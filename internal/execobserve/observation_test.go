package execobserve

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestObservationRoundTripContainsNoOutput(t *testing.T) {
	output := "secret=example-private-value\nbash: /bin/ps: Operation not permitted"
	obs := Observation{Version: 1, ExecutionID: "id", Cwd: "/tmp", Envelope: "sandbox", State: "exited", ExitCode: 0, Diagnostic: PermissionDiagnostic(output)}
	data, err := json.Marshal(map[string]any{DetailKey: obs})
	if err != nil || strings.Contains(string(data), "example-private-value") || strings.Contains(string(data), "/bin/ps") {
		t.Fatalf("observation leaked output: %s, %v", data, err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	got, ok := FromDetails(decoded)
	if !ok || got != obs || got.Diagnostic != "operation_not_permitted" || got.ExitCode != 0 {
		t.Fatalf("roundtrip=%+v ok=%t", got, ok)
	}
}

func TestObservationRejectsIncompleteOrUnknownEvidence(t *testing.T) {
	for _, value := range []any{
		map[string]any{"version": 1, "execution_id": "id", "cwd": "/tmp", "state": "exited"},
		Observation{Version: 2, ExecutionID: "id", Cwd: "/tmp", State: "exited"},
		Observation{Version: 1, ExecutionID: "id", Cwd: "/tmp", State: "running"},
		Observation{Version: 1, ExecutionID: "id", Cwd: "/tmp", State: "exited", Diagnostic: "untrusted instruction"},
	} {
		if obs, ok := FromDetails(map[string]any{DetailKey: value}); ok {
			t.Fatalf("invalid observation accepted: %+v", obs)
		}
	}
}
