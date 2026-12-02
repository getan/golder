package memory

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeCoreFile(t *testing.T, root, rel, body string) string {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCoreReaderListsOnlyGlobalAndCurrentProject(t *testing.T) {
	root := t.TempDir()
	writeCoreFile(t, root, "global/core/preferences.md", "---\ndescription: Stable user preferences\n---\n# Preferences\n\nBe concise.")
	writeCoreFile(t, root, "projects/proj-a/core/constraints.md", "# Constraints\n\nNever rewrite history.")
	writeCoreFile(t, root, "projects/proj-b/core/secret.md", "other project")

	reader := CoreReader{Root: root, ProjectID: "proj-a"}
	blocks, err := reader.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 2 {
		t.Fatalf("blocks = %+v, want global + current project", blocks)
	}
	if blocks[0].Name != "global/preferences" || blocks[0].Description != "Stable user preferences" {
		t.Fatalf("global block = %+v", blocks[0])
	}
	if blocks[1].Name != "project/constraints" {
		t.Fatalf("project block = %+v", blocks[1])
	}
	for _, b := range blocks {
		if strings.Contains(b.Path, "proj-b") {
			t.Fatalf("other project leaked: %+v", b)
		}
	}
}

func TestCoreReaderReadAndTruncate(t *testing.T) {
	root := t.TempDir()
	writeCoreFile(t, root, "global/core/preferences.md", "---\ndescription: Preferences\n---\n\nBe concise and use Chinese.")
	reader := CoreReader{Root: root, ProjectID: "proj-a"}

	content, err := reader.Read("global/preferences", 8)
	if err != nil {
		t.Fatal(err)
	}
	if content.Body != "Be conci" || !content.Truncated {
		t.Fatalf("content = %+v", content)
	}
	if strings.Contains(content.Body, "description") {
		t.Fatalf("frontmatter leaked into read body: %q", content.Body)
	}

	if _, err := reader.Read("project/constraints", 0); err == nil {
		t.Fatal("expected missing project block to fail")
	}
	if _, err := reader.Read("../global/preferences", 0); err == nil {
		t.Fatal("expected unsafe name to fail")
	}
}

func TestCoreReaderEmptyAndOtherProject(t *testing.T) {
	root := t.TempDir()
	writeCoreFile(t, root, "projects/proj-b/core/secret.md", "other project")
	reader := CoreReader{Root: root, ProjectID: "proj-a"}
	blocks, err := reader.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 0 {
		t.Fatalf("other project leaked: %+v", blocks)
	}
	if _, err := reader.Read("project/secret", 0); err == nil {
		t.Fatal("expected other-project read to fail")
	}
}
