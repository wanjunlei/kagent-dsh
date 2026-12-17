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

	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"github.com/kagent-dev/kagent/go/harness/runtime"
)

func TestContextBounds(t *testing.T) {
	for _, settings := range []*configv1.ADKCompressionConfig{{CompactionInterval: ptr(int64(-1))}, {CompactionInterval: ptr(int64(1)), OverlapSize: ptr(int64(1))}, {TokenThreshold: ptr(int64(1))}, {EventRetentionSize: ptr(int64(3))}} {
		_, err := Configure(&configv1.ADKConfig{Agent: &configv1.ADKAgentConfig{ContextConfig: &configv1.ADKContextConfig{Compaction: settings}}}, func(string) string { return "" })
		if err == nil {
			t.Fatal("Invalid context settings accepted")
		}
	}
}

func TestContextHarnessEnvironment(t *testing.T) {
	model := &configv1.ADKModelConfig{Model: "code", Provider: &configv1.ADKModelConfig_Openai{Openai: &configv1.ADKOpenAI{BaseUrl: "https://model.example.test/v1"}}}
	for _, tc := range []struct {
		name, raw string
		wantErr   bool
	}{
		{"default", `{}`, false},
		{"interval", `{"compactionInterval":8,"overlapSize":2}`, false},
		{"tokens", `{"tokenThreshold":96000,"eventRetentionSize":12}`, false},
		{"disabled", `{"enabled":false}`, false},
		{"unknown-model", `{"summarizerModel":{"model":"other"}}`, true},
		{"null", `null`, true},
		{"trailing", `{} {}`, true},
		{"no-trigger", `{"compactionInterval":0}`, true},
		{"overlap", `{"compactionInterval":2,"overlapSize":2}`, true},
		{"incomplete-tokens", `{"tokenThreshold":100}`, true},
		{"disabled-settings", `{"enabled":false,"compactionInterval":8}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Configure(&configv1.ADKConfig{Agent: &configv1.ADKAgentConfig{Model: model}}, func(key string) string {
				if key == "DSH_CONTEXT_COMPACTION" {
					return tc.raw
				}
				return ""
			})
			if (err != nil) != tc.wantErr {
				t.Fatalf("compaction configuration: %v", err)
			}
			if err != nil {
				return
			}
			if cfg.Memory != nil || cfg.Summary != nil || cfg.Model != "code" || cfg.ModelURL != "https://model.example.test/v1" {
				t.Fatal("BYO compaction changed the model or enabled vector memory")
			}
			if tc.name == "disabled" {
				if cfg.Context != nil {
					t.Fatal("Disabled compaction remained active")
				}
			} else if cfg.Context == nil {
				t.Fatal("Harness compaction was ignored")
			}
		})
	}
	_, err := Configure(&configv1.ADKConfig{Agent: &configv1.ADKAgentConfig{Model: model, ContextConfig: &configv1.ADKContextConfig{Compaction: &configv1.ADKCompressionConfig{CompactionInterval: ptr(int64(8))}}}}, func(key string) string {
		if key == "DSH_CONTEXT_COMPACTION" {
			return `{}`
		}
		return ""
	})
	if err == nil {
		t.Fatal("Conflicting compiled and Harness compaction settings accepted")
	}
}

func TestRealDSHContextConfiguration(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	for _, mode := range []string{"interval", "tokens", "summary-model", "summary-failure", "byo-env", "byo-env-failure"} {
		t.Run(mode, func(t *testing.T) {
			var summaries, regular atomic.Int64
			var permitSummary atomic.Bool
			permitSummary.Store(!strings.HasSuffix(mode, "failure"))
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				messages := body["messages"].([]any)
				last := messages[len(messages)-1].(map[string]any)
				rawLast, _ := json.Marshal(last["content"])
				if strings.Contains(string(rawLast), "NATIVE_CONTEXT_SUMMARY {{literal}}") {
					summaries.Add(1)
					if mode == "summary-model" && body["model"] != "summary-special" {
						t.Error("Dedicated summarizer route was ignored")
					}
					text := "CTX_ACTUAL_CHECKPOINT"
					if !permitSummary.Load() {
						text = ""
					}
					frame := map[string]any{"id": "summary-response", "model": body["model"], "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": text}, "finish_reason": "stop"}}, "usage": map[string]any{"prompt_tokens": 20, "completion_tokens": 5}}
					data, _ := json.Marshal(frame)
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
					return
				}
				n := regular.Add(1)
				raw, _ := json.Marshal(messages)
				if n > 1 && permitSummary.Load() && !strings.Contains(string(raw), "CTX_ACTUAL_CHECKPOINT") {
					t.Error("Native checkpoint absent from later model input")
				}
				if n > 1 && !permitSummary.Load() && !strings.Contains(string(raw), "UNCOMPACTED_SOURCE") {
					t.Error("Failed summary lost the original native context")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				frame := map[string]any{"id": "context-regular", "model": body["model"], "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": "WIRE_OK"}, "finish_reason": "stop"}}, "usage": map[string]any{"prompt_tokens": 8000, "completion_tokens": 5}}
				data, _ := json.Marshal(frame)
				fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
			}))
			defer model.Close()
			baseModel := &configv1.ADKModelConfig{Model: "normal", Provider: &configv1.ADKModelConfig_Openai{Openai: &configv1.ADKOpenAI{BaseUrl: model.URL + "/v1"}}}
			settings := &configv1.ADKCompressionConfig{CompactionInterval: ptr(int64(1)), PromptTemplate: "NATIVE_CONTEXT_SUMMARY {{literal}}"}
			if mode == "tokens" {
				settings.CompactionInterval = nil
				settings.TokenThreshold = ptr(int64(10))
				settings.EventRetentionSize = ptr(int64(2))
			}
			if mode == "summary-model" {
				settings.SummarizerModel = &configv1.ADKModelConfig{Model: "summary-special", Provider: &configv1.ADKModelConfig_Openai{Openai: &configv1.ADKOpenAI{BaseUrl: model.URL + "/v1", MaxCompletionTokens: ptr(int64(256))}}}
			}
			agentConfig := &configv1.ADKAgentConfig{Model: baseModel, ContextConfig: &configv1.ADKContextConfig{Compaction: settings}}
			if strings.HasPrefix(mode, "byo-env") {
				agentConfig.ContextConfig = nil
			}
			cfg, err := Configure(&configv1.ADKConfig{Agent: agentConfig}, func(key string) string {
				if strings.HasPrefix(mode, "byo-env") && key == "DSH_CONTEXT_COMPACTION" {
					return `{"compactionInterval":1,"promptTemplate":"NATIVE_CONTEXT_SUMMARY {{literal}}"}`
				}
				return ""
			})
			if err != nil {
				t.Fatal(err)
			}
			local := testConfig(t)
			cfg.DataDir, cfg.PluginPath, cfg.Executable = local.DataDir, local.PluginPath, binary
			runner, err := New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			first := &captureSink{}
			out, err := runner.Run(context.Background(), runtime.Turn{Prompt: "UNCOMPACTED_SOURCE " + strings.Repeat("context-value ", 1200)}, first)
			if err != nil || out.Failure != nil {
				t.Fatalf("Initial context: %v %+v", err, out)
			}
			runner, err = New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			second := &captureSink{}
			out, err = runner.Run(context.Background(), runtime.Turn{Prompt: "Continue after process restore.", ContinuationID: first.id}, second)
			if err != nil || out.Failure != nil || second.id != first.id || !strings.Contains(second.text, "WIRE_OK") {
				t.Fatalf("Context restore: %v %+v %s", err, out, second.text)
			}
			if summaries.Load() != 1 {
				t.Fatalf("Expected one real summarization, got %d", summaries.Load())
			}
			if strings.HasSuffix(mode, "failure") {
				permitSummary.Store(true)
				runner, err = New(cfg, os.Environ())
				if err != nil {
					t.Fatal(err)
				}
				third := &captureSink{}
				out, err = runner.Run(context.Background(), runtime.Turn{Prompt: "Retry useful compaction.", ContinuationID: first.id}, third)
				if err != nil || out.Failure != nil || !strings.Contains(third.text, "WIRE_OK") || summaries.Load() != 2 {
					t.Fatalf("Summary recovery: %v %+v", err, out)
				}
			}
		})
	}
}
