// Package workerproto implements GWP, the local full-duplex protocol used
// between a Golder manager and its workers.
package workerproto

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
)

const (
	// Version is the GWP wire version. Breaking changes bump this value.
	Version = 1
	// MaxPayloadBytes bounds one decoded payload. Evidence is chunked by the
	// caller when it exceeds this limit.
	MaxPayloadBytes = 16 << 20

	magic      = "GWP1"
	headerSize = 26
)

// Kind identifies the wire role of a frame.
type Kind uint8

const (
	KindRequest Kind = iota + 1
	KindResponse
	KindNotification
	KindPing
	KindPong
	KindClose
	KindChannelOpen
)

// Channel is a logical duplex stream. Each channel is carried by one smux
// stream; the first frame on that stream is KindChannelOpen.
type Channel uint8

const (
	ChannelControl Channel = iota + 1
	ChannelTask
	ChannelEvents
	ChannelQA
	ChannelEvidence
)

// Frame is one GWP message. Payload is JSON for request/response/notification
// frames and empty for control frames.
type Frame struct {
	Kind      Kind
	Channel   Channel
	Flags     uint8
	RequestID string
	Seq       uint64
	Payload   []byte
}

var checksumTable = crc32.MakeTable(crc32.Castagnoli)

// WriteFrame writes one complete frame. It always writes the header, request
// id and payload with write-all semantics.
func WriteFrame(w io.Writer, f Frame) error {
	if f.Kind == 0 {
		return errors.New("workerproto: missing frame kind")
	}
	if f.Channel == 0 {
		return errors.New("workerproto: missing channel")
	}
	if len(f.RequestID) > 0xffff {
		return errors.New("workerproto: request id too long")
	}
	if len(f.Payload) > MaxPayloadBytes {
		return fmt.Errorf("workerproto: payload too large: %d", len(f.Payload))
	}
	var h [headerSize]byte
	copy(h[0:4], magic)
	h[4] = Version
	h[5] = byte(f.Kind)
	h[6] = byte(f.Channel)
	h[7] = f.Flags
	binary.BigEndian.PutUint16(h[8:10], uint16(len(f.RequestID)))
	binary.BigEndian.PutUint64(h[10:18], f.Seq)
	binary.BigEndian.PutUint32(h[18:22], uint32(len(f.Payload)))
	binary.BigEndian.PutUint32(h[22:26], checksum(f.RequestID, f.Payload))
	if err := writeAll(w, h[:]); err != nil {
		return err
	}
	if len(f.RequestID) > 0 {
		if err := writeAll(w, []byte(f.RequestID)); err != nil {
			return err
		}
	}
	if len(f.Payload) > 0 {
		return writeAll(w, f.Payload)
	}
	return nil
}

// ReadFrame reads one complete frame, validating magic, version, lengths and
// checksum before returning.
func ReadFrame(r io.Reader) (Frame, error) {
	var h [headerSize]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return Frame{}, err
	}
	if string(h[0:4]) != magic {
		return Frame{}, errors.New("workerproto: bad magic")
	}
	if h[4] != Version {
		return Frame{}, fmt.Errorf("workerproto: unsupported version %d", h[4])
	}
	f := Frame{
		Kind:    Kind(h[5]),
		Channel: Channel(h[6]),
		Flags:   h[7],
		Seq:     binary.BigEndian.Uint64(h[10:18]),
	}
	requestLen := int(binary.BigEndian.Uint16(h[8:10]))
	payloadLen := int(binary.BigEndian.Uint32(h[18:22]))
	if f.Kind == 0 || f.Channel == 0 {
		return Frame{}, errors.New("workerproto: invalid frame kind/channel")
	}
	if payloadLen > MaxPayloadBytes {
		return Frame{}, fmt.Errorf("workerproto: payload too large: %d", payloadLen)
	}
	request := make([]byte, requestLen)
	if _, err := io.ReadFull(r, request); err != nil {
		return Frame{}, err
	}
	f.RequestID = string(request)
	f.Payload = make([]byte, payloadLen)
	if _, err := io.ReadFull(r, f.Payload); err != nil {
		return Frame{}, err
	}
	if got, want := binary.BigEndian.Uint32(h[22:26]), checksum(f.RequestID, f.Payload); got != want {
		return Frame{}, errors.New("workerproto: checksum mismatch")
	}
	return f, nil
}

func checksum(requestID string, payload []byte) uint32 {
	h := crc32.New(checksumTable)
	_, _ = h.Write([]byte(requestID))
	_, _ = h.Write(payload)
	return h.Sum32()
}

func writeAll(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, err := w.Write(p)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		p = p[n:]
	}
	return nil
}
