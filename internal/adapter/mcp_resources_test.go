package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"github.com/kagent-dev/kagent/go/harness/runtime"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRealDSHMCPResources(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	for _, mode := range []string{"root", "child"} {
		t.Run(mode, func(t *testing.T) {
			var generation, requests, parentRequests, lists, templates, reads atomic.Int64
			notices := make(chan struct{}, 4)
			mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, ": ready\n\n")
					w.(http.Flusher).Flush()
					for {
						select {
						case <-notices:
							fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/resources/list_changed\"}\n\n")
							w.(http.Flusher).Flush()
						case <-r.Context().Done():
							return
						}
					}
				}
				if r.Method == "DELETE" {
					return
				}
				var f map[string]any
				json.NewDecoder(r.Body).Decode(&f)
				if f["id"] == nil {
					w.WriteHeader(202)
					return
				}
				value := "before"
				if generation.Load() > 0 {
					value = "after"
				}
				var result any
				switch f["method"] {
				case "initialize":
					result = map[string]any{"protocolVersion": f["params"].(map[string]any)["protocolVersion"], "capabilities": map[string]any{"tools": map[string]any{}, "resources": map[string]any{"listChanged": true}}, "serverInfo": map[string]any{"name": "resource-native", "version": "1"}}
				case "tools/list":
					result = map[string]any{"tools": []any{map[string]any{"name": "refresh", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}}}}
				case "tools/call":
					generation.Store(1)
					notices <- struct{}{}
					result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "changed"}}}
				case "resources/list":
					lists.Add(1)
					result = map[string]any{"ttlMs": 600000, "resources": []any{map[string]any{"uri": "test://" + value, "name": value}}}
				case "resources/templates/list":
					templates.Add(1)
					result = map[string]any{"ttlMs": 600000, "resourceTemplates": []any{map[string]any{"uriTemplate": "test://" + value + "/{id}", "name": value}}}
				case "resources/read":
					reads.Add(1)
					result = map[string]any{"contents": []any{map[string]any{"uri": "test://after", "text": "RESOURCE_CONTENT_AFTER"}}}
				default:
					t.Errorf("Unexpected resource method: %v", f["method"])
					result = map[string]any{}
				}
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": f["id"], "result": result})
			}))
			defer mcp.Close()
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				if mode == "child" && body["model"] == "parent" {
					if parentRequests.Add(1) == 1 {
						subAgentToolReply(w, "researcher", map[string]any{"description": "resources", "prompt": "Verify resources."})
					} else {
						chatReply(w, true, true)
					}
					return
				}
				step := requests.Add(1)
				defs := map[string]bool{}
				refresh, server := "", ""
				for _, raw := range body["tools"].([]any) {
					name := raw.(map[string]any)["function"].(map[string]any)["name"].(string)
					defs[name] = true
					if strings.HasSuffix(name, "__refresh") {
						refresh = name
						server = strings.TrimSuffix(strings.TrimPrefix(name, "mcp__"), "__refresh")
					}
				}
				for _, name := range []string{"list_mcp_resources", "list_mcp_resource_templates", "read_mcp_resource"} {
					if !defs[name] {
						t.Errorf("Native resource tool unavailable: %s", name)
					}
				}
				messages, _ := json.Marshal(body["messages"])
				raw := string(messages)
				switch step {
				case 1:
					subAgentToolReply(w, "list_mcp_resources", map[string]any{"server": server})
				case 2:
					if !strings.Contains(raw, "test://before") {
						t.Error("Initial native list missing")
					}
					subAgentToolReply(w, "list_mcp_resource_templates", map[string]any{"server": server})
				case 3:
					subAgentToolReply(w, refresh, map[string]any{})
				default:
					if step > 20 {
						t.Error("Resource notification did not invalidate native cache")
						chatReply(w, true, true)
						return
					}
					if !strings.Contains(raw, "test://after") {
						subAgentToolReply(w, "list_mcp_resources", map[string]any{"server": server})
						return
					}
					if templates.Load() < 2 {
						subAgentToolReply(w, "list_mcp_resource_templates", map[string]any{"server": server})
						return
					}
					if !strings.Contains(raw, "test://after/{id}") {
						t.Error("Template cache not invalidated")
					}
					if reads.Load() == 0 {
						subAgentToolReply(w, "read_mcp_resource", map[string]any{"server": server, "uri": "test://after"})
						return
					}
					if !strings.Contains(raw, "RESOURCE_CONTENT_AFTER") {
						t.Error("Real native resource result missing")
					}
					chatReply(w, true, true)
				}
			}))
			defer model.Close()
			makeModel := func(name string) *configv1.ADKModelConfig {
				return &configv1.ADKModelConfig{Model: name, Provider: &configv1.ADKModelConfig_Openai{Openai: &configv1.ADKOpenAI{BaseUrl: model.URL + "/v1"}}}
			}
			binding := &configv1.ADKHTTPMCPServerConfig{Params: &configv1.ADKHTTPConnectionParams{Url: mcp.URL}, Tools: []string{"refresh"}}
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
			sink := &captureSink{}
			out, err := runner.Run(context.Background(), runtime.Turn{Prompt: "Verify native resources."}, sink)
			if err != nil || out.Failure != nil || !strings.Contains(sink.text, "WIRE_OK") {
				t.Fatalf("Resources: %v %+v %s", err, out, sink.text)
			}
			if generation.Load() != 1 || lists.Load() < 2 || templates.Load() != 2 || reads.Load() != 1 {
				t.Fatalf("Actual calls: generation=%d lists=%d templates=%d reads=%d", generation.Load(), lists.Load(), templates.Load(), reads.Load())
			}
		})
	}
}
