package main

import (
	"testing"

	"github.com/getan/golder/internal/proc"
)

func TestProcessRole(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"--subagent-rpc"}, proc.RoleSubagent},
		{[]string{"--dream"}, proc.RoleDream},
		{[]string{"--dream=true"}, proc.RoleDream},
		{[]string{"-dream"}, proc.RoleDream},
		{[]string{"--github-review"}, proc.RoleReview},
		{[]string{"--github-review=true", "--port", "1"}, proc.RoleReview},
		{[]string{"--model", "x", "--dream"}, ""},
		{[]string{"prompt", "--dream"}, ""},
		{[]string{"--", "--dream"}, ""},
		{[]string{"--unknown", "--dream"}, ""},
		{[]string{"--dream", "--"}, proc.RoleDream},
	}
	for _, tc := range cases {
		if got := processRole(tc.args); got != tc.want {
			t.Errorf("processRole(%q) = %q, want %q", tc.args, got, tc.want)
		}
	}
}
