package proc

import (
	"strings"
	"testing"
)

func TestRoleNamesFitProcessNameLimit(t *testing.T) {
	roles := []string{
		RoleWorkspace, RoleBrowserHub, RoleBrowse, RoleManager, RoleWorker,
		RoleSubagent, RoleDream, RoleReview, RoleComputer, RoleGuardian,
	}
	seen := make(map[string]bool, len(roles))
	for _, role := range roles {
		if !strings.HasPrefix(role, "golder-") {
			t.Errorf("role %q should start with golder-", role)
		}
		if len(role) > 15 {
			t.Errorf("role %q is %d bytes; macOS p_comm keeps at most 15", role, len(role))
		}
		if seen[role] {
			t.Errorf("duplicate role %q", role)
		}
		seen[role] = true
	}
}
