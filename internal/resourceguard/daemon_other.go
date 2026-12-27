//go:build !darwin && !linux

package resourceguard

import (
	"context"
	"errors"
	"io"
	"net"
)

func GuardianRoot() string { return "" }

func RunGuardianHelper(context.Context, io.Writer) error {
	return errors.New("resourceguard: guardian unsupported on this platform")
}

func RunGuardianFromFD(context.Context) error {
	return errors.New("resourceguard: guardian unsupported on this platform")
}

type GuardianClient struct{}

func NewGuardianClient() *GuardianClient { return &GuardianClient{} }

func (*GuardianClient) ProbeExisting(context.Context) (Status, bool, error) {
	return Status{}, false, errors.New("resourceguard: guardian unsupported on this platform")
}

func (*GuardianClient) Connect(context.Context) (net.Conn, string, error) {
	return nil, "", errors.New("resourceguard: guardian unsupported on this platform")
}
