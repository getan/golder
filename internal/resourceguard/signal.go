package resourceguard

import (
	"context"
	"fmt"
	"os"
)

// SystemSignaler signals one identity, never a process name or an unchecked
// PID. Callers must additionally prove that identity belongs to their work.
// Platforms without a stable process handle fail closed rather than risk
// delivering a signal after PID reuse.
type SystemSignaler struct{}

// Ready reports whether the platform can bind a signal to a stable identity.
func (SystemSignaler) Ready() error { return systemSignalReady() }

func (SystemSignaler) Signal(ctx context.Context, id Identity, force bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if id.PID <= 1 || id.PID == os.Getpid() || id.Start == 0 {
		return fmt.Errorf("resourceguard: refusing unsafe process identity")
	}
	return signalIdentity(id, force)
}
