package memory

import (
	"strings"
	"testing"
)

func TestBuildFtsQueryMultiWordOrJoin(t *testing.T) {
	got := buildFtsQuery("permission deadlock retry")
	want := `"permission" OR "deadlock" OR "retry"`
	if got != want {
		t.Fatalf("buildFtsQuery multi-word: got %q want %q", got, want)
	}
}

func TestBuildFtsQuerySingleToken(t *testing.T) {
	if got := buildFtsQuery("checkpoint"); got != `"checkpoint"` {
		t.Fatalf("buildFtsQuery single: got %q", got)
	}
}

func TestBuildFtsQueryCJKUsesNgrams(t *testing.T) {
	got := buildFtsQuery("配置文件")
	for _, want := range []string{`"配置"`, `"置文"`, `"文件"`, `"配置文"`, `"置文件"`} {
		if !strings.Contains(got, want) {
			t.Fatalf("buildFtsQuery CJK = %q, missing %s", got, want)
		}
	}
	if strings.Contains(got, `"配置文件"`) {
		t.Fatalf("buildFtsQuery should index CJK ngrams, got whole run: %q", got)
	}
}

func TestBuildFtsQueryPunctuationStripped(t *testing.T) {
	// FTS5 special chars and punctuation become separators; underscores and
	// digits are word characters.
	got := buildFtsQuery(`port: 5433 (postgres-db)  foo_bar`)
	want := `"port" OR "5433" OR "postgres" OR "db" OR "foo_bar"`
	if got != want {
		t.Fatalf("buildFtsQuery punctuation: got %q want %q", got, want)
	}
}

func TestBuildFtsQueryStripsEmbeddedQuotes(t *testing.T) {
	// A token can only contain word chars, so a raw double-quote is a
	// separator; but guard the strip explicitly.
	got := buildFtsQuery(`say "hello"`)
	want := `"say" OR "hello"`
	if got != want {
		t.Fatalf("buildFtsQuery quotes: got %q want %q", got, want)
	}
}

func TestBuildFtsQueryEmptyAndWhitespace(t *testing.T) {
	for _, in := range []string{"", "   ", "\t\n", "!!! ??? ... ---", "()[]{}"} {
		if got := buildFtsQuery(in); got != "" {
			t.Fatalf("buildFtsQuery(%q): got %q want empty", in, got)
		}
	}
}
