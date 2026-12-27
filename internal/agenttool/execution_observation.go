package agenttool

import (
	"github.com/getan/golder/internal/execobserve"
	"github.com/getan/golder/internal/execsess"
)

// executionObservation retains facts only; raw output stays on the normal
// redaction path and is never copied into structured metadata.
func executionObservation(snap execsess.Snapshot, output string) execobserve.Observation {
	obs := execobserve.Observation{
		Version: 1, ExecutionID: snap.ExecutionID, Cwd: snap.Dir,
		Envelope: snap.Sandbox.Envelope, State: string(snap.Status), ExitCode: snap.ExitCode,
		TTY: snap.TTY, TimedOut: snap.TimedOut, Interrupted: snap.Interrupted,
	}
	if obs.Envelope == "sandbox" {
		obs.Diagnostic = execobserve.PermissionDiagnostic(output)
	}
	return obs
}

func successfulPermissionObservationNote(obs execobserve.Observation) string {
	if obs.Envelope != "sandbox" || obs.State != "exited" || obs.ExitCode != 0 || obs.Diagnostic == "" {
		return ""
	}
	return "\n[sandbox observation: the command exited 0 but its untrusted output contained a permission-error pattern. This may be a handled error, not a proven sandbox denial; inspect effects before any retry.]"
}
