//go:build linux

package resourcepolicy

import "testing"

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
