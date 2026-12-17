// Package acp implements bounded JSON-RPC stdio transport for DSH ACP v1.
package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

const MaxFrameBytes = 16 << 20

type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("ACP error %d: %s", e.Code, e.Message) }

type Frame struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type Response struct {
	Result json.RawMessage
	Err    error
}

type Client struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	writeMu  sync.Mutex
	mu       sync.Mutex
	next     int64
	pending  map[string]chan Response
	events   chan Frame
	done     chan struct{}
	stop     chan struct{}
	stopOnce sync.Once
	err      error
	stderr   tail
}

// Start owns a new process group. stderr is bounded and never mixed into ACP.
func Start(command, environment []string, directory string) (*Client, error) {
	if len(command) == 0 {
		return nil, errors.New("ACP command is required")
	}
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Dir, cmd.Env = directory, environment
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c := &Client{cmd: cmd, pending: map[string]chan Response{}, events: make(chan Frame, 128), done: make(chan struct{}), stop: make(chan struct{})}
	cmd.Stderr = &c.stderr
	var err error
	if c.stdin, err = cmd.StdinPipe(); err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, fmt.Errorf("start DSH: %w", err)
	}
	go c.read(stdout)
	return c, nil
}

func (c *Client) read(stdout io.Reader) {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64<<10), MaxFrameBytes)
	var readErr error
	for scanner.Scan() {
		var f Frame
		if err := json.Unmarshal(scanner.Bytes(), &f); err != nil || f.JSONRPC != "2.0" {
			readErr = errors.New("DSH emitted an invalid ACP frame")
			break
		}
		if f.Method != "" {
			select {
			case c.events <- f:
			case <-c.stop:
			}
			continue
		}
		key := string(f.ID)
		c.mu.Lock()
		ch := c.pending[key]
		delete(c.pending, key)
		c.mu.Unlock()
		if ch != nil {
			r := Response{Result: f.Result}
			if f.Error != nil {
				r.Err = f.Error
			}
			ch <- r
		}
	}
	if err := scanner.Err(); err != nil {
		readErr = fmt.Errorf("read ACP frame: %w", err)
	}
	if readErr != nil {
		_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
	}
	waitErr := c.cmd.Wait()
	if readErr == nil {
		readErr = waitErr
	}
	if readErr == nil {
		readErr = io.EOF
	}
	c.mu.Lock()
	c.err = readErr
	for key, ch := range c.pending {
		ch <- Response{Err: fmt.Errorf("DSH transport closed: %w", readErr)}
		delete(c.pending, key)
	}
	c.mu.Unlock()
	close(c.events)
	close(c.done)
}

func (c *Client) send(value any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(b) > MaxFrameBytes {
		return errors.New("ACP frame exceeds maximum size")
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.stdin.Write(append(b, '\n'))
	return err
}

func (c *Client) Begin(method string, params any) (<-chan Response, error) {
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return nil, errors.New("DSH transport is closed")
	}
	select {
	case <-c.done:
		c.mu.Unlock()
		return nil, errors.New("DSH process is closed")
	default:
	}
	c.next++
	id := c.next
	key := fmt.Sprint(id)
	ch := make(chan Response, 1)
	c.pending[key] = ch
	c.mu.Unlock()
	err := c.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return nil, err
	}
	return ch, nil
}

func (c *Client) Call(ctx context.Context, method string, params, result any) error {
	ch, err := c.Begin(method, params)
	if err != nil {
		return err
	}
	select {
	case r := <-ch:
		if r.Err != nil {
			return r.Err
		}
		if result != nil {
			return json.Unmarshal(r.Result, result)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) Notify(method string, params any) error {
	return c.send(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (c *Client) Reply(id json.RawMessage, result any) error {
	return c.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (c *Client) Reject(id json.RawMessage) error {
	return c.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32601, "message": "Unsupported ACP client method"}})
}

func (c *Client) Events() <-chan Frame  { return c.events }
func (c *Client) Done() <-chan struct{} { return c.done }

// Close allows profile teardown and flush, then reaps every process in its group.
// A forced stop is an error: callers must not claim a durable clean boundary.
func (c *Client) Close() error {
	c.stopOnce.Do(func() { close(c.stop); _ = c.stdin.Close() })
	select {
	case <-c.done:
		c.mu.Lock()
		defer c.mu.Unlock()
		if errors.Is(c.err, io.EOF) {
			return nil
		}
		return c.err
	case <-time.After(10 * time.Second):
		_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGTERM)
	}
	select {
	case <-c.done:
		return errors.New("DSH required termination during shutdown")
	case <-time.After(2 * time.Second):
	}
	_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
	<-c.done
	return errors.New("DSH did not flush and exit within its shutdown deadline")
}

type tail struct {
	mu   sync.Mutex
	data []byte
}

func (t *tail) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := len(b)
	if n >= 64<<10 {
		t.data = append(t.data[:0], b[n-(64<<10):]...)
	} else {
		t.data = append(t.data, b...)
		if len(t.data) > 64<<10 {
			t.data = append([]byte(nil), t.data[len(t.data)-(64<<10):]...)
		}
	}
	return n, nil
}

// Diagnostic is for private local diagnostics; do not publish provider messages.
func (c *Client) Diagnostic() string {
	c.stderr.mu.Lock()
	defer c.stderr.mu.Unlock()
	return string(c.stderr.data)
}
