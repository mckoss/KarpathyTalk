package app

import (
	"database/sql"
	"fmt"
	"log"
	"math"
	"sort"
	"time"
)

// Trending feed configuration. The feed is computed by a background goroutine
// every trendingRebuildInterval and stored in the trending_posts table. Reads
// against the trending tab are then plain SQL against that materialized view.
const (
	// Only posts created within this many days are eligible for trending.
	// The gravity formula already buries older posts; this is just pruning.
	trendingWindowDays = 7

	// Maximum number of posts kept in the trending_posts table.
	trendingTopN = 200

	// Decay exponent in the score denominator. 1.8 matches Hacker News.
	trendingDecayExponent = 1.8

	// How often the background goroutine rebuilds the trending table.
	trendingRebuildInterval = 3 * time.Minute
)

// startTrendingRebuilder runs an initial trending rebuild synchronously and
// then spawns a goroutine that rebuilds on a fixed interval. Errors are
// logged and otherwise ignored — a failed rebuild leaves the previous
// trending table in place. The goroutine has no shutdown story; it dies
// with the process, which matches the rest of this binary's lifecycle.
func (app *App) startTrendingRebuilder() {
	if err := app.RebuildTrending(); err != nil {
		log.Printf("trending: initial rebuild failed: %v", err)
	}
	go func() {
		ticker := time.NewTicker(trendingRebuildInterval)
		defer ticker.Stop()
		for range ticker.C {
			if err := app.RebuildTrending(); err != nil {
				log.Printf("trending: rebuild failed: %v", err)
			}
		}
	}()
}

