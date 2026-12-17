package adapter

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

type NativePlugin struct {
	Module  string         `json:"module"`
	Config  map[string]any `json:"config"`
	Presets []string       `json:"presets"`
	SHA256  string         `json:"sha256"`
}

func configureNativePlugins(c *Config, getenv func(string) string, depth int) error {
	if depth != 0 || getenv("DSH_CORDIS_PLUGINS") == "" {
		return nil
	}
	if json.Unmarshal([]byte(getenv("DSH_CORDIS_PLUGINS")), &c.NativePlugins) != nil || len(c.NativePlugins) > 32 {
		return fmt.Errorf("DSH_CORDIS_PLUGINS must be an array of at most 32 native plugins")
	}
	seen := map[string]bool{}
	for i := range c.NativePlugins {
		p := &c.NativePlugins[i]
		if !filepath.IsAbs(p.Module) || seen[p.Module] {
			return fmt.Errorf("native plugins require unique absolute installed module paths")
		}
		seen[p.Module] = true
		b, err := os.ReadFile(p.Module)
		if err != nil || len(b) > 1<<20 {
			return fmt.Errorf("native plugin module is unavailable or exceeds 1 MiB")
		}
		hash := sha256.Sum256(b)
		p.SHA256 = hex.EncodeToString(hash[:])
		if len(p.Presets) == 0 {
			p.Presets = []string{"kagent-root"}
		}
	}
	return nil
}
