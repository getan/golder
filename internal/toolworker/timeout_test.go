//go:build !windows

package toolworker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/seatbelt"
)

type workerScriptRunner struct{ argv []string }

func (r workerScriptRunner) SandboxCall([]string, string, seatbelt.CallPolicy) ([]string, func(), error) {
	return append([]string(nil), r.argv...), nil, nil
}

func writeWorkerScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "worker.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func scriptedReadTool(t *testing.T, script string, timeout, exitGrace time.Duration) *Tool {
	t.Helper()
	root := t.TempDir()
	return &Tool{
		Original:  &agenttool.ReadTool{Root: root},
		Root:      root,
		Runner:    workerScriptRunner{argv: []string{script}},
		Mode:      permissions.New(permissions.Auto),
		timeout:   timeout,
		exitGrace: exitGrace,
	}
}

func processGone(pid int) bool {
	if pid <= 0 || runtime.GOOS == "windows" {
		return true
	}
	err := syscall.Kill(pid, 0)
	return errors.Is(err, syscall.ESRCH)
}

func waitProcessGone(t *testing.T, pid int, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if processGone(pid) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("worker process %d still exists after %s", pid, within)
}

func readPIDs(t *testing.T, path string) []int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var pids []int
	for _, field := range strings.Fields(string(data)) {
		pid, err := strconv.Atoi(field)
		if err != nil {
			t.Fatalf("bad pid %q: %v", field, err)
		}
		pids = append(pids, pid)
	}
	return pids
}

func TestWorkerTimeoutWithoutResultReapsProcessAndReleasesSlot(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pids")
	script := writeWorkerScript(t, `echo $$ > "`+pidFile+`"
read line
sleep 60`)
	tool := scriptedReadTool(t, script, 400*time.Millisecond, 80*time.Millisecond)
	start := time.Now()
	_, err := tool.Execute(context.Background(), "timeout-no-result", json.RawMessage(`{"path":"x"}`), nil)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("Execute error = %v, want timeout", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("timeout took %s", elapsed)
	}
	for _, pid := range readPIDs(t, pidFile) {
		waitProcessGone(t, pid, time.Second)
	}
	if len(workerSlots) != 0 {
		t.Fatalf("worker slot leaked after timeout: %d in use", len(workerSlots))
	}
}

func TestWorkerResultThenExitHangRecoversReadResult(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pids")
	script := writeWorkerScript(t, `read line
echo $$ > "`+pidFile+`"
sleep 60 &
echo $! >> "`+pidFile+`"
printf '%s\n' '{"kind":"result","result":{"content":[{"type":"text","text":"ok"}]}}'
wait`)
	tool := scriptedReadTool(t, script, 5*time.Second, 120*time.Millisecond)
	start := time.Now()
	res, err := tool.Execute(context.Background(), "result-then-hang", json.RawMessage(`{"path":"x"}`), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if text := agentcore.ContentToText(res.Content); text != "ok" {
		t.Fatalf("result = %q, want ok", text)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("exit grace did not bound call: %s", elapsed)
	}
	for _, pid := range readPIDs(t, pidFile) {
		waitProcessGone(t, pid, time.Second)
	}
	if len(workerSlots) != 0 {
		t.Fatalf("worker slot leaked after exit grace: %d in use", len(workerSlots))
	}
}

func TestWorkerPartialJSONTimesOut(t *testing.T) {
	script := writeWorkerScript(t, `read line
printf '{"kind":"res'
sleep 60`)
	tool := scriptedReadTool(t, script, 400*time.Millisecond, 80*time.Millisecond)
	start := time.Now()
	_, err := tool.Execute(context.Background(), "partial-json", json.RawMessage(`{"path":"x"}`), nil)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("Execute error = %v, want timeout", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("partial JSON timeout took %s", elapsed)
	}
	if len(workerSlots) != 0 {
		t.Fatalf("worker slot leaked after partial JSON timeout: %d in use", len(workerSlots))
	}
}

func TestWorkerUpstreamCancelStopsChild(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pids")
	script := writeWorkerScript(t, `echo $$ > "`+pidFile+`"
read line
sleep 60`)
	tool := scriptedReadTool(t, script, 5*time.Second, 100*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for {
			if _, err := os.Stat(pidFile); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	start := time.Now()
	_, err := tool.Execute(ctx, "cancel", json.RawMessage(`{"path":"x"}`), nil)
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("Execute error = %v, want cancelled", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("upstream cancel took %s", elapsed)
	}
	for _, pid := range readPIDs(t, pidFile) {
		waitProcessGone(t, pid, time.Second)
	}
}

func TestApplyPatchTimeoutNeverReplaysWrite(t *testing.T) {
	dir := t.TempDir()
	counter := filepath.Join(dir, "count")
	script := writeWorkerScript(t, `echo x >> "`+counter+`"
read line
sleep 60`)
	root := t.TempDir()
	tool := &Tool{
		Original:  &agenttool.ApplyPatchTool{Root: root, Snap: agenttool.NewFileSnapshotRecorder()},
		Root:      root,
		Snap:      agenttool.NewFileSnapshotRecorder(),
		Runner:    workerScriptRunner{argv: []string{script}},
		Mode:      permissions.New(permissions.Auto),
		timeout:   400 * time.Millisecond,
		exitGrace: 80 * time.Millisecond,
	}
	_, err := tool.Execute(context.Background(), "patch-timeout", json.RawMessage(`{"patch":"*** Begin Patch\n*** End Patch"}`), nil)
	if err == nil || !strings.Contains(err.Error(), "partially applied") {
		t.Fatalf("apply_patch timeout error = %v, want uncertain-write warning", err)
	}
	data, readErr := os.ReadFile(counter)
	if readErr != nil || strings.Count(string(data), "x") != 1 {
		t.Fatalf("apply_patch worker invoked %q times, want exactly once (err=%v)", data, readErr)
	}
}

func TestToolWorkerExitHelper(t *testing.T) {
	if os.Getenv("GOLDER_TOOLWORKER_EXIT_HELPER") == "1" {
		Exit(7)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestToolWorkerExitHelper$")
	cmd.Env = append(os.Environ(), "GOLDER_TOOLWORKER_EXIT_HELPER=1")
	err := cmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 {
		t.Fatalf("exit helper err=%v, want exit code 7", err)
	}
}

func TestIsolatedReadWorkersExitRepeatedly(t *testing.T) {
	if runtime.GOOS != "darwin" || !seatbelt.Available() {
		t.Skip("integration test requires macOS sandbox-exec")
	}
	root := t.TempDir()
	bin := workerBinary(t)
	if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	base := &Tool{
		Original: &agenttool.ReadTool{Root: root},
		Root:     root,
		Runner:   seatbelt.New(root),
		Mode:     permissions.New(permissions.Auto),
		Binary:   bin,
	}
	args, _ := json.Marshal(map[string]string{"path": "hello.txt"})
	errs := make(chan error, 24)
	for i := 0; i < 24; i++ {
		go func(index int) {
			tool := *base
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			res, err := tool.Execute(ctx, "read-"+string(rune('a'+index)), args, nil)
			if err == nil && !strings.Contains(agentcore.ContentToText(res.Content), "hello") {
				err = errors.New("read result missing content")
			}
			errs <- err
		}(i)
	}
	for i := 0; i < 24; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("isolated read worker failed: %v", err)
		}
	}
	if len(workerSlots) != 0 {
		t.Fatalf("worker slots leaked after repeated runs: %d", len(workerSlots))
	}
}
