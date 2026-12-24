package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/getan/golder/internal/swarmlease"
	"github.com/getan/golder/internal/tuiosctl"
	"github.com/getan/golder/internal/workerproto"
)

type fakeSwarmPanes struct {
	lists    []tuiosctl.WindowList
	wait     tuiosctl.WaitResult
	waitErr  error
	closeErr error
	closed   []string
}

func (f *fakeSwarmPanes) ListWindows(context.Context) (tuiosctl.WindowList, error) {
	if len(f.lists) == 0 {
		return tuiosctl.WindowList{}, errors.New("unexpected listing")
	}
	list := f.lists[0]
	if len(f.lists) > 1 {
		f.lists = f.lists[1:]
	}
	return list, nil
}

func (f *fakeSwarmPanes) WaitFor(context.Context, tuiosctl.WaitParams) (tuiosctl.WaitResult, error) {
	return f.wait, f.waitErr
}

func (f *fakeSwarmPanes) CloseWindow(_ context.Context, id string) error {
	f.closed = append(f.closed, id)
	return f.closeErr
}

func peerClosingOnExit(t *testing.T) *workerproto.Peer {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	server, err := workerproto.NewServerSessionWithToken(serverConn, "test-token")
	if err != nil {
		t.Fatal(err)
	}
	serverPeer := workerproto.NewPeer(server, workerproto.HandlerFunc(func(_ context.Context, _ workerproto.Channel, method string, _ json.RawMessage) (json.RawMessage, error) {
		if method == "worker.exit" {
			return json.RawMessage(`{"exiting":true}`), nil
		}
		return nil, nil
	}))
	go serverPeer.Serve()
	client, err := workerproto.NewClientSessionWithToken(clientConn, "test-token")
	if err != nil {
		t.Fatal(err)
	}
	peer := workerproto.NewPeer(client, nil)
	go peer.Serve()
	t.Cleanup(func() { _ = peer.Close(); _ = serverPeer.Close() })
	return peer
}

func TestExitWorkerPaneRequiresExactExitAndNoReplacementProcess(t *testing.T) {
	present := tuiosctl.WindowList{Total: 1, Windows: []tuiosctl.Window{{WindowID: "worker"}}}
	replaced := tuiosctl.WindowList{Total: 1, Windows: []tuiosctl.Window{{WindowID: "worker", ForegroundCmd: "user-shell"}}}
	for _, tc := range []struct {
		name         string
		lists        []tuiosctl.WindowList
		wait         tuiosctl.WaitResult
		closeErr     error
		wantErr      bool
		wantClosed   bool
		wantRecorded bool
	}{
		{"already removed", []tuiosctl.WindowList{{}}, tuiosctl.WaitResult{}, nil, false, false, true},
		{"confirmed exited", []tuiosctl.WindowList{present, present, {}}, tuiosctl.WaitResult{Matched: true, Window: "worker"}, nil, false, true, true},
		{"no exit event", []tuiosctl.WindowList{present}, tuiosctl.WaitResult{}, nil, true, false, false},
		{"wrong pane event", []tuiosctl.WindowList{present}, tuiosctl.WaitResult{Matched: true, Window: "other"}, nil, true, false, false},
		{"replacement foreground", []tuiosctl.WindowList{present, replaced}, tuiosctl.WaitResult{Matched: true, Window: "worker"}, nil, true, false, true},
		{"incomplete listing", []tuiosctl.WindowList{{Total: 2, Windows: present.Windows}}, tuiosctl.WaitResult{}, nil, true, false, false},
		{"close uncertain", []tuiosctl.WindowList{present, present}, tuiosctl.WaitResult{Matched: true, Window: "worker"}, errors.New("close failed"), true, true, true},
		{"still present after close", []tuiosctl.WindowList{present, present, present}, tuiosctl.WaitResult{Matched: true, Window: "worker"}, nil, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := peerClosingOnExit(t)
			panes := &fakeSwarmPanes{lists: tc.lists, wait: tc.wait, closeErr: tc.closeErr}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			recorded := false
			err := exitWorkerPane(ctx, peer, panes, "worker", func() error { recorded = true; return nil })
			if (err != nil) != tc.wantErr || (len(panes.closed) != 0) != tc.wantClosed || recorded != tc.wantRecorded {
				t.Fatalf("exit error=%v closed=%v recorded=%t", err, panes.closed, recorded)
			}
		})
	}
}

func TestInitialSwarmWatchIsBoundToBootstrapArguments(t *testing.T) {
	args := []string{"swarm-worker", "--socket", "/private/worker.sock", "--token-file", "/private/token", "--project", "/project", "--home", "/home", "--owner-lease", "/private/owner", "--owner-pipe", "1", "--owner-session", "session"}
	spec, err := initialSwarmWatch(args)
	if err != nil || spec == nil || spec.SessionID != "session" || spec.Endpoint != "/private/worker.sock" {
		t.Fatalf("watch = %+v, err=%v", spec, err)
	}
	args[len(args)-1] = "../other"
	if _, err := initialSwarmWatch(args); err == nil {
		t.Fatal("accepted a session outside the private state directory")
	}
	if spec, err := initialSwarmWatch([]string{"--model", "gpt"}); err != nil || spec != nil {
		t.Fatalf("ordinary workspace command created a watch: %+v %v", spec, err)
	}
}

