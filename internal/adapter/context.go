package adapter

import (
	"encoding/json"
	"fmt"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"io"
	"slices"
	"strconv"
	"strings"
)

type ContextSettings struct {
	Interval        int64  `json:"interval"`
	Overlap         int64  `json:"overlap"`
	TokenThreshold  int64  `json:"tokenThreshold"`
	Retain          int64  `json:"retain"`
	Prompt          string `json:"prompt"`
	SummaryProvider string `json:"summaryProvider,omitempty"`
	SummaryModel    string `json:"summaryModel,omitempty"`
	MaxTokens       int64  `json:"maxTokens"`
	TimeoutMS       int64  `json:"timeoutMs"`
}

func configureContext(cfg *Config, a *configv1.ADKAgentConfig, getenv func(string) string) error {
	settings := a.GetContextConfig().GetCompaction()
	if raw := getenv("DSH_CONTEXT_COMPACTION"); raw != "" {
		if settings != nil {
			return fmt.Errorf("DSH_CONTEXT_COMPACTION cannot combine with compiled context compaction")
		}
		var override *struct {
			Enabled            *bool  `json:"enabled"`
			CompactionInterval *int64 `json:"compactionInterval"`
			OverlapSize        *int64 `json:"overlapSize"`
			TokenThreshold     *int64 `json:"tokenThreshold"`
			EventRetentionSize *int64 `json:"eventRetentionSize"`
			PromptTemplate     string `json:"promptTemplate"`
		}
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.DisallowUnknownFields()
		if len(raw) > 65536 || decoder.Decode(&override) != nil || override == nil {
			return fmt.Errorf("DSH_CONTEXT_COMPACTION requires a bounded compaction settings object")
		}
		var trailing any
		if decoder.Decode(&trailing) != io.EOF {
			return fmt.Errorf("DSH_CONTEXT_COMPACTION contains trailing JSON")
		}
		if override.Enabled != nil && !*override.Enabled {
			if override.CompactionInterval != nil || override.OverlapSize != nil || override.TokenThreshold != nil || override.EventRetentionSize != nil || override.PromptTemplate != "" {
				return fmt.Errorf("disabled DSH_CONTEXT_COMPACTION cannot carry compaction settings")
			}
			return nil
		}
		settings = &configv1.ADKCompressionConfig{CompactionInterval: override.CompactionInterval, OverlapSize: override.OverlapSize, TokenThreshold: override.TokenThreshold, EventRetentionSize: override.EventRetentionSize, PromptTemplate: override.PromptTemplate}
		if settings.CompactionInterval == nil && settings.TokenThreshold == nil {
			interval := int64(8)
			settings.CompactionInterval = &interval
			if settings.OverlapSize == nil {
				overlap := int64(2)
				settings.OverlapSize = &overlap
			}
		}
		if settings.GetCompactionInterval() == 0 && settings.GetTokenThreshold() == 0 {
			return fmt.Errorf("DSH_CONTEXT_COMPACTION must enable an interval or token threshold")
		}
	}
	if settings == nil {
		return nil
	}
	c := &ContextSettings{TimeoutMS: 60000, Interval: settings.GetCompactionInterval(), Overlap: settings.GetOverlapSize(), TokenThreshold: settings.GetTokenThreshold(), Retain: settings.GetEventRetentionSize(), Prompt: settings.GetPromptTemplate(), MaxTokens: min(cfg.MaxOutputTokens, 8192)}
	if value := getenv("DSH_CONTEXT_SUMMARY_TIMEOUT_SECONDS"); value != "" {
		seconds, err := strconv.ParseInt(value, 10, 64)
		if err != nil || seconds < 1 || seconds > 86400 {
			return fmt.Errorf("DSH_CONTEXT_SUMMARY_TIMEOUT_SECONDS must be 1..86400")
		}
		c.TimeoutMS = seconds * 1000
	}
	if c.Interval < 0 || c.Interval > 1024 || c.Overlap < 0 || c.Overlap >= c.Interval && c.Overlap != 0 || c.TokenThreshold < 0 || c.Retain < 0 || c.Retain > 32768 || len(c.Prompt) > 65536 {
		return fmt.Errorf("invalid context compaction bounds")
	}
	if (c.TokenThreshold > 0) != (c.Retain > 0) {
		return fmt.Errorf("tokenThreshold and eventRetentionSize must be enabled together")
	}
	if settings.GetSummarizerModel() != nil {
		summary, err := configure(&configv1.ADKConfig{Agent: &configv1.ADKAgentConfig{Model: settings.SummarizerModel}}, getenv, 1)
		if err != nil {
			return fmt.Errorf("context summarizer: %w", err)
		}
		cfg.Summary = &summary
		c.SummaryModel = summary.Model
		c.MaxTokens = min(summary.MaxOutputTokens, 8192)
	}
	cfg.Context = c
	return nil
}
func (c Config) needsProfiles() bool {
	return len(c.SubAgents) > 0 || c.SkillsDirectory != "" || c.ToolMode == "ptc" || c.Context != nil || c.Memory != nil || c.FileTools != nil || len(c.RemoteAgents) > 0 || len(c.NativePlugins) > 0 || len(c.ClaudePlugins) > 0 || slices.Contains(c.MCPExtensions, "elicitation") || slices.Contains(c.MCPExtensions, "sampling") || slices.Contains(c.MCPExtensions, "roots") || slices.Contains(c.MCPExtensions, "wait")
}
func (c Config) hasContext() bool {
	if c.Context != nil {
		return true
	}
	for _, child := range c.SubAgents {
		if child.Config.hasContext() {
			return true
		}
	}
	return false
}
