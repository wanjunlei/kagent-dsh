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
	"time"

	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"github.com/kagent-dev/kagent/go/harness/runtime"
	"google.golang.org/protobuf/types/known/durationpb"
)

func ptr[T any](value T) *T { return &value }

func chatReply(w http.ResponseWriter, stream, usage bool) {
	u := map[string]any{"prompt_tokens": 13, "completion_tokens": 7, "total_tokens": 20, "prompt_tokens_details": map[string]any{"cached_tokens": 4}}
	if !stream {
		json.NewEncoder(w).Encode(map[string]any{"id": "chat-test", "model": "wire-test", "object": "chat.completion", "choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "WIRE_OK"}, "finish_reason": "stop"}}, "usage": u})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprint(w, `data: {"id":"chat-test","model":"wire-test","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"WIRE_OK"},"finish_reason":null}]}`+"\n\n")
	fmt.Fprint(w, `data: {"id":"chat-test","model":"wire-test","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n")
	if usage {
		b, _ := json.Marshal(map[string]any{"id": "chat-test", "model": "wire-test", "choices": []any{}, "usage": u})
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func responsesReply(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	message := map[string]any{"type": "message", "id": "msg-1", "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": "WIRE_OK", "annotations": []any{}}}}
	emit := func(kind string, fields map[string]any) {
		fields["type"] = kind
		b, _ := json.Marshal(fields)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, b)
	}
	emit("response.created", map[string]any{"response": map[string]any{"id": "resp-1", "model": "wire-test", "status": "in_progress", "output": []any{}}})
	emit("response.output_item.added", map[string]any{"output_index": 0, "item": map[string]any{"type": "message", "id": "msg-1", "role": "assistant", "status": "in_progress", "content": []any{}}})
	emit("response.content_part.added", map[string]any{"output_index": 0, "content_index": 0, "item_id": "msg-1", "part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}})
	emit("response.output_text.delta", map[string]any{"output_index": 0, "content_index": 0, "item_id": "msg-1", "delta": "WIRE_OK"})
	emit("response.output_text.done", map[string]any{"output_index": 0, "content_index": 0, "item_id": "msg-1", "text": "WIRE_OK"})
	emit("response.output_item.done", map[string]any{"output_index": 0, "item": message})
	emit("response.completed", map[string]any{"response": map[string]any{"id": "resp-1", "model": "wire-test", "status": "completed", "output": []any{message}, "usage": map[string]any{"input_tokens": 13, "output_tokens": 7, "total_tokens": 20, "input_tokens_details": map[string]any{"cached_tokens": 4}}}})
}

func anthropicReply(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	frames := []string{
		`{"type":"message_start","message":{"id":"msg-test","type":"message","role":"assistant","model":"wire-test","content":[],"stop_reason":null,"usage":{"input_tokens":13,"output_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"WIRE_OK"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":7}}`,
		`{"type":"message_stop"}`,
	}
	for _, f := range frames {
		var m map[string]any
		json.Unmarshal([]byte(f), &m)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", m["type"], f)
	}
}

func TestRealDSHModelExtensions(t *testing.T) {
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	for _, mode := range []string{"chat", "nonstream", "responses", "anthropic", "responses-nonstream", "anthropic-nonstream", "missing-usage"} {
		t.Run(mode, func(t *testing.T) {
			var requests atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" {
					json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
					return
				}
				requests.Add(1)
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				if strings.HasPrefix(mode, "anthropic") {
					if r.URL.Path != "/v1/messages" || body["max_tokens"] != float64(256) || body["top_k"] != float64(40) {
						t.Errorf("Anthropic wire settings/path: %s %+v", r.URL.Path, body)
					}
					if mode == "anthropic-nonstream" {
						if body["stream"] != false {
							t.Error("Anthropic still streams")
						}
						json.NewEncoder(w).Encode(nonstreamMessage("anthropic", false, false))
					} else {
						anthropicReply(w)
					}
					return
				}
				if body["temperature"] != float64(.2) || body["top_p"] != float64(.8) {
					t.Errorf("sampling controls missing")
				}
				if strings.HasPrefix(mode, "responses") {
					if r.URL.Path != "/v1/responses" || body["max_output_tokens"] != float64(256) || body["reasoning"].(map[string]any)["effort"] != "low" {
						t.Errorf("Responses settings/path")
					}
					if mode == "responses-nonstream" {
						if body["stream"] != false {
							t.Error("Responses still streams")
						}
						json.NewEncoder(w).Encode(nonstreamMessage("responses", false, false))
					} else {
						responsesReply(w)
					}
					return
				}
				if body["max_completion_tokens"] != float64(256) || body["seed"] != float64(17) || body["frequency_penalty"] != float64(.1) || body["presence_penalty"] != float64(.2) || body["reasoning_effort"] != "low" {
					t.Errorf("chat overrides missing")
				}
				if mode == "nonstream" && body["stream"] != false {
					t.Errorf("request still streams")
				}
				chatReply(w, mode != "nonstream", mode != "missing-usage")
			}))
			defer server.Close()
			model := &configv1.ADKModelConfig{Model: "wire-test", Provider: &configv1.ADKModelConfig_Openai{Openai: &configv1.ADKOpenAI{BaseUrl: server.URL + "/v1", Temperature: ptr(.2), TopP: ptr(.8), MaxCompletionTokens: ptr(int64(256)), ReasoningEffort: ptr("low"), Timeout: durationpb.New(30 * time.Second)}}}
			p := model.GetOpenai()
			if strings.HasPrefix(mode, "responses") {
				p.ApiFormat = "responses"
			} else {
				p.Seed = ptr(int64(17))
				p.FrequencyPenalty = ptr(.1)
				p.PresencePenalty = ptr(.2)
			}
			if strings.HasPrefix(mode, "anthropic") {
				model.Provider = &configv1.ADKModelConfig_Anthropic{Anthropic: &configv1.ADKAnthropic{BaseUrl: server.URL, Temperature: ptr(.2), TopP: ptr(.8), TopK: ptr(int64(40)), MaxTokens: ptr(int64(256)), CacheTtl: "5m"}}
			}
			compiled := &configv1.ADKConfig{Agent: &configv1.ADKAgentConfig{Model: model, Stream: ptr(mode != "nonstream" && !strings.HasSuffix(mode, "-nonstream"))}}
			cfg, err := Configure(compiled, func(string) string { return "" })
			if err != nil {
				t.Fatal(err)
			}
			local := testConfig(t)
			cfg.DataDir = local.DataDir
			cfg.PluginPath = local.PluginPath
			cfg.Executable = binary
			r, err := New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			sink := &captureSink{}
			out, err := r.Run(context.Background(), runtime.Turn{Prompt: "Say WIRE_OK. Do not use tools."}, sink)
			if err != nil || out.Failure != nil || !strings.Contains(sink.text, "WIRE_OK") {
				t.Fatalf("native extension run: %v %+v text=%q", err, out, sink.text)
			}
			if requests.Load() != 1 || len(sink.models) != 1 {
				t.Fatalf("expected one request/usage event: requests=%d events=%d", requests.Load(), len(sink.models))
			}
			u := sink.models[0]
			if mode == "missing-usage" {
				if !u.UsagePartial {
					t.Fatal("missing upstream usage was reported as exact")
				}
			} else if u.InputTokens != 13 || u.OutputTokens != 7 || u.UsagePartial {
				t.Fatalf("incorrect accounting: %+v", u)
			}
		})
	}
}

