package memory

import (
	"os"
	"testing"
	"time"
)

// seedSearchCorpus writes a small memory corpus and indexes it. "checkpoint" is
// deliberately a common word (appears in many docs) while "permission" and
// "deadlock" are rare, so BM25 + the relative floor can be exercised.
func seedSearchCorpus(t *testing.T, st *Store, root string) map[string]string {
	t.Helper()
	paths := map[string]string{}
	paths["rare"] = writeFile(t, root,
		"permission deadlock encountered during checkpoint save then retry succeeded",
		"projects", "proj1", "notes", "rare.md")
	paths["c1"] = writeFile(t, root, "checkpoint state alpha", "global", "checkpoint", "c1.md")
	paths["c2"] = writeFile(t, root, "checkpoint state beta", "global", "checkpoint", "c2.md")
	paths["c3"] = writeFile(t, root, "checkpoint state gamma", "global", "checkpoint", "c3.md")
	paths["c4"] = writeFile(t, root, "checkpoint state delta", "global", "checkpoint", "c4.md")
	paths["user"] = writeFile(t, root, "unrelated grocery shopping list", "global", "user", "u1.md")
	if _, err := st.Reconcile(); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	return paths
}

func resultPaths(rs []SearchResult) map[string]bool {
	m := make(map[string]bool, len(rs))
	for _, r := range rs {
		m[r.Path] = true
	}
	return m
}

func TestSearchMultiWordOrRecall(t *testing.T) {
	st, root, _ := openTempWithRoots(t)
	p := seedSearchCorpus(t, st, root)

	// OR recall: a query spanning a rare word (in one doc) and the common word
	// (in several) should surface docs matching either. Disable the floor so we
	// verify raw OR recall independent of trimming.
	res, err := st.Search("permission checkpoint", SearchOptions{ScoreFloor: -1})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	got := resultPaths(res)
	if !got[p["rare"]] {
		t.Fatalf("expected rare doc in recall results, got %v", got)
	}
	if !got[p["c1"]] {
		t.Fatalf("expected a checkpoint doc in recall results, got %v", got)
	}
}

func TestSearchScoreFloorDropsCommonWordOnly(t *testing.T) {
	st, root, _ := openTempWithRoots(t)
	p := seedSearchCorpus(t, st, root)

	// The rare doc matches permission+deadlock+checkpoint; the c* docs match
	// only the common "checkpoint". With the default floor the multi-rare doc
	// ranks top and the common-word-only docs are trimmed.
	res, err := st.Search("permission deadlock checkpoint", SearchOptions{})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(res) == 0 {
		t.Fatal("expected at least the top result")
	}
	if res[0].Path != p["rare"] {
		t.Fatalf("expected rare doc ranked top, got %q", res[0].Path)
	}
	// Higher = better after negation: the top score should be positive-most.
	for _, r := range res[1:] {
		if r.Score > res[0].Score {
			t.Fatalf("result %q outscored the top hit", r.Path)
		}
	}
	got := resultPaths(res)
	for _, key := range []string{"c1", "c2", "c3", "c4"} {
		if got[p[key]] {
			t.Fatalf("common-word-only doc %s should have been dropped by floor, got %v", key, got)
		}
	}
}

func TestSearchScopeAndTypeFilters(t *testing.T) {
	st, root, _ := openTempWithRoots(t)
	p := seedSearchCorpus(t, st, root)

	// scope filter: only the projects doc should match under scope=projects.
	res, err := st.Search("checkpoint permission", SearchOptions{Scope: "projects", ScoreFloor: -1})
	if err != nil {
		t.Fatalf("Search scope: %v", err)
	}
	got := resultPaths(res)
	if !got[p["rare"]] || len(got) != 1 {
		t.Fatalf("scope=projects should return only the rare doc, got %v", got)
	}

	// type filter: only global/checkpoint docs, none of the projects/user docs.
	res, err = st.Search("checkpoint permission", SearchOptions{Type: string(TypeCheckpoint), ScoreFloor: -1})
	if err != nil {
		t.Fatalf("Search type: %v", err)
	}
	got = resultPaths(res)
	if got[p["rare"]] || got[p["user"]] {
		t.Fatalf("type=checkpoint should exclude non-checkpoint docs, got %v", got)
	}
	if !got[p["c1"]] {
		t.Fatalf("type=checkpoint should include checkpoint docs, got %v", got)
	}
}

