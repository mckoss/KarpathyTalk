package app

import (
	"database/sql"
	"fmt"
	"log"
	"math"
	"time"
)

// TimeScore ranking algorithm.
//
// Instead of periodically recomputing all scores (O(n) every few minutes),
// TimeScore stores a single float64 per post that is updated O(1) at the
// moment engagement changes. The value is directly comparable across all
// posts without recomputation.
//
// The key insight: use exponential decay and work in log-space.
//
//	raw_score(t) = engagement * e^(-λ * age(t))
//
// Taking the log:
//
//	timescore = log(engagement) + λ * created_hours_since_epoch
//	          = log(engagement) + λ * created_hours
//	          ─────────────────   ─────────────────
//	          changes on events   fixed at creation
//
// Since λ * created_hours is constant for a given post, and log(engagement)
// only changes when someone likes/reposts/replies, the stored timescore
// only needs updating on engagement events — not on every tick of the clock.
//
// Comparing two timescores is equivalent to comparing their raw scores at
// any point in time, because the time-dependent term (−λ * now) cancels out:
//
//	timescore_A > timescore_B
//	⟺ log(eng_A) + λ*created_A > log(eng_B) + λ*created_B
//	⟺ log(eng_A) - λ*(now - created_A) > log(eng_B) - λ*(now - created_B)
//	⟺ raw_score_A(now) > raw_score_B(now)
//
// This means the ORDER BY on timescore is always correct without any
// periodic refresh. Working in log-space also avoids floating-point
// underflow that would occur with raw exponential decay on old posts.
//
// The decay constant λ is chosen so that the half-life is approximately
// 6 hours, roughly matching the behavior of the original HN-style formula
// with exponent 1.8.

const (
	// Half-life of the exponential decay in hours. A post's effective score
	// halves every this many hours if no new engagement arrives.
	timescoreHalfLifeHours = 6.0

	// Derived decay constant: λ = ln(2) / half_life.
	timescoreLambda = 0.693147180559945 / timescoreHalfLifeHours

	// Epoch for converting wall-clock time to "created_hours". Using a fixed
	// epoch keeps the numbers in a reasonable range. Any date before the
	// first possible post works.
	// 2026-01-01T00:00:00Z
	timescoreEpochUnix int64 = 1767225600

	// Minimum engagement before a post appears in trending. Matches the
	// original algorithm's behavior of excluding zero-engagement posts.
	timescoreMinEngagement = 1

	// How often to run the light maintenance pass that catches any posts
	// whose timescore was missed. This is NOT the scoring hot path.
	timescoreMaintenanceInterval = 10 * time.Minute
)

// timescoreEpochHours converts a time.Time to hours since the timescore epoch.
func timescoreEpochHours(t time.Time) float64 {
	return t.Sub(time.Unix(timescoreEpochUnix, 0)).Hours()
}

// computeTimescore calculates the timescore for a post given its creation
// time and its current non-self engagement count.
//
//	timescore = log(engagement) + λ * created_hours_since_epoch
//
// Returns (score, true) for positive engagement, or (0, false) for zero.
func computeTimescore(createdAt time.Time, engagement int64) (float64, bool) {
	if engagement < int64(timescoreMinEngagement) {
		return 0, false
	}
	createdHours := timescoreEpochHours(createdAt)
	score := math.Log(float64(engagement)) + timescoreLambda*createdHours
	return score, true
}

// --- Schema migration ---

// EnsureTimescoreColumn adds the timescore column to the posts table if it
// doesn't already exist, and creates the index for trending queries. Safe
// to call on every startup.
func (app *App) EnsureTimescoreColumn() error {
	var count int
	err := app.DB.QueryRow(`
		SELECT COUNT(*) FROM pragma_table_info('posts') WHERE name = 'timescore'
	`).Scan(&count)
	if err != nil {
		return fmt.Errorf("timescore: check column: %w", err)
	}
	if count == 0 {
		if _, err := app.DB.Exec(`ALTER TABLE posts ADD COLUMN timescore REAL`); err != nil {
			return fmt.Errorf("timescore: add column: %w", err)
		}
		log.Println("timescore: added timescore column to posts table")
	}

	// Partial index: only top-level posts with a score are candidates.
	if _, err := app.DB.Exec(`
		CREATE INDEX IF NOT EXISTS idx_posts_timescore
		ON posts(timescore DESC)
		WHERE timescore IS NOT NULL AND parent_post_id IS NULL
	`); err != nil {
		return fmt.Errorf("timescore: create index: %w", err)
	}
	return nil
}

