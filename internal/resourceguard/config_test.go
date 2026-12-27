package resourceguard

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadLimitsFileDefaultsAndOverrides(t *testing.T) {
	const total = uint64(16 << 30)
	path := filepath.Join(t.TempDir(), "resource-guardian.toml")
	want, err := DefaultLimits(total)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := LoadLimitsFile(path, total); err != nil || got != want {
		t.Fatalf("missing file = %+v, %v; want %+v", got, err, want)
	}
	if err := os.WriteFile(path, []byte("job_hard_mib = 3072\ntotal_hard_mib = 6144\nmax_jobs = 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadLimitsFile(path, total)
	if err != nil || got.JobHard != 3<<30 || got.TotalHard != 6<<30 || got.MaxJobs != 3 || got.Reserve != want.Reserve || got.JobSoft != got.JobHard*3/5 || got.TotalSoft != got.TotalHard*4/5 {
		t.Fatalf("overrides = %+v, %v", got, err)
	}
	if err := os.WriteFile(path, []byte("total_hard_mib = 1024\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = LoadLimitsFile(path, total)
	if err != nil || got.TotalHard != 1<<30 || got.JobHard != got.TotalHard {
		t.Fatalf("lower total did not shrink the default job cap: %+v, %v", got, err)
	}
}

func TestLoadLimitsFileRejectsInvalidAndUnsafeValues(t *testing.T) {
	for name, body := range map[string]string{
		"zero job":         "job_hard_mib = 0",
		"negative total":   "total_hard_mib = -1",
		"zero concurrency": "max_jobs = 0",
		"huge concurrency": "max_jobs = 65",
		"unknown key":      "max_job = 2",
		"bad syntax":       "job_hard_mib = [",
		"job above total":  "job_hard_mib = 4096\ntotal_hard_mib = 2048",
		"host reserve":     "total_hard_mib = 16384",
		"overflow":         "job_hard_mib = 9223372036854775807",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "policy.toml")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadLimitsFile(path, 16<<30); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("invalid policy %q: %v", body, err)
			}
		})
	}
}
