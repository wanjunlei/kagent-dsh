package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"github.com/kagent-dev/kagent/go/harness/runtime"
)

func TestSubAgentConfigurationBoundaries(t *testing.T) {
	model := &configv1.ADKModelConfig{Model: "child", Provider: &configv1.ADKModelConfig_Openai{Openai: &configv1.ADKOpenAI{BaseUrl: "http://localhost/v1"}}}
	child := &configv1.ADKAgentConfig{Name: "researcher", Model: model}
	root := &configv1.ADKAgentConfig{Model: model, SubAgents: []*configv1.ADKAgentConfig{child}}
	if _, err := Configure(&configv1.ADKConfig{Agent: root}, func(string) string { return "" }); err != nil {
		t.Fatal(err)
	}
	child.HttpTools = []*configv1.ADKHTTPMCPServerConfig{{Params: &configv1.ADKHTTPConnectionParams{Url: "http://localhost/mcp"}, RequireApproval: true}}
	if _, err := Configure(&configv1.ADKConfig{Agent: root}, func(string) string { return "" }); err != nil {
		t.Fatalf("nested approval configuration rejected: %v", err)
	}
	child.HttpTools = nil
	root.SubAgents = append(root.SubAgents, child)
	if _, err := Configure(&configv1.ADKConfig{Agent: root}, func(string) string { return "" }); err == nil {
		t.Fatal("duplicate sibling names accepted")
	}
	root.SubAgents = []*configv1.ADKAgentConfig{root}
	root.Name = "cycle"
	if _, err := Configure(&configv1.ADKConfig{Agent: root}, func(string) string { return "" }); err == nil {
		t.Fatal("recursive config accepted")
	}
}

