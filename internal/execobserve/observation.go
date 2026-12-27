// Package execobserve defines descriptive, non-authorizing execution evidence.
// It never stores command output or treats program text as an OS verdict.
package execobserve

import (
	"encoding/json"
	"strings"
)

const DetailKey = "execution_observation"

// Observation is an executor-supplied snapshot. Diagnostic is a fixed label
// inferred from untrusted combined process output, even when ExitCode is zero.
// It must never be used as proof of a sandbox denial or permission to retry.
type Observation struct {
	Version     int    `json:"version"`
	ExecutionID string `json:"execution_id"`
	Cwd         string `json:"cwd"`
	Envelope    string `json:"envelope"`
	State       string `json:"state"`
	ExitCode    int    `json:"exit_code"`
	TTY         bool   `json:"tty"`
	TimedOut    bool   `json:"timed_out"`
	Interrupted bool   `json:"interrupted"`
	Diagnostic  string `json:"diagnostic,omitempty"`
}

// PermissionDiagnostic recognizes only fixed phrases. The source may be
// stdout or stderr and may have been written by any program in the pipeline.
func PermissionDiagnostic(output string) string {
	lower := strings.ToLower(output)
	for _, marker := range []struct{ text, label string }{
		{"operation not permitted", "operation_not_permitted"},
		{"permission denied", "permission_denied"},
		{"read-only file system", "read_only_file_system"},
	} {
		if strings.Contains(lower, marker.text) {
			return marker.label
		}
	}
	return ""
}

// FromDetails handles both an in-memory observation and the generic map
// produced by a persisted JSON transcript. Unknown versions are ignored.
func FromDetails(details any) (Observation, bool) {
	fields, ok := details.(map[string]any)
	if !ok {
		return Observation{}, false
	}
	value, ok := fields[DetailKey]
	if !ok {
		return Observation{}, false
	}
	data, err := json.Marshal(value)
	if err != nil || len(data) > 8192 {
		return Observation{}, false
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(data, &raw) != nil {
		return Observation{}, false
	}
	for _, key := range []string{"version", "execution_id", "cwd", "envelope", "state", "exit_code", "tty", "timed_out", "interrupted"} {
		if field, ok := raw[key]; !ok || string(field) == "null" {
			return Observation{}, false
		}
	}
	var obs Observation
	if json.Unmarshal(data, &obs) != nil || obs.Version != 1 || obs.ExecutionID == "" || obs.Cwd == "" || obs.State != "exited" {
		return Observation{}, false
	}
	switch obs.Diagnostic {
	case "", "operation_not_permitted", "permission_denied", "read_only_file_system":
	default:
		return Observation{}, false
	}
	return obs, true
}
