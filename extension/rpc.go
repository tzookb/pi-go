package extension

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
)

// Minimal bidirectional JSON-RPC 2.0 over newline-delimited JSON.

type rpcMessage struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id,omitempty"`
	Method  string           `json:"method,omitempty"`
	Params  json.RawMessage  `json:"params,omitempty"`
	Result  json.RawMessage  `json:"result,omitempty"`
	Error   *RPCError        `json:"error,omitempty"`
}

// RPCError is a JSON-RPC error object.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("rpc error %d: %s", e.Code, e.Message) }

const (
	rpcMethodNotFound = -32601
	rpcInternal       = -32603
	rpcNoUI           = -32001
)

type rpcResult struct {
	result json.RawMessage
	err    error
}

type rpcHandler func(ctx context.Context, params json.RawMessage) (any, error)

type rpcConn struct {
	w   io.Writer
	wmu sync.Mutex

	mu       sync.Mutex
	pending  map[int64]chan rpcResult
	closed   bool
	closeErr error
	nextID   atomic.Int64

	handlers      map[string]rpcHandler
	notifications map[string]func(params json.RawMessage)
	done          chan struct{}
}

// newRPCConn creates a connection. Register handlers, then call start.
func newRPCConn(w io.Writer) *rpcConn {
	c := &rpcConn{
		w:             w,
		pending:       map[int64]chan rpcResult{},
		handlers:      map[string]rpcHandler{},
		notifications: map[string]func(json.RawMessage){},
		done:          make(chan struct{}),
	}
	return c
}

func (c *rpcConn) start(r io.Reader) { go c.readLoop(r) }

func (c *rpcConn) send(m rpcMessage) error {
	m.JSONRPC = "2.0"
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err = c.w.Write(append(b, '\n'))
	return err
}

func (c *rpcConn) readLoop(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1024*1024), 256*1024*1024)
	for sc.Scan() {
		var m rpcMessage
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			continue // ignore non-protocol output
		}
		switch {
		case m.Method != "" && m.ID != nil:
			go c.handleRequest(m)
		case m.Method != "":
			if h := c.notifications[m.Method]; h != nil {
				h(m.Params)
			}
		case m.ID != nil:
			var id int64
			if json.Unmarshal(*m.ID, &id) != nil {
				continue
			}
			c.mu.Lock()
			ch := c.pending[id]
			delete(c.pending, id)
			c.mu.Unlock()
			if ch != nil {
				if m.Error != nil {
					ch <- rpcResult{err: m.Error}
				} else {
					ch <- rpcResult{result: m.Result}
				}
			}
		}
	}
	err := sc.Err()
	if err == nil {
		err = io.EOF
	}
	c.closeWith(fmt.Errorf("extension process closed its output: %w", err))
}

func (c *rpcConn) closeWith(err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.closeErr = err
	pending := c.pending
	c.pending = map[int64]chan rpcResult{}
	c.mu.Unlock()
	for _, ch := range pending {
		ch <- rpcResult{err: err}
	}
	close(c.done)
}

func (c *rpcConn) handleRequest(m rpcMessage) {
	resp := rpcMessage{ID: m.ID}
	h := c.handlers[m.Method]
	if h == nil {
		resp.Error = &RPCError{Code: rpcMethodNotFound, Message: "method not found: " + m.Method}
	} else {
		res, err := func() (res any, err error) {
			defer func() {
				if p := recover(); p != nil {
					err = fmt.Errorf("panic: %v", p)
				}
			}()
			return h(context.Background(), m.Params)
		}()
		var re *RPCError
		switch {
		case errors.As(err, &re):
			resp.Error = re
		case errors.Is(err, ErrNoUI):
			resp.Error = &RPCError{Code: rpcNoUI, Message: err.Error()}
		case err != nil:
			resp.Error = &RPCError{Code: rpcInternal, Message: err.Error()}
		default:
			b, err := json.Marshal(res)
			if err != nil {
				resp.Error = &RPCError{Code: rpcInternal, Message: err.Error()}
			} else {
				resp.Result = b
			}
		}
	}
	_ = c.send(resp)
}

// call sends a request and waits for the response. Cancelling ctx sends $/cancelRequest and
// returns ctx.Err().
func (c *rpcConn) call(ctx context.Context, method string, params any, out any) error {
	id := c.nextID.Add(1)
	ch := make(chan rpcResult, 1)
	c.mu.Lock()
	if c.closed {
		err := c.closeErr
		c.mu.Unlock()
		return err
	}
	c.pending[id] = ch
	c.mu.Unlock()

	p, err := json.Marshal(params)
	if err != nil {
		return err
	}
	raw := json.RawMessage(fmt.Sprint(id))
	if err := c.send(rpcMessage{ID: &raw, Method: method, Params: p}); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return err
	}
	select {
	case r := <-ch:
		if r.err != nil {
			return r.err
		}
		if out != nil && len(r.result) > 0 && string(r.result) != "null" {
			return json.Unmarshal(r.result, out)
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		_ = c.notify("$/cancelRequest", map[string]any{"id": id})
		return ctx.Err()
	}
}

func (c *rpcConn) notify(method string, params any) error {
	p, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return c.send(rpcMessage{Method: method, Params: p})
}
