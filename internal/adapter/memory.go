package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kagent-dev/kagent/go/adk/pkg/embedding"
	"github.com/kagent-dev/kagent/go/adk/pkg/models"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
)

type MemorySettings struct {
	TTLDays    int64                        `json:"ttlDays"`
	Embedding  *configv1.ADKEmbeddingConfig `json:"embedding"`
	AuthPath   string                       `json:"authPath,omitempty"`
	Executable string                       `json:"executable"`
	StatePath  string                       `json:"statePath"`
}

func configureMemory(c *Config, a *configv1.ADKAgentConfig) error {
	m := a.GetMemory()
	if m == nil {
		return nil
	}
	e := m.GetEmbedding()
	if e == nil || e.Model == "" {
		return fmt.Errorf("memory requires an explicit embedding model")
	}
	switch e.Provider {
	case "", "openai", "azure_openai", "ollama", "gemini", "vertex_ai", "bedrock", "foundry":
	default:
		return fmt.Errorf("unknown memory embedding provider %q", e.Provider)
	}
	if e.GetTlsCaCertPath() != "" && !filepath.IsAbs(e.GetTlsCaCertPath()) {
		return fmt.Errorf("embedding CA path must be absolute")
	}
	days := m.TtlDays
	if days == 0 {
		days = 15
	}
	if days < 1 || days > 106751 {
		return fmt.Errorf("memory ttlDays must be 1..106751")
	}
	c.Memory = &MemorySettings{TTLDays: days, Embedding: e}
	return nil
}

// RunEmbeddingHelper is a short-lived, stdin/stdout-only adapter subprocess.
// It reuses kagent's provider clients; no session or memory reaches the platform.
func RunEmbeddingHelper(path string, input io.Reader, output io.Writer) error {
	b, err := os.ReadFile(path)
	if err != nil || len(b) > 65536 {
		return fmt.Errorf("invalid private embedding configuration")
	}
	var settings MemorySettings
	if json.Unmarshal(b, &settings) != nil || settings.Embedding == nil {
		return fmt.Errorf("invalid embedding configuration")
	}
	var request struct {
		Texts []string `json:"texts"`
	}
	decoder := json.NewDecoder(io.LimitReader(input, 1<<20))
	if decoder.Decode(&request) != nil || len(request.Texts) < 1 || len(request.Texts) > 32 {
		return fmt.Errorf("invalid embedding request")
	}
	for _, text := range request.Texts {
		if len(text) == 0 || len(text) > 65536 {
			return fmt.Errorf("invalid embedding text length")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if settings.Embedding.ApiKeyPassthrough {
		b, err = os.ReadFile(settings.AuthPath)
		var auth struct {
			Bearer string `json:"bearer"`
		}
		if err != nil || json.Unmarshal(b, &auth) != nil || auth.Bearer == "" {
			return fmt.Errorf("embedding requires current caller credential")
		}
		ctx = context.WithValue(ctx, models.BearerTokenKey, auth.Bearer)
	}
	// openai-go concatenates paths onto BaseURL. A root without the trailing
	// slash would silently send /v1embeddings instead of /v1/embeddings.
	if settings.Embedding.BaseUrl != "" {
		settings.Embedding.BaseUrl = strings.TrimRight(settings.Embedding.BaseUrl, "/") + "/"
	}
	client, err := embedding.New(embedding.Config{EmbeddingConfig: settings.Embedding})
	if err != nil {
		return fmt.Errorf("embedding provider configuration failed")
	}
	vectors, err := client.Generate(ctx, request.Texts)
	if err != nil || len(vectors) != len(request.Texts) {
		return fmt.Errorf("embedding provider did not return all requested vectors")
	}
	for _, vector := range vectors {
		if len(vector) != 768 {
			return fmt.Errorf("invalid embedding dimensions")
		}
		for _, v := range vector {
			if math.IsInf(float64(v), 0) || math.IsNaN(float64(v)) {
				return fmt.Errorf("invalid embedding values")
			}
		}
	}
	return json.NewEncoder(output).Encode(map[string]any{"vectors": vectors})
}
