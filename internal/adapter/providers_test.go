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

func TestRealDSHAdditionalProviders(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	for _, mode := range []string{"mistral", "azure-chat", "azure-responses", "foundry", "n-stream", "n-json"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				expected := "/v1/chat/completions"
				if mode == "azure-chat" || mode == "foundry" {
					expected = "/openai/deployments/deployment/chat/completions"
					if r.URL.Query().Get("api-version") != "version-fixture" {
						t.Error("Azure API version missing")
					}
				}
				if mode == "azure-responses" {
					expected = "/openai/v1/responses"
				}
				if r.URL.Path != expected {
					t.Errorf("Wrong route %s, expected %s", r.URL.Path, expected)
				}
				if strings.HasPrefix(mode, "azure") || mode == "foundry" {
					if r.Header.Get("api-key") != "kagent-egress-placeholder" || r.Header.Get("Authorization") != "" {
						t.Error("Azure API key route or conflicting placeholder bearer")
					}
				}
				if mode == "azure-responses" {
					responsesReply(w)
					return
				}
				if strings.HasPrefix(mode, "n-") {
					if body["n"] != float64(2) {
						t.Error("Multiple choice count missing")
					}
					choices := []any{map[string]any{"index": 1, "message": map[string]any{"role": "assistant", "content": "MUST_NOT_APPEAR"}, "finish_reason": "stop"}, map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "WIRE_OK"}, "finish_reason": "stop"}}
					if mode == "n-json" {
						w.Header().Set("Content-Type", "application/json")
						json.NewEncoder(w).Encode(map[string]any{"id": "n-native", "model": "m", "choices": choices, "usage": map[string]any{"prompt_tokens": 15, "completion_tokens": 8}})
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					for _, choice := range choices {
						c := choice.(map[string]any)
						c["delta"] = c["message"]
						delete(c, "message")
						data, _ := json.Marshal(map[string]any{"id": "n-native", "model": "m", "choices": []any{choice}})
						fmt.Fprintf(w, "data: %s\n\n", data)
					}
					fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":15,\"completion_tokens\":8}}\n\ndata: [DONE]\n\n")
					return
				}
				chatReply(w, true, true)
			}))
			defer server.Close()
			model := &configv1.ADKModelConfig{Model: "m"}
			switch mode {
			case "mistral":
				model.Provider = &configv1.ADKModelConfig_Mistral{Mistral: &configv1.ADKMistral{BaseUrl: server.URL + "/v1", Temperature: ptr(0.2)}}
			case "azure-chat", "azure-responses":
				p := &configv1.ADKAzureOpenAI{Endpoint: server.URL, Deployment: "deployment", ApiVersion: "version-fixture"}
				if mode == "azure-responses" {
					p.ApiFormat = "responses"
				}
				model.Provider = &configv1.ADKModelConfig_AzureOpenai{AzureOpenai: p}
			case "foundry":
				model.Provider = &configv1.ADKModelConfig_Foundry{Foundry: &configv1.ADKFoundry{Endpoint: server.URL, Deployment: "deployment", ApiVersion: "version-fixture", ApiFormat: "openai"}}
			default:
				model.Provider = &configv1.ADKModelConfig_Openai{Openai: &configv1.ADKOpenAI{BaseUrl: server.URL + "/v1", N: ptr(int64(2))}}
			}
			compiled := &configv1.ADKConfig{Agent: &configv1.ADKAgentConfig{Model: model}}
			if mode == "n-json" {
				compiled.Agent.Stream = ptr(false)
			}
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
			out, err := runner.Run(context.Background(), runtime.Turn{Prompt: "Respond."}, sink)
			if err != nil || out.Failure != nil || out.Pending != nil || !strings.Contains(sink.text, "WIRE_OK") || strings.Contains(sink.text, "MUST_NOT_APPEAR") || calls.Load() != 1 {
				t.Fatalf("Native provider %s: %v %+v %s calls %d", mode, err, out, sink.text, calls.Load())
			}
		})
	}
}
