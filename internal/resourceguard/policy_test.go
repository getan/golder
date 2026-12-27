package resourceguard

import (
	"math"
	"testing"
)

func TestDefaultLimitsFitTheHost(t *testing.T) {
	const gib = uint64(1 << 30)
	for _, total := range []uint64{1 * gib, 4 * gib, 16 * gib, 64 * gib} {
		limits, err := DefaultLimits(total)
		if err != nil {
			t.Fatal(err)
		}
		if err := limits.Validate(); err != nil {
			t.Fatalf("%d GiB: %v", total/gib, err)
		}
		if limits.Reserve >= total || limits.TotalHard > total-limits.Reserve || limits.JobHard > limits.TotalHard {
			t.Fatalf("%d GiB: limits do not fit: %+v", total/gib, limits)
		}
	}
	if _, err := DefaultLimits(0); err == nil {
		t.Fatal("unknown host size must not become unlimited")
	}
}

func TestEvaluateStopsTheOwnedRunaway(t *testing.T) {
	limits := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 2}
	tests := []struct {
		name      string
		sample    Sample
		wantBlock bool
		wantStop  string
		wantCause Cause
	}{
		{"normal", Sample{HostKnown: true, Available: 100, Pressure: PressureNormal, Jobs: []Usage{{ID: "a", Bytes: 9, Known: true, Owned: true}}}, false, "", ""},
		{"soft", Sample{HostKnown: true, Available: 100, Pressure: PressureNormal, Jobs: []Usage{{ID: "a", Bytes: 10, Known: true, Owned: true}}}, false, "", ""},
		{"single hard", Sample{HostKnown: true, Available: 100, Pressure: PressureNormal, Jobs: []Usage{{ID: "a", Bytes: 20, Known: true, Owned: true}}}, true, "a", CauseJobMemory},
		{"global hard", Sample{HostKnown: true, Available: 100, Pressure: PressureNormal, Jobs: []Usage{{ID: "a", Bytes: 19, Known: true, Owned: true}, {ID: "b", Bytes: 19, Known: true, Owned: true}, {ID: "c", Bytes: 2, Known: true, Owned: true}}}, true, "a", CauseTotalMemory},
		{"pressure", Sample{HostKnown: true, Available: 100, Pressure: PressureCritical, Jobs: []Usage{{ID: "a", Bytes: 9, Known: true, Owned: true}}}, true, "a", CauseSystemPressure},
		{"reserve blocks admission", Sample{HostKnown: true, Available: 9, Pressure: PressureNormal, Jobs: []Usage{{ID: "a", Bytes: 9, Known: true, Owned: true}}}, true, "", ""},
		{"unknown host", Sample{Jobs: []Usage{{ID: "a", Bytes: 9, Known: true, Owned: true}}}, true, "", ""},
		{"unknown pressure", Sample{HostKnown: true, Available: 100, Jobs: []Usage{{ID: "a", Bytes: 9, Known: true, Owned: true}}}, true, "", ""},
		{"unknown workload", Sample{HostKnown: true, Available: 100, Pressure: PressureNormal, Jobs: []Usage{{ID: "a", Known: false, Owned: true}}}, true, "", ""},
		{"never kill unowned", Sample{HostKnown: true, Available: 100, Pressure: PressureNormal, Jobs: []Usage{{ID: "a", Bytes: 100, Known: true, Owned: false}}}, true, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Evaluate(limits, tt.sample)
			if got.BlockNew != tt.wantBlock || got.StopID != tt.wantStop || got.Cause != tt.wantCause {
				t.Fatalf("got %+v, want block=%t stop=%q cause=%q", got, tt.wantBlock, tt.wantStop, tt.wantCause)
			}
		})
	}
}

func TestEvaluateRejectsAmbiguousIdentityAndSaturates(t *testing.T) {
	limits := Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 2}
	duplicate := Sample{HostKnown: true, Available: 100, Pressure: PressureNormal, Jobs: []Usage{{ID: "a", Bytes: 1, Known: true, Owned: true}, {ID: "a", Bytes: 1, Known: true, Owned: true}}}
	if got := Evaluate(limits, duplicate); !got.BlockNew || got.StopID != "" {
		t.Fatalf("duplicate identity must fail closed without a kill: %+v", got)
	}
	if got := addSaturating(math.MaxUint64-3, 4); got != math.MaxUint64 {
		t.Fatalf("overflow wrapped instead of saturating: %d", got)
	}
}
