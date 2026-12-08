//go:build windows

package workerproto

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"time"

	"github.com/Microsoft/go-winio"
)

func pipeEndpoint(endpoint string) string {
	sum := sha256.Sum256([]byte(endpoint))
	return `\\.\pipe\golder-worker-` + hex.EncodeToString(sum[:16])
}

// Listen creates a Windows named-pipe listener for endpoint.
func Listen(endpoint string) (net.Listener, error) {
	if endpoint == "" {
		return nil, fmt.Errorf("workerproto: empty endpoint")
	}
	return winio.ListenPipe(pipeEndpoint(endpoint), nil)
}

// Dial connects to the Windows named pipe mapped from endpoint.
func Dial(ctx context.Context, endpoint string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	timeout := 3 * time.Second
	conn, err := winio.DialPipe(pipeEndpoint(endpoint), &timeout)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}
