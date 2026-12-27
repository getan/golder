package resourceguard

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"time"
)

const remoteHandshakeMagic = "GRG1"

// guardianProof binds a fresh challenge to both kernel-observed peers. This
// prevents a local socket impostor from learning the token or relaying a valid
// proof from a different connection before the framed protocol authenticates.
func guardianProof(token string, nonce []byte, client, server Identity) []byte {
	mac := hmac.New(sha256.New, []byte(token))
	_, _ = mac.Write([]byte("golder-resource-guardian-v1\x00"))
	_, _ = mac.Write(nonce)
	var ids [32]byte
	binary.BigEndian.PutUint64(ids[0:8], uint64(client.PID))
	binary.BigEndian.PutUint64(ids[8:16], client.Start)
	binary.BigEndian.PutUint64(ids[16:24], uint64(server.PID))
	binary.BigEndian.PutUint64(ids[24:32], server.Start)
	_, _ = mac.Write(ids[:])
	return mac.Sum(nil)
}

func handshakeDeadline(ctx context.Context, conn net.Conn) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline := time.Now().Add(3 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	return conn.SetDeadline(deadline)
}

func writeHandshake(conn net.Conn, data []byte) error {
	for len(data) > 0 {
		n, err := conn.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func authenticateGuardianServer(ctx context.Context, conn net.Conn, sampler Sampler, token string) error {
	server, err := PeerIdentity(ctx, conn, sampler)
	if err != nil {
		return err
	}
	self, exists, err := sampler.Lookup(ctx, os.Getpid())
	if err != nil || !exists || self.PID != os.Getpid() || self.Start == 0 {
		return errors.New("resourceguard: local process identity unavailable")
	}
	if err := handshakeDeadline(ctx, conn); err != nil {
		return err
	}
	defer conn.SetDeadline(time.Time{})
	var request [4 + 32]byte
	copy(request[:4], remoteHandshakeMagic)
	if _, err := rand.Read(request[4:]); err != nil {
		return err
	}
	if err := writeHandshake(conn, request[:]); err != nil {
		return err
	}
	var response [sha256.Size]byte
	if _, err := io.ReadFull(conn, response[:]); err != nil {
		return err
	}
	if !hmac.Equal(response[:], guardianProof(token, request[4:], self.Identity, server)) {
		return errors.New("resourceguard: guardian authentication failed")
	}
	return nil
}

func authenticateGuardianClient(ctx context.Context, conn net.Conn, sampler Sampler, token string, client Identity) error {
	self, exists, err := sampler.Lookup(ctx, os.Getpid())
	if err != nil || !exists || self.PID != os.Getpid() || self.Start == 0 {
		return errors.New("resourceguard: guardian process identity unavailable")
	}
	if err := handshakeDeadline(ctx, conn); err != nil {
		return err
	}
	defer conn.SetDeadline(time.Time{})
	var request [4 + 32]byte
	if _, err := io.ReadFull(conn, request[:]); err != nil {
		return err
	}
	if string(request[:4]) != remoteHandshakeMagic {
		return errors.New("resourceguard: invalid guardian handshake")
	}
	return writeHandshake(conn, guardianProof(token, request[4:], client, self.Identity))
}
