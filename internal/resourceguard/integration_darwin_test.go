//go:build darwin

package resourceguard_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/getan/golder/internal/execsess"
	"github.com/getan/golder/internal/privatepath"
	"github.com/getan/golder/internal/resourceguard"
)

type boundedIntegrationSampler struct{ resourceguard.Sampler }

func (boundedIntegrationSampler) Host(context.Context) (resourceguard.Host, error) {
	return resourceguard.Host{Total: 100, Available: 80, Pressure: resourceguard.PressureNormal, PressureKnown: true}, nil
}

func TestIndependentGuardianRunsManagedCommand(t *testing.T) {
	root, err := os.MkdirTemp("", "golder-guardian-process-")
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
		var status struct {
			Ready bool `json:"ready"`
		}
		err := json.NewDecoder(readyR).Decode(&status)
		if err == nil && !status.Ready {
			err = errors.New("guardian did not become ready")
		}
		readyDone <- err
	}()
	select {
	case err := <-readyDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("guardian did not report readiness")
	}
	token, err := privatepath.ReadFile(filepath.Join(root, "token"), 0o600, 129)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "unix", filepath.Join(root, "guardian.sock"))
	if err != nil {
		t.Fatal(err)
	}
	operation, stopOperation := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopOperation()
	work, err := resourceguard.NewRemoteWorkForScope(operation, conn, string(token), resourceguard.Scope{ID: "process-test", Kind: resourceguard.ScopeMain})
	if err != nil {
		t.Fatal(err)
	}
	manager := execsess.NewManager()
	t.Cleanup(manager.KillAll)
	session, err := manager.Start(execsess.StartRequest{Argv: []string{"/bin/sh", "-c", "printf guarded"}, Guard: work, Context: t.Context()})
	if err != nil {
		if errors.Is(err, syscall.EPERM) {
			t.Skipf("sandbox denies the owned-group capability probe: %v", err)
		}
		t.Fatal(err)
	}
	if !session.Wait(t.Context(), 5*time.Second, execsess.WaitExit) {
		t.Fatal("guarded command did not finish")
	}
	snapshot := session.Snapshot()
	if snapshot.ExitCode != 0 || snapshot.Resource == nil || !snapshot.Resource.Cleanup.KnownGone || snapshot.Resource.Cleanup.Unknown || session.ReadNew() != "guarded" {
		t.Fatalf("guarded command snapshot=%+v", snapshot)
	}
	if _, err := os.Lstat(filepath.Join(root, "active")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("confirmed command left recovery marker: %v", err)
	}
}

func (boundedIntegrationSampler) Resident(context.Context, resourceguard.Identity) (uint64, error) {
	return 1, nil
}

// This smoke test runs only a command that exits normally. It exercises the
// authenticated service, guarded launch and cleanup without stressing memory.
func TestGuardianAuthenticatedCommandLifecycle(t *testing.T) {
	root, err := os.MkdirTemp("", "golder-guardian-integration-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	journal, err := resourceguard.OpenJournal(filepath.Join(root, "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	sampler := boundedIntegrationSampler{Sampler: resourceguard.NewSystemSampler()}
	limits := resourceguard.Limits{JobSoft: 10, JobHard: 20, TotalSoft: 30, TotalHard: 40, Reserve: 10, MaxJobs: 1}
	supervisor, err := resourceguard.NewGroupSupervisor(limits, sampler, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	token := strings.Repeat("t", 32)
	service, err := resourceguard.NewRemoteService(supervisor, journal, token)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(root, "guardian.sock"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- service.Serve(ctx, listener, 100*time.Millisecond) }()
	select {
	case <-service.Ready():
	case err := <-done:
		t.Fatalf("guardian startup: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("guardian did not become ready")
	}
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "unix", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	work, err := resourceguard.NewRemoteWorkForScope(t.Context(), conn, token, resourceguard.Scope{ID: "test", Kind: resourceguard.ScopeMain})
	if err != nil {
		t.Fatal(err)
	}
	manager := execsess.NewManager()
	t.Cleanup(manager.KillAll)
	session, err := manager.Start(execsess.StartRequest{Argv: []string{"/bin/sh", "-c", "printf guarded"}, Guard: work, Context: t.Context()})
	if err != nil {
		if errors.Is(err, syscall.EPERM) {
			t.Skipf("sandbox denies the owned-group capability probe: %v", err)
		}
		t.Fatal(err)
	}
	if !session.Wait(t.Context(), 5*time.Second, execsess.WaitExit) {
		t.Fatal("guarded command did not finish")
	}
	snapshot := session.Snapshot()
	if snapshot.ExitCode != 0 || snapshot.Resource == nil || !snapshot.Resource.Cleanup.KnownGone || snapshot.Resource.Cleanup.Unknown || session.ReadNew() != "guarded" {
		t.Fatalf("guarded command snapshot=%+v", snapshot)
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
}
