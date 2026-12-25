package agentcore

import (
	"context"
	"testing"
)

func TestElicitationContextRoundTrip(t *testing.T) {
	if ElicitationFromContext(context.Background()) != nil {
		t.Fatal("a plain context must not carry an elicitation handler")
	}
	called := 0
	fn := func(context.Context, ElicitationRequest) (ElicitationAnswer, error) {
		called++
		return ElicitationAnswer{Action: "accept"}, nil
	}
	got := ElicitationFromContext(WithElicitation(context.Background(), fn))
	if got == nil {
		t.Fatal("WithElicitation did not publish a handler")
	}
	if _, err := got(context.Background(), ElicitationRequest{}); err != nil || called != 1 {
		t.Fatalf("handler round trip: called=%d err=%v", called, err)
	}
	if ElicitationFromContext(WithElicitation(context.Background(), nil)) != nil {
		t.Fatal("a nil handler must not be published")
	}
}