// --- Event-driven score updates ---

// refreshTimescore recomputes the timescore for a single post from scratch.
// It queries the non-self engagement (likes + reposts + replies) and writes
// the result. Called within a transaction from engagement toggle paths.
func (app *App) refreshTimescore(tx *sql.Tx, postID int64) error {
	var rootAuthorID int64
	var rootCreatedAt time.Time
	err := tx.QueryRow(`
		SELECT author_id, created_at FROM posts WHERE id = ?
	`, postID).Scan(&rootAuthorID, &rootCreatedAt)
	if err != nil {
		return fmt.Errorf("timescore: lookup post %d: %w", postID, err)
	}

	// Count non-self engagement across all three signals.
	var engagement int64

	var likeCnt int64
	if err := tx.QueryRow(`
		SELECT COUNT(*) FROM likes WHERE post_id = ? AND user_id != ?
	`, postID, rootAuthorID).Scan(&likeCnt); err != nil {
		return fmt.Errorf("timescore: count likes: %w", err)
	}
	engagement += likeCnt

	var repostCnt int64
	if err := tx.QueryRow(`
		SELECT COUNT(*) FROM reposts WHERE post_id = ? AND user_id != ?
	`, postID, rootAuthorID).Scan(&repostCnt); err != nil {
		return fmt.Errorf("timescore: count reposts: %w", err)
	}
	engagement += repostCnt

	var replyCnt int64
	if err := tx.QueryRow(`
		SELECT COUNT(*) FROM posts WHERE parent_post_id = ? AND author_id != ?
	`, postID, rootAuthorID).Scan(&replyCnt); err != nil {
		return fmt.Errorf("timescore: count replies: %w", err)
	}
	engagement += replyCnt

	score, ok := computeTimescore(rootCreatedAt, engagement)
	if !ok {
		if _, err := tx.Exec(`UPDATE posts SET timescore = NULL WHERE id = ?`, postID); err != nil {
			return fmt.Errorf("timescore: clear score: %w", err)
		}
		return nil
	}
	if _, err := tx.Exec(`UPDATE posts SET timescore = ? WHERE id = ?`, score, postID); err != nil {
		return fmt.Errorf("timescore: update score: %w", err)
	}
	return nil
}

// RefreshTimescoreForPost is the non-transactional wrapper for refreshing a
// single post's timescore.
func (app *App) RefreshTimescoreForPost(postID int64) error {
	tx, err := app.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := app.refreshTimescore(tx, postID); err != nil {
		return err
	}
	return tx.Commit()
}

// UpdateTimescoreOnLike should be called after a like is toggled.
func (app *App) UpdateTimescoreOnLike(postID int64) {
	if err := app.RefreshTimescoreForPost(postID); err != nil {
		log.Printf("timescore: update on like for post %d: %v", postID, err)
	}
}

// UpdateTimescoreOnRepost should be called after a repost is toggled.
func (app *App) UpdateTimescoreOnRepost(postID int64) {
	if err := app.RefreshTimescoreForPost(postID); err != nil {
		log.Printf("timescore: update on repost for post %d: %v", postID, err)
	}
}

// UpdateTimescoreOnReply should be called after a reply is created.
func (app *App) UpdateTimescoreOnReply(parentPostID int64) {
	if err := app.RefreshTimescoreForPost(parentPostID); err != nil {
		log.Printf("timescore: update on reply for post %d: %v", parentPostID, err)
	}
}

// --- Trending query ---

