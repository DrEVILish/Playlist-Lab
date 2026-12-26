package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"

	"github.com/drevilish/playlist-lab/internal/logging"
)

const cdpWriteTimeout = 10 * time.Second

// cdpMaxMessageSize caps a single CDP WebSocket message (including across
// fragments) so an unexpectedly huge page evaluation cannot exhaust server
// memory. Overridden only in tests.
var cdpMaxMessageSize int64 = 64 << 20

type fetchPausedEvent struct {
	SessionID    string
	RequestID    string
	ResourceType string
	URL          string
}

type cdpError struct {
	Code    int64  `json:"code"`
	Message string `json:"message"`
}

func (e *cdpError) Error() string {
	if e.Code != 0 {
		return fmt.Sprintf("cdp error %d: %s", e.Code, e.Message)
	}
	return fmt.Sprintf("cdp error: %s", e.Message)
}

type cdpReply struct {
	Result json.RawMessage
	Err    error
}

type cdpEnvelope struct {
	ID        int64           `json:"id"`
	SessionID string          `json:"sessionId"`
	Method    string          `json:"method"`
	Params    json.RawMessage `json:"params"`
	Result    json.RawMessage `json:"result"`
	Error     *cdpError       `json:"error"`
}

type cdpOutgoing struct {
	ID        int64  `json:"id"`
	SessionID string `json:"sessionId,omitempty"`
	Method    string `json:"method"`
	Params    any    `json:"params,omitempty"`
}

type fetchPausedParams struct {
	RequestID    string `json:"requestId"`
	ResourceType string `json:"resourceType"`
	Request      struct {
		URL string `json:"url"`
	} `json:"request"`
}

type cdpConn struct {
	conn           net.Conn
	maxMessageSize int64
	writeMu        sync.Mutex
	pendingMu      sync.Mutex
	pendingClosed  bool
	nextID         int64
	pending        map[int64]chan cdpReply
	onFetchPaused  func(fetchPausedEvent)
	closed         chan struct{}
	closeOnce      sync.Once
	errMu          sync.Mutex
	readErr        error
}

func dialCDP(ctx context.Context, wsURL, bearerToken string, onFetchPaused func(fetchPausedEvent)) (*cdpConn, error) {
	var dialer ws.Dialer
	if bearerToken != "" {
		dialer.Header = ws.HandshakeHeaderHTTP(http.Header{
			"Authorization": {"Bearer " + bearerToken},
		})
	}
	conn, br, _, err := dialer.Dial(ctx, wsURL)
	if err != nil {
		return nil, err
	}

	var reader io.Reader = conn
	if br != nil {
		if n := br.Buffered(); n > 0 {
			if peek, perr := br.Peek(n); perr == nil {
				buffered := append([]byte(nil), peek...)
				reader = io.MultiReader(bytes.NewReader(buffered), conn)
			}
		}
		ws.PutReader(br)
	}

	c := &cdpConn{
		conn:           conn,
		maxMessageSize: cdpMaxMessageSize,
		pending:        make(map[int64]chan cdpReply),
		onFetchPaused:  onFetchPaused,
		closed:         make(chan struct{}),
	}
	go c.readLoop(reader)
	return c, nil
}

func (c *cdpConn) readLoop(r io.Reader) {
	defer c.close()

	var msgs []wsutil.Message
	for {
		var err error
		msgs, err = readCDPMessage(r, c.maxMessageSize, msgs[:0])
		if err != nil {
			c.setReadErr(err)
			return
		}
		for _, msg := range msgs {
			if msg.OpCode.IsControl() {
				c.writeMu.Lock()
				_ = c.conn.SetWriteDeadline(time.Now().Add(cdpWriteTimeout))
				cerr := wsutil.HandleControlMessage(c.conn, ws.StateClientSide, msg)
				_ = c.conn.SetWriteDeadline(time.Time{})
				c.writeMu.Unlock()
				if cerr != nil {
					c.setReadErr(cerr)
					return
				}
				if msg.OpCode == ws.OpClose {
					return
				}
				continue
			}
			if msg.OpCode == ws.OpText {
				c.handleText(msg.Payload)
			}
		}
	}
}

