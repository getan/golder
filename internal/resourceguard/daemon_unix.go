//go:build darwin || linux

package resourceguard

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/getan/golder/internal/privatepath"
)

const (
	guardianTokenFile  = "token"
	guardianSocketFile = "guardian.sock"
	guardianSampleTime = 500 * time.Millisecond
)

var errGuardianNotRunning = errors.New("resourceguard: guardian is not running")

// ErrGroupSignalUnavailable means the host cannot safely control even a
// test-owned process group. Managed commands must not be released in that mode.
var ErrGroupSignalUnavailable = errors.New("resourceguard: owned-group signaling unavailable")

// GuardianRoot is fixed per OS account rather than selected by a project or
// model environment, so separate Golder sessions do not obtain separate pools.
func GuardianRoot() string {
	return filepath.Join("/tmp", fmt.Sprintf("golder-resource-%d", os.Geteuid()))
}

type guardianReady struct {
	Ready bool   `json:"ready"`
	Error string `json:"error,omitempty"`
}

func readGuardianToken(root string) (string, error) {
	data, err := privatepath.ReadFile(filepath.Join(root, guardianTokenFile), privatepath.FileMode, 129)
	if err != nil {
		return "", err
	}
	token := string(data)
	if len(token) < 26 || len(token) > 128 || strings.TrimSpace(token) != token {
		return "", errors.New("resourceguard: guardian token is invalid")
	}
	return token, nil
}

func loadOrCreateGuardianToken(root string) (string, error) {
	token, err := readGuardianToken(root)
	if err == nil {
		return token, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	token = rand.Text()
	path := filepath.Join(root, guardianTokenFile)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, privatepath.FileMode)
	if err != nil {
		return "", fmt.Errorf("resourceguard: create guardian token: %w", err)
	}
	_, writeErr := io.WriteString(file, token)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	if closeErr := file.Close(); writeErr == nil {
		writeErr = closeErr
	}
	if writeErr == nil {
		writeErr = syncJournalDir(root)
	}
	if writeErr != nil {
		return "", fmt.Errorf("resourceguard: persist guardian token: %w", writeErr)
	}
	return token, nil
}

