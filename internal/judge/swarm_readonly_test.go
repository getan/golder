package judge

import (
	"encoding/json"
	"testing"
)

func TestSwarmReadOnlyActionAllowlist(t *testing.T) {
	for _, tc := range []struct {
		action string
		allow  bool
	}{{"status", true}, {"wait", true}, {"schedule_list", true}, {"schedule_delete", true}, {"board_read", true}, {"board_post", false}, {"plan_set", false}, {"plan_clear", false}, {"discard_queued", false}, {"spawn", false}, {"assign", false}, {"rename", false}, {"review", false}, {"stop", false}, {"", false}} {
		args, _ := json.Marshal(map[string]string{"action": tc.action})
		if got := readOnlyAllowedCall("swarm", args); got != tc.allow {
			t.Errorf("%q allowed=%t, want %t", tc.action, got, tc.allow)
		}
	}
}
