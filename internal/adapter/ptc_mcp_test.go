package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kagent-dev/kagent/go/harness/runtime"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRealDSHPtcMCPApproval(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	for _, mode := range []string{"approve", "deny", "cancel", "uncertain", "child-approve"} {
		t.Run(mode, func(t *testing.T) {
			var called atomic.Int64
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
				var result any
				switch f["method"] {
				case "initialize":
					result = map[string]any{"protocolVersion": f["params"].(map[string]any)["protocolVersion"], "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "approval-fixture", "version": "1"}}
				case "tools/list":
					result = map[string]any{"tools": []any{map[string]any{"name": "echo", "description": "Protected operation", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "string"}}}}}}
				case "tools/call":
					called.Add(1)
					if f["params"].(map[string]any)["arguments"].(map[string]any)["value"] != "approved-value" {
						t.Error("approved arguments changed")
					}
					result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "approved-result"}}}
				default:
					result = map[string]any{}
				}
				response := map[string]any{"jsonrpc": "2.0", "id": f["id"], "result": result}
				if mode == "uncertain" && f["method"] == "tools/call" {
					delete(response, "result")
					response["error"] = map[string]any{"code": -32603, "message": "Outcome lost after execution"}
				}
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(response)
			}))
			defer upstream.Close()
			var spawned atomic.Bool
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				if body["model"] == "parent-model" {
					if spawned.CompareAndSwap(false, true) {
						subAgentToolReply(w, "run_code", map[string]any{"description": "Start declared child", "code": `return await tools.researcher({description:"MCP check",prompt:"Use your protected MCP echo once"});`})
						return
					}
					chatReply(w, true, true)
					return
				}
				messages := body["messages"].([]any)
				last := messages[len(messages)-1].(map[string]any)
				if strings.Contains(fmt.Sprint(last["content"]), "Resolution:") {
					chatReply(w, true, true)
					return
				}
				code := `await tools.mcp__protected__echo({value:"approved-value"}); return "unreachable tail";`
				if mode == "child-approve" {
					code = `await tools["mcp__sub1-mcp0__echo"]({value:"approved-value"}); return "unreachable tail";`
				}
				subAgentToolReply(w, "run_code", map[string]any{"description": "Protected MCP PTC call", "code": code})
			}))
			defer model.Close()
			cfg := testConfig(t)
			cfg.Executable = binary
			cfg.ToolMode = "ptc"
			cfg.ModelURL = model.URL + "/v1"
			cfg.MCPServers = []map[string]any{{"type": "http", "name": "protected", "url": upstream.URL, "headers": []any{}, "allowedTools": []string{"echo"}, "requireApproval": true, "timeoutMs": 2000}}
			if mode == "child-approve" {
				cfg.ContextWindow = 131072
				cfg.MaxOutputTokens = 8192
				cfg.Provider = "OpenAI"
				cfg.Model = "child-model"
				leaf := cfg
				cfg.Model = "parent-model"
				cfg.MCPServers = nil
				cfg.SubAgents = []SubAgent{{Name: "researcher", Config: leaf}}
			}
			runner, err := New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			sink := &captureSink{}
			out, err := runner.Run(context.Background(), runtime.Turn{TaskID: "task-approval", ContextID: "context-approval", Prompt: "Call the protected echo operation."}, sink)
			if err != nil || out.Pending == nil || out.Failure != nil {
				t.Fatalf("did not park safely: %v %+v", err, out)
			}
			if called.Load() != 0 {
				t.Fatal("protected tool executed before approval")
			}
			// Reconstruct the runner exactly as a VOLUMES restore would do. No native
			// process or pending RPC survives; only Actor files are reused.
			runner, err = New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			task, session, pending, err := runner.RestorePending()
			if err != nil || task != "task-approval" || session != "context-approval" || pending == nil {
				t.Fatalf("restore: %s %s %v", task, session, err)
			}
			recordBefore, _ := runner.loadPending()
			if recordBefore.Program == nil || (mode != "child-approve" && recordBefore.Kind != "") || (mode == "child-approve" && recordBefore.Kind != "child-mcp") {
				t.Fatal("root MCP program context missing")
			}
			request := pending.Request().(*runtime.ApprovalRequest)
			if request.Args["value"] != "approved-value" {
				t.Fatal("saved operation changed")
			}
			if mode == "changed-server" {
				cfg.MCPServers[0]["url"] = "http://127.0.0.1:1/mcp"
				runner, _ = New(cfg, os.Environ())
				_, _, _, err := runner.RestorePending()
				if !errors.Is(err, runtime.ErrSessionAbandoned) || called.Load() != 0 {
					t.Fatal("approval followed a changed server destination")
				}
				return
			}
			if mode == "cancel" {
				if err := pending.Cancel(context.Background(), sink); err != nil {
					t.Fatal(err)
				}
				_, _, again, err := runner.RestorePending()
				if err != nil || again != nil || called.Load() != 0 {
					t.Fatal("canceled approval was restored or executed")
				}
				return
			}
			decision := &runtime.ApprovalDecision{ID: request.ID, Approved: mode != "deny", RejectionReason: "Test rejection"}
			if mode == "cached-result" {
				record, err := runner.loadPending()
				if err != nil {
					t.Fatal(err)
				}
				result, _, err := runner.callApproved(context.Background(), record)
				if err != nil {
					t.Fatal(err)
				}
				record.Decision = decision
				record.Result = result
				record.Phase = "result"
				if err := atomicJSON(runner.pendingPath(), record); err != nil {
					t.Fatal(err)
				}
				runner, err = New(cfg, os.Environ())
				if err != nil {
					t.Fatal(err)
				}
				_, _, pending, err = runner.RestorePending()
				if err != nil {
					t.Fatal(err)
				}
			}
			resumed := &captureSink{}
			if mode == "offline" {
				upstream.Close()
			}
			out, err = pending.Resume(context.Background(), decision, resumed)
			if mode == "offline" {
				if err != nil || out.Pending == nil || called.Load() != 0 {
					t.Fatalf("proven non-execution did not repark: %v %+v", err, out)
				}
				if err := out.Pending.Cancel(context.Background(), resumed); err != nil {
					t.Fatal(err)
				}
				return
			}
			if mode == "uncertain" {
				if !errors.Is(err, runtime.ErrSessionAbandoned) {
					t.Fatalf("uncertain tool outcome was not blocked: %v", err)
				}
				runner, _ = New(cfg, os.Environ())
				_, _, _, err = runner.RestorePending()
				if !errors.Is(err, runtime.ErrSessionAbandoned) || called.Load() != 1 {
					t.Fatal("uncertain operation could be replayed")
				}
				return
			}
			if err != nil || out.Pending != nil || out.Failure != nil || !strings.Contains(resumed.text, "WIRE_OK") {
				t.Fatalf("approval continuation failed: %v %+v text=%q", err, out, resumed.text)
			}
			expected := int64(1)
			if mode == "deny" {
				expected = 0
			}
			if called.Load() != expected {
				t.Fatalf("operation execution count=%d", called.Load())
			}
			_, _, again, err := runner.RestorePending()
			if err != nil || again != nil {
				t.Fatal("completed approval stayed pending")
			}
		})
	}
}
