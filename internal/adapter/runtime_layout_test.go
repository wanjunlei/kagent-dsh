package adapter

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestRuntimeLayout(t *testing.T) {
	for _, tc := range []struct {
		name, root, plugin, wantRoot, wantPlugin string
		invalid                                  bool
	}{
		{"default", "", "", "/opt/dsh/runtime", "/opt/dsh/runtime/plugins/kagent.mjs", false},
		{"custom-root", "/srv/dsh", "", "/srv/dsh", "/srv/dsh/plugins/kagent.mjs", false},
		{"plugin-tree", "", "/srv/agent/runtime/plugins/custom.mjs", "/srv/agent/runtime", "/srv/agent/runtime/plugins/custom.mjs", false},
		{"separate-plugin", "/opt/dsh/runtime", "/config/custom.mjs", "/opt/dsh/runtime", "/config/custom.mjs", false},
		{"legacy-entry", "", "/opt/dsh/kagent-instructions.mjs", "/opt/dsh/runtime", "/opt/dsh/kagent-instructions.mjs", false},
		{"relative-root", "runtime", "", "", "", true},
		{"relative-plugin", "", "plugins/custom.mjs", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c Config
			err := configureRuntimeLayout(&c, func(key string) string {
				if key == "DSH_RUNTIME_DIR" {
					return tc.root
				}
				if key == "DSH_INSTRUCTIONS_PLUGIN" {
					return tc.plugin
				}
				return ""
			})
			if tc.invalid {
				if err == nil {
					t.Fatal("relative runtime resource accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.runtimeDir() != tc.wantRoot || c.PluginPath != tc.wantPlugin {
				t.Fatalf("layout changed: root=%q plugin=%q", c.runtimeDir(), c.PluginPath)
			}
			for _, relative := range []string{"helpers/mcp-bridge.mjs", "helpers/remote-resume.mjs", "plugins/compaction.mjs", "converters/dsh-convert.py"} {
				path := c.runtimeFile(relative)
				if !filepath.IsAbs(path) || !strings.HasPrefix(path, tc.wantRoot+string(filepath.Separator)) {
					t.Fatalf("resource outside configured tree: %s", path)
				}
			}
		})
	}
}
