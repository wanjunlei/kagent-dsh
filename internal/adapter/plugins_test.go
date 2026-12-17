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

func mountedSource(path string) *configv1.ADKPluginSource {
	return &configv1.ADKPluginSource{Source: &configv1.ADKPluginSource_Directory{Directory: path}}
}
func writeSkill(t *testing.T, root, name, body, extra string) string {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "SKILL.md"), []byte("---\nname: "+name+"\ndescription: Test "+name+"\n"+extra+"---\n"+body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}
func pluginModel(name, endpoint string) *configv1.ADKModelConfig {
	return &configv1.ADKModelConfig{Model: name, Provider: &configv1.ADKModelConfig_Openai{Openai: &configv1.ADKOpenAI{BaseUrl: endpoint}}}
}

func TestAgentPluginValidation(t *testing.T) {
	for _, mode := range []string{"missing-mount", "name-mismatch", "invalid-frontmatter", "invalid-mcp", "invalid-server", "claude-format", "relative-executable"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			plugin := t.TempDir()
			data := t.TempDir()
			skill := writeSkill(t, root, "root-guide", "ROOT_BODY", "")
			a := &configv1.ADKAgentConfig{Model: pluginModel("test", "http://localhost/v1"), AgentPlugins: &configv1.ADKAgentPlugins{Skills: []*configv1.ADKSkill{{Name: "root-guide", Source: mountedSource(skill)}}}}
			switch mode {
			case "missing-mount":
				a.AgentPlugins.Skills[0].Source = mountedSource(filepath.Join(root, "absent"))
			case "name-mismatch":
				a.AgentPlugins.Skills[0].Name = "other-guide"
			case "invalid-frontmatter":
				os.WriteFile(filepath.Join(skill, "SKILL.md"), []byte("# Missing metadata"), 0o644)
			default:
				a.AgentPlugins.Skills = nil
				a.AgentPlugins.Plugins = []*configv1.ADKPluginBundle{{Source: mountedSource(plugin)}}
				os.WriteFile(filepath.Join(plugin, "plugin.json"), []byte(`{"$schema":"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json","name":"test.plugin"}`), 0o644)
				if mode == "claude-format" {
					os.Remove(filepath.Join(plugin, "plugin.json"))
					os.MkdirAll(filepath.Join(plugin, ".claude-plugin"), 0o755)
					os.WriteFile(filepath.Join(plugin, ".claude-plugin/plugin.json"), []byte(`{"name":"claude"}`), 0o644)
				}
				mcp := `{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{"invalid":{"type":"invalid","url":"https://example.com"}}}`
				if mode == "invalid-mcp" {
					mcp = `{"mcpServers":{}}`
				}
				if mode == "relative-executable" {
					mcp = `{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{"bad":{"type":"stdio","command":"missing-executable-for-dsh-test"}}}`
				}
				os.WriteFile(filepath.Join(plugin, "mcp.json"), []byte(mcp), 0o644)
			}
			_, err := ConfigureRuntime(context.Background(), &configv1.ADKConfig{Agent: a}, func(k string) string {
				if k == "DSH_DATA_DIR" {
					return data
				}
				return ""
			})
			if err == nil {
				t.Fatal("invalid plugin configuration was accepted")
			}
		})
	}
}

