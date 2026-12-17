package adapter

import (
	"fmt"
	"github.com/google/uuid"
	"os"
	"path/filepath"
)

func (r *Runner) verifyHookCycle(cycle, native string) error {
	root := filepath.Join(r.cfg.DataDir, "adapter/hooks/cycles", cycle)
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) && len(r.cfg.ClaudePlugins) == 0 {
		return nil
	}
	if err != nil {
		return fmt.Errorf("Hook lifecycle receipt is unavailable")
	}
	if len(entries) > 65 {
		return fmt.Errorf("Hook lifecycle exceeds the declared Agent limit")
	}
	foundRoot := false
	for _, entry := range entries {
		var row struct {
			Version  int    `json:"version"`
			NativeID string `json:"native_id"`
			Preset   string `json:"preset"`
			Phase    string `json:"phase"`
		}
		if err := readPrivateJSON(filepath.Join(root, entry.Name()), &row); err != nil {
			return err
		}
		if _, err := uuid.Parse(row.NativeID); err != nil || row.Version != 1 || row.Phase != "complete" || entry.Name() != row.NativeID+".json" {
			return fmt.Errorf("Hook lifecycle did not settle before Actor suspension")
		}
		if row.Preset == "kagent-root" {
			if row.NativeID != native {
				return fmt.Errorf("Hook root ownership changed")
			}
			foundRoot = true
		} else {
			if _, _, err := r.declaredChild(row.Preset); err != nil {
				return err
			}
		}
	}
	if len(r.cfg.ClaudePlugins) > 0 && !foundRoot {
		return fmt.Errorf("Root hook lifecycle receipt is missing")
	}
	return os.RemoveAll(root)
}
