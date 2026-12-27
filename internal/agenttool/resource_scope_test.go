package agenttool

import (
	"context"
	"testing"

	"github.com/getan/golder/internal/execsess"
	"github.com/getan/golder/internal/resourceguard"
)

func TestBashRecordsTheOwningResourceScope(t *testing.T) {
	sessions := execsess.NewManager()
	t.Cleanup(sessions.KillAll)
	tool := &BashTool{Dir: t.TempDir(), Sessions: sessions}
	scope := resourceguard.NewScope(context.Background(), resourceguard.ScopeSubagent)
	ctx := resourceguard.WithScope(t.Context(), scope)
	if _, err := runBashCtx(t, ctx, tool, map[string]any{"command": "echo ok"}, nil); err != nil {
		t.Fatal(err)
	}
	list := sessions.List()
	if len(list) != 1 || list[0].Scope != scope {
		t.Fatalf("sessions=%+v, want owner %+v", list, scope)
	}
}
