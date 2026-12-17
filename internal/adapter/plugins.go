package adapter

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	runtimeconfig "github.com/kagent-dev/kagent/go/adk/pkg/config"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"github.com/kagent-dev/kagent/go/pkg/logging"
	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"
)

// ConfigureRuntime materializes immutable resources before pure configuration
// translation. The bootstrap object remains unchanged and is never persisted as
// a second session store. All mutable package and skill state lives under /data.
func ConfigureRuntime(ctx context.Context, compiled *configv1.ADKConfig, getenv func(string) string) (Config, error) {
	count := 0
	var validate func(*configv1.ADKAgentConfig, int) error
	validate = func(a *configv1.ADKAgentConfig, depth int) error {
		count++
		if a == nil || depth > 8 || count > 65 {
			return fmt.Errorf("agent resource tree requires a root, at most 64 descendants and depth at most 8")
		}
		for _, child := range a.SubAgents {
			if err := validate(child, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	if err := validate(compiled.GetAgent(), 0); err != nil {
		return Config{}, err
	}
	prepared := proto.Clone(compiled).(*configv1.ADKConfig)
	plain := proto.Clone(compiled).(*configv1.ADKConfig)
	clearPluginDeclarations(plain.Agent)
	cfg, err := Configure(plain, getenv)
	if err != nil {
		return cfg, err
	}
	if err = ctx.Err(); err != nil {
		return cfg, err
	}
	if !hasPluginDeclarations(prepared.Agent) {
		return cfg, nil
	}
	// Revision-pinned callers reuse the same cache. A standalone configuration
	// change receives a different cache key instead of reusing index-based data.
	resources := []*configv1.ADKAgentPlugins{}
	stdioCounts := map[*configv1.ADKAgentConfig]int{}
	var collect func(*configv1.ADKAgentConfig)
	collect = func(a *configv1.ADKAgentConfig) {
		resources = append(resources, a.AgentPlugins)
		stdioCounts[a] = len(a.StdioTools)
		for _, child := range a.SubAgents {
			collect(child)
		}
	}
	collect(prepared.Agent)
	encoded, err := json.Marshal(resources)
	if err != nil {
		return cfg, err
	}
	root := filepath.Join(cfg.DataDir, "adapter", "resources", fmt.Sprintf("%x", sha256.Sum256(encoded)))
	if err = os.MkdirAll(root, 0o700); err != nil {
		return cfg, err
	}
	var invalid atomic.Bool
	pluginCtx := logging.IntoContext(ctx, slog.New(pluginErrors{invalid: &invalid}))
	claude := map[*configv1.ADKAgentConfig][]ClaudePlugin{}
	err = materializeDSHPlugins(pluginCtx, prepared.Agent, runtimeconfig.AgentPluginPaths{Packages: filepath.Join(root, "packages"), Skills: filepath.Join(root, "skills"), Data: filepath.Join(root, "data")}, claude)
	if err != nil {
		return cfg, fmt.Errorf("prepare dsh Agent Plugin resources: %w", err)
	}
	if invalid.Load() {
		return cfg, fmt.Errorf("Agent Plugin mcp.json contains invalid configuration; no partial plugin MCP configuration will be activated")
	}
	for agent, start := range stdioCounts {
		for _, server := range agent.StdioTools[start:] {
			if !filepath.IsAbs(server.Command) {
				command, err := exec.LookPath(server.Command)
				if err != nil {
					return cfg, fmt.Errorf("plugin MCP executable is not available in the runtime")
				}
				server.Command = command
			}
		}
	}
	if err = validateSelectedSkills(prepared.Agent); err != nil {
		return cfg, err
	}
	clearPluginDeclarations(prepared.Agent)
	cfg, err = Configure(prepared, getenv)
	if err != nil {
		return cfg, err
	}
	var bind func(*Config, *configv1.ADKAgentConfig)
	bind = func(c *Config, a *configv1.ADKAgentConfig) {
		c.ClaudePlugins = claude[a]
		for i := range c.SubAgents {
			bind(&c.SubAgents[i].Config, a.SubAgents[i])
		}
	}
	bind(&cfg, prepared.Agent)
	return cfg, nil
}

// The upstream materializer logs invalid MCP entries and skips them. A DSH
// configuration must fail as a whole instead of silently losing declarations.
// Capture only the fact that an error occurred; never echo raw plugin headers.
type pluginErrors struct{ invalid *atomic.Bool }

func (h pluginErrors) Enabled(context.Context, slog.Level) bool { return true }
func (h pluginErrors) Handle(_ context.Context, r slog.Record) error {
	if r.Level >= slog.LevelError {
		h.invalid.Store(true)
	}
	return nil
}
func (h pluginErrors) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h pluginErrors) WithGroup(string) slog.Handler      { return h }

func clearPluginDeclarations(a *configv1.ADKAgentConfig) {
	a.AgentPlugins = nil
	for _, child := range a.SubAgents {
		clearPluginDeclarations(child)
	}
}
func hasPluginDeclarations(a *configv1.ADKAgentConfig) bool {
	if a.AgentPlugins != nil {
		return true
	}
	for _, child := range a.SubAgents {
		if hasPluginDeclarations(child) {
			return true
		}
	}
	return false
}

func validateSelectedSkills(a *configv1.ADKAgentConfig) error {
	names := []string{}
	for _, skill := range a.GetAgentPlugins().GetSkills() {
		names = append(names, skill.GetName())
	}
	for _, plugin := range a.GetAgentPlugins().GetPlugins() {
		names = append(names, plugin.GetSkills()...)
	}
	for _, name := range names {
		if !regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`).MatchString(name) {
			return fmt.Errorf("skill %q requires a dsh-compatible kebab-case name", name)
		}
		path := filepath.Join(a.SkillsDirectory, name, "SKILL.md")
		info, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("skill %q is unavailable", name)
		}
		if !info.Mode().IsRegular() || info.Size() > 4<<20 {
			return fmt.Errorf("skill %q must be a regular SKILL.md of at most 4 MiB", name)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read skill %q: %w", name, err)
		}
		text := string(data)
		text = strings.ReplaceAll(text, "\r\n", "\n")
		if !utf8.Valid(data) || !strings.HasPrefix(text, "---\n") {
			return fmt.Errorf("skill %q requires UTF-8 YAML frontmatter", name)
		}
		lines := strings.Split(text, "\n")
		end := 0
		for i := 1; i < len(lines); i++ {
			if lines[i] == "---" {
				end = i
				break
			}
		}
		if end == 0 {
			return fmt.Errorf("skill %q frontmatter is incomplete", name)
		}
		front := strings.Join(lines[1:end], "\n")
		var fields map[string]any
		if yaml.Unmarshal([]byte(front), &fields) != nil {
			return fmt.Errorf("skill %q frontmatter is invalid YAML", name)
		}
		declared, _ := fields["name"].(string)
		description, _ := fields["description"].(string)
		if declared != name || strings.TrimSpace(description) == "" {
			return fmt.Errorf("skill %q frontmatter must declare the selected name and a nonempty description", name)
		}
		for _, key := range []string{"disable-model-invocation", "user-invocable"} {
			if value, exists := fields[key]; exists {
				if _, ok := value.(bool); !ok {
					return fmt.Errorf("skill %q %s must be boolean", name, key)
				}
			}
		}
		for _, key := range []string{"disableModelInvocation", "modelInvocable", "userInvocable"} {
			if _, exists := fields[key]; exists {
				return fmt.Errorf("skill %q uses an unsupported invocation field", name)
			}
		}
	}
	for _, child := range a.SubAgents {
		if err := validateSelectedSkills(child); err != nil {
			return fmt.Errorf("subagent %q: %w", child.Name, err)
		}
	}
	return nil
}
