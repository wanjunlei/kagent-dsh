package adapter

import (
	"strings"
	"testing"

	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"google.golang.org/protobuf/types/known/durationpb"
	"time"
)

func TestCompilerModelAndMCPContract(t *testing.T) {
	compiled := &configv1.ADKConfig{Agent: &configv1.ADKAgentConfig{Instruction: "literal {{value}}", Model: &configv1.ADKModelConfig{Model: "deepseek-chat", Provider: &configv1.ADKModelConfig_Openai{Openai: &configv1.ADKOpenAI{BaseUrl: "https://api.deepseek.com/v1", ApiFormat: "chatCompletions"}}}}}
	cfg, err := Configure(compiled, func(string) string { return "" })
	if err != nil || cfg.API != "openai-completions" || cfg.Model != "deepseek-chat" {
		t.Fatalf("compiler compatibility: %+v %v", cfg, err)
	}
	temperature := 0.0
	compiled.Agent.Model.GetOpenai().Temperature = &temperature
	if cfg, err = Configure(compiled, func(string) string { return "" }); err != nil || cfg.Controls["temperature"] != temperature {
		t.Fatal("explicit zero temperature was lost")
	}
	compiled.Agent.Model.GetOpenai().Temperature = nil
	compiled.Agent.HttpTools = []*configv1.ADKHTTPMCPServerConfig{{Params: &configv1.ADKHTTPConnectionParams{Url: "https://tools.example.com/mcp"}, RequireApproval: true}}
	if cfg, err = Configure(compiled, func(string) string { return "" }); err != nil || cfg.MCPServers[0]["requireApproval"] != true {
		t.Fatal("MCP approval requirement was not preserved")
	}
	compiled.Agent.HttpTools[0].RequireApproval = false
	compiled.Agent.HttpTools[0].Tools = []string{"one-tool-only"}
	if cfg, err = Configure(compiled, func(string) string { return "" }); err != nil || cfg.MCPServers[0]["allowedTools"].([]string)[0] != "one-tool-only" {
		t.Fatal("MCP tool whitelist was lost")
	}
	compiled.Agent.HttpTools[0].Tools = nil
	compiled.Agent.HttpTools[0].Params.Timeout = durationpb.New(30 * time.Second)
	compiled.Agent.HttpTools[0].Params.SseReadTimeout = durationpb.New(5 * time.Minute)
	cfg, err = Configure(compiled, func(string) string { return "" })
	if err != nil || len(cfg.MCPServers) != 1 || cfg.MCPServers[0]["readTimeoutMs"] != int64(300000) || cfg.MCPServers[0]["timeoutMs"] != int64(30000) {
		t.Fatalf("whole HTTP MCP server: %v", err)
	}
}

func TestOutputSchemaUnsupported(t *testing.T) {
	for _, nested := range []bool{false, true} {
		root := &configv1.ADKAgentConfig{}
		target := root
		if nested {
			target = &configv1.ADKAgentConfig{Name: "child", Model: &configv1.ADKModelConfig{Model: "code", Provider: &configv1.ADKModelConfig_Openai{Openai: &configv1.ADKOpenAI{BaseUrl: "https://model.example/v1"}}}}
			root.SubAgents = []*configv1.ADKAgentConfig{target}
		}
		target.Output = &configv1.ADKOutputConfig{JsonSchema: []byte(`{"type":"object"}`)}
		if _, err := Configure(&configv1.ADKConfig{Agent: root}, func(string) string { return "" }); err == nil || !strings.Contains(err.Error(), "does not support outputSchema") {
			t.Fatalf("output schema must be rejected (nested=%v): %v", nested, err)
		}
	}
}

func TestUserQuestionConfiguration(t *testing.T) {
	compiled := &configv1.ADKConfig{Agent: &configv1.ADKAgentConfig{}}
	for _, tc := range []struct {
		value, mode    string
		enabled, valid bool
	}{
		{"", "native", true, true}, {"", "ptc", true, true}, {"true", "native", true, true}, {"false", "ptc", false, true}, {"true", "ptc", true, true}, {"yes", "native", false, false},
	} {
		cfg, err := Configure(compiled, func(key string) string {
			if key == "DSH_USER_QUESTIONS" {
				return tc.value
			}
			if key == "DSH_TOOL_MODE" {
				return tc.mode
			}
			return ""
		})
		if (err == nil) != tc.valid || err == nil && cfg.UserQuestions != tc.enabled {
			t.Fatalf("question configuration %+v: enabled=%v err=%v", tc, cfg.UserQuestions, err)
		}
	}
}

func TestPtcContinuationConfiguration(t *testing.T) {
	compiled := &configv1.ADKConfig{Agent: &configv1.ADKAgentConfig{}}
	for _, value := range []string{"", "report-only", "continue", "unsafe"} {
		cfg, err := Configure(compiled, func(key string) string {
			if key == "DSH_PTC_AFTER_APPROVAL" {
				return value
			}
			return ""
		})
		if value == "unsafe" {
			if err == nil {
				t.Fatal("invalid PTC policy accepted")
			}
			continue
		}
		expected := value
		if expected == "" {
			expected = "report-only"
		}
		if err != nil || cfg.ptcContinuation() != expected {
			t.Fatalf("continuation=%q: %v", value, err)
		}
	}
	cfg := testConfig(t)
	for _, entry := range cfg.Environment([]string{"DSH_KAGENT_PTC_REPORT_ONLY=1"}) {
		if entry == "DSH_KAGENT_PTC_REPORT_ONLY=1" {
			t.Fatal("ambient private summary flag was trusted")
		}
	}
}
