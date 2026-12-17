package adapter

import (
	"encoding/json"
	"fmt"
	"path/filepath"
)

type FileToolSettings struct {
	MediaConverters    map[string][]string `json:"mediaConverters"`
	DocumentConverters map[string][]string `json:"documentConverters"`
	TimeoutMS          int64               `json:"timeoutMs"`
}

func configureFileTools(c *Config, getenv func(string) string) error {
	enabled := getenv("DSH_FILE_TOOLS")
	if enabled != "" && enabled != "true" && enabled != "false" {
		return fmt.Errorf("DSH_FILE_TOOLS must be true or false")
	}
	if enabled == "false" {
		return nil
	}
	script := getenv("DSH_CONVERTER_SCRIPT")
	if script == "" {
		script = c.runtimeFile("converters/dsh-convert.py")
	}
	if !filepath.IsAbs(script) {
		return fmt.Errorf("DSH_CONVERTER_SCRIPT must be absolute")
	}
	settings := &FileToolSettings{TimeoutMS: 60000, MediaConverters: map[string][]string{}, DocumentConverters: map[string][]string{}}
	for _, kind := range []string{"audio", "video"} {
		settings.MediaConverters[kind] = []string{"/usr/bin/python3", script, "--kind", kind}
	}
	for _, kind := range []string{"doc", "xls", "ppt"} {
		settings.DocumentConverters[kind] = []string{"/usr/bin/python3", script, "--kind", "office", "--format", kind}
	}
	settings.DocumentConverters["ocr"] = []string{"/usr/bin/python3", script, "--kind", "ocr"}
	if value := getenv("DSH_MEDIA_CONVERTERS"); value != "" {
		settings.MediaConverters = map[string][]string{}
		if err := json.Unmarshal([]byte(value), &settings.MediaConverters); err != nil {
			return fmt.Errorf("DSH_MEDIA_CONVERTERS requires an object of audio/video command arrays")
		}
		for kind, argv := range settings.MediaConverters {
			if kind != "audio" && kind != "video" || len(argv) < 1 || len(argv) > 32 || !filepath.IsAbs(argv[0]) {
				return fmt.Errorf("Media converter requires audio/video and an absolute installed executable")
			}
			size := 0
			for _, arg := range argv {
				size += len(arg)
			}
			if size > 8192 {
				return fmt.Errorf("Media converter command exceeds 8 KiB")
			}
		}
	}
	if value := getenv("DSH_DOCUMENT_CONVERTERS"); value != "" {
		settings.DocumentConverters = map[string][]string{}
		if json.Unmarshal([]byte(value), &settings.DocumentConverters) != nil {
			return fmt.Errorf("DSH_DOCUMENT_CONVERTERS requires an object of doc/xls/ppt/ocr command arrays")
		}
		for kind, argv := range settings.DocumentConverters {
			if kind != "doc" && kind != "xls" && kind != "ppt" && kind != "ocr" {
				return fmt.Errorf("unknown document converter kind")
			}
			if len(argv) < 1 || len(argv) > 32 || !filepath.IsAbs(argv[0]) {
				return fmt.Errorf("document converter requires an absolute installed executable")
			}
			size := 0
			for _, arg := range argv {
				size += len(arg)
			}
			if size > 8192 {
				return fmt.Errorf("document converter command exceeds 8 KiB")
			}
		}
	}
	c.FileTools = settings
	return nil
}
