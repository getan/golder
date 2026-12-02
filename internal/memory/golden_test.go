package memory

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestGoldenRetrieval is a small deterministic evaluation set for the local
// retrieval contract: English BM25, CJK substring n-grams, scope isolation,
// global preferences, and session episodes.
func TestGoldenRetrieval(t *testing.T) {
	st, root, _ := openTempWithRoots(t)
	files := []struct {
		rel  []string
		body string
	}{
		{[]string{"global", "user", "prefs.md"}, "user prefers concise Chinese answers and dark mode"},
		{[]string{"projects", "proj-a", "reference", "auth.md"}, "permission deadlock during checkpoint retry"},
		{[]string{"projects", "proj-a", "notes", "cjk.md"}, "修改配置文件后重启服务"},
		{[]string{"sessions", "sess-a", "episodes", "experiment.md"}, "temporary branch experiment"},
		{[]string{"projects", "proj-b", "notes", "other.md"}, "permission deadlock in unrelated project"},
	}
	for _, f := range files {
		writeFile(t, root, f.body, f.rel...)
	}
	if _, err := st.Reconcile(); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		query    string
		scopes   []ScopeRef
		wantFile string
		notWant  string
	}{
		{
			name:     "english project recall",
			query:    "permission deadlock",
			scopes:   []ScopeRef{{Scope: ScopeProjects, ScopeID: "proj-a"}},
			wantFile: "auth.md",
			notWant:  "other.md",
		},
		{
			name:     "cjk substring",
			query:    "配置文件",
			scopes:   []ScopeRef{{Scope: ScopeProjects, ScopeID: "proj-a"}},
			wantFile: "cjk.md",
		},
		{
			name:     "global preference",
			query:    "concise Chinese",
			scopes:   []ScopeRef{{Scope: ScopeGlobal}},
			wantFile: "prefs.md",
		},
		{
			name:     "session episode",
			query:    "temporary experiment",
			scopes:   []ScopeRef{{Scope: ScopeSessions, ScopeID: "sess-a"}},
			wantFile: "experiment.md",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := st.Search(tc.query, SearchOptions{Scopes: tc.scopes, ScoreFloor: -1, Limit: 10})
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, r := range res {
				got = append(got, filepath.Base(r.Path))
			}
			joined := strings.Join(got, ",")
			if !strings.Contains(joined, tc.wantFile) {
				t.Fatalf("query %q got %v, want %s", tc.query, got, tc.wantFile)
			}
			if tc.notWant != "" && strings.Contains(joined, tc.notWant) {
				t.Fatalf("query %q leaked %s: %v", tc.query, tc.notWant, got)
			}
		})
	}
}
