package app

import (
	"testing"
	"time"
)

// trendingTestSetup creates an "author" user plus a second "other" user and
// n top-level posts authored by author. Tests use author/other to construct
// realistic cross-user engagement (likes, reposts, replies from other) and
// self-engagement scenarios (the author engaging with their own posts).
func trendingTestSetup(t *testing.T, app *App, n int) (author, other *User, ids []int64) {
	t.Helper()
	author, err := app.UpsertUser(1, "author", "Author", "https://example.com/a.png")
	if err != nil {
		t.Fatalf("UpsertUser author: %v", err)
	}
	other, err = app.UpsertUser(2, "other", "Other", "https://example.com/o.png")
	if err != nil {
		t.Fatalf("UpsertUser other: %v", err)
	}
	ids = make([]int64, n)
	for i := 0; i < n; i++ {
		id, err := app.CreatePost(author.ID, "p", "<p>p</p>", nil, nil, nil, nil)
		if err != nil {
			t.Fatalf("CreatePost[%d]: %v", i, err)
		}
		ids[i] = id
	}
	return author, other, ids
}

// addReplies creates n replies to parentID authored by replier. Uses the real
// CreatePost path so parent.comment_count is bumped and a child posts row is
// created, which is what RebuildTrending actually counts.
func addReplies(t *testing.T, app *App, replier *User, parentID int64, n int) {
	t.Helper()
	parent := parentID
	for i := 0; i < n; i++ {
		if _, err := app.CreatePost(replier.ID, "r", "<p>r</p>", &parent, nil, nil, nil); err != nil {
			t.Fatalf("CreatePost reply: %v", err)
		}
	}
}

func setCreatedAt(t *testing.T, app *App, postID int64, when time.Time) {
	t.Helper()
	if _, err := app.DB.Exec(
		`UPDATE posts SET created_at = ? WHERE id = ?`,
		when.UTC(), postID,
	); err != nil {
		t.Fatalf("setCreatedAt(%d): %v", postID, err)
	}
}

func TestRebuildTrendingExcludesZeroEngagement(t *testing.T) {
	app := newTestApp(t)
	_, other, ids := trendingTestSetup(t, app, 3)

	// Only the middle post has real engagement; the other two should be excluded.
	addReplies(t, app, other, ids[1], 1)

	if err := app.RebuildTrending(); err != nil {
		t.Fatalf("RebuildTrending: %v", err)
	}
	posts, _, err := app.GetTrendingPosts(50, 0)
	if err != nil {
		t.Fatalf("GetTrendingPosts: %v", err)
	}
	if len(posts) != 1 {
		t.Fatalf("len(posts) = %d, want 1", len(posts))
	}
	if posts[0].ID != ids[1] {
		t.Fatalf("trending post = %d, want %d", posts[0].ID, ids[1])
	}
}

func TestRebuildTrendingOrdersByEngagementWhenAgesEqual(t *testing.T) {
	app := newTestApp(t)
	_, other, ids := trendingTestSetup(t, app, 3)

	// Identical age means age cancels out and the score reduces to engagement.
	pinned := time.Now().UTC().Add(-1 * time.Hour)
	for _, id := range ids {
		setCreatedAt(t, app, id, pinned)
	}
	addReplies(t, app, other, ids[0], 1)
	addReplies(t, app, other, ids[1], 10)
	addReplies(t, app, other, ids[2], 5)

	if err := app.RebuildTrending(); err != nil {
		t.Fatalf("RebuildTrending: %v", err)
	}
	posts, _, err := app.GetTrendingPosts(50, 0)
	if err != nil {
		t.Fatalf("GetTrendingPosts: %v", err)
	}
	if len(posts) != 3 {
		t.Fatalf("len(posts) = %d, want 3", len(posts))
	}
	want := []int64{ids[1], ids[2], ids[0]} // 10, 5, 1
	for i, w := range want {
		if posts[i].ID != w {
			t.Fatalf("posts[%d].ID = %d, want %d", i, posts[i].ID, w)
		}
	}
}

