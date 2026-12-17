package adapter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	runtimeconfig "github.com/kagent-dev/kagent/go/adk/pkg/config"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"github.com/kagent-dev/kagent/go/core/pkg/agentplugins"
)

type ClaudePlugin struct {
	Root   string                      `json:"root"`
	SHA256 string                      `json:"sha256"`
	Hooks  map[string][]ClaudeHookRule `json:"hooks"`
}
type ClaudeHookRule struct {
	Matcher string       `json:"matcher,omitempty"`
	Hooks   []ClaudeHook `json:"hooks"`
}
type ClaudeHook struct {
	Type           string            `json:"type"`
	Command        string            `json:"command,omitempty"`
	URL            string            `json:"url,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
	AllowedEnvVars []string          `json:"allowedEnvVars,omitempty"`
	Prompt         string            `json:"prompt,omitempty"`
	Timeout        int               `json:"timeout,omitempty"`
	Async          bool              `json:"async,omitempty"`
}

func materializeDSHPlugins(ctx context.Context, a *configv1.ADKAgentConfig, paths runtimeconfig.AgentPluginPaths, plugins map[*configv1.ADKAgentConfig][]ClaudePlugin) error {
	if a.AgentPlugins != nil {
		resources := runtimeconfig.PluginResources(a.AgentPlugins)
		materialized, err := agentplugins.Materialize(ctx, resources, agentplugins.Paths{Packages: paths.Packages, Skills: paths.Skills})
		if err != nil {
			return err
		}
		mcp, err := agentplugins.LoadMCP(ctx, materialized, paths.Data)
		if err != nil {
			return err
		}
		for _, server := range mcp.StreamableHTTP {
			a.HttpTools = append(a.HttpTools, &configv1.ADKHTTPMCPServerConfig{Params: &configv1.ADKHTTPConnectionParams{Url: server.URL, Headers: server.Headers}})
		}
		for _, server := range mcp.SSE {
			a.SseTools = append(a.SseTools, &configv1.ADKSSEMCPServerConfig{Params: &configv1.ADKSSEConnectionParams{Url: server.URL, Headers: server.Headers}})
		}
		for _, server := range mcp.Stdio {
			a.StdioTools = append(a.StdioTools, &configv1.ADKStdioMCPServerConfig{Command: server.Command, Args: server.Args, Env: server.Env, Dir: server.Dir})
		}
		a.SkillsDirectory = materialized.SkillsDirectory
		for _, root := range materialized.ClaudeFormatPluginRoots() {
			plugin, err := loadClaudePlugin(root)
			if err != nil {
				return err
			}
			plugins[a] = append(plugins[a], plugin)
			for i, bundle := range resources.Plugins {
				base := bundle.Source.Directory
				if base == "" {
					base = filepath.Join(paths.Packages, fmt.Sprintf("plugin-%d", i))
				}
				candidate, err := filepath.EvalSymlinks(filepath.Join(base, bundle.Source.Path))
				if err != nil {
					return err
				}
				if candidate != root {
					continue
				}
				for _, name := range bundle.Skills {
					source, err := containedClaudePath(root, filepath.Join("skills", name))
					if err != nil {
						return err
					}
					dest := filepath.Join(paths.Skills, name)
					if err := copyClaudeSkill(source, dest); err != nil {
						return err
					}
				}
			}
			if err := loadClaudeMCP(root, a); err != nil {
				return err
			}
		}
	}
	for i, child := range a.SubAgents {
		suffix := filepath.Join("subagents", fmt.Sprint(i))
		if err := materializeDSHPlugins(ctx, child, runtimeconfig.AgentPluginPaths{Packages: filepath.Join(paths.Packages, suffix), Skills: filepath.Join(paths.Skills, suffix), Data: filepath.Join(paths.Data, suffix)}, plugins); err != nil {
			return fmt.Errorf("subagent %q: %w", child.Name, err)
		}
	}
	return nil
}

func containedClaudePath(root, path string) (string, error) {
	if filepath.IsAbs(path) {
		return "", fmt.Errorf("plugin component paths must be relative")
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(root, path))
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("plugin component escapes its package")
	}
	return resolved, nil
}
func copyClaudeSkill(source, dest string) error {
	total, count := int64(0), 0
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		count++
		if count > 2048 {
			return fmt.Errorf("plugin skill exceeds 2048 entries")
		}
		rel, _ := filepath.Rel(source, path)
		target := filepath.Join(dest, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		if !info.Mode().IsRegular() || info.Size() > 4<<20 || total > 16<<20 {
			return fmt.Errorf("plugin skill must contain bounded regular files")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0600)
	})
}
func claudeTreeHash(root string) (string, error) {
	hash := sha256.New()
	var total int64
	count := 0
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		count++
		total += info.Size()
		if !info.Mode().IsRegular() || info.Size() > 4<<20 || total > 64<<20 || count > 8192 {
			return fmt.Errorf("Claude plugin requires bounded regular package files")
		}
		rel, _ := filepath.Rel(root, path)
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		fmt.Fprintf(hash, "%s\x00%x\n", filepath.ToSlash(rel), sum)
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
func loadClaudePlugin(root string) (ClaudePlugin, error) {
	plugin := ClaudePlugin{Root: root, Hooks: map[string][]ClaudeHookRule{}}
	raw, err := os.ReadFile(filepath.Join(root, ".claude-plugin/plugin.json"))
	if err != nil {
		return plugin, err
	}
	var manifest struct {
		Hooks json.RawMessage `json:"hooks"`
	}
	if json.Unmarshal(raw, &manifest) != nil {
		return plugin, fmt.Errorf("invalid Claude plugin manifest")
	}
	files := []string{}
	if len(manifest.Hooks) == 0 {
		if _, err := os.Stat(filepath.Join(root, "hooks/hooks.json")); err == nil {
			files = append(files, "hooks/hooks.json")
		} else if !os.IsNotExist(err) {
			return plugin, err
		}
	} else {
		var path string
		var paths []string
		if json.Unmarshal(manifest.Hooks, &path) == nil {
			files = append(files, path)
		} else if json.Unmarshal(manifest.Hooks, &paths) == nil {
			files = append(files, paths...)
		} else {
			if err := mergeClaudeHooks(&plugin, manifest.Hooks); err != nil {
				return plugin, err
			}
		}
	}
	for _, name := range files {
		path, err := containedClaudePath(root, name)
		if err != nil {
			return plugin, err
		}
		raw, err := os.ReadFile(path)
		if err != nil || len(raw) > 1<<20 {
			return plugin, fmt.Errorf("invalid Claude hooks file")
		}
		if err := mergeClaudeHooks(&plugin, raw); err != nil {
			return plugin, err
		}
	}
	plugin.SHA256, err = claudeTreeHash(root)
	return plugin, err
}
func mergeClaudeHooks(plugin *ClaudePlugin, raw []byte) error {
	var doc struct {
		Hooks map[string][]ClaudeHookRule `json:"hooks"`
	}
	if json.Unmarshal(raw, &doc) != nil || doc.Hooks == nil {
		return fmt.Errorf("Claude hooks require a hooks object")
	}
	supported := map[string]bool{"SessionStart": true, "SessionEnd": true, "UserPromptSubmit": true, "PreToolUse": true, "PermissionRequest": true, "PostToolUse": true, "PostToolUseFailure": true, "Stop": true, "SubagentStart": true, "SubagentStop": true}
	count := 0
	for event, rules := range doc.Hooks {
		if !supported[event] {
			return fmt.Errorf("hook event %q has no DSH lifecycle equivalent", event)
		}
		for _, rule := range rules {
			if len(rule.Matcher) > 512 {
				return fmt.Errorf("hook matcher exceeds 512 characters")
			}
			if rule.Matcher != "*" {
				if _, err := regexp.Compile(rule.Matcher); err != nil {
					return fmt.Errorf("invalid hook matcher")
				}
			}
			for _, hook := range rule.Hooks {
				count++
				if count > 128 || hook.Timeout < 0 || hook.Timeout > 120 {
					return fmt.Errorf("hook count/timeout exceeds bounds")
				}
				switch hook.Type {
				case "command":
					if strings.TrimSpace(hook.Command) == "" || len(hook.Command) > 8192 {
						return fmt.Errorf("invalid hook command")
					}
				case "http":
					if validURL(hook.URL) != nil {
						return fmt.Errorf("invalid hook HTTP URL")
					}
				case "prompt", "agent":
					if hook.Prompt == "" || len(hook.Prompt) > 8192 {
						return fmt.Errorf("invalid hook prompt")
					}
				default:
					return fmt.Errorf("unsupported Claude hook handler %q", hook.Type)
				}
				if hook.Async && hook.Type != "command" {
					return fmt.Errorf("async hooks require command handlers")
				}
			}
		}
		plugin.Hooks[event] = append(plugin.Hooks[event], rules...)
	}
	return nil
}
func loadClaudeMCP(root string, a *configv1.ADKAgentConfig) error {
	path := filepath.Join(root, ".mcp.json")
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || len(data) > 1<<20 {
		return fmt.Errorf("invalid Claude .mcp.json")
	}
	var doc struct {
		Servers map[string]struct {
			Type, Command, URL string
			Args               []string
			Env, Headers       map[string]string
		} `json:"mcpServers"`
	}
	if json.Unmarshal(data, &doc) != nil || doc.Servers == nil {
		return fmt.Errorf("invalid Claude MCP configuration")
	}
	expand := func(value string) string {
		return strings.ReplaceAll(strings.ReplaceAll(value, "${CLAUDE_PLUGIN_ROOT}", root), "${PLUGIN_ROOT}", root)
	}
	names := make([]string, 0, len(doc.Servers))
	for name := range doc.Servers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		s := doc.Servers[name]
		for i, arg := range s.Args {
			s.Args[i] = expand(arg)
		}
		for k, v := range s.Env {
			s.Env[k] = expand(v)
		}
		for k, v := range s.Headers {
			s.Headers[k] = expand(v)
		}
		switch s.Type {
		case "", "stdio":
			command := expand(s.Command)
			if command == "" {
				return fmt.Errorf("missing Claude MCP command")
			}
			a.StdioTools = append(a.StdioTools, &configv1.ADKStdioMCPServerConfig{Command: command, Args: s.Args, Env: s.Env, Dir: root})
		case "http":
			if err := validURL(s.URL); err != nil {
				return err
			}
			a.HttpTools = append(a.HttpTools, &configv1.ADKHTTPMCPServerConfig{Params: &configv1.ADKHTTPConnectionParams{Url: s.URL, Headers: s.Headers}})
		case "sse":
			if err := validURL(s.URL); err != nil {
				return err
			}
			a.SseTools = append(a.SseTools, &configv1.ADKSSEMCPServerConfig{Params: &configv1.ADKSSEConnectionParams{Url: s.URL, Headers: s.Headers}})
		default:
			return fmt.Errorf("unsupported Claude MCP transport")
		}
	}
	return nil
}