func readCDPMessage(r io.Reader, maxMessageSize int64, msgs []wsutil.Message) ([]wsutil.Message, error) {
	rd := &wsutil.Reader{
		Source:         r,
		State:          ws.StateClientSide,
		CheckUTF8:      true,
		MaxMessageSize: maxMessageSize,
		OnIntermediate: func(hdr ws.Header, src io.Reader) error {
			bts, err := io.ReadAll(src)
			if err != nil {
				return err
			}
			msgs = append(msgs, wsutil.Message{OpCode: hdr.OpCode, Payload: bts})
			return nil
		},
	}
	hdr, err := rd.NextFrame()
	if err != nil {
		return msgs, err
	}
	payload, err := io.ReadAll(rd)
	if err != nil {
		return msgs, err
	}
	return append(msgs, wsutil.Message{OpCode: hdr.OpCode, Payload: payload}), nil
}

func (c *cdpConn) handleText(payload []byte) {
	var env cdpEnvelope
	if err := json.Unmarshal(payload, &env); err != nil {
		logging.Check(err)
		return
	}
	if env.ID != 0 {
		c.pendingMu.Lock()
		ch, ok := c.pending[env.ID]
		if ok {
			delete(c.pending, env.ID)
		}
		c.pendingMu.Unlock()
		if ok {
			var reply cdpReply
			if env.Error != nil {
				reply.Err = env.Error
			} else {
				reply.Result = env.Result
			}
			ch <- reply
		}
		return
	}
	if env.Method == "Fetch.requestPaused" && c.onFetchPaused != nil {
		var params fetchPausedParams
		if err := json.Unmarshal(env.Params, &params); err != nil || params.RequestID == "" {
			logging.Check(err)
			return
		}
		go c.onFetchPaused(fetchPausedEvent{
			SessionID:    env.SessionID,
			RequestID:    params.RequestID,
			ResourceType: params.ResourceType,
			URL:          params.Request.URL,
		})
	}
}

func (c *cdpConn) call(ctx context.Context, sessionID, method string, params any, out any) error {
	c.pendingMu.Lock()
	if c.pendingClosed {
		c.pendingMu.Unlock()
		return c.connectionError()
	}
	c.nextID++
	id := c.nextID
	ch := make(chan cdpReply, 1)
	c.pending[id] = ch
	c.pendingMu.Unlock()

	payload, err := json.Marshal(cdpOutgoing{
		ID:        id,
		SessionID: sessionID,
		Method:    method,
		Params:    params,
	})
	if err != nil {
		c.removePending(id)
		return err
	}
	if err := c.writeText(payload); err != nil {
		c.removePending(id)
		return err
	}

	select {
	case reply := <-ch:
		if reply.Err != nil {
			return reply.Err
		}
		if out != nil && len(reply.Result) > 0 {
			return json.Unmarshal(reply.Result, out)
		}
		return nil
	case <-ctx.Done():
		c.removePending(id)
		return ctx.Err()
	case <-c.closed:
		return c.connectionError()
	}
}

func (c *cdpConn) send(sessionID, method string, params any) error {
	c.pendingMu.Lock()
	if c.pendingClosed {
		c.pendingMu.Unlock()
		return c.connectionError()
	}
	c.nextID++
	id := c.nextID
	c.pendingMu.Unlock()

	payload, err := json.Marshal(cdpOutgoing{
		ID:        id,
		SessionID: sessionID,
		Method:    method,
		Params:    params,
	})
	if err != nil {
		return err
	}
	return c.writeText(payload)
}

func (c *cdpConn) writeText(payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(cdpWriteTimeout))
	err := wsutil.WriteClientText(c.conn, payload)
	_ = c.conn.SetWriteDeadline(time.Time{})
	return err
}

func (c *cdpConn) removePending(id int64) {
	c.pendingMu.Lock()
	delete(c.pending, id)
	c.pendingMu.Unlock()
}

func (c *cdpConn) setReadErr(err error) {
	if err == nil {
		return
	}
	c.errMu.Lock()
	if c.readErr == nil {
		c.readErr = err
	}
	c.errMu.Unlock()
}

func (c *cdpConn) connectionError() error {
	c.errMu.Lock()
	err := c.readErr
	c.errMu.Unlock()
	if err != nil {
		return fmt.Errorf("cdp connection closed: %w", err)
	}
	return errors.New("cdp connection closed")
}

func (c *cdpConn) close() {
	c.closeOnce.Do(func() {
		c.pendingMu.Lock()
		c.pendingClosed = true
		clear(c.pending)
		c.pendingMu.Unlock()

		_ = c.conn.SetDeadline(time.Now())
		_ = c.conn.Close()
		close(c.closed)
	})
}
