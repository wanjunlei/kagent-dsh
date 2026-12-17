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

	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"github.com/kagent-dev/kagent/go/harness/runtime"
)

func nonstreamMessage(api string, tool, missingUsage bool) map[string]any {
	var value map[string]any
	if api == "responses" {
		output := []any{map[string]any{"type": "reasoning", "id": "rs-proof", "summary": []any{map[string]any{"type": "summary_text", "text": "PRIVATE_REASONING"}}, "encrypted_content": "OPAQUE_RESPONSE_SIGNATURE"}}
		if tool {
			output = append(output, map[string]any{"type": "function_call", "id": "fc-proof", "call_id": "call-proof", "name": "write", "arguments": `{"file_path":"protocol-proof.txt","content":"NONSTREAM_TOOL_PROOF"}`, "status": "completed"})
		} else {
			output = append(output, map[string]any{"type": "message", "id": "msg-proof", "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": "WIRE_OK", "annotations": []any{}}}})
		}
		value = map[string]any{"id": "resp-proof", "object": "response", "model": "wire-test", "status": "completed", "output": output}
		if !missingUsage {
			value["usage"] = map[string]any{"input_tokens": 13, "output_tokens": 7, "total_tokens": 20, "input_tokens_details": map[string]any{"cached_tokens": 4}}
		}
	} else {
		content := []any{map[string]any{"type": "thinking", "thinking": "PRIVATE_REASONING", "signature": "OPAQUE_ANTHROPIC_SIGNATURE"}, map[string]any{"type": "redacted_thinking", "data": "OPAQUE_REDACTED"}}
		stop := "end_turn"
		if tool {
			content = append(content, map[string]any{"type": "tool_use", "id": "call-proof", "name": "write", "input": map[string]any{"file_path": "protocol-proof.txt", "content": "NONSTREAM_TOOL_PROOF"}})
			stop = "tool_use"
		} else {
			content = append(content, map[string]any{"type": "text", "text": "WIRE_OK"})
		}
		value = map[string]any{"id": "msg-proof", "type": "message", "role": "assistant", "model": "wire-test", "stop_reason": stop, "stop_sequence": nil, "content": content}
		if !missingUsage {
			value["usage"] = map[string]any{"input_tokens": 7, "output_tokens": 7, "cache_read_input_tokens": 4, "cache_creation_input_tokens": 2}
		}
	}
	return value
}
func nonstreamConfig(t *testing.T, api, endpoint, binary string) Config {
	t.Helper()
	model := &configv1.ADKModelConfig{Model: "wire-test", Provider: &configv1.ADKModelConfig_Openai{Openai: &configv1.ADKOpenAI{BaseUrl: endpoint + "/v1", ApiFormat: "responses"}}}
	if api == "anthropic" {
		model.Provider = &configv1.ADKModelConfig_Anthropic{Anthropic: &configv1.ADKAnthropic{BaseUrl: endpoint, MaxTokens: ptr(int64(256))}}
	}
	cfg, err := Configure(&configv1.ADKConfig{Agent: &configv1.ADKAgentConfig{Model: model, Stream: ptr(false)}}, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	local := testConfig(t)
	cfg.DataDir = local.DataDir
	cfg.PluginPath = local.PluginPath
	cfg.Executable = binary
	return cfg
}
func TestRealDSHNonstreamToolAndRestore(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	for _, api := range []string{"responses", "anthropic"} {
		t.Run(api, func(t *testing.T) {
			var requests atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				n := requests.Add(1)
				if body["stream"] != false {
					t.Error("upstream request did not disable streaming")
				}
				raw, _ := json.Marshal(body)
				if n > 1 {
					marker := "function_call_output"
					if api == "anthropic" {
						marker = "tool_result"
					}
					if !strings.Contains(string(raw), marker) {
						t.Error("native tool result envelope was lost")
					}
					if !strings.Contains(string(raw), "NONSTREAM_TOOL_PROOF") {
						t.Error("real native tool result is missing")
					}
					signature := "OPAQUE_RESPONSE_SIGNATURE"
					if api == "anthropic" {
						signature = "OPAQUE_ANTHROPIC_SIGNATURE"
					}
					if !strings.Contains(string(raw), signature) {
						t.Error("provider reasoning signature lost in native history")
					}
				}
				json.NewEncoder(w).Encode(nonstreamMessage(api, n == 1, false))
			}))
			defer server.Close()
			cfg := nonstreamConfig(t, api, server.URL, binary)
			runner, err := New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			first := &captureSink{}
			out, err := runner.Run(context.Background(), runtime.Turn{Prompt: "Write the verification file then say WIRE_OK."}, first)
			if err != nil || out.Failure != nil || first.text != "WIRE_OK" || first.calls != 1 || first.results != 1 {
				t.Fatalf("non-stream tool roundtrip: %v %+v %+v", err, out, first)
			}
			data, _ := os.ReadFile(filepath.Join(cfg.DataDir, "workspace/protocol-proof.txt"))
			if string(data) != "NONSTREAM_TOOL_PROOF" {
				t.Fatal("native tool was not actually executed")
			}
			runner, err = New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			second := &captureSink{}
			out, err = runner.Run(context.Background(), runtime.Turn{ContinuationID: first.id, Prompt: "Use the previous result and say WIRE_OK."}, second)
			if err != nil || out.Failure != nil || second.text != "WIRE_OK" || second.id != first.id || requests.Load() != 3 {
				t.Fatalf("cold non-stream continuation: %v %+v calls=%d", err, out, requests.Load())
			}
			for _, sink := range []*captureSink{first, second} {
				for _, usage := range sink.models {
					if usage.InputTokens != 13 || usage.OutputTokens != 7 || usage.UsagePartial {
						t.Fatalf("incorrect non-stream accounting: %+v", usage)
					}
				}
			}
			if strings.Contains(first.text, "PRIVATE_REASONING") {
				t.Fatal("private thinking leaked as assistant text")
			}
		})
	}
}
func TestRealDSHNonstreamBoundaries(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	for _, api := range []string{"responses", "anthropic"} {
		for _, mode := range []string{"missing-usage", "unknown-block", "malformed", "failed", "truncated-tool"} {
			t.Run(api+"/"+mode, func(t *testing.T) {
				var requests atomic.Int64
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					var body map[string]any
					json.NewDecoder(r.Body).Decode(&body)
					if body["stream"] != false {
						t.Error("request unexpectedly streamed")
					}
					if mode == "malformed" {
						fmt.Fprint(w, `{"broken":`)
						return
					}
					value := nonstreamMessage(api, mode == "truncated-tool", mode == "missing-usage")
					if mode == "failed" {
						if api == "responses" {
							value["status"] = "failed"
							value["error"] = map[string]any{"code": "controlled", "message": "Fixture refused the request"}
						} else {
							value["stop_reason"] = "refusal"
						}
					}
					if mode == "unknown-block" {
						if api == "responses" {
							value["output"] = []any{map[string]any{"type": "unadapted_block", "id": "bad"}}
						} else {
							value["content"] = []any{map[string]any{"type": "unadapted_block"}}
						}
					}
					if mode == "truncated-tool" {
						if api == "responses" {
							value["status"] = "incomplete"
							value["incomplete_details"] = map[string]any{"reason": "max_output_tokens"}
						} else {
							value["stop_reason"] = "max_tokens"
						}
					}
					json.NewEncoder(w).Encode(value)
				}))
				defer server.Close()
				cfg := nonstreamConfig(t, api, server.URL, binary)
				runner, err := New(cfg, os.Environ())
				if err != nil {
					t.Fatal(err)
				}
				sink := &captureSink{}
				out, err := runner.Run(context.Background(), runtime.Turn{Prompt: "Run this controlled protocol check."}, sink)
				if mode == "missing-usage" {
					if err != nil || out.Failure != nil || sink.text != "WIRE_OK" || len(sink.models) != 1 || !sink.models[0].UsagePartial {
						t.Fatalf("missing usage handling: %v %+v %+v", err, out, sink.models)
					}
				} else if mode != "truncated-tool" && err == nil && out.Failure == nil {
					t.Fatalf("invalid non-stream result was accepted: %s", mode)
				}
				if _, e := os.Stat(filepath.Join(cfg.DataDir, "workspace/protocol-proof.txt")); !os.IsNotExist(e) {
					t.Fatal("failed/truncated output executed a tool")
				}
				if requests.Load() != 1 {
					t.Fatalf("failed/truncated response caused a retry: %d", requests.Load())
				}
			})
		}
	}
}