func TestRebuildTrendingAgeDecayBeatsRawEngagement(t *testing.T) {
	app := newTestApp(t)
	_, other, ids := trendingTestSetup(t, app, 2)

	// Old high-engagement post:  10 / (102)^1.8 ≈ 0.0024
	// Fresh low-engagement post:  2 / (2)^1.8   ≈ 0.5743
	addReplies(t, app, other, ids[0], 10)
	setCreatedAt(t, app, ids[0], time.Now().UTC().Add(-100*time.Hour))
	addReplies(t, app, other, ids[1], 2)
	setCreatedAt(t, app, ids[1], time.Now().UTC().Add(-1*time.Minute))

	if err := app.RebuildTrending(); err != nil {
		t.Fatalf("RebuildTrending: %v", err)
	}
	posts, _, err := app.GetTrendingPosts(50, 0)
	if err != nil {
		t.Fatalf("GetTrendingPosts: %v", err)
	}
	if len(posts) != 2 {
		t.Fatalf("len(posts) = %d, want 2", len(posts))
	}
	if posts[0].ID != ids[1] {
		t.Fatalf("posts[0].ID = %d, want %d (fresh post should rank first)", posts[0].ID, ids[1])
	}
}

func TestRebuildTrendingExcludesPostsOutsideWindow(t *testing.T) {
	app := newTestApp(t)
	_, other, ids := trendingTestSetup(t, app, 2)

	// Fresh post (inside window) with modest engagement, old post (outside
	// window) with much more engagement. The old post must still be excluded.
	addReplies(t, app, other, ids[0], 2)
	setCreatedAt(t, app, ids[0], time.Now().UTC().Add(-6*24*time.Hour))
	addReplies(t, app, other, ids[1], 10)
	setCreatedAt(t, app, ids[1], time.Now().UTC().Add(-8*24*time.Hour))

	if err := app.RebuildTrending(); err != nil {
		t.Fatalf("RebuildTrending: %v", err)
	}
	posts, _, err := app.GetTrendingPosts(50, 0)
	if err != nil {
		t.Fatalf("GetTrendingPosts: %v", err)
	}
	if len(posts) != 1 {
		t.Fatalf("len(posts) = %d, want 1", len(posts))
	}
	if posts[0].ID != ids[0] {
		t.Fatalf("posts[0].ID = %d, want %d", posts[0].ID, ids[0])
	}
}

func TestRebuildTrendingExcludesReplies(t *testing.T) {
	app := newTestApp(t)
	author, other, ids := trendingTestSetup(t, app, 1)
	parent := ids[0]

	// Parent gets one real reply from other so it's eligible for trending.
	addReplies(t, app, other, parent, 1)

	// Create a second reply-to-parent, then have author like the reply. The
	// reply now has cross-user engagement but it must never appear in the
	// trending feed because only top-level posts are eligible.
	parentPtr := parent
	replyID, err := app.CreatePost(other.ID, "r", "<p>r</p>", &parentPtr, nil, nil, nil)
	if err != nil {
		t.Fatalf("CreatePost reply: %v", err)
	}
	if _, err := app.ToggleLike(author.ID, replyID); err != nil {
		t.Fatalf("ToggleLike reply: %v", err)
	}

	if err := app.RebuildTrending(); err != nil {
		t.Fatalf("RebuildTrending: %v", err)
	}
	posts, _, err := app.GetTrendingPosts(50, 0)
	if err != nil {
		t.Fatalf("GetTrendingPosts: %v", err)
	}
	for _, p := range posts {
		if p.ID == replyID {
			t.Fatalf("reply %d unexpectedly present in trending", replyID)
		}
	}
	if len(posts) != 1 || posts[0].ID != parent {
		t.Fatalf("trending = %v, want exactly [%d]", postIDs(posts), parent)
	}
}

