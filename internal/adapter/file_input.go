package adapter

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	"os"
	"path/filepath"
	"strings"
)

type admittedFile struct {
	Data      string `json:"data"`
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	Digest    string `json:"digest"`
}

func (c Config) fileBlocks(blocks []map[string]any) ([]map[string]any, []admittedFile, error) {
	wire := []map[string]any{}
	files := []admittedFile{}
	total := 0
	for _, block := range blocks {
		if block["type"] != "file" {
			wire = append(wire, block)
			continue
		}
		if !c.FileInput {
			return nil, nil, fmt.Errorf("Native file input is disabled")
		}
		data, ok := block["data"].(string)
		if !ok || len(data) > 12<<20 {
			return nil, nil, fmt.Errorf("Invalid file input encoding")
		}
		raw, err := base64.StdEncoding.Strict().DecodeString(data)
		total += len(raw)
		if err != nil || len(raw) == 0 || total > maxAttachmentBytes {
			return nil, nil, fmt.Errorf("File input exceeds the 8 MiB bound")
		}
		name, _ := block["name"].(string)
		name = filepath.Base(name)
		if name == "" || name == "." || name == "/" || len(name) > 255 {
			return nil, nil, fmt.Errorf("Invalid file display name")
		}
		media, _ := block["mimeType"].(string)
		files = append(files, admittedFile{Data: data, Name: name, MediaType: media, Digest: fmt.Sprintf("%x", sha256.Sum256(raw))})
		label, _ := json.Marshal(map[string]any{"name": name, "media_type": media, "bytes": len(raw)})
		wire = append(wire, map[string]any{"type": "text", "text": "User supplied a file. The original bytes will be admitted to the native attachment store; this label does not claim the contents have been interpreted: " + string(label)})
	}
	return wire, files, nil
}
func (c Config) fileManifestPath() string {
	return filepath.Join(c.DataDir, "adapter", "file-admission-"+uuid.NewString()+".json")
}
func verifyFileReceipt(path, native string, files []admittedFile) error {
	var receipt struct {
		Version  int    `json:"version"`
		NativeID string `json:"native_id"`
		Files    []struct {
			Digest string `json:"digest"`
			ID     string `json:"attachment_id"`
		} `json:"files"`
	}
	if readPrivateJSON(path+".ack", &receipt) != nil || receipt.Version != 1 || receipt.NativeID != native || len(receipt.Files) != len(files) {
		return fmt.Errorf("Native file admission did not commit its receipt")
	}
	for i, file := range receipt.Files {
		if file.Digest != files[i].Digest || file.ID != "sha256:"+file.Digest || len(file.ID) != 71 {
			return fmt.Errorf("Native file bytes do not match the original upload")
		}
	}
	return nil
}
func fileInputEnv(environment []string, path string) []string {
	for i, value := range environment {
		if strings.HasPrefix(value, "DSH_KAGENT_FILE_INPUT=") {
			environment[i] = "DSH_KAGENT_FILE_INPUT=" + path
		}
	}
	return environment
}
func removeFileManifest(path string) { _ = os.Remove(path); _ = os.Remove(path + ".ack") }
