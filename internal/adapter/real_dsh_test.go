package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kagent-dev/kagent/go/harness/runtime"
)

// This uses the real pinned DSH process and a controlled model transport. It
// proves ACP/history/tools behavior, not reasoning quality or a live API key.
func TestRealDSH(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE for the real DSH acceptance suite")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	var mu sync.Mutex
	var bodies []string
	waiting := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"object":"list","data":[{"id":"dsh-test","object":"model"}]}`)
			return
		}
		if req.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, req)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Errorf("decode mock request: %v", err)
			http.Error(w, "bad", 400)
			return
		}
		b, _ := json.Marshal(body)
		raw := string(b)
		mu.Lock()
		bodies = append(bodies, raw)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(delta map[string]any, finish any) {
			frame := map[string]any{"id": "chatcmpl-dsh-test", "object": "chat.completion.chunk", "created": 1, "model": "dsh-test", "choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}}}
			data, _ := json.Marshal(frame)
			fmt.Fprintf(w, "data: %s\n\n", data)
			w.(http.Flusher).Flush()
		}
		if strings.Contains(raw, "wait-for-cancel") {
			send(map[string]any{"role": "assistant", "content": ""}, nil)
			select {
			case waiting <- struct{}{}:
			default:
			}
			<-req.Context().Done()
			return
		}
		if strings.Contains(raw, "write-proof-file") && !strings.Contains(raw, `"role":"tool"`) {
			args, _ := json.Marshal(map[string]string{"file_path": "proof.txt", "content": "native-tool-ok"})
			send(map[string]any{"role": "assistant", "tool_calls": []map[string]any{{"index": 0, "id": "call-write-proof", "type": "function", "function": map[string]string{"name": "write", "arguments": string(args)}}}}, nil)
			send(map[string]any{}, "tool_calls")
		} else {
			send(map[string]any{"role": "assistant", "content": "remembered "}, nil)
			send(map[string]any{"content": "DSH_CONTEXT_PROOF_7321"}, nil)
			send(map[string]any{}, "stop")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	cfg := testConfig(t)
	cfg.Executable = binary
	cfg.Model = "dsh-test"
	cfg.ModelURL = server.URL + "/v1"
	cfg.Instruction = "Keep this literal instruction {{untouched}}."
	cfg.TurnTimeout = 45 * time.Second
	runner, err := New(cfg, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	if err = runner.Validate(context.Background()); err != nil {
		t.Fatal(err)
	}
	first := &captureSink{}
	out, err := runner.Run(context.Background(), runtime.Turn{Prompt: "Remember DSH_CONTEXT_PROOF_7321."}, first)
	if err != nil || out.Failure != nil {
		t.Fatalf("real DSH first turn: %v %+v", err, out)
	}
	if !strings.Contains(first.text, "DSH_CONTEXT_PROOF_7321") {
		t.Fatalf("real DSH reply: %q", first.text)
	}
	// Explicitly reconstruct the adapter. Every turn also reconstructs DSH.
	runner, err = New(cfg, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	second := &captureSink{}
	out, err = runner.Run(context.Background(), runtime.Turn{Prompt: "Return the token from the previous turn.", ContinuationID: first.id}, second)
	if err != nil || out.Failure != nil || second.id != first.id {
		t.Fatalf("real DSH resume: %v %+v", err, out)
	}
	mu.Lock()
	requests := append([]string(nil), bodies...)
	mu.Unlock()
	if len(requests) < 2 || !strings.Contains(requests[len(requests)-1], "Remember DSH_CONTEXT_PROOF_7321.") || !strings.Contains(requests[0], "{{untouched}}") {
		t.Fatal("native persisted history or literal system instruction did not reach the model")
	}
	tool := &captureSink{}
	out, err = runner.Run(context.Background(), runtime.Turn{Prompt: "write-proof-file", ContinuationID: first.id}, tool)
	if err != nil || out.Failure != nil {
		t.Fatalf("real DSH tool: %v %+v", err, out)
	}
	content, err := os.ReadFile(filepath.Join(cfg.DataDir, "workspace/proof.txt"))
	if err != nil || string(content) != "native-tool-ok" || tool.calls < 1 || tool.results < 1 {
		t.Fatalf("real DSH tool execution/projection failed: %v calls=%d results=%d", err, tool.calls, tool.results)
	}
	// Separate native conversation: the previous history must not cause the
	// controlled model to interpret the cancellation request as a tool response.
	cancelCfg := cfg
	cancelCfg.DataDir = t.TempDir()
	cancelRunner, err := New(cancelCfg, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := cancelRunner.Run(ctx, runtime.Turn{Prompt: "wait-for-cancel"}, &captureSink{})
		done <- err
	}()
	select {
	case <-waiting:
	case <-time.After(30 * time.Second):
		t.Fatal("real DSH did not reach the model for cancellation")
	}
	cancel()
	select {
	case err = <-done:
		if err != context.Canceled {
			t.Fatalf("real DSH cancellation: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("real DSH did not settle cancellation")
	}
	t.Log("real DSH: message streaming, native history after process restart, literal instructions, filesystem tool, cancellation passed")
}
