package adapter

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

func (c Config) modelPolicy() map[string]any {
	return map[string]any{"query": c.Query, "authHeader": c.AuthHeader, "credential": c.Credential, "pricing": c.Pricing, "choices": c.Choices, "provider": c.Provider, "endpoint": c.ModelURL, "api": c.API, "controls": c.Controls, "request": c.RequestParams, "timeoutMs": c.RequestTimeoutMS, "nonStreaming": c.NonStreaming, "tls": c.TLS, "apiKeyPassthrough": c.APIKeyPassthrough, "authPath": c.callerPath()}
}

// Child presets are actual DSH compositions, retained in native session headers
// and subagent descriptors. They do not share the ACP root's scoped MCP clients.
func (c Config) prepareSubAgents(patch *[]map[string]any, rootPolicy map[string]any) error {
	node, err := exec.LookPath("node")
	if err != nil {
		return err
	}
	profiles := map[string]any{}
	for _, row := range *patch {
		if row["id"] == "llm-pi-ai" {
			profiles = row["config"].(map[string]any)["providers"].(map[string]any)
		}
	}
	policies := map[string]any{}
	nodes := map[string]any{}
	rows := []map[string]any{
		{"id": "kagent-agent-presets", "name": "@deepseek-ai/dsh-agent-preset-registry", "config": map[string]any{"default": "kagent-root"}},
		{"id": "kagent-root-preset", "name": "@deepseek-ai/dsh-agent-preset", "config": map[string]any{"id": "kagent-root", "plugins": []any{}}},
	}
	count := 0
	var visit func(Config, string) error
	visit = func(parent Config, id string) error {
		children := []map[string]any{}
		for _, child := range parent.SubAgents {
			count++
			if count > 64 {
				return fmt.Errorf("at most 64 declared subagent configurations are supported")
			}
			childID := fmt.Sprintf("kagent-sub-%d", count)
			cc := child.Config
			children = append(children, map[string]any{"name": child.Name, "description": child.Description, "preset": childID, "provider": childID, "model": cc.Model})
			profile := map[string]any{"api": cc.API, "baseURL": cc.ModelURL, "apiKeyEnv": "DSH_KAGENT_GATEWAY_TOKEN", "models": []any{map[string]any{"id": cc.Model, "contextWindow": cc.ContextWindow, "maxTokens": cc.MaxOutputTokens, "input": []string{"text"}}}, "retryPolicy": map[string]any{"mode": "normal", "maxRetries": 0}}
			if cc.ImageInput {
				profile["models"].([]any)[0].(map[string]any)["input"] = []string{"text", "image"}
			}
			if cc.RequestTimeoutMS > 0 {
				profile["timeoutMs"] = cc.RequestTimeoutMS
				profile["streamIdleTimeoutMs"] = cc.RequestTimeoutMS
			}
			if cc.CacheRetention != "" {
				profile["cacheRetention"] = cc.CacheRetention
			}
			if len(cc.Headers) > 0 {
				profile["headers"] = cc.Headers
			}
			profiles[childID], policies[childID] = profile, cc.modelPolicy()
			policies[childID].(map[string]any)["authPath"] = c.callerPath()
			plugins := []map[string]any{}
			for i, server := range cc.MCPServers {
				spec := map[string]any{}
				for k, v := range server {
					spec[k] = v
				}
				name := fmt.Sprintf("sub%d-mcp%d", count, i)
				spec["name"] = name
				spec["approvalRoot"] = filepath.Join(c.DataDir, "adapter/approval")
				spec["approvalToolsPath"] = filepath.Join(c.DataDir, "adapter", name+"-tools.json")
				spec["statePath"] = filepath.Join(c.DataDir, "adapter/mcp-state", name+".sqlite")
				spec["authPath"] = c.callerPath()
				spec["sampling"] = c.samplingSpec(cc)
				path := filepath.Join(c.DataDir, "adapter", name+".json")
				b, err := json.Marshal(spec)
				if err != nil {
					return err
				}
				if err = os.WriteFile(path, b, 0o600); err != nil {
					return err
				}
				env := map[string]string{}
				for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "no_proxy", "all_proxy", "NODE_USE_ENV_PROXY", "NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "SSL_CERT_DIR", "CURL_CA_BUNDLE"} {
					if value := os.Getenv(key); value != "" {
						env[key] = value
					}
				}
				plugins = append(plugins, map[string]any{"id": name, "name": "@deepseek-ai/dsh-mcp-client", "config": map[string]any{"transport": "stdio", "serverName": name, "command": node, "args": []string{c.runtimeFile("helpers/mcp-bridge.mjs"), path}, "env": env, "cwd": filepath.Join(c.DataDir, "workspace"), "failOnStartupError": true}})
			}
			rows = append(rows, map[string]any{"id": childID, "name": "@deepseek-ai/dsh-agent-preset", "config": map[string]any{"id": childID, "name": child.Name, "description": child.Description, "plugins": plugins}})
			if err := visit(cc, childID); err != nil {
				return err
			}
		}
		approvalServers := []map[string]string{}
		if id == "kagent-root" {
			for i, server := range parent.MCPServers {
				if server["requireApproval"] == true {
					approvalServers = append(approvalServers, map[string]string{"name": server["name"].(string), "toolsPath": filepath.Join(c.DataDir, fmt.Sprintf("adapter/mcp-%d-tools.json", i))})
				}
			}
		} else {
			for i, server := range parent.MCPServers {
				if server["requireApproval"] == true {
					name := fmt.Sprintf("sub%s-mcp%d", id[len("kagent-sub-"):], i)
					approvalServers = append(approvalServers, map[string]string{"name": name, "toolsPath": filepath.Join(c.DataDir, "adapter", name+"-tools.json")})
				}
			}
		}
		if parent.Summary != nil {
			summaryID := id + "-summary"
			sc := parent.Summary
			profiles[summaryID] = map[string]any{"api": sc.API, "baseURL": sc.ModelURL, "apiKeyEnv": "DSH_KAGENT_GATEWAY_TOKEN", "models": []any{map[string]any{"id": sc.Model, "contextWindow": sc.ContextWindow, "maxTokens": sc.MaxOutputTokens, "input": []string{"text"}}}, "headers": sc.Headers, "retryPolicy": map[string]any{"mode": "normal", "maxRetries": 0}}
			policy := sc.modelPolicy()
			policy["authPath"] = c.callerPath()
			policies[summaryID] = policy
			parent.Context.SummaryProvider = summaryID
		}
		var memoryPath string
		if parent.Memory != nil {
			settings := *parent.Memory
			settings.AuthPath, settings.Executable = c.callerPath(), c.HelperExecutable
			settings.StatePath = filepath.Join(c.DataDir, "adapter/memory", id+".sqlite")
			memoryPath = filepath.Join(c.DataDir, "adapter", id+"-memory.json")
			b, err := json.Marshal(settings)
			if err != nil {
				return err
			}
			if err = os.WriteFile(memoryPath, b, 0600); err != nil {
				return err
			}
		}
		remotePaths := []string{}
		for i, remote := range parent.RemoteAgents {
			remote.Executable = c.HelperExecutable
			remote.AuthPath = c.callerPath()
			remote.StatePath = filepath.Join(c.DataDir, "adapter/remote", fmt.Sprintf("%s-%d.sqlite", id, i))
			path := filepath.Join(c.DataDir, "adapter", fmt.Sprintf("%s-remote-%d.json", id, i))
			b, err := json.Marshal(remote)
			if err != nil {
				return err
			}
			if err = os.WriteFile(path, b, 0600); err != nil {
				return err
			}
			remotePaths = append(remotePaths, path)
		}
		plugins := []NativePlugin{}
		for _, plugin := range c.NativePlugins {
			for _, preset := range plugin.Presets {
				if preset == id {
					plugins = append(plugins, plugin)
				}
			}
		}
		nodes[id] = map[string]any{"claudePlugins": parent.ClaudePlugins, "nativePlugins": plugins, "remotePaths": remotePaths, "memoryPath": memoryPath, "context": parent.Context, "instruction": parent.Instruction, "children": children, "skillsDirectory": parent.SkillsDirectory, "approvalServers": approvalServers}
		return nil
	}
	if err := visit(c, "kagent-root"); err != nil {
		return err
	}
	for _, plugin := range c.NativePlugins {
		for _, preset := range plugin.Presets {
			if _, ok := nodes[preset]; !ok {
				return fmt.Errorf("native plugin references an undeclared preset %q", preset)
			}
		}
	}
	rootPolicy["routes"] = policies
	b, err := json.Marshal(nodes)
	if err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(c.DataDir, "adapter/subagents.json"), b, 0o600); err != nil {
		return err
	}
	if len(c.SubAgents) > 0 {
		*patch = append(*patch, map[string]any{"id": "tool-subagent", "disabled": true}, map[string]any{"id": "tool-subagent-fork", "disabled": true}, map[string]any{"id": "tool-workflow", "disabled": true})
	}
	*patch = append(*patch, map[string]any{"insert": rows})
	return nil
}
