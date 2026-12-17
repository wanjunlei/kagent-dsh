package adapter

import (
	"context"
	"encoding/json"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"github.com/kagent-dev/kagent/go/harness/runtime"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

func TestMemoryConfiguration(t *testing.T) {
	for _, memory := range []*configv1.ADKMemoryConfig{{}, {TtlDays: -1, Embedding: &configv1.ADKEmbeddingConfig{Model: "e"}}, {Embedding: &configv1.ADKEmbeddingConfig{Model: "e", Provider: "typo"}}} {
		if _, err := Configure(&configv1.ADKConfig{Agent: &configv1.ADKAgentConfig{Memory: memory}}, func(string) string { return "" }); err == nil {
			t.Fatal("Invalid memory configuration accepted")
		}
	}
}
func TestRealDSHActorMemory(t *testing.T) {
	binary, helper := os.Getenv("DSH_REAL_EXECUTABLE"), os.Getenv("DSH_EMBEDDING_TEST_EXECUTABLE")
	if binary == "" || helper == "" {
		t.Skip("set DSH_REAL_EXECUTABLE and DSH_EMBEDDING_TEST_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("OPENAI_API_KEY", "ACTOR_EMBEDDING_KEY")
	var calls, embeddings atomic.Int64
	var fail atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/embeddings") {
			w.Header().Set("Content-Type", "application/json")
			embeddings.Add(1)
			if r.Header.Get("Authorization") != "Bearer ACTOR_EMBEDDING_KEY" {
				t.Error("Embedding credential missing")
			}
			if fail.Load() {
				http.Error(w, "controlled failure", 400)
				return
			}
			var body struct {
				Input []string `json:"input"`
				Model string   `json:"model"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			if body.Model != "embedding-model" {
				t.Error("Wrong embedding model")
			}
			data := []any{}
			for i, text := range body.Input {
				v := make([]float64, 768)
				v[0] = 1
				if strings.Contains(text, "blue") {
					v[1] = 1
				}
				data = append(data, map[string]any{"object": "embedding", "index": i, "embedding": v})
			}
			json.NewEncoder(w).Encode(map[string]any{"data": data, "model": body.Model, "object": "list", "usage": map[string]any{"prompt_tokens": 3, "total_tokens": 3}})
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		n := calls.Add(1)
		switch n {
		case 1:
			subAgentToolReply(w, "save_memory", map[string]any{"content": "Preferred color is blue."})
		case 2:
			raw, _ := json.Marshal(body["messages"])
			if !strings.Contains(string(raw), "saved") || !strings.Contains(string(raw), "true") {
				t.Error("Saved fact not in native history")
			}
			chatReply(w, true, true)
		case 3:
			raw, _ := json.Marshal(body["messages"])
			if !strings.Contains(string(raw), "Actor-local saved facts") || !strings.Contains(string(raw), "Preferred color is blue.") {
				t.Error("Cold actor memory not preloaded")
			}
			subAgentToolReply(w, "load_memory", map[string]any{"query": "blue"})
		case 4:
			raw, _ := json.Marshal(body["messages"])
			if !strings.Contains(string(raw), "score") {
				t.Error("Explicit vector search missing")
			}
			chatReply(w, true, true)
		case 5:
			subAgentToolReply(w, "save_memory", map[string]any{"content": "Must not persist after provider failure."})
		default:
			raw, _ := json.Marshal(body["messages"])
			if !strings.Contains(string(raw), "Embedding provider request failed") {
				t.Error("Embedding error not surfaced truthfully")
			}
			chatReply(w, true, true)
		}
	}))
	defer server.Close()
	compiled := &configv1.ADKConfig{Agent: &configv1.ADKAgentConfig{Model: &configv1.ADKModelConfig{Model: "memory-agent", Provider: &configv1.ADKModelConfig_Openai{Openai: &configv1.ADKOpenAI{BaseUrl: server.URL + "/v1"}}}, Memory: &configv1.ADKMemoryConfig{Embedding: &configv1.ADKEmbeddingConfig{Provider: "openai", Model: "embedding-model", BaseUrl: server.URL + "/v1"}}}}
	cfg, err := Configure(compiled, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	local := testConfig(t)
	cfg.DataDir, cfg.PluginPath, cfg.Executable, cfg.HelperExecutable = local.DataDir, local.PluginPath, binary, helper
	var id string
	for i := 0; i < 3; i++ {
		if i == 2 {
			fail.Store(true)
		}
		runner, err := New(cfg, os.Environ())
		if err != nil {
			t.Fatal(err)
		}
		sink := &captureSink{}
		out, err := runner.Run(context.Background(), runtime.Turn{Prompt: "blue preference", ContinuationID: id}, sink)
		if err != nil || out.Failure != nil || out.Pending != nil || !strings.Contains(sink.text, "WIRE_OK") {
			t.Fatalf("Actor memory turn %d: %v %+v %s", i, err, out, sink.text)
		}
		if i == 0 {
			id = sink.id
		} else if sink.id != id {
			t.Fatal("Native session changed")
		}
	}
	if embeddings.Load() < 3 {
		t.Fatal("Actual embedding calls not made")
	}
}
