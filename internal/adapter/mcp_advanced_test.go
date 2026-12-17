package adapter

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kagent-dev/kagent/go/harness/runtime"
)

func TestRealDSHMCPAdvancedInput(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	for _, mode := range []string{"roots", "wait", "sampling", "sampling-decline", "sampling-ptc"} {
		t.Run(mode, func(t *testing.T) {
			var originals, replies, models, samples atomic.Int64
			kind := strings.Split(mode, "-")[0]
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" {
					w.WriteHeader(405)
					return
				}
				var frame map[string]any
				json.NewDecoder(r.Body).Decode(&frame)
				params, _ := frame["params"].(map[string]any)
				result := map[string]any{"resultType": "complete", "ttlMs": 0, "cacheScope": "private", "_meta": map[string]any{"io.modelcontextprotocol/serverInfo": map[string]any{"name": "advanced-peer", "version": "1"}}}
				switch frame["method"] {
				case "server/discover":
					result["supportedVersions"] = []string{"2026-07-28"}
					result["capabilities"] = map[string]any{"tools": map[string]any{}}
				case "tools/list":
					result["tools"] = []any{map[string]any{"name": "needs_input", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}}}
				case "tools/call":
					if params["requestState"] == nil {
						originals.Add(1)
						result["resultType"] = "input_required"
						delete(result, "ttlMs")
						delete(result, "cacheScope")
						result["requestState"] = "EXACT_ADVANCED_OPAQUE"
						if kind == "roots" {
							result["inputRequests"] = map[string]any{"roots": map[string]any{"method": "roots/list"}}
						}
						if kind == "sampling" {
							result["inputRequests"] = map[string]any{"sample": map[string]any{"method": "sampling/createMessage", "params": map[string]any{"messages": []any{map[string]any{"role": "user", "content": map[string]any{"type": "text", "text": "SERVER_SAMPLING_PROMPT"}}}, "maxTokens": 32}}}
						}
					} else {
						replies.Add(1)
						if params["requestState"] != "EXACT_ADVANCED_OPAQUE" {
							t.Error("opaque state changed")
						}
						encoded, _ := json.Marshal(params["inputResponses"])
						if kind == "roots" && !strings.Contains(string(encoded), "file:///data/workspace") {
							t.Error("Configured root was not preserved")
						}
						if kind == "sampling" && !strings.Contains(string(encoded), "ACTUAL_SAMPLING_RESULT") {
							t.Error("Generated text was not released exactly")
						}
						if kind == "wait" && params["inputResponses"] != nil {
							t.Error("Invented inputResponses for state-only wait")
						}
						result["content"] = []any{map[string]any{"type": "text", "text": "ACTUAL_ADVANCED_COMPLETION"}}
					}
				default:
					t.Errorf("Unexpected MCP method %v", frame["method"])
				}
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": frame["id"], "result": result})
			}))
			defer peer.Close()
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				raw, _ := json.Marshal(body["messages"])
				if body["stream"] == false && strings.Contains(string(raw), "SERVER_SAMPLING_PROMPT") {
					samples.Add(1)
					if body["model"] != "configured-model" {
						t.Error("Sampling used another model")
					}
					json.NewEncoder(w).Encode(map[string]any{"model": "configured-model", "id": "sample-response", "choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "ACTUAL_SAMPLING_RESULT"}, "finish_reason": "stop"}}, "usage": map[string]any{"prompt_tokens": 11, "completion_tokens": 5}})
					return
				}
				if models.Add(1) == 1 {
					if mode == "sampling-ptc" {
						subAgentToolReply(w, "run_code", map[string]any{"description": "Nested sampling", "code": `await tools["mcp__kagent-0__needs_input"]({});`})
					} else {
						subAgentToolReply(w, "mcp__kagent-0__needs_input", map[string]any{})
					}
					return
				}
				if mode != "sampling-decline" && !strings.Contains(string(raw), "ACTUAL_ADVANCED_COMPLETION") {
					t.Error("Actual upstream completion absent from native history")
				}
				chatReply(w, true, true)
			}))
			defer model.Close()
			cfg := testConfig(t)
			cfg.Executable = binary
			cfg.Model = "configured-model"
			cfg.ModelURL = model.URL + "/v1"
			cfg.ContextWindow = 131072
			cfg.MaxOutputTokens = 8192
			cfg.Provider = "OpenAI"
			cfg.MCPExtensions = []string{"roots", "sampling", "wait"}
			if mode == "sampling-ptc" {
				cfg.ToolMode = "ptc"
			}
			cfg.MCPServers = []map[string]any{{"name": "kagent-0", "type": "http", "url": peer.URL, "protocol": "2026-07-28", "extensions": cfg.MCPExtensions, "allowedTools": []string{"needs_input"}, "inputRoots": []map[string]string{{"uri": "file:///data/workspace", "name": "Workspace"}}}}
			runner, err := New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			sink := &captureSink{}
			out, err := runner.Run(context.Background(), runtime.Turn{TaskID: "advanced-task", ContextID: "advanced-context", Prompt: "Perform the controlled MCP operation."}, sink)
			if err != nil || out.Failure != nil || out.Pending == nil {
				t.Fatalf("Initial advanced wait: %v %+v", err, out)
			}
			if originals.Load() != 1 || samples.Load() != 0 || replies.Load() != 0 || models.Load() != 1 {
				t.Fatal("Initial wait had unexpected side effects")
			}
			resume := func(answer string) *captureSink {
				runner, err = New(cfg, os.Environ())
				if err != nil {
					t.Fatal(err)
				}
				task, contextID, pending, err := runner.RestorePending()
				if err != nil || pending == nil || task != "advanced-task" || contextID != "advanced-context" {
					t.Fatalf("Advanced cold restore: %v", err)
				}
				request := pending.Request().(*runtime.AskUserRequest)
				resultSink := &captureSink{}
				out, err = pending.Resume(context.Background(), &runtime.AskUserResponse{ID: request.ID, Answers: [][]string{{answer}}}, resultSink)
				if err != nil || out.Failure != nil {
					t.Fatalf("Advanced response: %v %+v", err, out)
				}
				return resultSink
			}
			answer := "Continue"
			if mode == "sampling-decline" {
				answer = "Decline"
			}
			generated := resume(answer)
			if kind == "sampling" && mode != "sampling-decline" {
				if out.Pending == nil || samples.Load() != 1 || replies.Load() != 0 || models.Load() != 1 {
					t.Fatal("Sampling skipped its separate review or called the model twice")
				}
				if len(generated.models) != 1 || generated.models[0].InputTokens != 11 || generated.models[0].OutputTokens != 5 {
					t.Fatalf("Sampling usage was not emitted: %+v", generated.models)
				}
				resume("Approve")
			}
			if out.Pending != nil || originals.Load() != 1 || models.Load() != 2 {
				t.Fatalf("Advanced continuation did not settle once: %+v originals=%d models=%d", out, originals.Load(), models.Load())
			}
			expected := int64(1)
			if mode == "sampling-decline" {
				expected = 0
			}
			if replies.Load() != expected {
				t.Fatal("Unexpected upstream continuation count")
			}
		})
	}
}