// TestRebuildTrendingSelfEngagementExcluded is the regression test for users
// gaming the feed by replying to / liking / reposting their own posts.
func TestRebuildTrendingSelfEngagementExcluded(t *testing.T) {
	app := newTestApp(t)
	author, other, ids := trendingTestSetup(t, app, 2)

	// Pin both posts to the same age so scoring is engagement-only.
	pinned := time.Now().UTC().Add(-1 * time.Hour)
	setCreatedAt(t, app, ids[0], pinned)
	setCreatedAt(t, app, ids[1], pinned)

	// ids[0]: 5 replies from another user — real engagement = 5.
	addReplies(t, app, other, ids[0], 5)

	// ids[1]: the author self-replies 5 times and also self-likes and
	// self-reposts. None of this should count.
	addReplies(t, app, author, ids[1], 5)
	if _, err := app.ToggleLike(author.ID, ids[1]); err != nil {
		t.Fatalf("ToggleLike self: %v", err)
	}
	selfPost, err := app.GetPost(ids[1])
	if err != nil {
		t.Fatalf("GetPost: %v", err)
	}
	if _, err := app.ToggleRepost(author.ID, ids[1], selfPost.CurrentRevisionID); err != nil {
		t.Fatalf("ToggleRepost self: %v", err)
	}

	if err := app.RebuildTrending(); err != nil {
		t.Fatalf("RebuildTrending: %v", err)
	}
	posts, _, err := app.GetTrendingPosts(50, 0)
	if err != nil {
		t.Fatalf("GetTrendingPosts: %v", err)
	}
	if len(posts) != 1 {
		t.Fatalf("len(posts) = %d, want 1 (got=%v)", len(posts), postIDs(posts))
	}
	if posts[0].ID != ids[0] {
		t.Fatalf("posts[0].ID = %d, want %d (self-engaged post should be excluded)", posts[0].ID, ids[0])
	}
}

func TestGetTrendingPostsCursorPagination(t *testing.T) {
	app := newTestApp(t)
	_, other, ids := trendingTestSetup(t, app, 5)

	// Pin all posts to the same age so order is engagement-only.
	pinned := time.Now().UTC().Add(-1 * time.Hour)
	for _, id := range ids {
		setCreatedAt(t, app, id, pinned)
	}
	addReplies(t, app, other, ids[0], 5)
	addReplies(t, app, other, ids[1], 4)
	addReplies(t, app, other, ids[2], 3)
	addReplies(t, app, other, ids[3], 2)
	addReplies(t, app, other, ids[4], 1)

	if err := app.RebuildTrending(); err != nil {
		t.Fatalf("RebuildTrending: %v", err)
	}

	want := []int64{ids[0], ids[1], ids[2], ids[3], ids[4]}
	var got []int64
	var afterRank int64
	for i := 0; i < 10; i++ { // safety bound
		posts, ranks, err := app.GetTrendingPosts(2, afterRank)
		if err != nil {
			t.Fatalf("GetTrendingPosts: %v", err)
		}
		if len(posts) == 0 {
			break
		}
		for _, p := range posts {
			got = append(got, p.ID)
		}
		afterRank = ranks[len(ranks)-1]
	}
	if len(got) != len(want) {
		t.Fatalf("got %d posts, want %d (got=%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got[%d] = %d, want %d (full got=%v)", i, got[i], want[i], got)
		}
	}
}

func TestRebuildTrendingIsIdempotent(t *testing.T) {
	app := newTestApp(t)
	_, other, ids := trendingTestSetup(t, app, 2)
	addReplies(t, app, other, ids[0], 5)
	addReplies(t, app, other, ids[1], 3)

	for i := 0; i < 3; i++ {
		if err := app.RebuildTrending(); err != nil {
			t.Fatalf("RebuildTrending #%d: %v", i, err)
		}
	}
	posts, ranks, err := app.GetTrendingPosts(50, 0)
	if err != nil {
		t.Fatalf("GetTrendingPosts: %v", err)
	}
	if len(posts) != 2 {
		t.Fatalf("len(posts) = %d, want 2", len(posts))
	}
	// Ranks should always be 1 and 2 — never accumulate across rebuilds.
	if ranks[0] != 1 || ranks[1] != 2 {
		t.Fatalf("ranks = %v, want [1 2]", ranks)
	}
}

func postIDs(posts []*Post) []int64 {
	out := make([]int64, len(posts))
	for i, p := range posts {
		out[i] = p.ID
	}
	return out
}
