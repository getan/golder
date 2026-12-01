//go:build windows

package workspace

import "os"

type displayProxy struct {
	output *os.File
}

func newWorkspaceDisplay(realOut *os.File) (*displayProxy, error) {
	return &displayProxy{output: realOut}, nil
}

func (p *displayProxy) Output() *os.File { return p.output }

func (p *displayProxy) Close() error { return nil }
