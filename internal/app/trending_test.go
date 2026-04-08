package app

import (
	"math"
	"testing"
	"time"
)

// trendingTestSetup creates an "author" user plus a second "other" user and
// n top-level posts authored by author.
func trendingTestSetup(t *testing.T, app *App, n int) (author, other *User, ids []int64) {
	t.Helper()

	// Ensure the timescore column exists in the test DB.
	if err := app.EnsureTimescoreColumn(); err != nil {
		t.Fatalf("EnsureTimescoreColumn: %v", err)
	}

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

	// Only the middle post has real engagement.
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

	// Identical age means the λ*created_hours term cancels out across posts,
	// so ordering reduces to log(engagement).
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

	// Old post with lots of engagement vs fresh post with little engagement.
	// With a 6-hour half-life, a 100-hour-old post is ~2^(100/6) ≈ 65000×
	// decayed, so 10 engagement won't beat 2 engagement on a fresh post.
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

func TestRebuildTrendingExcludesReplies(t *testing.T) {
	app := newTestApp(t)
	author, other, ids := trendingTestSetup(t, app, 1)
	parent := ids[0]

	addReplies(t, app, other, parent, 1)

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

func TestRebuildTrendingSelfEngagementExcluded(t *testing.T) {
	app := newTestApp(t)
	author, other, ids := trendingTestSetup(t, app, 2)

	pinned := time.Now().UTC().Add(-1 * time.Hour)
	setCreatedAt(t, app, ids[0], pinned)
	setCreatedAt(t, app, ids[1], pinned)

	// ids[0]: 5 real replies from other.
	addReplies(t, app, other, ids[0], 5)

	// ids[1]: self-engagement only — should have zero real engagement.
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
	for i := 0; i < 10; i++ {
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
	// Ranks should be 1, 2 (sequential from OFFSET pagination).
	if ranks[0] != 1 || ranks[1] != 2 {
		t.Fatalf("ranks = %v, want [1 2]", ranks)
	}
}

// TestComputeTimescore verifies the core math.
func TestComputeTimescore(t *testing.T) {
	epoch := time.Unix(timescoreEpochUnix, 0)

	// Zero engagement → no score.
	_, ok := computeTimescore(epoch, 0)
	if ok {
		t.Fatal("expected no score for zero engagement")
	}

	// A post created at epoch+10h with engagement=1:
	// score = log(1) + λ*10 = 0 + (ln2/6)*10 ≈ 1.1552
	created := epoch.Add(10 * time.Hour)
	score, ok := computeTimescore(created, 1)
	if !ok {
		t.Fatal("expected score for engagement=1")
	}
	expected := timescoreLambda * 10.0
	if math.Abs(score-expected) > 0.0001 {
		t.Fatalf("score = %f, want ≈ %f", score, expected)
	}

	// Newer post with same engagement should have higher timescore.
	newer := epoch.Add(20 * time.Hour)
	scoreNewer, _ := computeTimescore(newer, 1)
	if scoreNewer <= score {
		t.Fatalf("newer post score %f should be > older post score %f", scoreNewer, score)
	}

	// Same age, more engagement → higher score.
	scoreMore, _ := computeTimescore(created, 10)
	if scoreMore <= score {
		t.Fatalf("more engagement score %f should be > less engagement score %f", scoreMore, score)
	}
}

// TestTimescoreEventDriven verifies that UpdateTimescoreOn* methods update
// the score without requiring a full RebuildTrending call.
func TestTimescoreEventDriven(t *testing.T) {
	app := newTestApp(t)
	if err := app.EnsureTimescoreColumn(); err != nil {
		t.Fatalf("EnsureTimescoreColumn: %v", err)
	}

	author, err := app.UpsertUser(10, "author", "Author", "https://example.com/a.png")
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}
	other, err := app.UpsertUser(20, "other", "Other", "https://example.com/o.png")
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	postID, err := app.CreatePost(author.ID, "test", "<p>test</p>", nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("CreatePost: %v", err)
	}

	// No engagement yet — should not appear in trending.
	posts, _, err := app.GetTrendingPosts(50, 0)
	if err != nil {
		t.Fatalf("GetTrendingPosts: %v", err)
	}
	for _, p := range posts {
		if p.ID == postID {
			t.Fatal("post should not be in trending with zero engagement")
		}
	}

	// Like from other user, then event-driven update.
	if _, err := app.ToggleLike(other.ID, postID); err != nil {
		t.Fatalf("ToggleLike: %v", err)
	}
	app.UpdateTimescoreOnLike(postID)

	// Now it should appear.
	posts, _, err = app.GetTrendingPosts(50, 0)
	if err != nil {
		t.Fatalf("GetTrendingPosts: %v", err)
	}
	found := false
	for _, p := range posts {
		if p.ID == postID {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("post should appear in trending after event-driven like update")
	}

	// Unlike → should disappear.
	if _, err := app.ToggleLike(other.ID, postID); err != nil {
		t.Fatalf("ToggleLike (unlike): %v", err)
	}
	app.UpdateTimescoreOnLike(postID)

	posts, _, err = app.GetTrendingPosts(50, 0)
	if err != nil {
		t.Fatalf("GetTrendingPosts: %v", err)
	}
	for _, p := range posts {
		if p.ID == postID {
			t.Fatal("post should not be in trending after unlike")
		}
	}
}

func postIDs(posts []*Post) []int64 {
	out := make([]int64, len(posts))
	for i, p := range posts {
		out[i] = p.ID
	}
	return out
}
