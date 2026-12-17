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
	"sync/atomic"
	"testing"
	"time"

	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"github.com/kagent-dev/kagent/go/harness/runtime"
)

// Observe the public native registry, so the fixture never relies on a sleep
// to assume that receipt of tools/list means DSH has committed the update.
func dynamicObserver(t *testing.T, cfg *Config) string {
	t.Helper()
	root, err := filepath.Abs(cfg.runtimeDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err = os.CopyFS(dir, os.DirFS(root)); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(filepath.Join(filepath.Dir(root), "node_modules"), filepath.Join(dir, "node_modules")); err != nil {
		t.Fatal(err)
	}
	cfg.RuntimeDir = dir
	ack := filepath.Join(dir, "native-registry-ready.json")
	ackJSON, _ := json.Marshal(ack)
	observer := `import * as adapter from './kagent.mjs';
import {writeFileSync} from 'node:fs';
export const name='dynamic-mcp-test-observer';export const inject=adapter.inject;
export function apply(ctx){adapter.apply(ctx);const agents=[];
  function check(){for(const agent of agents){const tools=ctx.tools.schemas(agent).filter(t=>t.name.startsWith('mcp__'));
    if(tools.some(t=>t.name.endsWith('__new'))&&!tools.some(t=>t.name.endsWith('__old')||t.name.endsWith('__hidden'))&&
       tools.some(t=>t.name.endsWith('__echo')&&t.description==='after'))writeFileSync(` + string(ackJSON) + `,JSON.stringify(tools.map(t=>t.name)));}}
  ctx.on('agent/created',({agent})=>{agents.push(agent);check();});ctx.on('tools/change',check);
}`
	cfg.PluginPath = filepath.Join(dir, "plugins", "dynamic-observer.mjs")
	if err = os.WriteFile(cfg.PluginPath, []byte(observer), 0600); err != nil {
		t.Fatal(err)
	}
	return ack
}

func TestRealDSHMCPDynamic(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	for _, mode := range []string{"root", "child", "failed-refresh"} {
		t.Run(mode, func(t *testing.T) {
			var generation, refreshCalls, newCalls, parentRequests, targetRequests atomic.Int64
			notifications := make(chan struct{}, 4)
			failedDiscovery := make(chan struct{}, 1)
			ack := ""
			mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, ": ready\n\n")
					w.(http.Flusher).Flush()
					for {
						select {
						case <-notifications:
							fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/tools/list_changed\"}\n\n")
							w.(http.Flusher).Flush()
						case <-r.Context().Done():
							return
						}
					}
				}
				if r.Method == "DELETE" {
					w.WriteHeader(200)
					return
				}
				var f map[string]any
				if err := json.NewDecoder(r.Body).Decode(&f); err != nil {
					http.Error(w, "bad request", 400)
					return
				}
				if f["id"] == nil {
					w.WriteHeader(202)
					return
				}
				var result any
				switch f["method"] {
				case "initialize":
					result = map[string]any{"protocolVersion": f["params"].(map[string]any)["protocolVersion"], "capabilities": map[string]any{"tools": map[string]any{"listChanged": true}}, "serverInfo": map[string]any{"name": "dynamic-native", "version": "1"}}
				case "tools/list":
					if generation.Load() == 2 {
						select {
						case failedDiscovery <- struct{}{}:
						default:
						}
						w.Header().Set("Content-Type", "application/json")
						json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": f["id"], "error": map[string]any{"code": -32603, "message": "Discovery unavailable"}})
						return
					}
					names, description := []string{"refresh", "old", "echo", "hidden"}, "before"
					if generation.Load() > 0 {
						names, description = []string{"refresh", "new", "echo", "hidden"}, "after"
					}
					tools := []any{}
					for _, name := range names {
						tools = append(tools, map[string]any{"name": name, "description": description, "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "string"}}}})
					}
					result = map[string]any{"tools": tools}
				case "tools/call":
					params := f["params"].(map[string]any)
					switch params["name"] {
					case "refresh":
						refreshCalls.Add(1)
						generation.Store(1)
						if mode == "failed-refresh" {
							generation.Store(2)
						}
						notifications <- struct{}{}
						if mode == "failed-refresh" {
							select {
							case <-failedDiscovery:
							case <-time.After(12 * time.Second):
								t.Error("Native did not attempt failed discovery")
							}
							break
						}
						deadline := time.Now().Add(12 * time.Second)
						for {
							if _, err := os.Stat(ack); err == nil {
								break
							}
							if time.Now().After(deadline) {
								t.Error("Native registry did not commit dynamic change")
								break
							}
							time.Sleep(10 * time.Millisecond)
						}
					case "new", "old":
						if params["name"] == "old" && mode != "failed-refresh" {
							t.Error("Removed tool executed")
						}
						newCalls.Add(1)
						if params["arguments"].(map[string]any)["value"] != "changed" {
							t.Error("Dynamic call arguments changed")
						}
					default:
						t.Errorf("Unexpected or disallowed upstream call: %v", params["name"])
					}
					result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "DYNAMIC_RESULT"}}}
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
				tools := map[string]map[string]any{}
				for _, raw := range body["tools"].([]any) {
					f := raw.(map[string]any)["function"].(map[string]any)
					tools[f["name"].(string)] = f
				}
				if mode == "child" && body["model"] == "parent-model" {
					for name := range tools {
						if strings.HasPrefix(name, "mcp__") {
							t.Error("Child dynamic tools leaked into parent")
						}
					}
					if parentRequests.Add(1) == 1 {
						subAgentToolReply(w, "researcher", map[string]any{"description": "dynamic child", "prompt": "Call refresh, then the newly available tool, then report WIRE_OK."})
						return
					}
					chatReply(w, true, true)
					return
				}
				request := targetRequests.Add(1)
				selected := ""
				for name, definition := range tools {
					if strings.HasSuffix(name, "__hidden") {
						t.Error("Hidden tool leaked")
					}
					if request == 1 && strings.HasSuffix(name, "__refresh") {
						selected = name
					}
					if request > 1 && strings.HasSuffix(name, "__old") && mode != "failed-refresh" {
						t.Error("Removed tool remained in model schema")
					}
					if request > 1 && strings.HasSuffix(name, "__echo") && definition["description"] != "after" && mode != "failed-refresh" {
						t.Error("Changed schema was not refreshed")
					}
					if request > 1 && strings.HasSuffix(name, "__new") {
						if mode == "failed-refresh" {
							t.Error("Failed discovery changed native tools")
						}
						selected = name
					}
					if request > 1 && strings.HasSuffix(name, "__old") && mode == "failed-refresh" {
						selected = name
					}
				}
				if request > 2 {
					chatReply(w, true, true)
					return
				}
				if selected == "" {
					t.Error("Dynamic tool missing from native model request")
					chatReply(w, true, true)
					return
				}
				subAgentToolReply(w, selected, map[string]any{"value": "changed"})
			}))
			defer model.Close()
			makeModel := func(name string) *configv1.ADKModelConfig {
				return &configv1.ADKModelConfig{Model: name, Provider: &configv1.ADKModelConfig_Openai{Openai: &configv1.ADKOpenAI{BaseUrl: model.URL + "/v1", MaxCompletionTokens: ptr(int64(256))}}}
			}
			binding := &configv1.ADKHTTPMCPServerConfig{Params: &configv1.ADKHTTPConnectionParams{Url: mcp.URL}, Tools: []string{"refresh", "old", "new", "echo"}}
			root := &configv1.ADKAgentConfig{Model: makeModel("parent-model"), HttpTools: []*configv1.ADKHTTPMCPServerConfig{binding}}
			if mode == "child" {
				root.HttpTools = nil
				root.SubAgents = []*configv1.ADKAgentConfig{{Name: "researcher", Model: makeModel("child-model"), HttpTools: []*configv1.ADKHTTPMCPServerConfig{binding}}}
			}
			cfg, err := Configure(&configv1.ADKConfig{Agent: root}, func(string) string { return "" })
			if err != nil {
				t.Fatal(err)
			}
			local := testConfig(t)
			cfg.DataDir, cfg.PluginPath, cfg.Executable = local.DataDir, local.PluginPath, binary
			ack = dynamicObserver(t, &cfg)
			runner, err := New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			sink := &captureSink{}
			out, err := runner.Run(context.Background(), runtime.Turn{Prompt: "Run the requested dynamic tool verification."}, sink)
			if err != nil || out.Failure != nil || !strings.Contains(sink.text, "WIRE_OK") {
				t.Fatalf("Dynamic native run: %v %+v %s", err, out, sink.text)
			}
			if refreshCalls.Load() != 1 || newCalls.Load() != 1 || targetRequests.Load() != 3 {
				t.Fatalf("Incorrect actual calls: refresh=%d new=%d model=%d", refreshCalls.Load(), newCalls.Load(), targetRequests.Load())
			}
			if _, err = os.Stat(ack); err != nil && mode != "failed-refresh" {
				t.Fatal("No native registry update proof", err)
			}
			if mode == "root" {
				runner, err = New(cfg, os.Environ())
				if err != nil {
					t.Fatal(err)
				}
				restored := &captureSink{}
				out, err = runner.Run(context.Background(), runtime.Turn{Prompt: "Verify latest dynamic tools after process restore.", ContinuationID: sink.id}, restored)
				if err != nil || out.Failure != nil || restored.id != sink.id || !strings.Contains(restored.text, "WIRE_OK") {
					t.Fatalf("Dynamic cold restore: %v %+v", err, out)
				}
				if refreshCalls.Load() != 1 || newCalls.Load() != 1 || targetRequests.Load() != 4 {
					t.Fatal("Restore repeated side effects")
				}
			}
		})
	}
}
