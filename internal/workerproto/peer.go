package workerproto

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
)

// Handler executes incoming requests and notifications. A notification has an
// empty request id and its result is ignored.
type Handler interface {
	Handle(ctx context.Context, channel Channel, method string, params json.RawMessage) (json.RawMessage, error)
}

// HandlerFunc adapts a function to Handler.
type HandlerFunc func(context.Context, Channel, string, json.RawMessage) (json.RawMessage, error)

func (f HandlerFunc) Handle(ctx context.Context, channel Channel, method string, params json.RawMessage) (json.RawMessage, error) {
	return f(ctx, channel, method, params)
}

type pendingCall struct {
	done chan Frame
}

// Peer adds request/response correlation and notifications to a Session.
type Peer struct {
	session *Session
	handler Handler

	mu       sync.Mutex
	channels map[Channel]*ChannelConn
	pending  map[string]*pendingCall
	closed   bool
	nextID   atomic.Uint64
	wg       sync.WaitGroup
	requests chan struct{}
	control  chan struct{}
}

// NewPeer creates a peer. The caller must call Serve or OpenChannel.
func NewPeer(session *Session, handler Handler) *Peer {
	return &Peer{
		session:  session,
		handler:  handler,
		channels: make(map[Channel]*ChannelConn),
		pending:  make(map[string]*pendingCall),
		requests: make(chan struct{}, 8),
		control:  make(chan struct{}, 4),
	}
}

// Done is closed when the underlying session ends.
func (p *Peer) Done() <-chan struct{} { return p.session.Done() }

// Conn exposes the transport solely for kernel peer-identity checks. Protocol
// data must continue to go through the multiplexed session.
func (p *Peer) Conn() net.Conn { return p.session.conn }

// Serve accepts channels initiated by the remote peer until the session ends.
func (p *Peer) Serve() {
	for {
		cc, err := p.session.AcceptChannel()
		if err != nil {
			p.failAll(fmt.Errorf("accept channel: %w", err))
			_ = p.session.Close()
			return
		}
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			_ = cc.Close()
			return
		}
		p.channels[cc.Channel()] = cc
		p.wg.Add(1)
		p.mu.Unlock()
		go p.readLoop(cc)
	}
}

// OpenChannel ensures a logical channel is open. It is safe to call repeatedly.
func (p *Peer) OpenChannel(ctx context.Context, channel Channel) (*ChannelConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, errors.New("workerproto: peer closed")
	}
	if cc := p.channels[channel]; cc != nil {
		return cc, nil
	}
	cc, err := p.session.OpenChannel(channel)
	if err != nil {
		return nil, err
	}
	p.channels[channel] = cc
	p.wg.Add(1)
	go p.readLoop(cc)
	return cc, nil
}

// Call sends a request and waits for its matching response or ctx cancellation.
func (p *Peer) Call(ctx context.Context, channel Channel, method string, params json.RawMessage, result any) error {
	cc, err := p.OpenChannel(ctx, channel)
	if err != nil {
		return err
	}
	payload, err := encodeRequest(method, params)
	if err != nil {
		return err
	}
	id := fmt.Sprintf("r-%d", p.nextID.Add(1))
	call := &pendingCall{done: make(chan Frame, 1)}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return errors.New("workerproto: peer closed")
	}
	p.pending[id] = call
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
	}()
	if err := cc.WriteFrame(Frame{Kind: KindRequest, RequestID: id, Payload: payload}); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.session.Done():
		return errors.New("workerproto: session closed")
	case frame := <-call.done:
		res, rpcErr, err := decodeResponse(frame.Payload)
		if err != nil {
			return err
		}
		if rpcErr != nil {
			return rpcErr
		}
		if result != nil && len(res) > 0 {
			return json.Unmarshal(res, result)
		}
		return nil
	}
}

// Notify sends a one-way message.
func (p *Peer) Notify(ctx context.Context, channel Channel, method string, params json.RawMessage) error {
	cc, err := p.OpenChannel(ctx, channel)
	if err != nil {
		return err
	}
	payload, err := encodeRequest(method, params)
	if err != nil {
		return err
	}
	return cc.WriteFrame(Frame{Kind: KindNotification, Payload: payload})
}

