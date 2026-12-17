package adapter

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

type nativeApprovalNode struct {
	ID     string `json:"id"`
	Preset string `json:"preset"`
}
type childContinuationKey struct{}

func isChildApproval(kind string) bool  { return kind == "child-mcp" || kind == "child-native" }
func isNativeApproval(kind string) bool { return kind == "native" || kind == "child-native" }

func (r *Runner) declaredChild(preset string) (SubAgent, []string, error) {
	var found SubAgent
	var path []string
	count := 0
	var visit func(Config, []string)
	visit = func(parent Config, ancestors []string) {
		for _, child := range parent.SubAgents {
			count++
			id := fmt.Sprintf("kagent-sub-%d", count)
			chain := append(append([]string{}, ancestors...), id)
			if id == preset {
				found, path = child, chain
			}
			visit(child.Config, chain)
		}
	}
	visit(r.cfg, []string{"kagent-root"})
	if path == nil {
		return found, nil, fmt.Errorf("native approval child is no longer declared")
	}
	return found, path, nil
}

// Use the same preorder and private server names as prepareSubAgents. Never
// resolve a child's approval against a similarly named root MCP configuration.
func (r *Runner) approvalServer(server, tool string) (map[string]any, string, []string, error) {
	var spec map[string]any
	path := ""
	presets := []string{}
	if strings.HasPrefix(server, "sub") {
		count := 0
		var visit func(Config, []string)
		visit = func(parent Config, ancestors []string) {
			for _, child := range parent.SubAgents {
				count++
				id := fmt.Sprintf("kagent-sub-%d", count)
				chain := append(append([]string{}, ancestors...), id)
				for i, s := range child.Config.MCPServers {
					name := fmt.Sprintf("sub%d-mcp%d", count, i)
					if name == server {
						spec = map[string]any{}
						for k, v := range s {
							spec[k] = v
						}
						spec["name"] = name
						spec["child_config"] = child
						spec["child_presets"] = chain
						path = filepath.Join(r.cfg.DataDir, "adapter", name+".json")
						presets = chain
					}
				}
				visit(child.Config, chain)
			}
		}
		visit(r.cfg, []string{"kagent-root"})
	}
	if spec == nil {
		i, err := r.protectedServer(server, tool)
		if err != nil {
			return nil, "", nil, err
		}
		spec = map[string]any{}
		for k, v := range r.cfg.MCPServers[i] {
			spec[k] = v
		}
		path = filepath.Join(r.cfg.DataDir, fmt.Sprintf("adapter/mcp-%d.json", i))
	}
	if spec["requireApproval"] != true {
		return nil, "", nil, fmt.Errorf("server is not approval protected")
	}
	if !allowedMCPName(spec, tool) {
		return nil, "", nil, fmt.Errorf("tool is outside the configured allowlist")
	}
	return spec, path, presets, nil
}

func (r *Runner) validateChildPath(kind, server, tool, root string, path []nativeApprovalNode) error {
	if !isChildApproval(kind) {
		if len(path) > 0 {
			return fmt.Errorf("non-child approval contains child identity")
		}
		return nil
	}
	var presets []string
	var err error
	if kind == "child-native" {
		if !strings.HasPrefix(server, "@native:") {
			return fmt.Errorf("invalid native child server scope")
		}
		_, presets, err = r.declaredChild(strings.TrimPrefix(server, "@native:"))
	} else {
		_, _, presets, err = r.approvalServer(server, tool)
	}
	if err != nil {
		return err
	}
	if len(path) < 2 || len(path) > 9 || len(path) != len(presets) || path[0].ID != root {
		return fmt.Errorf("invalid child approval ancestry")
	}
	seen := map[string]bool{}
	for i, node := range path {
		if _, err := uuid.Parse(node.ID); err != nil || seen[node.ID] || node.Preset != presets[i] {
			return fmt.Errorf("invalid child approval identity")
		}
		seen[node.ID] = true
	}
	return nil
}

func (r *Runner) childContinuation(ctx context.Context, p *pendingApproval, resolution string) (context.Context, func(), error) {
	if !isChildApproval(p.Kind) {
		return ctx, func() {}, nil
	}
	if err := r.validateChildPath(p.Kind, p.Server, p.Tool, p.NativeID, p.NativePath); err != nil {
		return ctx, func() {}, err
	}
	path := filepath.Join(r.approvalRoot(), "child-continuation-"+uuid.NewString()+".json")
	if err := atomicJSON(path, map[string]any{"version": 1, "request_id": p.Request.ID, "native_path": p.NativePath, "resolution": resolution}); err != nil {
		return ctx, func() {}, err
	}
	return context.WithValue(ctx, childContinuationKey{}, path), func() { _ = os.Remove(path) }, nil
}