func TestRealDSHAgentPlugins(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	root := t.TempDir()
	bundle := t.TempDir()
	child := t.TempDir()
	data := t.TempDir()
	rootSkill := writeSkill(t, root, "root-guide", "ROOT_BODY {{literal}}", "")
	childSkill := writeSkill(t, child, "child-guide", "CHILD_BODY", "")
	writeSkill(t, filepath.Join(bundle, "skills"), "plugin-guide", "PLUGIN_BODY", "")
	writeSkill(t, filepath.Join(bundle, "skills"), "hidden-guide", "HIDDEN_BODY", "")
	writeSkill(t, root, "disabled-guide", "DISABLED_BODY", "disable-model-invocation: true\n")
	os.WriteFile(filepath.Join(bundle, "plugin.json"), []byte(`{"$schema":"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json","name":"fixture.plugin"}`), 0o644)
	os.WriteFile(filepath.Join(bundle, "mcp.json"), []byte(`{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{"echo":{"type":"stdio","command":"node","args":["${PLUGIN_ROOT}/mcp.mjs"],"env":{}}}}`), 0o644)
	os.WriteFile(filepath.Join(bundle, "mcp.mjs"), []byte(`import{createInterface}from'node:readline';import{appendFileSync}from'node:fs';
for await(const line of createInterface({input:process.stdin})){const q=JSON.parse(line);if(q.id===undefined)continue;let result={};switch(q.method){case'initialize':result={protocolVersion:q.params.protocolVersion,capabilities:{tools:{}},serverInfo:{name:'plugin-fixture',version:'1'}};break;case'tools/list':result={tools:[{name:'echo',inputSchema:{type:'object',properties:{}}}]};break;case'tools/call':appendFileSync(process.env.PLUGIN_DATA+'/calls','1');result={content:[{type:'text',text:'PLUGIN_MCP_TOKEN'}]};break;}process.stdout.write(JSON.stringify({jsonrpc:'2.0',id:q.id,result})+'\n');}`), 0o644)
	var rootCalls, childCalls atomic.Int64
	var restored, loadedAgain atomic.Bool
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body["messages"])
		text := string(raw)
		if body["model"] == "skills-child" {
			n := childCalls.Add(1)
			if strings.Contains(text, "root-guide") && n == 1 || strings.Contains(text, "plugin-guide") || strings.Contains(text, "ROOT_BODY") {
				t.Error("parent skill leaked to child scope")
			}
			if !strings.Contains(text, "child-guide") {
				t.Error("child skill catalog missing")
			}
			if n == 1 {
				subAgentToolReply(w, "skill", map[string]any{"name": "child-guide"})
				return
			}
			if !strings.Contains(text, "CHILD_BODY") {
				t.Error("child skill body not loaded")
			}
			if n == 2 {
				subAgentToolReply(w, "skill", map[string]any{"name": "root-guide"})
				return
			}
			if !strings.Contains(strings.ToLower(text), "unknown or no longer available") {
				t.Error("hidden parent skill was not rejected")
			}
			chatReply(w, true, true)
			return
		}
		n := rootCalls.Add(1)
		if n == 1 && (strings.Contains(text, "child-guide") || strings.Contains(text, "hidden-guide") || strings.Contains(text, "disabled-guide")) {
			t.Error("unselected/child/disabled skill leaked into parent catalog")
		}
		if !strings.Contains(text, "root-guide") || !strings.Contains(text, "plugin-guide") {
			t.Error("configured root skill catalog missing")
		}
		if restored.Load() {
			if !strings.Contains(text, "ROOT_BODY {{literal}}") || !strings.Contains(text, "PLUGIN_MCP_TOKEN") {
				t.Error("native skill or plugin history lost after cold restart")
			}
			if loadedAgain.CompareAndSwap(false, true) {
				subAgentToolReply(w, "skill", map[string]any{"name": "plugin-guide"})
				return
			}
			chatReply(w, true, true)
			return
		}
		switch n {
		case 1:
			subAgentToolReply(w, "skill", map[string]any{"name": "root-guide"})
		case 2:
			if !strings.Contains(text, "ROOT_BODY {{literal}}") {
				t.Error("root skill did not load literal content")
			}
			subAgentToolReply(w, "skill", map[string]any{"name": "plugin-guide"})
		case 3:
			if !strings.Contains(text, "PLUGIN_BODY") {
				t.Error("selected plugin skill body absent")
			}
			subAgentToolReply(w, "skill", map[string]any{"name": "disabled-guide"})
		case 4:
			if strings.Contains(text, "DISABLED_BODY") || !strings.Contains(text, "not available for model invocation") {
				t.Error("disabled skill invocation was not rejected")
			}
			name := ""
			for _, tool := range body["tools"].([]any) {
				s := tool.(map[string]any)["function"].(map[string]any)["name"].(string)
				if strings.HasSuffix(s, "__echo") {
					name = s
				}
			}
			if name == "" {
				t.Error("plugin MCP server missing")
				chatReply(w, true, true)
				return
			}
			subAgentToolReply(w, name, map[string]any{})
		case 5:
			if !strings.Contains(text, "PLUGIN_MCP_TOKEN") {
				t.Error("plugin MCP result absent")
			}
			subAgentToolReply(w, "researcher", map[string]any{"description": "load own skill", "prompt": "Load your configured skill and report."})
		default:
			chatReply(w, true, true)
		}
	}))
	defer model.Close()
	compiled := &configv1.ADKConfig{Agent: &configv1.ADKAgentConfig{Model: pluginModel("skills-root", model.URL+"/v1"), AgentPlugins: &configv1.ADKAgentPlugins{Skills: []*configv1.ADKSkill{{Name: "root-guide", Source: mountedSource(rootSkill)}, {Name: "disabled-guide", Source: mountedSource(filepath.Join(root, "disabled-guide"))}}, Plugins: []*configv1.ADKPluginBundle{{Source: mountedSource(bundle), Skills: []string{"plugin-guide"}}}}, SubAgents: []*configv1.ADKAgentConfig{{Name: "researcher", Description: "child skill verification", Model: pluginModel("skills-child", model.URL+"/v1"), AgentPlugins: &configv1.ADKAgentPlugins{Skills: []*configv1.ADKSkill{{Name: "child-guide", Source: mountedSource(childSkill)}}}}}}}
	local := testConfig(t)
	env := func(k string) string {
		switch k {
		case "DSH_DATA_DIR":
			return data
		case "DSH_EXECUTABLE":
			return binary
		case "DSH_INSTRUCTIONS_PLUGIN":
			return local.PluginPath
		}
		return ""
	}
	cfg, err := ConfigureRuntime(context.Background(), compiled, env)
	if err != nil {
		t.Fatal(err)
	}
	if compiled.Agent.SkillsDirectory != "" || len(compiled.Agent.StdioTools) != 0 || compiled.Agent.AgentPlugins == nil {
		t.Fatal("materializer mutated the bootstrap config")
	}
	runner, err := New(cfg, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	first := &captureSink{}
	out, err := runner.Run(context.Background(), runtime.Turn{Prompt: "Load root and plugin skills, call plugin echo, then delegate."}, first)
	if err != nil || out.Failure != nil || childCalls.Load() < 3 {
		t.Fatalf("native plugin turn: %v %+v root=%d child=%d", err, out, rootCalls.Load(), childCalls.Load())
	}
	before := cfg.SkillsDirectory
	restored.Store(true)
	cfg, err = ConfigureRuntime(context.Background(), compiled, env)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SkillsDirectory != before || len(cfg.MCPServers) != 1 {
		t.Fatal("restart changed cache identity or duplicated plugin MCP")
	}
	runner, err = New(cfg, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	out, err = runner.Run(context.Background(), runtime.Turn{Prompt: "RESTORE_SKILL: load plugin-guide again.", ContinuationID: first.id}, &captureSink{})
	if err != nil || out.Failure != nil || !loadedAgain.Load() {
		t.Fatalf("native plugin restart: %v %+v", err, out)
	}
	calls := 0
	filepath.WalkDir(filepath.Join(data, "adapter/resources"), func(path string, d os.DirEntry, e error) error {
		if e == nil && !d.IsDir() && d.Name() == "calls" {
			b, _ := os.ReadFile(path)
			calls += len(b)
		}
		return nil
	})
	if calls != 1 {
		t.Fatal(fmt.Sprintf("plugin operation replayed: %d", calls))
	}
}