func TestRegisterSwarmWatchRequiresExactPrivateOwner(t *testing.T) {
	home := t.TempDir()
	owner, err := swarmlease.New(filepath.Join(home, "swarm", "owners"))
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	tokenDir := filepath.Join(home, "swarm", "workers")
	if err := os.MkdirAll(tokenDir, 0o700); err != nil {
		t.Fatal(err)
	}
	token := filepath.Join(tokenDir, "test.token")
	if err := os.WriteFile(token, []byte("test-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &ownerServer{home: home, done: make(chan struct{})}
	spec := SwarmWatch{OwnerLease: owner.Path(), SessionID: "conversation", Endpoint: "worker-endpoint", TokenFile: token, Project: home}
	if err := s.registerSwarmWatch(spec, true, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.registerSwarmWatch(spec, true, nil); err == nil {
		t.Fatal("duplicate endpoint registration succeeded")
	}
	wrong := spec
	wrong.SessionID = "../elsewhere"
	if err := s.registerSwarmWatch(wrong, true, nil); err == nil {
		t.Fatal("watch accepted a session outside the state root")
	}
	if err := s.disarmSwarmWatch(spec.Endpoint, "different-owner"); err == nil {
		t.Fatal("another owner disarmed this worker")
	}
	if err := s.disarmSwarmWatch(spec.Endpoint, spec.OwnerLease); err != nil {
		t.Fatal(err)
	}
	if err := s.disarmSwarmWatch(spec.Endpoint, spec.OwnerLease); err == nil {
		t.Fatal("uncertain stop was armed a second time")
	}
	if err := s.forgetSwarmWatch(spec.Endpoint, spec.OwnerLease); err != nil {
		t.Fatal(err)
	}
	s.wg.Wait()
	close(s.done)
}

func TestBootstrapPipeMatchesOwnerGeneration(t *testing.T) {
	owner, err := swarmlease.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	reader, err := owner.BootstrapPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	exited, err := bootstrapOwnerPipe(reader, owner.Path())
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
		t.Fatal("owner pipe reported exit while its owner was alive")
	default:
	}
	owner.Close()
	select {
	case confirmed := <-exited:
		if !confirmed {
			t.Fatal("owner pipe did not confirm EOF")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("owner pipe did not close")
	}
	if _, err := owner.BootstrapPipe(); err == nil {
		t.Fatal("closed owner created another bootstrap proof")
	}
}

func TestBootstrapOwnerPipeOnlyAcceptsEOF(t *testing.T) {
	for _, tc := range []struct {
		name string
		data bool
		want bool
	}{{"owner closed", false, true}, {"unexpected data", true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			defer writer.Close()
			if _, err := writer.Write([]byte("owner.lease\n")); err != nil {
				t.Fatal(err)
			}
			result, err := bootstrapOwnerPipe(reader, "/private/owner.lease")
			if err != nil {
				t.Fatal(err)
			}
			if tc.data {
				if _, err := writer.Write([]byte("x")); err != nil {
					t.Fatal(err)
				}
			} else {
				_ = writer.Close()
			}
			select {
			case got := <-result:
				if got != tc.want {
					t.Fatalf("owner exit proof = %t, want %t", got, tc.want)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("owner pipe did not finish")
			}
		})
	}
}

func TestOwnerWatchOnlyRunsForConfirmedUnarmedOwnerExit(t *testing.T) {
	for _, tc := range []struct {
		name       string
		disarm     bool
		badPipe    bool
		wantCalled bool
	}{
		{"confirmed owner exit", false, false, true},
		{"explicitly disarmed", true, false, false},
		{"unconfirmed bootstrap pipe", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			lease, err := swarmlease.New(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			proof, err := swarmlease.Open(lease.Path(), dir, true)
			if err != nil {
				t.Fatal(err)
			}
			w := &orphanWatch{spec: SwarmWatch{Endpoint: "worker-endpoint", OwnerLease: lease.Path()}, proof: proof, stop: make(chan struct{})}
			if tc.badPipe {
				result := make(chan bool, 1)
				result <- false
				w.parentDone = result
			}
			s := &ownerServer{done: make(chan struct{}), watches: map[string]*orphanWatch{w.spec.Endpoint: w}}
			called := make(chan SwarmWatch, 1)
			s.wg.Add(1)
			go s.runSwarmOwnerWatch(w, func(_ context.Context, spec SwarmWatch) error { called <- spec; return nil })
			if tc.disarm {
				if err := s.disarmSwarmWatch(w.spec.Endpoint, w.spec.OwnerLease); err != nil {
					t.Fatal(err)
				}
			}
			lease.Close()
			finished := make(chan struct{})
			go func() { s.wg.Wait(); close(finished) }()
			select {
			case <-finished:
			case <-time.After(3 * time.Second):
				close(s.done)
				t.Fatal("owner watcher did not finish")
			}
			close(s.done)
			select {
			case got := <-called:
				if !tc.wantCalled || got.Endpoint != w.spec.Endpoint {
					t.Fatalf("unexpected cleanup: %+v", got)
				}
			default:
				if tc.wantCalled {
					t.Fatal("confirmed owner exit did not invoke cleanup")
				}
			}
		})
	}
}
