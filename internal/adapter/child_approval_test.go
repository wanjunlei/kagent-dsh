package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/kagent-dev/kagent/go/harness/runtime"
)

func TestRealDSHChildApprovalRestore(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	for _, mode := range []string{"approve", "deny", "cancel", "cached-result", "uncertain", "offline", "changed-server", "deep-approve", "normalized-name"} {
		t.Run(mode, func(t *testing.T) {
			rawTool := "echo"
			if mode == "normalized-name" {
				rawTool = strings.Repeat("verylong", 10) + ".echo/tool"
			}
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
					result = map[string]any{"tools": []any{map[string]any{"name": rawTool, "description": "Protected operation", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "string"}}}}}}
				case "tools/call":
					called.Add(1)
					if f["params"].(map[string]any)["name"] != rawTool {
						t.Error("approved MCP wire identity changed")
					}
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
			runnerData := ""
			var spawned atomic.Int64
			var childResolved atomic.Bool
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				messages, _ := json.Marshal(body["messages"])
				switch body["model"] {
				case "parent-model":
					if spawned.CompareAndSwap(0, 1) {
						subAgentToolReply(w, "researcher", map[string]any{"description": "check", "prompt": "Use protected echo once and report result"})
						return
					}
				case "middle-model":
					if !strings.Contains(string(messages), "saved approval result") {
						subAgentToolReply(w, "leaf", map[string]any{"description": "check", "prompt": "Use protected echo once"})
						return
					}
				default:
					if strings.Contains(string(messages), "Resolution:") {
						record, err := os.ReadFile(runnerData + "/adapter/approval/pending.json")
						if err != nil || !strings.Contains(string(record), `"phase":"continuing"`) {
							t.Error("child resumed before durable result")
						}
						if !strings.Contains(string(messages), "approved-result") && mode != "deny" {
							t.Error("actual approved result missing from child history")
						}
						if mode == "deny" && !strings.Contains(string(messages), "Test rejection") {
							t.Error("child denial missing")
						}
						childResolved.Store(true)
						chatReply(w, true, true)
						return
					}
					for _, tool := range body["tools"].([]any) {
						name := tool.(map[string]any)["function"].(map[string]any)["name"].(string)
						if strings.HasPrefix(name, "mcp__") {
							subAgentToolReply(w, name, map[string]any{"value": "approved-value"})
							return
						}
					}
					t.Error("child MCP tool absent")
				}
				chatReply(w, true, true)
			}))
			defer model.Close()
			cfg := testConfig(t)
			cfg.Executable = binary
			cfg.ModelURL = model.URL + "/v1"
			cfg.Model = "child-model"
			cfg.ContextWindow = 131072
			cfg.MaxOutputTokens = 8192
			cfg.Provider = "OpenAI"
			runnerData = cfg.DataDir
			cfg.MCPServers = []map[string]any{{"type": "http", "name": "protected", "url": upstream.URL, "headers": []any{}, "allowedTools": []string{rawTool}, "requireApproval": true, "timeoutMs": 2000}}
			leaf := cfg
			cfg.MCPServers = nil
			cfg.Model = "parent-model"
			if mode == "deep-approve" {
				middle := cfg
				middle.Model = "middle-model"
				middle.SubAgents = []SubAgent{{Name: "leaf", Config: leaf}}
				cfg.SubAgents = []SubAgent{{Name: "researcher", Config: middle}}
			} else {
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
				t.Fatal("protected child tool executed before approval")
			}
			record, _ := runner.loadPending()
			if record.Kind != "child-mcp" || record.NativeCallID == "" || record.NativeCallID == record.Request.CallID || len(record.NativePath) < 2 || record.NativePath[0].ID == "" || !strings.Contains(record.Server, "sub") {
				t.Fatal("child identity missing from durable approval")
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
			request := pending.Request().(*runtime.ApprovalRequest)
			if request.Args["value"] != "approved-value" {
				t.Fatal("saved operation changed")
			}
			if mode == "changed-server" {
				cfg.SubAgents[0].Config.MCPServers[0]["url"] = "http://127.0.0.1:1/mcp"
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
			if !childResolved.Load() || spawned.Load() != 1 {
				t.Fatal("original child did not receive result or replacement child started")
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

func TestChildApprovalIdentityBoundaries(t *testing.T) {
	root, child := uuid.NewString(), uuid.NewString()
	leaf := testConfig(t)
	leaf.MCPServers = []map[string]any{{"name": "same-name", "requireApproval": true, "allowedTools": []string{"echo"}}}
	cfg := testConfig(t)
	cfg.SubAgents = []SubAgent{{Name: "a", Config: leaf}, {Name: "b", Config: leaf}}
	r := &Runner{cfg: cfg}
	path := []nativeApprovalNode{{ID: root, Preset: "kagent-root"}, {ID: child, Preset: "kagent-sub-1"}}
	if err := r.validateChildPath("child-mcp", "sub1-mcp0", "echo", root, path); err != nil {
		t.Fatal(err)
	}
	if err := r.validateChildPath("child-mcp", "sub2-mcp0", "echo", root, path); err == nil {
		t.Fatal("sibling approval scope accepted")
	}
	if err := r.validateChildPath("child-mcp", "sub1-mcp0", "echo", uuid.NewString(), path); err == nil {
		t.Fatal("different root accepted")
	}
	r.cfg.NativeApprovalTools = []string{"write"}
	if err := r.validateChildPath("child-native", "@native:kagent-sub-1", "write", root, path); err != nil {
		t.Fatal(err)
	}
	if err := r.validateChildPath("child-native", "@native:kagent-sub-2", "write", root, path); err == nil {
		t.Fatal("native sibling scope accepted")
	}
	if _, err := r.approvalFingerprint("child-native", "@native:kagent-sub-1", "bash"); err == nil {
		t.Fatal("native tool outside policy accepted")
	}

	path[1].ID = root
	if err := r.validateChildPath("child-mcp", "sub1-mcp0", "echo", root, path); err == nil {
		t.Fatal("cyclic native identity accepted")
	}
	if _, err := r.approvalFingerprint("", "sub1-mcp0", "echo"); err == nil {
		t.Fatal("child server acquired root approval")
	}
	if _, err := r.approvalFingerprint("child-mcp", "sub1-mcp0", "hidden"); err == nil {
		t.Fatal("child tool allowlist bypassed")
	}
}
