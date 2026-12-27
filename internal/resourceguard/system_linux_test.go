//go:build linux

package resourceguard

import (
	"fmt"
	"strings"
	"testing"
)

func TestParseLinuxStatHandlesParenthesesAndReuseIdentity(t *testing.T) {
	fields := make([]string, 22)
	for i := range fields {
		fields[i] = "0"
	}
	fields[0], fields[1], fields[2], fields[19], fields[21] = "S", "45", "99", "12345", "7"
	p, rss, err := parseLinuxStat(fmt.Sprintf("99 (name ) with parens) %s", strings.Join(fields, " ")), 4096)
	if err != nil || p.PID != 99 || p.Parent != 45 || p.Group != 99 || p.Start != 12345 || rss != 7*4096 {
		t.Fatalf("stat = %+v, %d, %v", p, rss, err)
	}
	if _, _, err := parseLinuxStat("99 (bad) S 1", 4096); err == nil {
		t.Fatal("short stat accepted")
	}
}

func TestParseLinuxPressure(t *testing.T) {
	for _, tt := range []struct {
		raw  string
		want Pressure
		ok   bool
	}{
		{"some avg10=0.00 avg60=0.00\nfull avg10=0.00 avg60=0.00", PressureNormal, true},
		{"some avg10=21.00 avg60=0.00\nfull avg10=0.00 avg60=0.00", PressureWarning, true},
		{"some avg10=21.00 avg60=0.00\nfull avg10=10.00 avg60=0.00", PressureCritical, true},
		{"some avg10=NaN avg60=0.00\nfull avg10=0.00 avg60=0.00", PressureUnknown, false},
		{"some avg10=0.00", PressureUnknown, false},
	} {
		got, ok := parseLinuxPressure(tt.raw)
		if got != tt.want || ok != tt.ok {
			t.Errorf("%q: got %v %t, want %v %t", tt.raw, got, ok, tt.want, tt.ok)
		}
	}
}
