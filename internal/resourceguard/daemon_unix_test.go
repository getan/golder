//go:build darwin || linux

package resourceguard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/getan/golder/internal/proc"
)

func TestGuardianTokenIsPrivateAndStable(t *testing.T) {
	root := t.TempDir()
	first, err := loadOrCreateGuardianToken(root)
	if err != nil || len(first) < 26 {
		t.Fatalf("token creation failed: length=%d err=%v", len(first), err)
	}
	second, err := loadOrCreateGuardianToken(root)
	if err != nil || first != second {
		t.Fatalf("token was not stable: err=%v", err)
	}
	info, err := os.Stat(filepath.Join(root, guardianTokenFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("token permissions: %v, %v", info, err)
	}
}

func TestGuardianRefusesStartupWhenGroupSignalsAreUnavailable(t *testing.T) {
	root := t.TempDir()
	var ready bytes.Buffer
	err := runGuardianHelperWithProbe(t.Context(), root, &ready, func(context.Context) error { return ErrGroupSignalUnavailable })
	if !errors.Is(err, ErrGroupSignalUnavailable) {
		t.Fatalf("guardian startup=%v", err)
	}
	var status guardianReady
	if err := json.Unmarshal(ready.Bytes(), &status); err != nil || status.Ready || status.Error != "signal_unavailable" {
		t.Fatalf("readiness=%s err=%v", ready.Bytes(), err)
	}
	if _, err := os.Lstat(filepath.Join(root, guardianSocketFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unavailable guardian exposed a socket: %v", err)
	}
}

func TestGuardianHelperChild(t *testing.T) {
	if os.Getenv("GOLDER_TEST_GUARDIAN_CHILD") != "1" {
		return
	}
	_ = os.Unsetenv("GOLDER_NO_PROCESS_RENAME")
	proc.Rename(proc.RoleGuardian)
	ready := os.NewFile(3, "ready")
	lifetime := os.NewFile(4, "lifetime")
	if ready == nil || lifetime == nil {
		os.Exit(2)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		_, _ = io.Copy(io.Discard, lifetime)
		cancel()
	}()
	err := runGuardianHelperWithSampler(ctx, os.Getenv("GOLDER_TEST_GUARDIAN_ROOT"), ready, func(context.Context) error { return nil }, stableGuardianTestSampler{Sampler: NewSystemSampler()})
	if err != nil && !errors.Is(err, context.Canceled) {
		os.Exit(2)
	}
	os.Exit(0)
}

func TestGuardianHelperRunsInIndependentProcess(t *testing.T) {
	root, err := os.MkdirTemp("", "golder-guard-child-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	readyR, readyW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer readyR.Close()
	lifeR, lifeW, err := os.Pipe()
	if err != nil {
		_ = readyW.Close()
		t.Fatal(err)
	}
	defer lifeW.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestGuardianHelperChild$")
	cmd.Env = append(os.Environ(), "GOLDER_TEST_GUARDIAN_CHILD=1", "GOLDER_TEST_GUARDIAN_ROOT="+root)
	cmd.ExtraFiles = []*os.File{readyW, lifeR}
	if err := cmd.Start(); err != nil {
		_ = readyW.Close()
		_ = lifeR.Close()
		t.Fatal(err)
	}
	_ = readyW.Close()
	_ = lifeR.Close()
	childDone := make(chan error, 1)
	go func() { childDone <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = lifeW.Close()
		select {
		case <-childDone:
		case <-time.After(5 * time.Second):
			t.Error("guardian test process did not stop")
		}
	})
	readyDone := make(chan error, 1)
	go func() {
		var status guardianReady
		err := json.NewDecoder(readyR).Decode(&status)
		if err == nil && !status.Ready {
			err = errors.New(status.Error)
		}
		readyDone <- err
	}()
	select {
	case err := <-readyDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("guardian test process did not report readiness")
	}
	client := &GuardianClient{root: root}
	operation, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, token, err := client.Connect(operation)
	if err != nil {
		t.Fatal(err)
	}
	work, err := NewRemoteWorkForScope(operation, conn, token, Scope{ID: "independent", Kind: ScopeMain})
	if err != nil {
		t.Fatal(err)
	}
	if out := work.Stop(t.Context(), Event{}); !out.Cleanup.KnownGone || out.Cleanup.Unknown {
		t.Fatalf("unused independent reservation cleanup=%+v", out)
	}
}

type guardianReadyWriter chan []byte

type stableGuardianTestSampler struct{ Sampler }

func (stableGuardianTestSampler) Host(context.Context) (Host, error) {
	return Host{Total: 16 << 30, Available: 12 << 30, Pressure: PressureNormal, PressureKnown: true}, nil
}

func (w guardianReadyWriter) Write(p []byte) (int, error) {
	data := append([]byte(nil), p...)
	w <- data
	return len(p), nil
}

func TestGuardianHelperServesAuthenticatedReservations(t *testing.T) {
	root, err := os.MkdirTemp("", "golder-guard-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ready := make(guardianReadyWriter, 1)
	done := make(chan error, 1)
	go func() {
		done <- runGuardianHelperWithSampler(ctx, root, ready, func(context.Context) error { return nil }, stableGuardianTestSampler{Sampler: NewSystemSampler()})
	}()
	select {
	case data := <-ready:
		var status guardianReady
		if err := json.Unmarshal(data, &status); err != nil || !status.Ready {
			select {
			case helperErr := <-done:
				if errors.Is(helperErr, os.ErrPermission) || errors.Is(helperErr, syscall.EPERM) {
					t.Skipf("local guardian capability unavailable: %v", helperErr)
				}
				t.Fatalf("guardian startup=%s err=%v", data, helperErr)
			case <-time.After(time.Second):
				t.Fatalf("guardian readiness=%s err=%v", data, err)
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("guardian did not report readiness")
	}
	client := &GuardianClient{root: root}
	operation, stopOperation := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopOperation()
	observed, running, err := client.ProbeExisting(operation)
	if err != nil || !running || !observed.Monitoring || observed.Active != 0 || observed.Limits.MaxJobs != 2 {
		t.Fatalf("existing guardian probe: status=%+v running=%t err=%v", observed, running, err)
	}
	conn, token, err := client.Connect(operation)
	if err != nil {
		t.Fatal(err)
	}
	work, err := NewRemoteWorkForScope(operation, conn, token, Scope{ID: "test", Kind: ScopeMain})
	if err != nil {
		t.Fatal(err)
	}
	if out := work.Stop(t.Context(), Event{}); !out.Cleanup.KnownGone || out.Cleanup.Unknown {
		t.Fatalf("unused reservation cleanup=%+v", out)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("guardian shutdown=%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("guardian did not stop")
	}
	if _, running, err := client.ProbeExisting(t.Context()); err != nil || running {
		t.Fatalf("stopped guardian probe: running=%t err=%v", running, err)
	}
}

func TestGuardianDoesNotOverwriteUnrelatedEndpoint(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, guardianSocketFile)
	if err := os.WriteFile(path, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if listener, err := listenGuardian(root); err == nil {
		_ = listener.Close()
		t.Fatal("regular file was accepted as a stale socket")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "keep" {
		t.Fatalf("unrelated endpoint changed: %q, %v", data, err)
	}
}

func TestGuardianClientFailsClosedOnUncleanMarker(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "active"), []byte("marker"), 0o600); err != nil {
		t.Fatal(err)
	}
	client := &GuardianClient{root: root}
	if conn, _, err := client.Connect(t.Context()); !errors.Is(err, ErrRecoveryRequired) {
		if conn != nil {
			_ = conn.Close()
		}
		t.Fatalf("unclean guardian=%v", err)
	}
}
