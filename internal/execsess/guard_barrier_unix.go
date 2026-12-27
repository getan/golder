//go:build !windows

package execsess

import (
	"errors"
	"os"
	"os/exec"
	"sync"
)

// launchBarrier keeps the actual command from executing until trusted launch
// code has registered its already-running process with the resource guard.
// Closing the writer without releasing it fails closed.
type launchBarrier struct {
	reader *os.File
	writer *os.File
	once   sync.Once
}

func guardedCommand(argv []string) (*exec.Cmd, *launchBarrier, error) {
	if len(argv) == 0 {
		return nil, nil, errors.New("execsess: empty guarded argv")
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	// Positional arguments preserve argv without interpolating a shell command.
	// fd 3 is closed before exec so it is never exposed to the actual command.
	args := []string{"-c", `IFS= read -r gate <&3 || exit 125; [ "$gate" = "go" ] || exit 125; exec 3<&-; exec "$@"`, "golder-resource-barrier"}
	args = append(args, argv...)
	cmd := exec.Command("/bin/sh", args...)
	cmd.ExtraFiles = []*os.File{r}
	return cmd, &launchBarrier{reader: r, writer: w}, nil
}

func (b *launchBarrier) parentStarted() error { return b.reader.Close() }

func (b *launchBarrier) release() error {
	var err error
	ran := false
	b.once.Do(func() {
		ran = true
		_, err = b.writer.WriteString("go\n")
		if closeErr := b.writer.Close(); err == nil {
			err = closeErr
		}
	})
	if !ran {
		return errors.New("execsess: launch barrier already resolved")
	}
	return err
}

func (b *launchBarrier) abort() {
	b.once.Do(func() { _ = b.writer.Close() })
	_ = b.reader.Close()
}
