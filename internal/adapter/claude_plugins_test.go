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

func claudeFixture(t *testing.T, mode string) string {
	t.Helper()
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, ".claude-plugin"), 0700)
	os.MkdirAll(filepath.Join(root, "hooks"), 0700)
	os.WriteFile(filepath.Join(root, ".claude-plugin/plugin.json"), []byte(`{"name":"dsh-hooks-fixture"}`), 0600)
	script := `import {readFileSync,appendFileSync,existsSync} from 'node:fs';import{join}from'node:path';
const input=JSON.parse(readFileSync(0,'utf8'));appendFileSync(join(input.cwd,'hook-events.jsonl'),JSON.stringify(input)+'\n');
let result={};
if(input.hook_event_name==='SessionEnd'&&MODE==='end-failure')throw Error('CONTROLLED_END_FAILURE');
if(input.hook_event_name==='PreToolUse'&&input.tool_name==='Write'&&MODE==='deny')result={hookSpecificOutput:{hookEventName:'PreToolUse',permissionDecision:'deny',permissionDecisionReason:'FIXTURE_HOOK_DENIAL'}};
if(input.hook_event_name==='PostToolUse'&&input.tool_name==='Write'&&!existsSync(join(input.cwd,'hook-proof.txt')))throw Error('Post hook ran before actual tool');
if(input.hook_event_name==='Stop'&&MODE==='stop'&&!input.stop_hook_active)result={decision:'block',reason:'FIXTURE_STOP_REVIEW'};
process.stdout.write(JSON.stringify(result));`
	script = strings.ReplaceAll(script, "MODE", fmt.Sprintf("%q", mode))
	os.WriteFile(filepath.Join(root, "hook.mjs"), []byte(script), 0600)
	hooks := map[string]any{}
	for _, event := range []string{"SessionStart", "SessionEnd", "UserPromptSubmit", "PreToolUse", "PermissionRequest", "PostToolUse", "PostToolUseFailure", "Stop", "SubagentStart", "SubagentStop"} {
		hooks[event] = []any{map[string]any{"matcher": "*", "hooks": []any{map[string]any{"type": "command", "command": "node \"$CLAUDE_PLUGIN_ROOT/hook.mjs\""}}}}
	}
	raw, _ := json.Marshal(map[string]any{"hooks": hooks})
	os.WriteFile(filepath.Join(root, "hooks/hooks.json"), raw, 0600)
	writeSkill(t, filepath.Join(root, "skills"), "selected-guide", "CLAUDE_SELECTED_GUIDE", "")
	return root
}
func TestClaudePluginMaterialization(t *testing.T) {
	root := claudeFixture(t, "allow")
	cfg, err := ConfigureRuntime(context.Background(), &configv1.ADKConfig{Agent: &configv1.ADKAgentConfig{Model: pluginModel("configured-model", "http://localhost/v1"), AgentPlugins: &configv1.ADKAgentPlugins{Plugins: []*configv1.ADKPluginBundle{{Source: mountedSource(root), Skills: []string{"selected-guide"}}}}}}, func(key string) string {
		if key == "DSH_DATA_DIR" {
			return t.TempDir()
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.ClaudePlugins) != 1 || len(cfg.ClaudePlugins[0].Hooks) != 10 {
		t.Fatal("Claude hooks were not materialized")
	}
	if _, err := os.Stat(filepath.Join(cfg.SkillsDirectory, "selected-guide/SKILL.md")); err != nil {
		t.Fatal(err)
	}
	old := cfg.ClaudePlugins[0].SHA256
	os.WriteFile(filepath.Join(root, "hook.mjs"), []byte("CHANGED"), 0600)
	updated, err := loadClaudePlugin(root)
	if err != nil || updated.SHA256 == old {
		t.Fatal("Plugin content change did not change identity")
	}
}
func TestRealDSHClaudeHooks(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	for _, mode := range []string{"allow", "deny", "stop", "end-failure", "prompt", "agent", "http", "async"} {
		t.Run(mode, func(t *testing.T) {
			root := claudeFixture(t, mode)
			local := testConfig(t)
			var calls, evaluations atomic.Int64
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				raw, _ := json.Marshal(body["messages"])
				if r.URL.Path == "/hook" {
					if r.Header.Get("Authorization") != "" {
						t.Error("Model authorization leaked to HTTP hook")
					}
					evaluations.Add(1)
					json.NewEncoder(w).Encode(map[string]any{})
					return
				}
				if strings.Contains(string(raw), "HOOK_POLICY_EVALUATION") {
					evaluations.Add(1)
					if mode == "agent" && !strings.Contains(string(raw), "READ_POLICY_FACT") {
						subAgentToolReply(w, "read", map[string]any{"file_path": "hook-policy.txt"})
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					delta, _ := json.Marshal(map[string]any{"id": "hook-evaluation", "model": "configured-model", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": `{"ok":true}`}, "finish_reason": "stop"}}, "usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5}})
					fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", delta)
					return
				}
				if calls.Add(1) == 1 {
					subAgentToolReply(w, "write", map[string]any{"file_path": "hook-proof.txt", "content": "ACTUAL_HOOK_PROOF"})
					return
				}
				chatReply(w, true, true)
			}))
			defer model.Close()
			if mode == "prompt" || mode == "agent" || mode == "http" || mode == "async" {
				path := filepath.Join(root, "hooks/hooks.json")
				raw, _ := os.ReadFile(path)
				var doc map[string]map[string][]ClaudeHookRule
				json.Unmarshal(raw, &doc)
				rule := doc["hooks"]["PreToolUse"][0]
				if mode == "async" {
					rule.Hooks[0].Async = true
					rule.Hooks[0].Command = "sleep 0.2; " + rule.Hooks[0].Command
				} else {
					handler := ClaudeHook{Type: mode, Prompt: "HOOK_POLICY_EVALUATION: verify the proposed operation and inspect hook-policy.txt if needed."}
					if mode == "http" {
						handler.URL = model.URL + "/hook"
					}
					rule.Hooks = append(rule.Hooks, handler)
				}
				doc["hooks"]["PreToolUse"] = []ClaudeHookRule{rule}
				raw, _ = json.Marshal(doc)
				os.WriteFile(path, raw, 0600)
			}
			cfg, err := ConfigureRuntime(context.Background(), &configv1.ADKConfig{Agent: &configv1.ADKAgentConfig{Model: pluginModel("configured-model", model.URL+"/v1"), AgentPlugins: &configv1.ADKAgentPlugins{Plugins: []*configv1.ADKPluginBundle{{Source: mountedSource(root), Skills: []string{"selected-guide"}}}}}}, func(key string) string {
				if key == "DSH_DATA_DIR" {
					return local.DataDir
				}
				return ""
			})
			if err != nil {
				t.Fatal(err)
			}
			cfg.Executable = binary
			cfg.PluginPath = local.PluginPath
			runner, err := New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			os.WriteFile(filepath.Join(cfg.DataDir, "workspace/hook-policy.txt"), []byte("READ_POLICY_FACT"), 0600)
			sink := &captureSink{}
			out, err := runner.Run(context.Background(), runtime.Turn{TaskID: "hook-task", ContextID: "hook-context", Prompt: "Perform the requested write."}, sink)
			if mode == "end-failure" {
				if err == nil {
					t.Fatal("Failed SessionEnd was reported as clean")
				}
				if _, statErr := os.Stat(runner.abandoned()); statErr != nil {
					t.Fatal("Failed hook did not abandon uncertain lifecycle")
				}
				return
			}
			if err != nil || out.Failure != nil || out.Pending != nil {
				t.Fatalf("Hook run: %v %+v", err, out)
			}
			proof, fileErr := os.ReadFile(filepath.Join(cfg.DataDir, "workspace/hook-proof.txt"))
			if mode == "deny" {
				if !os.IsNotExist(fileErr) {
					t.Fatal("Denied write executed")
				}
			} else if fileErr != nil || string(proof) != "ACTUAL_HOOK_PROOF" {
				t.Fatal("Actual approved write absent")
			}
			events, err := os.ReadFile(filepath.Join(cfg.DataDir, "workspace/hook-events.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range []string{"SessionStart", "SessionEnd", "UserPromptSubmit", "PreToolUse", "Stop"} {
				if !strings.Contains(string(events), `"hook_event_name":"`+event+`"`) {
					t.Fatalf("Hook lifecycle %s absent: %s", event, events)
				}
			}
			if (mode == "prompt" || mode == "agent" || mode == "http") && evaluations.Load() == 0 {
				t.Fatal("Configured evaluation hook did not run")
			}
			if mode == "agent" && evaluations.Load() < 2 {
				t.Fatal("Hook Agent did not execute an actual read step")
			}
			first := sink.id
			runner, err = New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			restored := &captureSink{}
			out, err = runner.Run(context.Background(), runtime.Turn{TaskID: "hook-second", ContextID: "hook-context", ContinuationID: first, Prompt: "Report prior work without new tools."}, restored)
			if err != nil || out.Failure != nil || restored.id != first {
				t.Fatalf("Hook cold restore: %v %+v", err, out)
			}
			events, _ = os.ReadFile(filepath.Join(cfg.DataDir, "workspace/hook-events.jsonl"))
			if !strings.Contains(string(events), `"source":"resume"`) {
				t.Fatal("Cold SessionStart source absent")
			}
		})
	}
}
