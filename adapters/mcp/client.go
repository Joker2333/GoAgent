// Package mcp adapts optional MCP stdio tools to the runtime's ordinary Tool
// interface. It is not an agent loop and grants no execution authority.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const ProtocolVersion = "2025-06-18"

var (
	ErrClosed       = errors.New("mcp: client closed")
	ErrToolsChanged = errors.New("mcp: tool list changed; reconnect and assemble a new host version")
)

// StdioConfig is trusted host configuration, never model or server input.
// Env is the complete child environment: nil means empty, NOT os.Environ().
// Command should be an absolute path; no shell is inserted. The context passed
// to NewStdio owns the entire process lifetime, not merely initialization.
// Zero limits select bounded defaults. Negative limits are rejected.
type StdioConfig struct {
	Command           string
	Args              []string
	Dir               string
	Env               []string
	MaxFrameBytes     int
	MaxResultBytes    int
	MaxInFlight       int
	QueueSize         int
	MaxTools          int
	MaxPages          int
	MaxDiscoveryBytes int
	StderrBytes       int
	RequestTimeout    time.Duration
	CloseTimeout      time.Duration
}

type rpcReply struct {
	result json.RawMessage
	err    error
}
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("mcp: JSON-RPC %d: %s", e.Code, e.Message) }

type Client struct {
	cfg              StdioConfig
	cmd              *exec.Cmd
	stdin            *os.File
	stdout           *os.File
	stderr           *os.File
	out              chan []byte
	slots            chan struct{}
	done             chan struct{}
	reaped           chan struct{}
	finished         chan struct{}
	wg               sync.WaitGroup
	mu               sync.Mutex
	next             uint64
	pending          map[string]chan rpcReply
	cause            error
	stale            bool
	stderrTail       []byte
	discoveryStarted bool
	discoveryDone    chan struct{}
	discovered       []remoteTool
	discoveryErr     error
}

func defaults(c *StdioConfig) error {
	limits := []struct {
		p        *int
		def, max int
	}{
		{&c.MaxFrameBytes, 1 << 20, 16 << 20}, {&c.MaxResultBytes, 256 << 10, 16 << 20},
		{&c.MaxInFlight, 32, 1024}, {&c.QueueSize, 64, 2048},
		{&c.MaxTools, 256, 16384}, {&c.MaxPages, 64, 4096},
		{&c.MaxDiscoveryBytes, 4 << 20, 64 << 20}, {&c.StderrBytes, 16 << 10, 1 << 20},
	}
	for _, l := range limits {
		if *l.p < 0 || *l.p > l.max {
			return errors.New("mcp: limit outside supported bounds")
		}
		if *l.p == 0 {
			*l.p = l.def
		}
	}
	if c.Command == "" {
		return errors.New("mcp: Command is required")
	}
	if c.RequestTimeout < 0 || c.CloseTimeout < 0 {
		return errors.New("mcp: negative timeout")
	}
	if c.RequestTimeout == 0 {
		c.RequestTimeout = 30 * time.Second
	}
	if c.CloseTimeout == 0 {
		c.CloseTimeout = 250 * time.Millisecond
	}
	return nil
}

