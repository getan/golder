package workerproto

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xtaci/smux"
)

// Session multiplexes GWP channels over one reliable ordered net.Conn.
type Session struct {
	mux   *smux.Session
	conn  net.Conn
	done  chan struct{}
	once  sync.Once
	token string
}

// NewClientSession wraps a connected net.Conn as a GWP client session.
func NewClientSession(conn net.Conn) (*Session, error) {
	return newSession(conn, false, "")
}

// NewServerSession wraps an accepted net.Conn as a GWP server session.
func NewServerSession(conn net.Conn) (*Session, error) {
	return newSession(conn, true, "")
}

// NewClientSessionWithToken wraps a connected net.Conn and authenticates each
// channel-open frame with token.
func NewClientSessionWithToken(conn net.Conn, token string) (*Session, error) {
	if token == "" {
		return nil, errors.New("workerproto: missing authentication token")
	}
	return newSession(conn, false, token)
}

// NewServerSessionWithToken wraps an accepted net.Conn and requires token on
// each channel-open frame.
func NewServerSessionWithToken(conn net.Conn, token string) (*Session, error) {
	if token == "" {
		return nil, errors.New("workerproto: missing authentication token")
	}
	return newSession(conn, true, token)
}

func newSession(conn net.Conn, server bool, token string) (*Session, error) {
	cfg := smux.DefaultConfig()
	cfg.Version = 2
	cfg.KeepAliveInterval = 5 * time.Second
	cfg.KeepAliveTimeout = 20 * time.Second
	cfg.MaxFrameSize = 32768
	cfg.MaxReceiveBuffer = 8 << 20
	cfg.MaxStreamBuffer = 256 << 10
	var (
		mux *smux.Session
		err error
	)
	if server {
		mux, err = smux.Server(conn, cfg)
	} else {
		mux, err = smux.Client(conn, cfg)
	}
	if err != nil {
		return nil, err
	}
	s := &Session{mux: mux, conn: conn, done: make(chan struct{}), token: token}
	// A dropped connection closes mux's close channel; without this the Done
	// channel would only close on an explicit Close, leaving peers and their
	// watcher goroutines waiting on a dead session.
	go func() {
		<-mux.CloseChan()
		_ = s.Close()
	}()
	return s, nil
}

// OpenChannel opens a logical duplex channel and sends its channel-open frame.
func (s *Session) OpenChannel(channel Channel) (*ChannelConn, error) {
	stream, err := s.mux.OpenStream()
	if err != nil {
		return nil, err
	}
	cc := &ChannelConn{Conn: stream, channel: channel}
	payload := []byte(s.token)
	if err := WriteFrame(stream, Frame{Kind: KindChannelOpen, Channel: channel, Payload: payload}); err != nil {
		_ = stream.Close()
		return nil, err
	}
	return cc, nil
}

// AcceptChannel accepts the next logical channel opened by the peer.
func (s *Session) AcceptChannel() (*ChannelConn, error) {
	stream, err := s.mux.AcceptStream()
	if err != nil {
		return nil, err
	}
	_ = stream.SetReadDeadline(time.Now().Add(3 * time.Second))
	first, err := ReadFrame(stream)
	_ = stream.SetReadDeadline(time.Time{})
	if err != nil {
		_ = stream.Close()
		return nil, err
	}
	if first.Kind != KindChannelOpen || first.Channel == 0 {
		_ = stream.Close()
		return nil, errors.New("workerproto: expected channel-open frame")
	}
	if subtle.ConstantTimeCompare([]byte(s.token), first.Payload) != 1 {
		_ = stream.Close()
		return nil, errors.New("workerproto: authentication failed")
	}
	return &ChannelConn{Conn: stream, channel: first.Channel}, nil
}

// Done is closed when the underlying session is closed.
func (s *Session) Done() <-chan struct{} { return s.done }

// Close closes the session and all channels.
func (s *Session) Close() error {
	var err error
	s.once.Do(func() {
		close(s.done)
		err = s.mux.Close()
	})
	return err
}

// ChannelConn is one logical GWP channel. Reads and writes may run
// concurrently; the embedded smux stream implements net.Conn.
type ChannelConn struct {
	net.Conn
	channel Channel
	seq     atomic.Uint64
	writeMu sync.Mutex
}

// Channel returns the logical channel carried by this connection.
func (c *ChannelConn) Channel() Channel { return c.channel }

// WriteFrame writes f on this channel, filling Channel and a monotonic Seq
// when the caller did not set them.
func (c *ChannelConn) WriteFrame(f Frame) error {
	// A peer may write a response and a notification from different goroutines
	// (the read loop dispatches requests asynchronously). A frame is several
	// Write calls, so the lock must span the whole frame or the bytes interleave.
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.Conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	defer c.Conn.SetWriteDeadline(time.Time{})
	f.Channel = c.channel
	if f.Seq == 0 {
		f.Seq = c.seq.Add(1)
	}
	return WriteFrame(c.Conn, f)
}

// ReadFrame reads the next frame and rejects frames for another channel.
func (c *ChannelConn) ReadFrame() (Frame, error) {
	f, err := ReadFrame(c.Conn)
	if err != nil {
		return Frame{}, err
	}
	if f.Channel != c.channel {
		return Frame{}, fmt.Errorf("workerproto: frame channel %d, want %d", f.Channel, c.channel)
	}
	return f, nil
}
