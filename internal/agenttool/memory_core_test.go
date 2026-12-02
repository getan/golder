package agenttool

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getan/golder/internal/memory"
)

func writeCoreToolFile(t *testing.T, root, rel, body string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func runMemoryCore(t *testing.T, tool *MemoryCoreTool, args map[string]any) (string, any) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	res, err := tool.Execute(context.Background(), "call-1", raw, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	return contentText(res.Content), res.Details
}

func TestMemoryCoreToolListAndRead(t *testing.T) {
	root := t.TempDir()
	writeCoreToolFile(t, root, "global/core/preferences.md", "---\ndescription: User preferences\n---\nBe concise.")
	writeCoreToolFile(t, root, "projects/proj-a/core/facts.md", "Project facts body.")
	tool := &MemoryCoreTool{Root: root, ProjectID: "proj-a"}

	text, details := runMemoryCore(t, tool, map[string]any{"action": "list"})
	if !strings.Contains(text, "global/preferences") || !strings.Contains(text, "project/facts") {
		t.Fatalf("list = %q", text)
	}
	if strings.Contains(text, "Be concise") {
		t.Fatalf("list must not include core body: %q", text)
	}
	if blocks, ok := details.([]memory.CoreBlock); !ok || len(blocks) != 2 {
		t.Fatalf("details = %T %+v", details, details)
	}

	text, details = runMemoryCore(t, tool, map[string]any{"action": "read", "name": "global/preferences", "max_chars": 5})
	if strings.Contains(text, "description") || !strings.Contains(text, "Be co") {
		t.Fatalf("read = %q", text)
	}
	if _, ok := details.(memory.CoreContent); !ok {
		t.Fatalf("details type = %T", details)
	}
}

func TestMemoryCoreToolRejectsUnknownAndNoRoot(t *testing.T) {
	tool := &MemoryCoreTool{}
	text, _ := runMemoryCore(t, tool, map[string]any{"action": "list"})
	if !strings.Contains(text, "no memory root") {
		t.Fatalf("no-root result = %q", text)
	}

	root := t.TempDir()
	writeCoreToolFile(t, root, "global/core/preferences.md", "body")
	tool = &MemoryCoreTool{Root: root}
	text, _ = runMemoryCore(t, tool, map[string]any{"action": "read", "name": "global/preferences"})
	if !strings.Contains(text, "body") {
		t.Fatalf("read = %q", text)
	}
	text, _ = runMemoryCore(t, tool, map[string]any{"action": "bogus"})
	if !strings.Contains(text, "unknown action") {
		t.Fatalf("unknown action = %q", text)
	}
}
