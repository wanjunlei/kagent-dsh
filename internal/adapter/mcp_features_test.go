package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kagent-dev/kagent/go/adk/pkg/models"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"github.com/kagent-dev/kagent/go/harness/runtime"
)

func TestRealDSHMCPFeatures(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	for _, mode := range []string{"root", "child", "task-approve", "task-deny", "task-cancel", "prompt-approve"} {
		t.Run(mode, func(t *testing.T) {
			protected := strings.Contains(mode, "-")
			var starts, prompts, targetCalls, parentCalls atomic.Int64
			task := map[string]any{"taskId": "owned-task", "status": "completed", "ttl": 600000, "createdAt": "2026-12-15T00:00:00Z", "lastUpdatedAt": "2026-12-15T00:00:00Z"}
			mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, ": ready\n\n")
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					return
				}
				if r.Method == "DELETE" {
					return
				}
				if r.Header.Get("Authorization") != "Bearer MCP_NATIVE_CALLER" {
					t.Error("MCP caller credential missing")
				}
				var f map[string]any
				json.NewDecoder(r.Body).Decode(&f)
				if f["id"] == nil {
					w.WriteHeader(202)
					return
				}
				var result any
				switch f["method"] {
				case "initialize":
					result = map[string]any{"protocolVersion": f["params"].(map[string]any)["protocolVersion"], "capabilities": map[string]any{"tools": map[string]any{}, "prompts": map[string]any{}, "tasks": map[string]any{"requests": map[string]any{"tools": map[string]any{"call": map[string]any{}}}, "cancel": map[string]any{}}}, "serverInfo": map[string]any{"name": "native-features", "version": "1"}}
				case "tools/list":
					result = map[string]any{"tools": []any{map[string]any{"name": "slow", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}, "execution": map[string]any{"taskSupport": "optional"}}}}
				case "tools/call":
					starts.Add(1)
					params := f["params"].(map[string]any)
					if params["name"] != "slow" || params["task"].(map[string]any)["ttl"] != float64(1777) {
						t.Error("Protected task operation changed")
					}
					result = map[string]any{"task": task}
				case "tasks/get":
					result = task
				case "tasks/result":
					result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "TASK_ACTUAL_RESULT"}}}
				case "prompts/list":
					result = map[string]any{"prompts": []any{map[string]any{"name": "review", "arguments": []any{map[string]any{"name": "language", "required": true}}}}}
				case "prompts/get":
					prompts.Add(1)
					result = map[string]any{"messages": []any{map[string]any{"role": "user", "content": map[string]any{"type": "text", "text": "PROMPT_ACTUAL_VALUE"}}}}
				default:
					t.Errorf("Unexpected method: %v", f["method"])
					result = map[string]any{}
				}
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": f["id"], "result": result})
			}))
			defer mcp.Close()
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") == "Bearer MCP_NATIVE_CALLER" {
					t.Error("MCP-only caller credential leaked to model")
				}
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				if mode == "child" && body["model"] == "parent" {
					if parentCalls.Add(1) == 1 {
						subAgentToolReply(w, "researcher", map[string]any{"description": "MCP features", "prompt": "Verify prompts and tasks."})
					} else {
						chatReply(w, true, true)
					}
					return
				}
				n := targetCalls.Add(1)
				find := func(suffix string) string {
					for _, raw := range body["tools"].([]any) {
						name := raw.(map[string]any)["function"].(map[string]any)["name"].(string)
						if strings.HasSuffix(name, "__"+suffix) {
							return name
						}
					}
					t.Errorf("Native adapter tool missing: %s", suffix)
					return suffix
				}
				args := map[string]any{"name": "slow", "arguments": map[string]any{"value": "exact"}, "operation_id": "native-operation", "ttl": 1777}
				if protected {
					if n == 1 {
						if mode == "prompt-approve" {
							subAgentToolReply(w, find("kagent_get_prompt"), map[string]any{"name": "review", "arguments": map[string]any{"language": "zh"}})
						} else {
							subAgentToolReply(w, find("kagent_task_start"), args)
						}
						return
					}
					raw, _ := json.Marshal(body["messages"])
					if mode == "task-approve" && !strings.Contains(string(raw), "owned-task") || mode == "prompt-approve" && !strings.Contains(string(raw), "PROMPT_ACTUAL_VALUE") {
						t.Error("Actual approved result missing from native history")
					}
					chatReply(w, true, true)
					return
				}
				switch n {
				case 1:
					subAgentToolReply(w, find("kagent_list_prompts"), map[string]any{})
				case 2:
					subAgentToolReply(w, find("kagent_get_prompt"), map[string]any{"name": "review", "arguments": map[string]any{"language": "zh"}})
				case 3:
					subAgentToolReply(w, find("kagent_task_start"), args)
				case 4:
					subAgentToolReply(w, find("kagent_task_get"), map[string]any{"taskId": "owned-task"})
				case 5:
					subAgentToolReply(w, find("kagent_task_result"), map[string]any{"taskId": "owned-task"})
				default:
					raw, _ := json.Marshal(body["messages"])
					if !strings.Contains(string(raw), "TASK_ACTUAL_RESULT") || !strings.Contains(string(raw), "PROMPT_ACTUAL_VALUE") {
						t.Error("Actual MCP feature results missing")
					}
					chatReply(w, true, true)
				}
			}))
			defer model.Close()
			makeModel := func(name string) *configv1.ADKModelConfig {
				return &configv1.ADKModelConfig{Model: name, Provider: &configv1.ADKModelConfig_Openai{Openai: &configv1.ADKOpenAI{BaseUrl: model.URL + "/v1"}}}
			}
			binding := &configv1.ADKHTTPMCPServerConfig{Params: &configv1.ADKHTTPConnectionParams{Url: mcp.URL}, Tools: []string{"slow"}, TokenPassthrough: true, RequireApproval: protected}
			root := &configv1.ADKAgentConfig{Model: makeModel("parent"), HttpTools: []*configv1.ADKHTTPMCPServerConfig{binding}}
			if mode == "child" {
				root.HttpTools = nil
				root.SubAgents = []*configv1.ADKAgentConfig{{Name: "researcher", Model: makeModel("child"), HttpTools: []*configv1.ADKHTTPMCPServerConfig{binding}}}
			}
			cfg, err := Configure(&configv1.ADKConfig{Agent: root}, func(string) string { return "" })
			if err != nil {
				t.Fatal(err)
			}
			local := testConfig(t)
			cfg.DataDir, cfg.PluginPath, cfg.Executable = local.DataDir, local.PluginPath, binary
			runner, err := New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.WithValue(context.Background(), models.BearerTokenKey, "MCP_NATIVE_CALLER")
			sink := &captureSink{}
			out, err := runner.Run(ctx, runtime.Turn{TaskID: "feature-task", ContextID: "feature-context", Prompt: "Verify MCP features."}, sink)
			if err != nil || out.Failure != nil {
				t.Fatalf("Native MCP features: %v %+v", err, out)
			}
			if protected {
				if out.Pending == nil || starts.Load() != 0 || prompts.Load() != 0 {
					t.Fatal("Protected adapter operation executed before approval")
				}
				runner, err = New(cfg, os.Environ())
				if err != nil {
					t.Fatal(err)
				}
				_, _, pending, err := runner.RestorePending()
				if err != nil || pending == nil {
					t.Fatalf("Protected adapter cold restore: %v", err)
				}
				if mode == "task-cancel" {
					if err := pending.Cancel(ctx, sink); err != nil {
						t.Fatal(err)
					}
					return
				}
				request := pending.Request().(*runtime.ApprovalRequest)
				resumed := &captureSink{}
				out, err = pending.Resume(ctx, &runtime.ApprovalDecision{ID: request.ID, Approved: mode != "task-deny"}, resumed)
				if err != nil || out.Pending != nil || out.Failure != nil || !strings.Contains(resumed.text, "WIRE_OK") || resumed.id != sink.id {
					t.Fatalf("Protected adapter resume: %v %+v %s", err, out, resumed.text)
				}
				if mode == "task-approve" && starts.Load() != 1 || mode == "prompt-approve" && prompts.Load() != 1 || mode == "task-deny" && starts.Load() != 0 {
					t.Fatal("Incorrect protected upstream execution count")
				}
			} else if out.Pending != nil || !strings.Contains(sink.text, "WIRE_OK") || starts.Load() != 1 || prompts.Load() != 1 {
				t.Fatalf("Native feature flow incomplete: %+v %s", out, sink.text)
			}
			if _, err := os.Stat(cfg.callerPath()); !os.IsNotExist(err) {
				t.Fatal("MCP caller credential persisted after turn")
			}
		})
	}
}