func TestSearchScopes(t *testing.T) {
	st, root, _ := openTempWithRoots(t)
	global := writeFile(t, root, "scope needle global", "global", "notes", "global.md")
	projectA := writeFile(t, root, "scope needle project a", "projects", "proj-a", "notes", "a.md")
	projectB := writeFile(t, root, "scope needle project b", "projects", "proj-b", "notes", "b.md")
	session := writeFile(t, root, "scope needle session", "sessions", "sess-1", "notes", "s.md")
	if _, err := st.Reconcile(); err != nil {
		t.Fatal(err)
	}

	res, err := st.Search("needle", SearchOptions{
		Scopes: []ScopeRef{
			{Scope: ScopeGlobal},
			{Scope: ScopeProjects, ScopeID: "proj-a"},
			{Scope: ScopeSessions, ScopeID: "sess-1"},
		},
		ScoreFloor: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := resultPaths(res)
	for _, want := range []string{global, projectA, session} {
		if !got[want] {
			t.Fatalf("missing scoped result %q: %v", want, got)
		}
	}
	if got[projectB] {
		t.Fatalf("cross-project result leaked: %v", got)
	}

	res, err = st.Search("needle", SearchOptions{
		Scopes:     []ScopeRef{{Scope: ScopeProjects, ScopeID: "proj-b"}},
		ScoreFloor: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := resultPaths(res); len(got) != 1 || !got[projectB] {
		t.Fatalf("single project scope = %v, want project-b", got)
	}
}

func TestSearchCJKSubstring(t *testing.T) {
	st, root, _ := openTempWithRoots(t)
	writeFile(t, root, "修改配置文件后重启服务", "global", "notes", "cjk.md")
	if _, err := st.Reconcile(); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"配置文件", "配置", "文件"} {
		res, err := st.Search(query, SearchOptions{ScoreFloor: -1})
		if err != nil {
			t.Fatalf("Search(%q): %v", query, err)
		}
		if len(res) == 0 {
			t.Fatalf("Search(%q) found no CJK hit", query)
		}
		if res[0].Snippet == "" {
			t.Fatalf("Search(%q) returned an empty snippet", query)
		}
	}
}

func TestRankScoreRecencyAndAccess(t *testing.T) {
	now := time.Now()
	recent := rankScore(1, 0, 0, now.Add(-time.Hour).UnixNano(), 0, now)
	old := rankScore(1, 0, 0, now.AddDate(-1, 0, 0).UnixNano(), 0, now)
	if recent <= old {
		t.Fatalf("recent score %f should exceed old %f", recent, old)
	}
	used := rankScore(1, 20, now.Add(-time.Hour).UnixNano(), now.Add(-time.Hour).UnixNano(), 0, now)
	if used <= recent {
		t.Fatalf("accessed score %f should exceed recent %f", used, recent)
	}
	important := rankScore(1, 0, 0, now.AddDate(-1, 0, 0).UnixNano(), 1, now)
	if important <= old {
		t.Fatalf("important score %f should exceed old %f", important, old)
	}
}

func TestSearchRecencyRanking(t *testing.T) {
	st, root, _ := openTempWithRoots(t)
	oldPath := writeFile(t, root, "ranking needle", "global", "notes", "old.md")
	recentPath := writeFile(t, root, "ranking needle", "global", "notes", "recent.md")
	now := time.Now()
	if err := os.Chtimes(oldPath, now.AddDate(-1, 0, 0), now.AddDate(-1, 0, 0)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(recentPath, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Reconcile(); err != nil {
		t.Fatal(err)
	}
	res, err := st.Search("needle", SearchOptions{ScoreFloor: -1, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) < 2 || res[0].Path != recentPath {
		t.Fatalf("recent memory should rank first: %+v", res)
	}
}

func TestSearchAccessRanking(t *testing.T) {
	st, root, _ := openTempWithRoots(t)
	coldPath := writeFile(t, root, "ranking needle", "global", "notes", "cold.md")
	hotPath := writeFile(t, root, "ranking needle", "global", "notes", "hot.md")
	if _, err := st.Reconcile(); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`UPDATE memory_index SET access_count = 20, last_accessed_at = ? WHERE path = ?`,
		time.Now().UnixNano(), hotPath); err != nil {
		t.Fatal(err)
	}
	res, err := st.Search("needle", SearchOptions{ScoreFloor: -1, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) < 2 || res[0].Path != hotPath {
		t.Fatalf("accessed memory should rank first: %+v (cold=%s)", res, coldPath)
	}
}

func TestSearchImportanceRanking(t *testing.T) {
	st, root, _ := openTempWithRoots(t)
	lowPath := writeFile(t, root, "---\nimportance: 0.1\n---\nranking needle", "global", "notes", "low.md")
	highPath := writeFile(t, root, "---\nimportance: 0.9\n---\nranking needle", "global", "notes", "high.md")
	now := time.Now()
	if err := os.Chtimes(lowPath, now, now); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(highPath, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Reconcile(); err != nil {
		t.Fatal(err)
	}
	res, err := st.Search("needle", SearchOptions{ScoreFloor: -1, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) < 2 || res[0].Path != highPath {
		t.Fatalf("high-importance memory should rank first: %+v", res)
	}
}

func TestSearchEmptyQueryReturnsNil(t *testing.T) {
	st, root, _ := openTempWithRoots(t)
	seedSearchCorpus(t, st, root)

	for _, q := range []string{"", "   ", "!!! ??? ---"} {
		res, err := st.Search(q, SearchOptions{})
		if err != nil {
			t.Fatalf("Search(%q): unexpected error %v", q, err)
		}
		if res != nil {
			t.Fatalf("Search(%q): expected nil results, got %v", q, res)
		}
	}
}

func TestSearchReconcileFirst(t *testing.T) {
	st, root, _ := openTempWithRoots(t)
	// Write a file but do NOT reconcile manually; ReconcileFirst should index it.
	writeFile(t, root, "lazy reconciled permission deadlock content", "global", "notes", "lazy.md")

	res, err := st.Search("permission deadlock", SearchOptions{ReconcileFirst: true})
	if err != nil {
		t.Fatalf("Search ReconcileFirst: %v", err)
	}
	if len(res) == 0 {
		t.Fatal("ReconcileFirst should have indexed and matched the lazy doc")
	}
}

func TestSearchLimit(t *testing.T) {
	st, root, _ := openTempWithRoots(t)
	seedSearchCorpus(t, st, root)

	res, err := st.Search("checkpoint", SearchOptions{Limit: 2, ScoreFloor: -1})
	if err != nil {
		t.Fatalf("Search limit: %v", err)
	}
	if len(res) > 2 {
		t.Fatalf("limit=2 should cap results, got %d", len(res))
	}
}