// GetTrendingPosts returns top-level posts ordered by timescore descending.
// Uses OFFSET-based pagination via afterRank for compatibility with the
// existing handler interface (afterRank == 0 → first page).
func (app *App) GetTrendingPosts(limit int, afterRank int64) ([]*Post, []int64, error) {
	var rows *sql.Rows
	var err error

	if afterRank == 0 {
		rows, err = app.DB.Query(`
			SELECT p.id, p.author_id, p.content, p.content_html, p.parent_post_id,
			       p.parent_post_revision_id, p.quote_of_id, p.quote_of_revision_id,
			       p.created_at, p.edited_at, p.like_count, p.repost_count, p.comment_count,
			       p.current_revision_id, p.revision_count
			FROM posts p
			WHERE p.timescore IS NOT NULL AND p.parent_post_id IS NULL
			ORDER BY p.timescore DESC
			LIMIT ?
		`, limit)
	} else {
		rows, err = app.DB.Query(`
			SELECT p.id, p.author_id, p.content, p.content_html, p.parent_post_id,
			       p.parent_post_revision_id, p.quote_of_id, p.quote_of_revision_id,
			       p.created_at, p.edited_at, p.like_count, p.repost_count, p.comment_count,
			       p.current_revision_id, p.revision_count
			FROM posts p
			WHERE p.timescore IS NOT NULL AND p.parent_post_id IS NULL
			ORDER BY p.timescore DESC
			LIMIT ? OFFSET ?
		`, limit, afterRank)
	}
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	var posts []*Post
	var ranks []int64
	rank := afterRank
	for rows.Next() {
		p := &Post{}
		var parentPostID sql.NullInt64
		var parentPostRevisionID sql.NullInt64
		var quoteOfID sql.NullInt64
		var quoteOfRevisionID sql.NullInt64
		var editedAt sql.NullTime
		if err := rows.Scan(
			&p.ID, &p.AuthorID, &p.Content, &p.ContentHTML, &parentPostID, &parentPostRevisionID,
			&quoteOfID, &quoteOfRevisionID,
			&p.CreatedAt, &editedAt, &p.LikeCount, &p.RepostCount, &p.ReplyCount,
			&p.CurrentRevisionID, &p.RevisionCount,
		); err != nil {
			return nil, nil, err
		}
		if parentPostID.Valid {
			p.ParentPostID = &parentPostID.Int64
		}
		if parentPostRevisionID.Valid {
			p.ParentPostRevisionID = &parentPostRevisionID.Int64
		}
		if quoteOfID.Valid {
			p.QuoteOfID = &quoteOfID.Int64
		}
		if quoteOfRevisionID.Valid {
			p.QuoteOfRevisionID = &quoteOfRevisionID.Int64
		}
		if editedAt.Valid {
			p.EditedAt = &editedAt.Time
		}
		p.RevisionID = p.CurrentRevisionID
		p.RevisionNumber = p.RevisionCount
		p.RevisionCreatedAt = p.CreatedAt
		rank++
		posts = append(posts, p)
		ranks = append(ranks, rank)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return posts, ranks, nil
}

// --- Maintenance / backfill ---

// RebuildTrending does a full backfill of all timescores from scratch.
// Used for initial migration and as a consistency safety net. Unlike the
// original algorithm, this is NOT on the hot path — normal operation is
// event-driven via the UpdateTimescoreOn* methods.
func (app *App) RebuildTrending() error {
	type candidate struct {
		id int64
	}
	rows, err := app.DB.Query(`
		SELECT id FROM posts WHERE parent_post_id IS NULL
	`)
	if err != nil {
		return fmt.Errorf("timescore rebuild: query posts: %w", err)
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id); err != nil {
			rows.Close()
			return fmt.Errorf("timescore rebuild: scan: %w", err)
		}
		candidates = append(candidates, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("timescore rebuild: iterate: %w", err)
	}

	tx, err := app.DB.Begin()
	if err != nil {
		return fmt.Errorf("timescore rebuild: begin tx: %w", err)
	}
	defer tx.Rollback()

	for _, c := range candidates {
		if err := app.refreshTimescore(tx, c.id); err != nil {
			return fmt.Errorf("timescore rebuild: post %d: %w", c.id, err)
		}
	}

	return tx.Commit()
}

// startTrendingRebuilder ensures the timescore column exists, does an initial
// full backfill, and starts a light maintenance goroutine.
func (app *App) startTrendingRebuilder() {
	if err := app.EnsureTimescoreColumn(); err != nil {
		log.Printf("timescore: schema migration failed: %v", err)
		return
	}

	if err := app.RebuildTrending(); err != nil {
		log.Printf("timescore: initial rebuild failed: %v", err)
	}

	go func() {
		ticker := time.NewTicker(timescoreMaintenanceInterval)
		defer ticker.Stop()
		for range ticker.C {
			if err := app.RebuildTrending(); err != nil {
				log.Printf("timescore: maintenance rebuild failed: %v", err)
			}
		}
	}()
}
