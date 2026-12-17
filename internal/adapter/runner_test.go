package adapter

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kagent-dev/kagent/go/harness/runtime"
)

type captureSink struct {
	mu             sync.Mutex
	id, text       string
	calls, results int
	started        chan struct{}
	once           sync.Once
	models         []runtime.ModelCall
}

func (s *captureSink) SessionStarted(e runtime.SessionStarted) error {
	s.id = e.ContinuationID
	return nil
}
func (s *captureSink) TextDelta(e runtime.TextDelta) error {
	s.mu.Lock()
	s.text += e.Text
	s.mu.Unlock()
	if s.started != nil {
		s.once.Do(func() { close(s.started) })
	}
	return nil
}
func (s *captureSink) ToolCall(runtime.ToolCall) error     { s.calls++; return nil }
func (s *captureSink) ToolResult(runtime.ToolResult) error { s.results++; return nil }
func (s *captureSink) ModelCall(m runtime.ModelCall) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.models = append(s.models, m)
}

func testConfig(t *testing.T) Config {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(cwd, "testdata/fake-dsh.py")
	// Executable permissions are preserved in the source archive and Docker context.
	return Config{DataDir: t.TempDir(), Executable: fake, PluginPath: filepath.Join(cwd, "../../runtime/plugins/kagent.mjs"), Model: "test-model", ModelURL: "http://127.0.0.1:1/v1", API: "openai-completions", PermissionDecision: "deny", TurnTimeout: 30 * time.Second, MCPServers: []map[string]any{}}
}

func TestTurnEventsAndNativeContinuation(t *testing.T) {
	cfg := testConfig(t)
	first, err := New(cfg, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	sink := &captureSink{}
	out, err := first.Run(context.Background(), runtime.Turn{Prompt: "hello"}, sink)
	if err != nil || out.Failure != nil {
		t.Fatalf("run: %v %+v", err, out)
	}
	if sink.text != "hello world" || sink.calls != 1 || sink.results != 1 {
		t.Fatalf("incorrect projection: %+v", sink)
	}
	if _, err = uuid.Parse(sink.id); err != nil {
		t.Fatal(err)
	}
	// A new Runner and a new DSH process must resume the exact native identity.
	second, err := New(cfg, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	resumed := &captureSink{}
	_, err = second.Run(context.Background(), runtime.Turn{Prompt: "continue", ContinuationID: sink.id}, resumed)
	if err != nil || resumed.id != sink.id {
		t.Fatalf("resume changed identity: %q %q %v", sink.id, resumed.id, err)
	}
	missing := &captureSink{}
	_, err = second.Run(context.Background(), runtime.Turn{Prompt: "continue", ContinuationID: uuid.NewString()}, missing)
	if err == nil || missing.id != "" {
		t.Fatal("missing continuation silently created a fresh session")
	}
}

func TestCancelSettlesAndAllowsNextTurn(t *testing.T) {
	cfg := testConfig(t)
	r, err := New(cfg, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	sink := &captureSink{started: make(chan struct{})}
	done := make(chan error, 1)
	go func() { _, err := r.Run(ctx, runtime.Turn{Prompt: "slow"}, sink); done <- err }()
	select {
	case <-sink.started:
	case <-time.After(5 * time.Second):
		t.Fatal("prompt never started")
	}
	cancel()
	select {
	case err = <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancel leaked a pending native turn")
	}
	next := &captureSink{}
	out, err := r.Run(context.Background(), runtime.Turn{Prompt: "next", ContinuationID: sink.id}, next)
	if err != nil || out.Failure != nil || next.text != "hello world" {
		t.Fatalf("next turn failed: %v %+v", err, out)
	}
}

func TestPermissionDecisions(t *testing.T) {
	for _, tc := range []struct{ policy, want string }{{"deny", "no"}, {"allow-once", "yes"}} {
		t.Run(tc.policy, func(t *testing.T) {
			cfg := testConfig(t)
			cfg.PermissionDecision = tc.policy
			r, err := New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			sink := &captureSink{}
			_, err = r.Run(context.Background(), runtime.Turn{Prompt: "permission"}, sink)
			if err != nil || sink.text != tc.want {
				t.Fatalf("permission: %v %q", err, sink.text)
			}
		})
	}
}

func TestAmbiguousCancellationCannotResumeOnWake(t *testing.T) {
	cfg := testConfig(t)
	r, err := New(cfg, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sink := &captureSink{started: make(chan struct{})}
	done := make(chan error, 1)
	go func() { _, err := r.Run(ctx, runtime.Turn{Prompt: "cancel-error"}, sink); done <- err }()
	select {
	case <-sink.started:
	case <-time.After(5 * time.Second):
		t.Fatal("prompt never started")
	}
	cancel()
	select {
	case err = <-done:
		var uncertain *runtime.CancellationError
		if !errors.As(err, &uncertain) {
			t.Fatalf("ambiguous cancellation was treated as clean: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not settle")
	}
	r, err = New(cfg, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.Run(context.Background(), runtime.Turn{Prompt: "next", ContinuationID: sink.id}, &captureSink{})
	if !errors.Is(err, runtime.ErrSessionAbandoned) {
		t.Fatal("uncertain cancellation could replay after wake")
	}
}

func TestAmbiguousPromptFailureCannotReplayOnWake(t *testing.T) {
	cfg := testConfig(t)
	r, err := New(cfg, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	sink := &captureSink{}
	_, err = r.Run(context.Background(), runtime.Turn{Prompt: "ambiguous-error"}, sink)
	if !errors.Is(err, runtime.ErrSessionAbandoned) {
		t.Fatalf("ambiguous result not rejected: %v", err)
	}
	r, err = New(cfg, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.Run(context.Background(), runtime.Turn{Prompt: "do not replay", ContinuationID: sink.id}, &captureSink{})
	if !errors.Is(err, runtime.ErrSessionAbandoned) {
		t.Fatal("a queued failed input could run after restart")
	}
}

func TestModelMissingIsClearAndCreatesNoNativeSession(t *testing.T) {
	cfg := testConfig(t)
	cfg.Model = ""
	r, err := New(cfg, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	sink := &captureSink{}
	out, err := r.Run(context.Background(), runtime.Turn{Prompt: "hello"}, sink)
	if err != nil || out.Failure == nil || !strings.Contains(out.Failure.Message, "not configured") || sink.id != "" {
		t.Fatalf("missing model: %v %+v", err, out)
	}
}
