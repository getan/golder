package workspacebackend

import (
	"errors"
	"strings"
	"testing"
)

func TestOwnerCleanupRegistrationErrorExplainsDaemonRestart(t *testing.T) {
	base := errors.New("invalid lifecycle request")
	old := ownerCleanupRegistrationError(base, "1.6.28", "1.6.30")
	for _, want := range []string{"workspace daemon version 1.6.28", "restart the workspace", "invalid lifecycle request"} {
		if !strings.Contains(old.Error(), want) {
			t.Fatalf("old daemon error %q missing %q", old, want)
		}
	}
	same := ownerCleanupRegistrationError(base, "1.6.30", "1.6.30")
	if !strings.Contains(same.Error(), "workspace daemon version 1.6.30") || !strings.Contains(same.Error(), "restart the workspace") {
		t.Fatalf("same-version error = %q", same)
	}
	unknown := ownerCleanupRegistrationError(base, "", "1.6.30")
	if !strings.Contains(unknown.Error(), "cannot register owner cleanup") {
		t.Fatalf("fallback error = %q", unknown)
	}
}
