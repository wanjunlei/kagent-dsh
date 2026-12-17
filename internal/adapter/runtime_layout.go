package adapter

import (
	"fmt"
	"path/filepath"
)

const defaultRuntimeDir = "/opt/dsh/runtime"

// Runtime resources have distinct entrypoints; internal modules are not launched
// as processes. A custom plugin can share the packaged resources via RuntimeDir.
func configureRuntimeLayout(c *Config, getenv func(string) string) error {
	c.RuntimeDir = getenv("DSH_RUNTIME_DIR")
	if c.RuntimeDir != "" && !filepath.IsAbs(c.RuntimeDir) {
		return fmt.Errorf("DSH_RUNTIME_DIR must be absolute")
	}
	root := c.RuntimeDir
	if root == "" {
		root = defaultRuntimeDir
	}
	c.PluginPath = filepath.Join(root, "plugins", "kagent.mjs")
	if path := getenv("DSH_INSTRUCTIONS_PLUGIN"); path != "" {
		if !filepath.IsAbs(path) {
			return fmt.Errorf("DSH_INSTRUCTIONS_PLUGIN must be absolute")
		}
		c.PluginPath = path
	}
	return nil
}

func (c Config) runtimeDir() string {
	if c.RuntimeDir != "" {
		return filepath.Clean(c.RuntimeDir)
	}
	dir := filepath.Dir(c.PluginPath)
	if filepath.Base(dir) == "plugins" {
		return filepath.Dir(dir)
	}
	// The container retains the former plugin entrypoint as a compatibility
	// symlink. Its resources still live under the structured runtime directory.
	return filepath.Join(dir, "runtime")
}

func (c Config) runtimeFile(relative string) string {
	return filepath.Join(c.runtimeDir(), relative)
}