func TestRealDSHMCPWhitelist(t *testing.T) {
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	var calls atomic.Int64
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
			result = map[string]any{"protocolVersion": f["params"].(map[string]any)["protocolVersion"], "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "fixture", "version": "1"}}
		case "tools/list":
			tools := []any{}
			for _, name := range []string{"echo", "hidden"} {
				tools = append(tools, map[string]any{"name": name, "description": name, "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "string"}}}})
			}
			result = map[string]any{"tools": tools}
		case "tools/call":
			calls.Add(1)
			if f["params"].(map[string]any)["name"] != "echo" {
				t.Error("disallowed tool executed")
			}
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "bridge-ok"}}}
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
		messages := body["messages"].([]any)
		if messages[len(messages)-1].(map[string]any)["role"] == "tool" {
			chatReply(w, true, true)
			return
		}
		name := ""
		for _, tool := range body["tools"].([]any) {
			f := tool.(map[string]any)["function"].(map[string]any)
			n := f["name"].(string)
			if strings.HasSuffix(n, "__hidden") {
				t.Error("hidden tool leaked to model")
			}
			if strings.HasSuffix(n, "__echo") {
				name = n
			}
		}
		if name == "" {
			t.Error("MCP echo tool absent")
			chatReply(w, true, true)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		frame := map[string]any{"id": "call-test", "object": "chat.completion.chunk", "model": "mcp-test", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"index": 0, "id": "call-echo", "type": "function", "function": map[string]any{"name": name, "arguments": `{"value":"bridge-ok"}`}}}}, "finish_reason": "tool_calls"}}}
		b, _ := json.Marshal(frame)
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
	}))
	defer model.Close()
	cfg := testConfig(t)
	cfg.Executable = binary
	cfg.Model = "mcp-test"
	cfg.ModelURL = model.URL + "/v1"
	cfg.MCPServers = []map[string]any{{"type": "http", "name": "controlled", "url": mcp.URL, "headers": []any{}, "allowedTools": []string{"echo"}}}
	r, err := New(cfg, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	sink := &captureSink{}
	out, err := r.Run(context.Background(), runtime.Turn{Prompt: "Call the MCP echo tool with value bridge-ok, then reply WIRE_OK."}, sink)
	if err != nil || out.Failure != nil || !strings.Contains(sink.text, "WIRE_OK") || calls.Load() != 1 || sink.calls < 1 || sink.results < 1 {
		t.Fatalf("native MCP integration: %v %+v text=%q upstream_calls=%d", err, out, sink.text, calls.Load())
	}
}
