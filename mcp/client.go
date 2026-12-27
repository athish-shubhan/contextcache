package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Client speaks to one upstream MCP server over stdio. Safe for concurrent
// use: requests are multiplexed by id.
type Client struct {
	cmd     *exec.Cmd
	w       io.WriteCloser
	out     chan []byte   // to the writer goroutine
	quit    chan struct{} // closed by Close: write what is queued, then stop
	wrote   chan struct{} // closed when the writer has stopped
	werr    error         // why it stopped, readable after wrote is closed
	once    sync.Once
	next    atomic.Int64
	mu      sync.Mutex
	pending map[string]chan Message
	onNote  func(Message)
	early   map[string]Message // notifications that arrived before onNote was set
	Info    InitializeResult
	done    chan struct{}
	err     error
}

func StartStdio(name string, args ...string) (*Client, error) {
	cmd := exec.Command(name, args...)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := NewClient(out, in)
	c.cmd = cmd
	return c, nil
}

// NewClient runs the protocol over any stream pair (pipes in tests).
func NewClient(r io.Reader, w io.WriteCloser) *Client {
	c := &Client{w: w, pending: map[string]chan Message{}, done: make(chan struct{}),
		out: make(chan []byte, 64), quit: make(chan struct{}), wrote: make(chan struct{})}
	go c.read(r)
	go c.write()
	return c
}

// OnNotification sets the function called for each server notification. It
// runs on the reading goroutine, so it must not wait for a reply itself.
// Notifications that arrived before any function was set are delivered now.
func (c *Client) OnNotification(f func(Message)) {
	c.mu.Lock()
	c.onNote = f
	early := c.early
	c.early = nil
	c.mu.Unlock()
	for _, m := range early {
		f(m)
	}
}

// write is the only goroutine that touches the pipe. A server that stops
// reading its stdin blocks this one, and callers still give up on time.
func (c *Client) write() {
	defer close(c.wrote)
	for {
		select {
		case b := <-c.out:
			if _, c.werr = c.w.Write(b); c.werr != nil {
				return
			}
		case <-c.quit:
			for {
				select {
				case b := <-c.out:
					if _, c.werr = c.w.Write(b); c.werr != nil {
						return
					}
				default:
					return
				}
			}
		}
	}
}

func (c *Client) read(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var m Message
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		if m.Method != "" {
			if m.IsRequest() {
				c.answer(m)
				continue
			}
			c.mu.Lock()
			f := c.onNote
			if f == nil { // the last one per method is enough
				if c.early == nil {
					c.early = map[string]Message{}
				}
				c.early[m.Method] = m
			}
			c.mu.Unlock()
			if f != nil {
				f(m)
			}
			continue
		}
		c.mu.Lock()
		ch := c.pending[string(m.ID)]
		delete(c.pending, string(m.ID))
		c.mu.Unlock()
		if ch != nil {
			ch <- m
		}
	}
	c.err = sc.Err()
	if c.err == nil {
		c.err = io.EOF
	}
	close(c.done)
}

// answer replies to a request from the server: ping gets its empty result,
// anything else is refused. A server may wait for either one.
func (c *Client) answer(m Message) {
	r := Message{JSONRPC: "2.0", ID: m.ID, Result: json.RawMessage(`{}`)}
	if m.Method != "ping" {
		r.Result, r.Error = nil, &Error{Code: MethodNotFound, Message: "client does not support " + m.Method}
	}
	b, _ := json.Marshal(r)
	select {
	case c.out <- append(b, '\n'):
	default: // the writer is stuck; blocking here would stop all replies too
	}
}

