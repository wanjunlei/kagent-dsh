package adapter

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kagent-dev/kagent/go/adk/pkg/models"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"github.com/kagent-dev/kagent/go/harness/runtime"
)

func TestCallerConfiguration(t *testing.T) {
	for _, name := range []string{"Host", "Proxy-Authorization", "Mcp-Session-Id", "bad name"} {
		if validateCallerHeaders([]string{name}) == nil {
			t.Fatalf("Transport header accepted: %s", name)
		}
	}
	if validateCallerHeaders([]string{"X-Project", "x-project"}) == nil {
		t.Fatal("Duplicate headers accepted")
	}
	if validateCallerHeaders([]string{"X-Project", "Authorization"}) != nil {
		t.Fatal("Explicit caller headers refused")
	}
	cfg := testConfig(t)
	cfg.SubAgents = []SubAgent{{Name: "child", Config: Config{APIKeyPassthrough: true}}}
	required, _ := cfg.callerRequirements()
	if !required {
		t.Fatal("Child model credential requirement lost")
	}
	if strings.HasPrefix(cfg.callerPath(), cfg.DataDir) {
		t.Fatal("Caller credentials must not persist in Actor data")
	}
}
func TestRealDSHCallerTLS(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	var calls atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer CALLER_NATIVE_FIXTURE" {
			t.Error("Caller bearer was not applied")
		}
		if r.Header.Get("OpenAI-Organization") != "org-fixture" {
			t.Error("Configured organization header lost")
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		if strings.Contains(string(raw), "CALLER_NATIVE_FIXTURE") {
			t.Error("Credential leaked into model input")
		}
		w.Header().Set("x-request-id", "actual-http-request")
		chatReply(w, true, true)
	}))
	defer server.Close()
	local := testConfig(t)
	certificate := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(certificate, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	compiled := &configv1.ADKConfig{Agent: &configv1.ADKAgentConfig{Model: &configv1.ADKModelConfig{Model: "requested-model", ApiKeyPassthrough: true, TlsCaCertPath: ptr(certificate), TlsDisableSystemCas: ptr(true), Headers: map[string]string{"OpenAI-Organization": "org-fixture"}, Provider: &configv1.ADKModelConfig_Openai{Openai: &configv1.ADKOpenAI{BaseUrl: server.URL + "/v1"}}}}}
	cfg, err := Configure(compiled, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir, cfg.PluginPath, cfg.Executable = local.DataDir, local.PluginPath, binary
	runner, err := New(cfg, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Run(context.Background(), runtime.Turn{Prompt: "No credential"}, &captureSink{}); err == nil || calls.Load() != 0 {
		t.Fatal("Missing credential started provider work")
	}
	ctx := context.WithValue(context.Background(), models.BearerTokenKey, "CALLER_NATIVE_FIXTURE")
	sink := &captureSink{}
	out, err := runner.Run(ctx, runtime.Turn{Prompt: "Verify credential and TLS."}, sink)
	if err != nil || out.Failure != nil || !strings.Contains(sink.text, "WIRE_OK") {
		t.Fatalf("Native TLS/caller: %v %+v %s", err, out, sink.text)
	}
	if calls.Load() != 1 || len(sink.models) != 1 {
		t.Fatal("Unexpected provider requests")
	}
	m := sink.models[0]
	if m.RequestID != "actual-http-request" || m.ResponseID != "chat-test" || m.ResponseModel != "wire-test" {
		t.Fatalf("Actual model identity missing: %+v", m)
	}
	if _, err := os.Stat(cfg.callerPath()); !os.IsNotExist(err) {
		t.Fatal("Caller credential survived turn cleanup")
	}
}
