package seatbelt

import (
	"slices"
	"testing"

	"github.com/getan/golder/internal/resourceguard"
)

func TestGuardianStateIsProtectedFromSandboxedCommands(t *testing.T) {
	root := resourceguard.GuardianRoot()
	if root != "" && !slices.Contains(ProtectedGolderPaths(), root) {
		t.Fatalf("guardian state %q is not protected", root)
	}
}
