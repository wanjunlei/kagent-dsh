package adapter

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/kagent-dev/kagent/go/adk/pkg/models"
)

func (c Config) callerPath() string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("dsh-kagent-caller-%x.json", sha256.Sum256([]byte(c.DataDir))))
}
func (c Config) callerRequirements() (bool, []string) {
	required := c.APIKeyPassthrough
	names := map[string]bool{}
	var visit func(Config)
	visit = func(config Config) {
		required = required || config.APIKeyPassthrough
		for _, remote := range config.RemoteAgents {
			staticAuth := false
			for key := range remote.Headers {
				staticAuth = staticAuth || strings.EqualFold(key, "authorization")
			}
			required = required || remote.TokenPassthrough && !staticAuth
		}
		if config.Memory != nil {
			required = required || config.Memory.Embedding.ApiKeyPassthrough
		}
		for _, server := range config.MCPServers {
			required = required || server["tokenPassthrough"] == true
			allowed, _ := server["allowedHeaders"].([]string)
			for _, name := range allowed {
				names[strings.ToLower(name)] = true
			}
		}
		if config.Summary != nil {
			visit(*config.Summary)
		}
		for _, child := range config.SubAgents {
			visit(child.Config)
		}
	}
	visit(c)
	out := []string{}
	for name := range names {
		out = append(out, name)
	}
	return required, out
}
func (r *Runner) prepareCaller(ctx context.Context) (func(), error) {
	required, names := r.cfg.callerRequirements()
	if !required && len(names) == 0 {
		return func() {}, nil
	}
	token := models.BearerTokenFromContext(ctx)
	if required && (token == "" || len(token) > 65536) {
		return nil, fmt.Errorf("configured passthrough requires a caller bearer credential")
	}
	headers := map[string]string{}
	if call, ok := a2asrv.CallContextFrom(ctx); ok && call.ServiceParams() != nil {
		for _, name := range names {
			if values, ok := call.ServiceParams().Get(name); ok && len(values) > 0 {
				headers[name] = values[0]
			}
		}
	}
	path := r.cfg.callerPath()
	if err := atomicJSON(path, map[string]any{"bearer": token, "headers": headers}); err != nil {
		return nil, fmt.Errorf("prepare private caller context: %w", err)
	}
	return func() { _ = os.Remove(path) }, nil
}