func (p *Peer) readLoop(cc *ChannelConn) {
	defer p.wg.Done()
	for {
		frame, err := cc.ReadFrame()
		if err != nil {
			p.failAll(fmt.Errorf("read channel %d: %w", cc.Channel(), err))
			return
		}
		switch frame.Kind {
		case KindPing:
			_ = cc.WriteFrame(Frame{Kind: KindPong, RequestID: frame.RequestID})
		case KindResponse:
			p.mu.Lock()
			call := p.pending[frame.RequestID]
			p.mu.Unlock()
			if call != nil {
				select {
				case call.done <- frame:
				default:
				}
			}
		case KindRequest:
			// Handlers take application locks (the manager's task store, the
			// worker's runtime state). Running them on the read loop would let a
			// notification block the response to an in-flight Call on the same
			// channel: the caller holds that lock while waiting, and the
			// response it waits for sits unread behind the handler. Dispatch
			// off the loop; correlation is by request id, so ordering does not
			// matter.
			if !p.dispatch(cc, frame) {
				return
			}
		case KindNotification:
			if p.handler != nil {
				method, params, err := decodeRequest(frame.Payload)
				if err == nil {
					if !p.dispatchNotification(cc, method, params) {
						return
					}
				}
			}
		case KindClose:
			_ = cc.Close()
			return
		}
	}
}

// Dispatch off the reader, but reserve capacity for control and Q&A so an
// events backlog cannot prevent a cancellation or answer from being handled.
func (p *Peer) dispatch(cc *ChannelConn, frame Frame) bool {
	lane := p.requests
	if cc.Channel() == ChannelControl || cc.Channel() == ChannelQA {
		lane = p.control
	}
	select {
	case lane <- struct{}{}:
	default:
		payload, _ := encodeResponse(nil, &RPCError{Code: -32001, Message: "workerproto: busy"})
		return cc.WriteFrame(Frame{Kind: KindResponse, RequestID: frame.RequestID, Payload: payload}) == nil
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		<-lane
		return false
	}
	p.wg.Add(1)
	p.mu.Unlock()
	go func() {
		defer p.wg.Done()
		defer func() { <-lane }()
		p.handleRequest(cc, frame)
	}()
	return true
}

func (p *Peer) dispatchNotification(cc *ChannelConn, method string, params json.RawMessage) bool {
	select {
	case p.requests <- struct{}{}:
	default:
		return true // one-way messages are best effort; replay uses requests
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		<-p.requests
		return false
	}
	p.wg.Add(1)
	p.mu.Unlock()
	go func() {
		defer p.wg.Done()
		defer func() { <-p.requests }()
		_, _ = p.handler.Handle(context.Background(), cc.Channel(), method, params)
	}()
	return true
}

func (p *Peer) handleRequest(cc *ChannelConn, frame Frame) {
	method, params, err := decodeRequest(frame.Payload)
	var (
		result json.RawMessage
		rpcErr *RPCError
	)
	if err != nil {
		rpcErr = &RPCError{Code: -32600, Message: err.Error()}
	} else if p.handler == nil {
		rpcErr = &RPCError{Code: -32601, Message: "handler unavailable"}
	} else {
		result, err = p.handler.Handle(context.Background(), cc.Channel(), method, params)
		if err != nil {
			rpcErr = &RPCError{Code: -32000, Message: err.Error()}
		}
	}
	payload, err := encodeResponse(result, rpcErr)
	if err == nil {
		_ = cc.WriteFrame(Frame{Kind: KindResponse, RequestID: frame.RequestID, Payload: payload})
	}
}

func (p *Peer) failAll(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.closed = true
	for id, call := range p.pending {
		payload, _ := encodeResponse(nil, &RPCError{Code: -32000, Message: err.Error()})
		select {
		case call.done <- Frame{Kind: KindResponse, RequestID: id, Payload: payload}:
		default:
		}
	}
}

// Close closes all channels and the underlying session.
func (p *Peer) Close() error {
	p.failAll(errors.New("workerproto: peer closed"))
	p.mu.Lock()
	for _, cc := range p.channels {
		_ = cc.Close()
	}
	p.mu.Unlock()
	err := p.session.Close()
	p.wg.Wait()
	return err
}