func (c *Client) send(ctx context.Context, m Message) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	select {
	case <-c.quit:
		return errors.New("mcp: client is closed")
	default:
	}
	select {
	case c.out <- append(b, '\n'):
		return nil
	case <-c.wrote:
		return fmt.Errorf("mcp: write: %w", c.werr)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Call sends a request and decodes the result into out (may be nil).
func (c *Client) Call(ctx context.Context, method string, params, out any) error {
	id := strconv.FormatInt(c.next.Add(1), 10)
	var p json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		p = b
	}
	ch := make(chan Message, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	if err := c.send(ctx, Message{JSONRPC: "2.0", ID: json.RawMessage(id), Method: method, Params: p}); err != nil {
		return err
	}
	m, err := c.wait(ctx, ch)
	if err != nil {
		if ctx.Err() != nil && method != "initialize" { // the spec forbids cancelling that one
			c.cancel(id)
		}
		return err
	}
	if m.Error != nil {
		return m.Error
	}
	if out != nil {
		return json.Unmarshal(m.Result, out)
	}
	return nil
}

// wait returns the reply on ch. A server may exit right after sending it, so a
// reply that is already there wins over the closed connection.
func (c *Client) wait(ctx context.Context, ch chan Message) (Message, error) {
	var err error
	select {
	case m := <-ch:
		return m, nil
	case <-c.done:
		err = fmt.Errorf("mcp: connection closed: %v", c.err)
	case <-c.wrote:
		err = fmt.Errorf("mcp: write: %v", c.werr)
	case <-ctx.Done():
		return Message{}, ctx.Err()
	}
	select {
	case m := <-ch:
		return m, nil
	default:
		return Message{}, err
	}
}

// cancel tells the server nobody is waiting, so a tool with side effects can
// stop before the agent tries again. Best effort: the server may be stuck.
func (c *Client) cancel(id string) {
	b, _ := json.Marshal(Message{JSONRPC: "2.0", Method: "notifications/cancelled",
		Params: json.RawMessage(`{"requestId":` + id + `,"reason":"timeout or caller gone"}`)})
	select {
	case c.out <- append(b, '\n'):
	default:
	}
}

func (c *Client) Notify(method string, params any) error {
	var p json.RawMessage
	if params != nil {
		p, _ = json.Marshal(params)
	}
	return c.send(context.Background(), Message{JSONRPC: "2.0", Method: method, Params: p})
}

func (c *Client) Initialize(ctx context.Context, name string) error {
	err := c.Call(ctx, "initialize", InitializeParams{ProtocolVersion: Versions[0], Capabilities: json.RawMessage(`{}`),
		ClientInfo: Implementation{Name: name, Version: "0.1"}}, &c.Info)
	if err != nil {
		return err
	}
	return c.Notify("notifications/initialized", nil)
}

// ListTools follows nextCursor until the server has listed everything. A
// server that hands out a cursor it already returned is an error rather
// than an endless loop.
func (c *Client) ListTools(ctx context.Context) ([]Tool, error) {
	var all []Tool
	cursor := ""
	seen := map[string]bool{}
	for {
		var r ListToolsResult
		if err := c.Call(ctx, "tools/list", ListToolsParams{Cursor: cursor}, &r); err != nil {
			return nil, err
		}
		all = append(all, r.Tools...)
		if r.NextCursor == "" {
			return all, nil
		}
		if seen[r.NextCursor] {
			return nil, fmt.Errorf("mcp: tools/list returned cursor %q twice", r.NextCursor)
		}
		seen[r.NextCursor] = true
		cursor = r.NextCursor
	}
}

// CallTool returns the server's result as sent, so that a proxy passes on
// content types and fields this package does not know.
func (c *Client) CallTool(ctx context.Context, p CallToolParams) (json.RawMessage, error) {
	var r json.RawMessage
	err := c.Call(ctx, "tools/call", p, &r)
	return r, err
}

// Close sends what is queued, for at most a second, and closes the pipe. A
// child process that has not exited 3 s later is killed.
func (c *Client) Close() error {
	c.once.Do(func() { close(c.quit) })
	select {
	case <-c.wrote:
	case <-time.After(time.Second):
	}
	_ = c.w.Close()
	if c.cmd != nil {
		defer time.AfterFunc(3*time.Second, func() { _ = c.cmd.Process.Kill() }).Stop()
		return c.cmd.Wait()
	}
	return nil
}