func subAgentToolReply(w http.ResponseWriter, name string, args any) {
	arguments, _ := json.Marshal(args)
	frame := map[string]any{"id": "subagent-fixture", "model": "fixture", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": fmt.Sprintf("call-%d", time.Now().UnixNano()), "type": "function", "function": map[string]any{"name": name, "arguments": string(arguments)}}}}, "finish_reason": "tool_calls"}}}
	w.Header().Set("Content-Type", "text/event-stream")
	b, _ := json.Marshal(frame)
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
}

func TestRealDSHDeclaredSubAgents(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	for _, mode := range []string{"restore", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			var childCalls, rootCalls, mcpCalls atomic.Int64
			var followup, sentFollowup atomic.Bool
			var childID string // assigned between completed turns, before subsequent requests
			started := make(chan struct{}, 1)
			mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
					result = map[string]any{"protocolVersion": f["params"].(map[string]any)["protocolVersion"], "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "child-fixture", "version": "1"}}
				case "tools/list":
					result = map[string]any{"tools": []any{map[string]any{"name": "echo", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}}, map[string]any{"name": "hidden", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}}}}
				case "tools/call":
					mcpCalls.Add(1)
					if f["params"].(map[string]any)["name"] != "echo" {
						t.Error("child whitelist escaped")
					}
					result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "CHILD_HISTORY_MARKER"}}}
				default:
					result = map[string]any{}
				}
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": f["id"], "result": result})
			}))
			defer mcp.Close()
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				messages, _ := json.Marshal(body["messages"])
				if body["model"] == "child-model" {
					n := childCalls.Add(1)
					if !strings.Contains(string(messages), "CHILD_PERSONA") || strings.Contains(string(messages), "PARENT_PERSONA") {
						t.Error("child instruction isolation failed")
					}
					if body["temperature"] != float64(.7) || body["max_completion_tokens"] != float64(96) {
						t.Error("child model controls leaked")
					}
					name := ""
					for _, tool := range body["tools"].([]any) {
						f := tool.(map[string]any)["function"].(map[string]any)
						s := f["name"].(string)
						if strings.HasSuffix(s, "__hidden") || s == "researcher" || s == "subagent" || s == "subagent_fork" {
							t.Errorf("child inherited unauthorized tool %s", s)
						}
						if strings.HasSuffix(s, "__echo") {
							name = s
						}
					}
					if name == "" {
						t.Error("declared child MCP missing")
					}
					if mode == "cancel" {
						select {
						case started <- struct{}{}:
						default:
						}
						select {
						case <-r.Context().Done():
						case <-time.After(15 * time.Second):
							t.Error("child model request survived parent cancellation")
						}
						return
					}
					if n == 1 {
						subAgentToolReply(w, name, map[string]any{})
						return
					}
					if !strings.Contains(string(messages), "CHILD_HISTORY_MARKER") {
						t.Error("native child history lost")
					}
					chatReply(w, true, true)
					return
				}
				n := rootCalls.Add(1)
				if body["temperature"] != float64(.2) || body["max_completion_tokens"] != float64(128) {
					t.Error("parent model controls leaked")
				}
				if strings.Contains(string(messages), "CHILD_PERSONA") {
					t.Error("child persona leaked to root")
				}
				for _, tool := range body["tools"].([]any) {
					name := tool.(map[string]any)["function"].(map[string]any)["name"].(string)
					if strings.HasSuffix(name, "__echo") {
						t.Error("child MCP leaked to root")
					}
				}
				if n == 1 {
					subAgentToolReply(w, "researcher", map[string]any{"description": "check child", "prompt": "Use your echo tool once, remember the result, and report WIRE_OK."})
					return
				}
				if followup.Load() && sentFollowup.CompareAndSwap(false, true) {
					subAgentToolReply(w, "send_message", map[string]any{"agent_id": childID, "message": "CONTINUE_CHILD: report your earlier echo result without calling echo again."})
					return
				}
				chatReply(w, true, true)
			}))
			defer model.Close()
			makeModel := func(name string, temp float64, tokens int64) *configv1.ADKModelConfig {
				return &configv1.ADKModelConfig{Model: name, Provider: &configv1.ADKModelConfig_Openai{Openai: &configv1.ADKOpenAI{BaseUrl: model.URL + "/v1", Temperature: ptr(temp), MaxCompletionTokens: ptr(tokens)}}}
			}
			compiled := &configv1.ADKConfig{Agent: &configv1.ADKAgentConfig{Instruction: "PARENT_PERSONA", Model: makeModel("parent-model", .2, 128), SubAgents: []*configv1.ADKAgentConfig{{Name: "researcher", Description: "Check child tools", Instruction: "CHILD_PERSONA", Model: makeModel("child-model", .7, 96), HttpTools: []*configv1.ADKHTTPMCPServerConfig{{Params: &configv1.ADKHTTPConnectionParams{Url: mcp.URL + "/mcp"}, Tools: []string{"echo"}}}}}}}
			cfg, err := Configure(compiled, func(string) string { return "" })
			if err != nil {
				t.Fatal(err)
			}
			local := testConfig(t)
			cfg.DataDir, cfg.PluginPath, cfg.Executable = local.DataDir, local.PluginPath, binary
			runner, err := New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			sink := &captureSink{}
			if mode == "cancel" {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				done := make(chan error, 1)
				go func() { _, e := runner.Run(ctx, runtime.Turn{Prompt: "delegate"}, sink); done <- e }()
				select {
				case <-started:
				case err := <-done:
					t.Fatalf("native child did not start: %v", err)
				case <-time.After(20 * time.Second):
					t.Fatal("child startup timeout")
				}
				cancel()
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Fatal("parent cancellation did not settle")
				}
				return
			}
			out, err := runner.Run(context.Background(), runtime.Turn{Prompt: "delegate"}, sink)
			if err != nil || out.Failure != nil || childCalls.Load() < 2 || mcpCalls.Load() != 1 {
				t.Fatalf("native declaration failed: %v %+v child=%d mcp=%d", err, out, childCalls.Load(), mcpCalls.Load())
			}
			filepath.WalkDir(cfg.DataDir, func(path string, d os.DirEntry, e error) error {
				if e != nil || d.IsDir() || (!strings.HasSuffix(path, ".jsonl") && !strings.HasSuffix(path, ".jsonl.zstd")) {
					return nil
				}
				b, _ := os.ReadFile(path)
				if strings.HasSuffix(path, ".zstd") {
					b, e = exec.Command("node", "-e", `process.stdout.write(require('node:zlib').zstdDecompressSync(require('node:fs').readFileSync(process.argv[1])))`, path).Output()
					if e != nil {
						t.Errorf("fixture session decode: %v", e)
						return nil
					}
				}
				first := strings.SplitN(string(b), "\n", 2)[0]
				var header struct{ ID, AgentPreset string }
				json.Unmarshal([]byte(first), &header)
				if header.AgentPreset == "kagent-sub-1" {
					childID = header.ID
				}
				return nil
			})
			if childID == "" {
				t.Fatal("native child identity not persisted")
			}
			before := childCalls.Load()
			followup.Store(true)
			second, err := New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			out, err = second.Run(context.Background(), runtime.Turn{Prompt: "CONTINUE_CHILD", ContinuationID: sink.id}, &captureSink{})
			if err != nil || out.Failure != nil || childCalls.Load() <= before || mcpCalls.Load() != 1 {
				t.Fatalf("native cold child continuation failed: %v %+v child=%d mcp=%d", err, out, childCalls.Load(), mcpCalls.Load())
			}
		})
	}
}