// NewStdio starts one child, negotiates exactly ProtocolVersion and requires a
// tools capability. Initialization failure always terminates and reaps the child.
func NewStdio(ctx context.Context, cfg StdioConfig) (*Client, error) {
	if ctx == nil {
		return nil, errors.New("mcp: nil lifetime context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := defaults(&cfg); err != nil {
		return nil, err
	}
	cfg.Args = append([]string(nil), cfg.Args...)
	cfg.Env = append([]string{}, cfg.Env...)
	cmd := exec.Command(cfg.Command, cfg.Args...)
	cmd.Dir, cmd.Env = cfg.Dir, cfg.Env
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		outR.Close()
		outW.Close()
		return nil, err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, errW
	err = cmd.Start()
	inR.Close()
	outW.Close()
	errW.Close()
	if err != nil {
		inW.Close()
		outR.Close()
		errR.Close()
		return nil, err
	}
	c := &Client{cfg: cfg, cmd: cmd, stdin: inW, stdout: outR, stderr: errR,
		out: make(chan []byte, cfg.QueueSize), slots: make(chan struct{}, cfg.MaxInFlight),
		done: make(chan struct{}), reaped: make(chan struct{}), finished: make(chan struct{}),
		pending: map[string]chan rpcReply{}, discoveryDone: make(chan struct{})}
	c.wg.Add(5)
	go c.readLoop()
	go c.writeLoop()
	go c.stderrLoop()
	go func() {
		defer c.wg.Done()
		err := cmd.Wait()
		close(c.reaped)
		if err == nil {
			err = io.EOF
		}
		c.stop(fmt.Errorf("mcp: process exit: %w", err))
	}()
	go func() {
		defer c.wg.Done()
		select {
		case <-ctx.Done():
			c.stop(ctx.Err())
		case <-c.done:
		}
	}()
	go c.cleanup()
	params := map[string]any{"protocolVersion": ProtocolVersion, "capabilities": map[string]any{},
		"clientInfo": map[string]string{"name": "go-agent-sdk", "version": "0.5"}}
	raw, _, err := c.request(ctx, "initialize", params)
	if err == nil {
		var result struct {
			ProtocolVersion string                     `json:"protocolVersion"`
			Capabilities    map[string]json.RawMessage `json:"capabilities"`
			ServerInfo      struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"serverInfo"`
		}
		if err = json.Unmarshal(raw, &result); err == nil {
			if result.ProtocolVersion != ProtocolVersion {
				err = fmt.Errorf("mcp: unsupported protocol version %q", result.ProtocolVersion)
			}
			var tools struct {
				ListChanged bool `json:"listChanged"`
			}
			cap := result.Capabilities["tools"]
			if !object(cap) || json.Unmarshal(cap, &tools) != nil {
				err = errors.New("mcp: invalid or missing tools capability")
			}
			if result.ServerInfo.Name == "" || result.ServerInfo.Version == "" {
				err = errors.New("mcp: missing serverInfo")
			}
		}
	}
	if err == nil {
		err = c.notify(ctx, "notifications/initialized", nil)
	}
	if err != nil {
		c.stop(err)
		c.Close()
		return nil, err
	}
	return c, nil
}

func (c *Client) stop(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cause != nil {
		return
	}
	if err == nil {
		err = ErrClosed
	}
	c.cause = err
	close(c.done)
}
func (c *Client) failure() error { c.mu.Lock(); defer c.mu.Unlock(); return c.cause }
func (c *Client) cleanup() {
	<-c.done
	c.stdin.Close()
	t := time.NewTimer(c.cfg.CloseTimeout)
	select {
	case <-c.reaped:
		if !t.Stop() {
			<-t.C
		}
	case <-t.C:
		c.cmd.Process.Kill()
		<-c.reaped
	}
	c.stdout.Close()
	c.stderr.Close()
	c.wg.Wait()
	close(c.finished)
}

// Close is concurrent-safe and idempotent. It closes stdin, gives the child a
// bounded exit interval, then kills it and joins all transport goroutines.
// The host must separately close its Engine; Close never executes tools.
func (c *Client) Close() error { c.stop(ErrClosed); <-c.finished; return nil }

// StderrTail returns bounded diagnostic data, never parsed as protocol or
// forwarded to a model. The host decides whether to log it (it may contain secrets).
func (c *Client) StderrTail() string { c.mu.Lock(); defer c.mu.Unlock(); return string(c.stderrTail) }
func (c *Client) stderrLoop() {
	defer c.wg.Done()
	buf := make([]byte, 4096)
	for {
		n, err := c.stderr.Read(buf)
		if n > 0 {
			c.mu.Lock()
			c.stderrTail = append(c.stderrTail, buf[:n]...)
			if len(c.stderrTail) > c.cfg.StderrBytes {
				c.stderrTail = append([]byte(nil), c.stderrTail[len(c.stderrTail)-c.cfg.StderrBytes:]...)
			}
			c.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}
func (c *Client) writeLoop() {
	defer c.wg.Done()
	for {
		select {
		case <-c.done:
			return
		case b := <-c.out:
			for len(b) > 0 {
				n, err := c.stdin.Write(b)
				if err != nil {
					c.stop(fmt.Errorf("mcp: write: %w", err))
					return
				}
				b = b[n:]
			}
		}
	}
}

func (c *Client) enqueue(ctx context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b) > c.cfg.MaxFrameBytes {
		return errors.New("mcp: outgoing frame exceeds limit")
	}
	b = append(b, '\n')
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-c.done:
		return c.failure()
	default:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return c.failure()
	case c.out <- b:
		return nil
	}
}
func (c *Client) notify(ctx context.Context, method string, params any) error {
	m := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		m["params"] = params
	}
	return c.enqueue(ctx, m)
}

// cancel is deliberately nonblocking: the bounded writer preserves request ->
// cancel ordering. Saturation closes the connection rather than leaking goroutines.
func (c *Client) cancel(id string) {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": id, "reason": "client context cancelled"}})
	b = append(b, '\n')
	select {
	case <-c.done:
	case c.out <- b:
	default:
		c.stop(errors.New("mcp: cancellation queue full"))
	}
}
func (c *Client) request(ctx context.Context, method string, params any) (json.RawMessage, bool, error) {
	if ctx == nil {
		return nil, false, errors.New("mcp: nil request context")
	}
	ctx, cancel := context.WithTimeout(ctx, c.cfg.RequestTimeout)
	defer cancel()
	select {
	case <-ctx.Done():
		return nil, false, ctx.Err()
	case <-c.done:
		return nil, false, c.failure()
	case c.slots <- struct{}{}:
	}
	defer func() { <-c.slots }()
	c.mu.Lock()
	c.next++
	id := "mcp-" + strconv.FormatUint(c.next, 10)
	ch := make(chan rpcReply, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.pending, id); c.mu.Unlock() }()
	err := c.enqueue(ctx, map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return nil, false, err
	}
	// Queue acceptance is a conservative dispatch boundary. No failure after it
	// proves the server did not act, including a JSON-RPC error response.
	select {
	case r := <-ch:
		return r.result, true, r.err
	case <-ctx.Done():
		if method != "initialize" {
			c.cancel(id)
		}
		return nil, true, ctx.Err()
	case <-c.done:
		return nil, true, c.failure()
	}
}

func (c *Client) readLoop() {
	defer c.wg.Done()
	r := bufio.NewReaderSize(c.stdout, 4096)
	for {
		var frame []byte
		for {
			part, err := r.ReadSlice('\n')
			if len(frame)+len(part) > c.cfg.MaxFrameBytes+1 {
				c.stop(errors.New("mcp: frame exceeds limit"))
				return
			}
			frame = append(frame, part...)
			if err == nil {
				break
			}
			if errors.Is(err, bufio.ErrBufferFull) {
				continue
			}
			c.stop(fmt.Errorf("mcp: incomplete frame or EOF: %w", err))
			return
		}
		frame = frame[:len(frame)-1]
		if err := c.receive(frame); err != nil {
			c.stop(err)
			return
		}
	}
}
func (c *Client) receive(frame []byte) error {
	if err := strictJSON(frame); err != nil {
		return fmt.Errorf("mcp: invalid JSON frame: %w", err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(frame, &m); err != nil || m == nil {
		return errors.New("mcp: frame must be object")
	}
	var version string
	if json.Unmarshal(m["jsonrpc"], &version) != nil || version != "2.0" {
		return errors.New("mcp: invalid jsonrpc version")
	}
	id, hasID := m["id"]
	if raw, hasMethod := m["method"]; hasMethod {
		var method string
		if json.Unmarshal(raw, &method) != nil || method == "" || m["result"] != nil || m["error"] != nil {
			return errors.New("mcp: malformed request or notification")
		}
		if p, ok := m["params"]; ok && !object(p) && !bytes.Equal(bytes.TrimSpace(p), []byte("null")) {
			return errors.New("mcp: params must be object")
		}
		if hasID {
			if !validID(id) {
				return errors.New("mcp: invalid server request ID")
			}
			b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "error": &RPCError{Code: -32601, Message: "client does not support server requests"}})
			if len(b) > c.cfg.MaxFrameBytes {
				return errors.New("mcp: error response exceeds frame limit")
			}
			select {
			case <-c.done:
				return c.failure()
			case c.out <- append(b, '\n'):
			default:
				return errors.New("mcp: server request queue full")
			}
		} else if method == "notifications/tools/list_changed" {
			c.mu.Lock()
			c.stale = true
			c.mu.Unlock()
		}
		return nil
	}
	if !hasID || (m["result"] == nil) == (m["error"] == nil) {
		return errors.New("mcp: malformed response")
	}
	var sid string
	if json.Unmarshal(id, &sid) != nil || !strings.HasPrefix(sid, "mcp-") {
		return errors.New("mcp: unexpected response ID")
	}
	n, err := strconv.ParseUint(strings.TrimPrefix(sid, "mcp-"), 10, 64)
	if err != nil || n == 0 || sid != "mcp-"+strconv.FormatUint(n, 10) {
		return errors.New("mcp: invalid response ID")
	}
	reply := rpcReply{result: m["result"]}
	if raw, ok := m["error"]; ok {
		var shape map[string]json.RawMessage
		var e RPCError
		if !object(raw) || json.Unmarshal(raw, &shape) != nil || shape["code"] == nil || shape["message"] == nil || json.Unmarshal(raw, &e) != nil {
			return errors.New("mcp: malformed RPC error")
		}
		var msg string
		var code int
		if json.Unmarshal(shape["message"], &msg) != nil || bytes.Equal(shape["message"], []byte("null")) || json.Unmarshal(shape["code"], &code) != nil || bytes.Equal(shape["code"], []byte("null")) {
			return errors.New("mcp: malformed RPC error fields")
		}
		reply.err = &e
	}
	c.mu.Lock()
	if n > c.next {
		c.mu.Unlock()
		return errors.New("mcp: response ID was never issued")
	}
	ch := c.pending[sid]
	delete(c.pending, sid)
	c.mu.Unlock()
	if ch != nil {
		ch <- reply
	} // Late/duplicate settled responses never enter another request.
	return nil
}
func validID(raw json.RawMessage) bool {
	var s string
	if len(raw) > 0 && raw[0] == '"' {
		return json.Unmarshal(raw, &s) == nil
	}
	var n json.Number
	return len(raw) > 0 && raw[0] != 'n' && json.Unmarshal(raw, &n) == nil && !strings.ContainsAny(string(n), ".eE")
}
func object(raw []byte) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 1 && raw[0] == '{' && raw[len(raw)-1] == '}'
}

// encoding/json permits duplicate object keys and invalid UTF-8. Neither is
// acceptable at an authority/protocol boundary. Depth is also explicitly bounded.
func strictJSON(b []byte) error {
	if !utf8.Valid(b) {
		return errors.New("invalid UTF-8")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var value func(int) error
	value = func(depth int) error {
		if depth > 64 {
			return errors.New("JSON nesting exceeds limit")
		}
		t, err := d.Token()
		if err != nil {
			return err
		}
		if delim, ok := t.(json.Delim); ok {
			switch delim {
			case '{':
				seen := map[string]bool{}
				for d.More() {
					k, err := d.Token()
					if err != nil {
						return err
					}
					s, ok := k.(string)
					if !ok || seen[s] {
						return errors.New("duplicate or invalid object key")
					}
					seen[s] = true
					if err := value(depth + 1); err != nil {
						return err
					}
				}
			case '[':
				for d.More() {
					if err := value(depth + 1); err != nil {
						return err
					}
				}
			default:
				return errors.New("unexpected delimiter")
			}
			_, err = d.Token()
			return err
		}
		return nil
	}
	if err := value(0); err != nil {
		return err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing JSON data")
	}
	return nil
}
