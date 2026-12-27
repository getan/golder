//go:build darwin || linux

package resourceguard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestUserPolicyPathIgnoresEnvironment(t *testing.T) {
	before, err := UserPolicyPath()
	if errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EPERM) {
		t.Skipf("account lookup is unavailable in the sandbox: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GOLDER_HOME", t.TempDir())
	after, err := UserPolicyPath()
	if err != nil || after != before {
		t.Fatalf("environment redirected shared policy: before=%q after=%q err=%v", before, after, err)
	}
}

func TestLoadLimitsFileRejectsUntrustedFileAndPreservesDirectoryMode(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "policy.toml")
	if err := os.WriteFile(path, []byte("max_jobs = 3"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadLimitsFile(path, 16<<30); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("loading changed user directory permissions: %v %v", info, err)
	}
	if err := os.Chmod(dir, 0o775); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadLimitsFile(path, 16<<30); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("group-writable parent accepted: %v", err)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o775 {
		t.Fatalf("rejected directory was chmodded: %v %v", info, err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadLimitsFile(filepath.Join(alias, "policy.toml"), 16<<30); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("symlinked policy directory accepted: %v", err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadLimitsFile(path, 16<<30); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("world-readable policy accepted: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "other")
	if err := os.WriteFile(target, []byte("max_jobs = 3"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadLimitsFile(path, 16<<30); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("symlink policy accepted: %v", err)
	}
}

func TestGuardianInvalidPolicyRefusesBeforeOpeningListener(t *testing.T) {
	root := t.TempDir()
	var ready bytes.Buffer
	err := runGuardianHelperWithPolicy(t.Context(), root, &ready, func(context.Context) error { return nil }, stableGuardianTestSampler{Sampler: NewSystemSampler()}, func(uint64) (Limits, error) {
		return Limits{}, ErrInvalidConfig
	})
	if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("startup = %v", err)
	}
	var status guardianReady
	if err := json.Unmarshal(ready.Bytes(), &status); err != nil || status.Ready || status.Error != "invalid_config" {
		t.Fatalf("readiness=%s err=%v", ready.Bytes(), err)
	}
	if _, err := os.Lstat(filepath.Join(root, guardianSocketFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid policy exposed a listener: %v", err)
	}
}
