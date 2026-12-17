package adapter

import (
	"context"
	"encoding/json"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"github.com/kagent-dev/kagent/go/harness/runtime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRealDSHMCPInput(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	for _, mode := range []string{"root", "api-invalid", "invalid", "decline", "cancel", "protected", "child", "ptc", "prompt", "resource"} {
		t.Run(mode, func(t *testing.T) {
			var originals, replies, models, parents atomic.Int64
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" {
					w.WriteHeader(405)
					return
				}
				var f map[string]any
				json.NewDecoder(r.Body).Decode(&f)
				if f["id"] == nil {
					w.WriteHeader(202)
					return
				}
				params, _ := f["params"].(map[string]any)
				result := map[string]any{"resultType": "complete", "ttlMs": 0, "cacheScope": "private", "_meta": map[string]any{"io.modelcontextprotocol/serverInfo": map[string]any{"name": "modern-input-native", "version": "1"}}}
				switch f["method"] {
				case "server/discover":
					result["supportedVersions"] = []string{"2026-07-28"}
					result["capabilities"] = map[string]any{"tools": map[string]any{}, "prompts": map[string]any{}, "resources": map[string]any{}}
				case "tools/list":
					result["tools"] = []any{map[string]any{"name": "needs_input", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}, "outputSchema": map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "string"}}, "required": []string{"value"}, "additionalProperties": false}}}
				case "tools/call", "prompts/get", "resources/read":
					input, _ := params["inputResponses"].(map[string]any)
					if input == nil {
						originals.Add(1)
						result["resultType"] = "input_required"
						delete(result, "ttlMs")
						delete(result, "cacheScope")
						result["requestState"] = "EXACT_OPAQUE_STATE"
						result["inputRequests"] = map[string]any{"form-request": map[string]any{"method": "elicitation/create", "params": map[string]any{"mode": "form", "message": "Provide the operation values.", "requestedSchema": map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"color": map[string]any{"type": "string", "enum": []string{"blue", "red"}}, "count": map[string]any{"type": "integer", "minimum": 1, "maximum": 3}}, "required": []string{"color", "count"}}}}}
					} else {
						replies.Add(1)
						if params["requestState"] != "EXACT_OPAQUE_STATE" {
							t.Error("Server requestState changed")
						}
						response := input["form-request"].(map[string]any)
						action := response["action"]
						expected := "accept"
						if mode == "decline" {
							expected = "decline"
						}
						if mode == "cancel" {
							expected = "cancel"
						}
						if action != expected {
							t.Errorf("Human action changed: %v", action)
						}
						if action == "accept" {
							content := response["content"].(map[string]any)
							if content["color"] != "blue" || content["count"] != float64(2) {
								t.Error("Form types/values changed")
							}
						}
						text := "MCP_INPUT_ACTUAL_RESULT"
						if mode == "resource" {
							result["contents"] = []any{map[string]any{"uri": params["uri"], "text": text}}
						} else if mode == "prompt" {
							result["messages"] = []any{map[string]any{"role": "user", "content": map[string]any{"type": "text", "text": text}}}
						} else {
							result["content"] = []any{map[string]any{"type": "text", "text": text}}
							result["structuredContent"] = map[string]any{"value": text}
						}
					}
				default:
					t.Errorf("Unexpected modern method: %v", f["method"])
				}
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": f["id"], "result": result})
			}))
			defer upstream.Close()
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				if mode == "child" && body["model"] == "parent" {
					if parents.Add(1) == 1 {
						subAgentToolReply(w, "researcher", map[string]any{"description": "MCP question", "prompt": "Call your MCP tool."})
					} else {
						chatReply(w, true, true)
					}
					return
				}
				if models.Add(1) == 1 {
					if mode == "resource" {
						subAgentToolReply(w, "read_mcp_resource", map[string]any{"server": "kagent-0", "uri": "test://owned"})
						return
					}
					if mode == "ptc" {
						subAgentToolReply(w, "run_code", map[string]any{"description": "MCP input in program", "code": "await tools.write({file_path:'mcp-input-prefix.txt',content:'PREFIX'}); await tools['mcp__kagent-0__needs_input']({}); await tools.write({file_path:'mcp-input-tail.txt',content:'TAIL'});"})
						return
					}
					suffix := "__needs_input"
					args := map[string]any{}
					if mode == "prompt" {
						suffix = "__kagent_get_prompt"
						args["name"] = "review"
					}
					name := ""
					for _, tool := range body["tools"].([]any) {
						candidate := tool.(map[string]any)["function"].(map[string]any)["name"].(string)
						if strings.HasSuffix(candidate, suffix) {
							name = candidate
						}
					}
					if name == "" {
						t.Error("MCP native entry missing")
					}
					subAgentToolReply(w, name, args)
					return
				}
				raw, _ := json.Marshal(body["messages"])
				if !strings.Contains(string(raw), "MCP_INPUT_ACTUAL_RESULT") {
					t.Error("Actual MCP continuation result absent from original native history")
				}
				chatReply(w, true, true)
			}))
			defer model.Close()
			makeModel := func(name string) *configv1.ADKModelConfig { return pluginModel(name, model.URL+"/v1") }
			binding := &configv1.ADKHTTPMCPServerConfig{Params: &configv1.ADKHTTPConnectionParams{Url: upstream.URL}, Tools: []string{"needs_input"}, RequireApproval: mode == "protected"}
			root := &configv1.ADKAgentConfig{Model: makeModel("parent"), HttpTools: []*configv1.ADKHTTPMCPServerConfig{binding}}
			if mode == "child" {
				root.HttpTools = nil
				root.SubAgents = []*configv1.ADKAgentConfig{{Name: "researcher", Model: makeModel("child"), HttpTools: []*configv1.ADKHTTPMCPServerConfig{binding}}}
			}
			cfg, err := Configure(&configv1.ADKConfig{Agent: root}, func(name string) string {
				switch name {
				case "DSH_MCP_EXTENSIONS":
					return "prompts,elicitation"
				case "DSH_MCP_PROTOCOL":
					return "2026-07-28"
				case "DSH_TOOL_MODE":
					if mode == "ptc" {
						return "ptc"
					}
				}
				return ""
			})
			if err != nil {
				t.Fatal(err)
			}
			local := testConfig(t)
			cfg.DataDir, cfg.PluginPath, cfg.Executable = local.DataDir, local.PluginPath, binary
			if mode == "api-invalid" {
				verifyA2AMCPInputRetry(t, cfg, &models, &originals, &replies)
				return
			}
			runner, err := New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			sink := &captureSink{}
			out, err := runner.Run(context.Background(), runtime.Turn{TaskID: "input-task", ContextID: "input-context", Prompt: "Perform the MCP operation and ask for missing inputs."}, sink)
			if err != nil || out.Failure != nil || out.Pending == nil || models.Load() != 1 {
				t.Fatalf("MCP input did not park: %v %+v models %d", err, out, models.Load())
			}
			if mode == "protected" {
				if originals.Load() != 0 {
					t.Fatal("Protected MCP operation ran before approval")
				}
				request, ok := out.Pending.Request().(*runtime.ApprovalRequest)
				if !ok {
					t.Fatal("Expected tool approval first")
				}
				out, err = out.Pending.Resume(context.Background(), &runtime.ApprovalDecision{ID: request.ID, Approved: true}, sink)
				if err != nil || out.Pending == nil || out.Failure != nil {
					t.Fatalf("Approved operation did not hand over to MCP input: %v %+v", err, out)
				}
			}
			if originals.Load() != 1 || replies.Load() != 0 {
				t.Fatal("MCP continuation not waiting for real human input")
			}
			runner, err = New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			task, contextID, pending, err := runner.RestorePending()
			if err != nil || pending == nil || task != "input-task" || contextID != "input-context" {
				t.Fatalf("MCP input cold restore: %v", err)
			}
			if mode == "cancel" {
				if err = pending.Cancel(context.Background(), sink); err != nil || replies.Load() != 1 {
					t.Fatalf("MCP input cancellation failed: %v", err)
				}
				return
			}
			request, ok := pending.Request().(*runtime.AskUserRequest)
			if !ok || len(request.Questions) != 2 {
				t.Fatal("MCP form was not mapped to the platform question request")
			}
			answers := [][]string{{"blue"}, {"2"}}
			if mode == "invalid" {
				rejected, rejectErr := pending.Resume(context.Background(), &runtime.AskUserResponse{ID: request.ID, Answers: [][]string{{"blue"}, {"0"}}}, sink)
				if rejectErr != nil || rejected.Pending == nil || rejected.Failure != nil || replies.Load() != 0 || models.Load() != 1 {
					t.Fatal("Invalid form sent upstream")
				}
				_, _, pending, err = runner.RestorePending()
				if err != nil || pending == nil {
					t.Fatal("Validation error consumed the pending question")
				}
			}
			if mode == "decline" {
				answers[0] = []string{}
			}
			resumed := &captureSink{}
			out, err = pending.Resume(context.Background(), &runtime.AskUserResponse{ID: request.ID, Answers: answers}, resumed)
			if err != nil || out.Pending != nil || out.Failure != nil || resumed.id != sink.id || !strings.Contains(resumed.text, "WIRE_OK") {
				t.Fatalf("MCP continuation: %v %+v %s", err, out, resumed.text)
			}
			if originals.Load() != 1 || replies.Load() != 1 {
				t.Fatal("Original MCP operation was replayed instead of explicitly continued")
			}
			if mode == "ptc" {
				if b, e := os.ReadFile(filepath.Join(cfg.DataDir, "workspace/mcp-input-prefix.txt")); e != nil || string(b) != "PREFIX" {
					t.Fatal("Prefix lost")
				}
				if _, e := os.Stat(filepath.Join(cfg.DataDir, "workspace/mcp-input-tail.txt")); !os.IsNotExist(e) {
					t.Fatal("PTC tail ran")
				}
			}
		})
	}
}
