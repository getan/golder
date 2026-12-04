package appsession

import (
	"context"
	"strings"
	"testing"
)

func TestSuccessfulRunAddsCompletionMeta(t *testing.T) {
	c, p := newSteeringController(t)
	if err := c.Submit(context.Background(), "initial"); err != nil {
		t.Fatal(err)
	}
	if got := waitSteeringRequest(t, p); strings.Join(got, "|") != "user:initial" {
		t.Fatalf("initial request = %v", got)
	}
	close(p.releases[0])
	waitSteeringEvent(t, c, EventRunEnd, "")

	var found bool
	for _, item := range c.Snapshot().Items {
		if item.Kind == ItemMeta && (strings.HasPrefix(item.Text, "Completed at ") || strings.HasPrefix(item.Text, "完成于 ")) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("completion metadata missing from %+v", c.Snapshot().Items)
	}
}