// RebuildTrending recomputes the trending_posts table from posts in the last
// trendingWindowDays days. Posts are scored using a Hacker News-style gravity
// formula:
//
//	score = engagement / (age_hours + 2)^trendingDecayExponent
//
// where engagement counts non-self likes, reposts, and replies. Self-engagement
// (the author liking / reposting / replying to their own post) is excluded so
// authors can't game the trending feed by bumping their own posts. We compute
// engagement fresh from the likes / reposts / posts tables rather than using
// the denormalized counters on posts, because those counters intentionally
// track total interactions for display and include self-engagement.
//
// Posts with zero real engagement are skipped entirely. The top trendingTopN
// scored posts are written to trending_posts in rank order (1 = highest
// score). The whole rebuild is wrapped in a single transaction so readers
// always see either the previous state or the new state, never a half-rebuilt
// table.
func (app *App) RebuildTrending() error {
	cutoff := time.Now().UTC().Add(-trendingWindowDays * 24 * time.Hour)

	// Candidates: every top-level post in the rolling window. We load
	// author_id for self-engagement filtering and created_at for scoring.
	type candidate struct {
		id        int64
		authorID  int64
		createdAt time.Time
	}
	var candidates []candidate
	rows, err := app.DB.Query(`
		SELECT id, author_id, created_at
		FROM posts
		WHERE parent_post_id IS NULL AND created_at > ?
	`, cutoff)
	if err != nil {
		return fmt.Errorf("trending: query candidates: %w", err)
	}
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.authorID, &c.createdAt); err != nil {
			rows.Close()
			return fmt.Errorf("trending: scan candidate: %w", err)
		}
		candidates = append(candidates, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("trending: iterate candidates: %w", err)
	}

	// Accumulate non-self engagement per post via three GROUP BY queries.
	// Each joins back to posts so we can (a) restrict to top-level posts in
	// the window and (b) filter out rows where the actor is the post's author.
	engagement := make(map[int64]int64, len(candidates))
	accumulate := func(query string) error {
		rows, err := app.DB.Query(query, cutoff)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var postID, count int64
			if err := rows.Scan(&postID, &count); err != nil {
				return err
			}
			engagement[postID] += count
		}
		return rows.Err()
	}

	if err := accumulate(`
		SELECT c.parent_post_id, COUNT(*)
		FROM posts c
		JOIN posts p ON p.id = c.parent_post_id
		WHERE p.parent_post_id IS NULL
		  AND p.created_at > ?
		  AND c.author_id != p.author_id
		GROUP BY c.parent_post_id
	`); err != nil {
		return fmt.Errorf("trending: replies: %w", err)
	}
	if err := accumulate(`
		SELECT l.post_id, COUNT(*)
		FROM likes l
		JOIN posts p ON p.id = l.post_id
		WHERE p.parent_post_id IS NULL
		  AND p.created_at > ?
		  AND l.user_id != p.author_id
		GROUP BY l.post_id
	`); err != nil {
		return fmt.Errorf("trending: likes: %w", err)
	}
	if err := accumulate(`
		SELECT r.post_id, COUNT(*)
		FROM reposts r
		JOIN posts p ON p.id = r.post_id
		WHERE p.parent_post_id IS NULL
		  AND p.created_at > ?
		  AND r.user_id != p.author_id
		GROUP BY r.post_id
	`); err != nil {
		return fmt.Errorf("trending: reposts: %w", err)
	}

	// Score each candidate using its real (non-self) engagement.
	type scored struct {
		id    int64
		score float64
	}
	var ranked []scored
	now := time.Now().UTC()
	for _, c := range candidates {
		eng := engagement[c.id]
		if eng == 0 {
			continue
		}
		ageHours := now.Sub(c.createdAt).Hours()
		if ageHours < 0 {
			ageHours = 0
		}
		score := float64(eng) / math.Pow(ageHours+2, trendingDecayExponent)
		ranked = append(ranked, scored{id: c.id, score: score})
	}

	sort.Slice(ranked, func(i, j int) bool {
		return ranked[i].score > ranked[j].score
	})
	if len(ranked) > trendingTopN {
		ranked = ranked[:trendingTopN]
	}

	tx, err := app.DB.Begin()
	if err != nil {
		return fmt.Errorf("trending: begin tx: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`DELETE FROM trending_posts`); err != nil {
		return fmt.Errorf("trending: delete: %w", err)
	}
	stmt, err := tx.Prepare(`INSERT INTO trending_posts (rank, post_id, score) VALUES (?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("trending: prepare insert: %w", err)
	}
	defer stmt.Close()
	for i, c := range ranked {
		if _, err := stmt.Exec(i+1, c.id, c.score); err != nil {
			return fmt.Errorf("trending: insert rank %d: %w", i+1, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("trending: commit: %w", err)
	}
	return nil
}

// GetTrendingPosts returns posts from the trending_posts materialized table,
// ordered by precomputed rank. Pagination uses afterRank as a cursor: pass 0
// for the first page, then the rank of the last post returned for subsequent
// pages. Returns a parallel slice of ranks so callers can pick the right
// cursor value after their own slicing — important when the rank space has
// gaps (deletions cascade into trending_posts between rebuilds).
func (app *App) GetTrendingPosts(limit int, afterRank int64) ([]*Post, []int64, error) {
	rows, err := app.DB.Query(`
		SELECT t.rank,
		       p.id, p.author_id, p.content, p.content_html, p.parent_post_id, p.parent_post_revision_id,
		       p.quote_of_id, p.quote_of_revision_id,
		       p.created_at, p.edited_at, p.like_count, p.repost_count, p.comment_count,
		       p.current_revision_id, p.revision_count
		FROM trending_posts t
		JOIN posts p ON p.id = t.post_id
		WHERE t.rank > ?
		ORDER BY t.rank
		LIMIT ?
	`, afterRank, limit)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	var posts []*Post
	var ranks []int64
	for rows.Next() {
		p := &Post{}
		var rank int64
		var parentPostID sql.NullInt64
		var parentPostRevisionID sql.NullInt64
		var quoteOfID sql.NullInt64
		var quoteOfRevisionID sql.NullInt64
		var editedAt sql.NullTime
		if err := rows.Scan(
			&rank,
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
		posts = append(posts, p)
		ranks = append(ranks, rank)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return posts, ranks, nil
}