func listenGuardian(root string) (*net.UnixListener, error) {
	path := filepath.Join(root, guardianSocketFile)
	if info, err := os.Lstat(path); err == nil {
		stat, ok := info.Sys().(*syscall.Stat_t)
		if info.Mode()&os.ModeSocket == 0 || !ok || stat.Uid != uint32(os.Geteuid()) {
			return nil, errors.New("resourceguard: guardian endpoint is not an owned socket")
		}
		conn, dialErr := net.DialTimeout("unix", path, 200*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			return nil, errors.New("resourceguard: guardian endpoint is already in use")
		}
		if !errors.Is(dialErr, syscall.ECONNREFUSED) && !errors.Is(dialErr, os.ErrNotExist) {
			return nil, fmt.Errorf("resourceguard: guardian endpoint unavailable: %w", dialErr)
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("resourceguard: stale guardian endpoint: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, privatepath.FileMode); err != nil {
		_ = listener.Close()
		return nil, err
	}
	return listener, nil
}

// RunGuardianHelper starts the per-user service. The readiness stream is an
// inherited private pipe, not an argv value, token, or model-controlled path.
func RunGuardianHelper(ctx context.Context, ready io.Writer) (result error) {
	return runGuardianHelper(ctx, GuardianRoot(), ready)
}

// RunGuardianFromFD accepts readiness only through the inherited pipe created
// by the launcher. It refuses arbitrary preexisting file descriptors.
func RunGuardianFromFD(ctx context.Context) error {
	ready := os.NewFile(3, "guardian-readiness")
	if ready == nil {
		return errors.New("resourceguard: guardian readiness pipe unavailable")
	}
	defer ready.Close()
	info, err := ready.Stat()
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return errors.New("resourceguard: guardian readiness pipe unavailable")
	}
	return RunGuardianHelper(ctx, ready)
}

func runGuardianHelper(ctx context.Context, root string, ready io.Writer) (result error) {
	return runGuardianHelperWithPolicy(ctx, root, ready, verifyOwnGroupSignal, NewSystemSampler(), UserLimits)
}

func runGuardianHelperWithProbe(ctx context.Context, root string, ready io.Writer, probe func(context.Context) error) (result error) {
	return runGuardianHelperWithSampler(ctx, root, ready, probe, NewSystemSampler())
}

func runGuardianHelperWithSampler(ctx context.Context, root string, ready io.Writer, probe func(context.Context) error, sampler Sampler) (result error) {
	return runGuardianHelperWithPolicy(ctx, root, ready, probe, sampler, DefaultLimits)
}

func runGuardianHelperWithPolicy(ctx context.Context, root string, ready io.Writer, probe func(context.Context) error, sampler Sampler, limitsForHost func(uint64) (Limits, error)) (result error) {
	announced := false
	defer func() {
		if !announced && ready != nil {
			code := "guardian_unavailable"
			if errors.Is(result, ErrRecoveryRequired) {
				code = "recovery_required"
			} else if errors.Is(result, ErrGroupSignalUnavailable) {
				code = "signal_unavailable"
			} else if errors.Is(result, ErrInvalidConfig) {
				code = "invalid_config"
			}
			_ = json.NewEncoder(ready).Encode(guardianReady{Error: code})
		}
	}()
	journal, err := OpenJournal(root)
	if err != nil {
		return err
	}
	defer journal.Close()
	token, err := loadOrCreateGuardianToken(root)
	if err != nil {
		return err
	}
	if probe == nil {
		return errors.New("resourceguard: group signal capability unavailable")
	}
	if err := probe(ctx); err != nil {
		return err
	}
	if sampler == nil {
		return errors.New("resourceguard: host sampler unavailable")
	}
	host, err := sampler.Host(ctx)
	if err != nil {
		return err
	}
	if limitsForHost == nil {
		return errors.New("resourceguard: policy loader unavailable")
	}
	limits, err := limitsForHost(host.Total)
	if err != nil {
		return err
	}
	supervisor, err := NewGroupSupervisor(limits, sampler, 250*time.Millisecond)
	if err != nil {
		return err
	}
	if err := supervisor.EnableOwnerAccounting(); err != nil {
		return err
	}
	if err := supervisor.SetPolicySource(limitsForHost); err != nil {
		return err
	}
	service, err := NewRemoteService(supervisor, journal, token)
	if err != nil {
		return err
	}
	listener, err := listenGuardian(root)
	if err != nil {
		return err
	}
	serviceCtx, cancel := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- service.Serve(serviceCtx, listener, guardianSampleTime) }()
	select {
	case <-service.Ready():
		if ready == nil {
			return errors.New("resourceguard: guardian readiness pipe unavailable")
		}
		if err := json.NewEncoder(ready).Encode(guardianReady{Ready: true}); err != nil {
			return err
		}
		announced = true
	case err := <-done:
		return err
	case <-serviceCtx.Done():
		return serviceCtx.Err()
	}
	return <-done
}

// verifyOwnGroupSignal checks capability only against a child created for this
// probe. Signal zero has no effect; EOF stops the child without a kill retry.
func verifyOwnGroupSignal(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cmd := exec.Command("/bin/sh", "-c", "IFS= read -r line")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return err
	}
	probeErr := syscall.Kill(-cmd.Process.Pid, 0)
	_ = stdin.Close()
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(2 * time.Second):
		return errors.New("resourceguard: signal probe cleanup is unconfirmed")
	}
	if probeErr != nil {
		return fmt.Errorf("%w: %v", ErrGroupSignalUnavailable, probeErr)
	}
	return nil
}

// GuardianClient lazily connects to, or starts, the per-user guardian. It does
// not run a user's command and never retries a command after unknown effects.
type GuardianClient struct {
	root string
	mu   sync.Mutex
}

func NewGuardianClient() *GuardianClient { return &GuardianClient{root: GuardianRoot()} }

