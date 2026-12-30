package tui

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/getan/golder/internal/manager"
)

func TestSwarmMutationSignalsRefreshAndWakesDelayImmediately(t *testing.T) {
	c := newTestSwarm(t, &swarmTestBackend{})
	launch := manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}
	c.updateLaunch(launch, nil)

	if _, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"status"}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.refresh:
		t.Fatal("read-only status signaled a refresh")
	default:
	}

	if _, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"spawn","name":"bad","goal":"bad","mode":"bogus"}`)); err == nil {
		t.Fatal("invalid spawn succeeded")
	}
	select {
	case <-c.refresh:
		t.Fatal("failed mutation signaled a refresh")
	default:
	}

	if _, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"spawn","name":"worker","goal":"first","mode":"read"}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.refresh:
	default:
		t.Fatal("successful spawn did not signal an immediate refresh")
	}

	c.notifyRefresh()
	start := time.Now()
	msg := refreshSwarm(c, false, true)()
	if _, ok := msg.(swarmRefreshMsg); !ok {
		t.Fatalf("refresh message = %#v", msg)
	}
	if elapsed := time.Since(start); elapsed >= 600*time.Millisecond {
		t.Fatalf("delayed refresh took %s after an explicit wake; want immediate", elapsed)
	}
}
