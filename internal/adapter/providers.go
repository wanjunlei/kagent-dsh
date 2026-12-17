package adapter

import (
	"fmt"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"google.golang.org/protobuf/proto"
	"net/url"
	"strings"
)

// These providers' OpenAI-compatible wire is served by the pinned native SDK.
// Deployment paths, Azure auth and API version remain provider-specific.
func configureAdditionalProvider(c *Config, m *configv1.ADKModelConfig, getenv func(string) string) (*configv1.ADKModelConfig, error) {
	p := &configv1.ADKOpenAI{}
	provider := ""
	switch {
	case m.GetMistral() != nil:
		original := m.GetMistral()
		provider = "Mistral"
		p.BaseUrl = original.BaseUrl
		if p.BaseUrl == "" {
			p.BaseUrl = "https://api.mistral.ai/v1"
		}
		p.MaxTokens, p.Temperature, p.TopP, p.Timeout = original.MaxTokens, original.Temperature, original.TopP, original.Timeout
	case m.GetAzureOpenai() != nil:
		original := m.GetAzureOpenai()
		provider = "AzureOpenAI"
		if original.StrictOutputSchema {
			return nil, fmt.Errorf("dsh does not support strictOutputSchema")
		}
		endpoint, deployment, version := original.Endpoint, original.Deployment, original.ApiVersion
		if endpoint == "" {
			endpoint = getenv("AZURE_OPENAI_ENDPOINT")
		}
		if deployment == "" {
			deployment = m.Model
		}
		if version == "" {
			version = "2024-02-15-preview"
		}
		if endpoint == "" {
			return nil, fmt.Errorf("Azure OpenAI endpoint is required")
		}
		if original.ApiFormat == "responses" {
			p.BaseUrl = strings.TrimRight(endpoint, "/") + "/openai/v1"
			p.ApiFormat = "responses"
			p.MaxCompletionTokens = original.MaxTokens
		} else if original.ApiFormat == "" || original.ApiFormat == "chatCompletions" || original.ApiFormat == "chat_completions" || original.ApiFormat == "chat-completions" {
			p.BaseUrl = strings.TrimRight(endpoint, "/") + "/openai/deployments/" + url.PathEscape(deployment)
			c.Query = map[string]string{"api-version": version}
			p.MaxTokens = original.MaxTokens
		} else {
			return nil, fmt.Errorf("unsupported Azure apiFormat")
		}
		if deployment != "" {
			m = proto.Clone(m).(*configv1.ADKModelConfig)
			m.Model = deployment
		}
		p.Temperature, p.TopP = original.Temperature, original.TopP
	case m.GetFoundry() != nil:
		original := m.GetFoundry()
		provider = "Foundry"
		if original.StrictOutputSchema {
			return nil, fmt.Errorf("dsh does not support strictOutputSchema")
		}
		endpoint, deployment, version := original.Endpoint, original.Deployment, original.ApiVersion
		if endpoint == "" {
			endpoint = getenv("FOUNDRY_ENDPOINT")
		}
		if deployment == "" {
			deployment = getenv("FOUNDRY_DEPLOYMENT")
		}
		if deployment == "" {
			deployment = m.Model
		}
		if version == "" {
			version = getenv("FOUNDRY_API_VERSION")
		}
		if version == "" {
			version = "2024-10-21"
		}
		if endpoint == "" {
			return nil, fmt.Errorf("Foundry endpoint is required")
		}
		if original.ApiFormat == "responses" {
			p.BaseUrl = strings.TrimRight(endpoint, "/") + "/openai/v1"
			p.ApiFormat = "responses"
		} else if original.ApiFormat == "" || original.ApiFormat == "openai" {
			p.BaseUrl = strings.TrimRight(endpoint, "/") + "/openai/deployments/" + url.PathEscape(deployment)
			c.Query = map[string]string{"api-version": version}
		} else {
			return nil, fmt.Errorf("unsupported Foundry apiFormat")
		}
		if deployment != "" {
			m = proto.Clone(m).(*configv1.ADKModelConfig)
			m.Model = deployment
		}
	default:
		return m, nil
	}
	normalized := proto.Clone(m).(*configv1.ADKModelConfig)
	normalized.Provider = &configv1.ADKModelConfig_Openai{Openai: p}
	c.Provider = provider
	if provider == "AzureOpenAI" || provider == "Foundry" {
		c.AuthHeader = "api-key"
		if normalized.Headers == nil {
			normalized.Headers = map[string]string{}
		}
		staticAuth := false
		for key := range normalized.Headers {
			if strings.EqualFold(key, "api-key") || strings.EqualFold(key, "authorization") {
				staticAuth = true
			}
			if strings.EqualFold(key, "authorization") && !normalized.ApiKeyPassthrough {
				c.AuthHeader = "authorization"
			}
		}
		mode := getenv("DSH_AZURE_AUTH_MODE")
		if mode == "" {
			mode = "egress"
		}
		if mode != "egress" && mode != "entra" {
			return nil, fmt.Errorf("DSH_AZURE_AUTH_MODE must be egress or entra")
		}
		if mode == "entra" {
			if normalized.ApiKeyPassthrough || staticAuth {
				return nil, fmt.Errorf("Azure Entra auth cannot combine with passthrough or static auth headers")
			}
			c.Credential = &CredentialSettings{Kind: "azure-entra", Executable: c.HelperExecutable}
			c.AuthHeader = "authorization"
		} else if !staticAuth {
			normalized.Headers["api-key"] = "kagent-egress-placeholder"
		}
		if original := m.GetAzureOpenai(); original != nil && original.Deployment != "" {
			normalized.Model = original.Deployment
		}
		if original := m.GetFoundry(); original != nil && original.Deployment != "" {
			normalized.Model = original.Deployment
		}
	}
	return normalized, nil
}