func (c *GuardianClient) dialExisting(ctx context.Context) (net.Conn, string, error) {
	token, err := readGuardianToken(c.root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", errGuardianNotRunning
	}
	if err != nil {
		return nil, "", err
	}
	conn, err := (&net.Dialer{Timeout: 500 * time.Millisecond}).DialContext(ctx, "unix", filepath.Join(c.root, guardianSocketFile))
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		return nil, "", errGuardianNotRunning
	}
	if err != nil {
		return nil, "", err
	}
	return conn, token, nil
}

// ProbeExisting never starts a guardian or reserves a slot. A running
// service is authenticated before aggregate status is returned.
func (c *GuardianClient) ProbeExisting(ctx context.Context) (Status, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := os.Lstat(c.root); errors.Is(err, os.ErrNotExist) {
		return Status{}, false, nil
	} else if err != nil {
		return Status{}, false, err
	}
	if err := privatepath.CheckOwnedDir(c.root); err != nil {
		return Status{}, false, err
	}
	conn, token, err := c.dialExisting(ctx)
	if errors.Is(err, errGuardianNotRunning) {
		return Status{}, false, nil
	}
	if err != nil {
		return Status{}, false, err
	}
	status, err := ProbeRemote(ctx, conn, token)
	if err != nil {
		return Status{}, false, err
	}
	return status, true, nil
}

func (c *GuardianClient) Connect(ctx context.Context) (net.Conn, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := privatepath.EnsureDir(c.root); err != nil {
		return nil, "", err
	}
	conn, token, err := c.dialExisting(ctx)
	if err == nil || !errors.Is(err, errGuardianNotRunning) {
		return conn, token, err
	}
	if _, err := os.Lstat(filepath.Join(c.root, "active")); err == nil {
		return nil, "", ErrRecoveryRequired
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, "", err
	}
	startErr := startGuardianHelper(ctx)
	if errors.Is(startErr, ErrRecoveryRequired) || errors.Is(startErr, ErrGroupSignalUnavailable) || errors.Is(startErr, ErrInvalidConfig) {
		return nil, "", startErr
	}
	// A concurrent session may have won the singleton lock while its listener
	// was still starting. Retry only the local connection, never the helper or a
	// user command, and stop promptly when the caller cancels.
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		conn, token, err = c.dialExisting(ctx)
		if err == nil || !errors.Is(err, errGuardianNotRunning) {
			return conn, token, err
		}
		if startErr == nil {
			return nil, "", fmt.Errorf("resourceguard: guardian startup state unknown: %w", err)
		}
		select {
		case <-ctx.Done():
			return nil, "", ctx.Err()
		case <-deadline.C:
			return nil, "", startErr
		case <-ticker.C:
		}
	}
}

func startGuardianHelper(ctx context.Context) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	defer reader.Close()
	cmd := exec.Command(exe, GuardianHelperFlag)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C"}
	cmd.ExtraFiles = []*os.File{writer}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		_ = writer.Close()
		return err
	}
	_ = writer.Close()
	go func() { _ = cmd.Wait() }()
	type response struct {
		ready guardianReady
		err   error
	}
	result := make(chan response, 1)
	go func() {
		var status guardianReady
		err := json.NewDecoder(io.LimitReader(bufio.NewReader(reader), 4096)).Decode(&status)
		result <- response{ready: status, err: err}
	}()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return errors.New("resourceguard: guardian startup state unknown")
	case r := <-result:
		if r.err != nil || !r.ready.Ready {
			if r.ready.Error == "recovery_required" {
				return ErrRecoveryRequired
			}
			if r.ready.Error == "signal_unavailable" {
				return ErrGroupSignalUnavailable
			}
			if r.ready.Error == "invalid_config" {
				return fmt.Errorf("%w: inspect ~/.golder/resource-guardian.toml; command not started", ErrInvalidConfig)
			}
			return errors.New("resourceguard: guardian startup unavailable")
		}
		return nil
	}
}
