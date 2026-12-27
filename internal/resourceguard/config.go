package resourceguard

import (
	"errors"
	"fmt"
	"math"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/BurntSushi/toml"
	"github.com/getan/golder/internal/privatepath"
)

// ErrInvalidConfig indicates that an explicitly configured per-user policy
// could not be trusted or applied. It is never a reason to run unprotected.
var ErrInvalidConfig = errors.New("resourceguard: invalid resource-guardian.toml")

type fileLimits struct {
	JobHardMiB   *int64 `toml:"job_hard_mib"`
	TotalHardMiB *int64 `toml:"total_hard_mib"`
	MaxJobs      *int64 `toml:"max_jobs"`
}

var accountPolicyPath = sync.OnceValues(func() (string, error) {
	uid := os.Geteuid()
	if uid < 0 {
		return "", fmt.Errorf("%w: account identity unavailable", ErrInvalidConfig)
	}
	current, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		return "", fmt.Errorf("%w: account lookup failed: %w", ErrInvalidConfig, err)
	}
	if current == nil || current.HomeDir == "" || !filepath.IsAbs(current.HomeDir) {
		return "", fmt.Errorf("%w: account home directory unavailable", ErrInvalidConfig)
	}
	return filepath.Join(current.HomeDir, ".golder", "resource-guardian.toml"), nil
})

// UserPolicyPath uses the operating system account, not model-controlled
// environment variables or the current project. All local sessions share it.
func UserPolicyPath() (string, error) {
	return accountPolicyPath()
}

// UserLimits resolves the single policy for the OS account. The guardian
// reloads it between samples; individual sessions cannot override it via env.
func UserLimits(total uint64) (Limits, error) {
	path, err := UserPolicyPath()
	if err != nil {
		return Limits{}, err
	}
	return LoadLimitsFile(path, total)
}

// LoadLimitsFile accepts optional byte budgets expressed in MiB, plus a
// concurrency cap. Missing config uses the adaptive defaults; malformed,
// insecure, unknown, or physically impossible values fail closed.
func LoadLimitsFile(path string, total uint64) (Limits, error) {
	limits, err := DefaultLimits(total)
	if err != nil {
		return Limits{}, err
	}
	if path == "" || !filepath.IsAbs(path) {
		return Limits{}, fmt.Errorf("%w: absolute policy path required", ErrInvalidConfig)
	}
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return limits, nil
	} else if err != nil {
		return Limits{}, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	// The parent must be owned, not a symlink, and not writable by others;
	// loading a policy must not silently chmod the user's existing directory.
	if err := privatepath.CheckOwnedDir(filepath.Dir(path)); err != nil {
		return Limits{}, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	data, err := privatepath.ReadFile(path, privatepath.FileMode, 16385)
	if err != nil {
		return Limits{}, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	if len(data) > 16384 {
		return Limits{}, fmt.Errorf("%w: policy is too large", ErrInvalidConfig)
	}
	var cfg fileLimits
	metadata, err := toml.Decode(string(data), &cfg)
	if err != nil {
		return Limits{}, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	if undecoded := metadata.Undecoded(); len(undecoded) > 0 {
		return Limits{}, fmt.Errorf("%w: unknown key %q", ErrInvalidConfig, undecoded[0].String())
	}
	const mib = uint64(1 << 20)
	toBytes := func(name string, value *int64) (uint64, error) {
		if value == nil {
			return 0, nil
		}
		if *value <= 0 || uint64(*value) > math.MaxUint64/mib {
			return 0, fmt.Errorf("%w: %s must be a positive size in MiB", ErrInvalidConfig, name)
		}
		return uint64(*value) * mib, nil
	}
	job, err := toBytes("job_hard_mib", cfg.JobHardMiB)
	if err != nil {
		return Limits{}, err
	}
	combined, err := toBytes("total_hard_mib", cfg.TotalHardMiB)
	if err != nil {
		return Limits{}, err
	}
	if combined != 0 {
		limits.TotalHard = combined
		if job == 0 {
			limits.JobHard = min(limits.JobHard, combined)
		}
	}
	if job != 0 {
		limits.JobHard = job
	}
	if cfg.MaxJobs != nil {
		if *cfg.MaxJobs < 1 || *cfg.MaxJobs > 64 {
			return Limits{}, fmt.Errorf("%w: max_jobs must be between 1 and 64", ErrInvalidConfig)
		}
		limits.MaxJobs = int(*cfg.MaxJobs)
	}
	if limits.Reserve >= total || limits.TotalHard > total-limits.Reserve {
		return Limits{}, fmt.Errorf("%w: total_hard_mib exceeds host memory after the system reserve", ErrInvalidConfig)
	}
	// Overflow-safe exact 3/5 and 4/5 thresholds, matching defaults.
	limits.JobSoft = (limits.JobHard/5)*3 + (limits.JobHard%5)*3/5
	limits.TotalSoft = (limits.TotalHard/5)*4 + (limits.TotalHard%5)*4/5
	if err := limits.Validate(); err != nil {
		return Limits{}, fmt.Errorf("%w: job hard limit must not exceed total hard limit", ErrInvalidConfig)
	}
	return limits, nil
}
