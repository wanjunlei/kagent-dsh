package adapter

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
)

const DSHVersion = "0.2.1-rc.5"

type Config struct {
	Memory              *MemorySettings
	HelperExecutable    string
	Choices             int64
	Pricing             map[string]any
	Credential          *CredentialSettings
	Query               map[string]string
	AuthHeader          string
	NativePlugins       []NativePlugin
	ClaudePlugins       []ClaudePlugin
	HookAgentMaxSteps   int
	CloseTimeout        time.Duration
	FileInput           bool
	FileTools           *FileToolSettings
	RemoteAgents        []RemoteSettings
	Context             *ContextSettings
	Summary             *Config
	APIKeyPassthrough   bool
	TLS                 map[string]any
	PTCContinuation     string
	UserQuestions       bool
	ToolMode            string
	DataDir             string
	Executable          string
	RuntimeDir          string
	PluginPath          string
	Model               string
	ModelURL            string
	API                 string
	Instruction         string
	Headers             map[string]string
	MCPServers          []map[string]any
	MCPExtensions       []string
	NativeApprovalTools []string
	PermissionDecision  string
	TurnTimeout         time.Duration
	Provider            string
	Controls            map[string]any
	RequestParams       map[string]any
	RequestTimeoutMS    int64
	NonStreaming        bool
	MaxOutputTokens     int64
	ContextWindow       int64
	Reasoning           string
	CacheRetention      string
	ImageInput          bool
	SubAgents           []SubAgent
	SkillsDirectory     string
}

func Configure(compiled *configv1.ADKConfig, getenv func(string) string) (Config, error) {
	return configure(compiled, getenv, 0)
}

type SubAgent struct {
	Name, Description string
	Config            Config
}

func configure(compiled *configv1.ADKConfig, getenv func(string) string, depth int) (Config, error) {
	cfg := Config{DataDir: "/data", Executable: "/opt/dsh/node_modules/.bin/dsh", API: "openai-completions", Provider: "OpenAI", PermissionDecision: "deny", TurnTimeout: 10 * time.Minute, MaxOutputTokens: 8192, ContextWindow: 131072, Controls: map[string]any{}, RequestParams: map[string]any{}}
	if err := configureRuntimeLayout(&cfg, getenv); err != nil {
		return cfg, err
	}
	cfg.UserQuestions = true
	cfg.FileInput = true
	cfg.HookAgentMaxSteps = 8
	cfg.CloseTimeout = 120 * time.Second
	for key, target := range map[string]*int{"DSH_HOOK_AGENT_MAX_STEPS": &cfg.HookAgentMaxSteps} {
		if value := getenv(key); value != "" {
			number, err := strconv.Atoi(value)
			if err != nil || number < 1 || number > 64 {
				return cfg, fmt.Errorf("%s must be 1..64", key)
			}
			*target = number
		}
	}
	if value := getenv("DSH_CLOSE_TIMEOUT_SECONDS"); value != "" {
		number, err := strconv.Atoi(value)
		if err != nil || number < 1 || number > 600 {
			return cfg, fmt.Errorf("DSH_CLOSE_TIMEOUT_SECONDS must be 1..600")
		}
		cfg.CloseTimeout = time.Duration(number) * time.Second
	}
	if value := getenv("DSH_FILE_INPUT"); value != "" {
		if value != "true" && value != "false" {
			return cfg, fmt.Errorf("DSH_FILE_INPUT must be true or false")
		}
		cfg.FileInput = value == "true"
	}
	if value := getenv("DSH_MODEL_PRICING"); value != "" {
		if err := json.Unmarshal([]byte(value), &cfg.Pricing); err != nil {
			return cfg, fmt.Errorf("invalid DSH_MODEL_PRICING JSON")
		}
		for key, value := range cfg.Pricing {
			if key == "currency" {
				if code, ok := value.(string); !ok || !regexp.MustCompile(`^[A-Z]{3}$`).MatchString(code) {
					return cfg, fmt.Errorf("pricing requires an uppercase currency code")
				}
				continue
			}
			switch key {
			case "input", "output", "cacheRead", "cacheWrite":
			default:
				return cfg, fmt.Errorf("unknown pricing field")
			}
			if price, ok := value.(float64); !ok || price < 0 || price > 1e9 {
				return cfg, fmt.Errorf("invalid per-million-token price")
			}
		}
		if len(cfg.Pricing) != 5 {
			return cfg, fmt.Errorf("pricing requires currency, input, output, cacheRead and cacheWrite prices per million tokens")
		}
	}
	for name, target := range map[string]*string{"DSH_DATA_DIR": &cfg.DataDir, "DSH_EXECUTABLE": &cfg.Executable, "DSH_PERMISSION_DECISION": &cfg.PermissionDecision} {
		if v := getenv(name); v != "" {
			*target = v
		}
	}
	if err := configureFileTools(&cfg, getenv); err != nil {
		return cfg, err
	}
	cfg.HelperExecutable = getenv("DSH_ADAPTER_EXECUTABLE")
	if cfg.HelperExecutable == "" {
		cfg.HelperExecutable = "/usr/local/bin/dsh-kagent"
	}
	if !filepath.IsAbs(cfg.HelperExecutable) {
		return cfg, fmt.Errorf("DSH_ADAPTER_EXECUTABLE must be absolute")
	}
	if err := configureNativePlugins(&cfg, getenv, depth); err != nil {
		return cfg, err
	}
	if !filepath.IsAbs(cfg.DataDir) || !filepath.IsAbs(cfg.Executable) || !filepath.IsAbs(cfg.PluginPath) {
		return cfg, fmt.Errorf("DSH paths must be absolute")
	}
	if cfg.PermissionDecision != "deny" && cfg.PermissionDecision != "allow-once" {
		return cfg, fmt.Errorf("DSH_PERMISSION_DECISION must be deny or allow-once")
	}
	cfg.ToolMode = getenv("DSH_TOOL_MODE")
	if cfg.ToolMode == "" {
		cfg.ToolMode = "native"
	}
	if cfg.ToolMode != "native" && cfg.ToolMode != "ptc" {
		return cfg, fmt.Errorf("DSH_TOOL_MODE must be native or ptc")
	}
	features := getenv("DSH_MCP_EXTENSIONS")
	if features == "" {
		features = "prompts,resources,tasks"
	}
	if features != "none" {
		seen := map[string]bool{}
		for _, name := range strings.Split(features, ",") {
			if (name != "prompts" && name != "resources" && name != "tasks" && name != "modern" && name != "elicitation" && name != "sampling" && name != "roots" && name != "wait") || seen[name] {
				return cfg, fmt.Errorf("DSH_MCP_EXTENSIONS must contain unique prompts,resources,tasks,modern,elicitation,sampling,roots,wait or none")
			}
			seen[name] = true
			cfg.MCPExtensions = append(cfg.MCPExtensions, name)
		}
	}
	cfg.PTCContinuation = getenv("DSH_PTC_AFTER_APPROVAL")
	if cfg.PTCContinuation == "" {
		cfg.PTCContinuation = "report-only"
	}
	if cfg.PTCContinuation != "report-only" && cfg.PTCContinuation != "continue" {
		return cfg, fmt.Errorf("DSH_PTC_AFTER_APPROVAL must be report-only or continue")
	}
	if value := getenv("DSH_USER_QUESTIONS"); value != "" {
		if value != "true" && value != "false" {
			return cfg, fmt.Errorf("DSH_USER_QUESTIONS must be true or false")
		}
		cfg.UserQuestions = value == "true"
	}
	if value := getenv("DSH_NATIVE_APPROVAL_TOOLS"); value != "" {
		seen := map[string]bool{}
		for _, name := range strings.Split(value, ",") {
			name = strings.TrimSpace(name)
			if !nativeApprovalName(name) || seen[name] {
				return cfg, fmt.Errorf("DSH_NATIVE_APPROVAL_TOOLS must contain unique supported native tool names")
			}
			seen[name] = true
			cfg.NativeApprovalTools = append(cfg.NativeApprovalTools, name)
		}
	}
	if v := getenv("DSH_TURN_TIMEOUT_SECONDS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 86400 {
			return cfg, fmt.Errorf("DSH_TURN_TIMEOUT_SECONDS must be 1..86400")
		}
		cfg.TurnTimeout = time.Duration(n) * time.Second
	}
	if v := getenv("DSH_MODEL_REQUEST_TIMEOUT_SECONDS"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 || n > 86400 {
			return cfg, fmt.Errorf("DSH_MODEL_REQUEST_TIMEOUT_SECONDS must be 1..86400")
		}
		cfg.RequestTimeoutMS = n * 1000
	}
	a := compiled.GetAgent()
	if a == nil || depth > 8 {
		return cfg, fmt.Errorf("agent configuration is required; declared subagent depth must not exceed 8")
	}
	if mode := getenv("DSH_MODEL_INPUT_MODALITIES"); mode != "" {
		if mode != "text" && mode != "text,image" {
			return cfg, fmt.Errorf("DSH_MODEL_INPUT_MODALITIES must be text or text,image")
		}
		cfg.ImageInput = mode == "text,image"
	}
	cfg.NonStreaming = a.Stream != nil && !a.GetStream()
	cfg.Instruction = a.GetInstruction()
	cfg.SkillsDirectory = a.GetSkillsDirectory()
	if cfg.SkillsDirectory != "" && !filepath.IsAbs(cfg.SkillsDirectory) {
		return cfg, fmt.Errorf("skills_directory must be absolute")
	}
	if a.GetAgentPlugins() != nil {
		return cfg, fmt.Errorf("agent plugin resources must pass ConfigureRuntime materialization")
	}
	if err := configureRemote(&cfg, a, getenv, depth); err != nil {
		return cfg, err
	}
	if err := configureMemory(&cfg, a); err != nil {
		return cfg, err
	}
	if a.GetOutput() != nil {
		return cfg, fmt.Errorf("dsh does not support outputSchema or outputSchemaFrom")
	}
	m := a.GetModel()
	if m != nil {
		var err error
		m, err = configureAdditionalProvider(&cfg, m, getenv)
		if err != nil {
			return cfg, err
		}
		p := m.GetOpenai()
		cfg.APIKeyPassthrough = m.GetApiKeyPassthrough()
		cfg.TLS = compileTLS(m.GetTlsInsecureSkipVerify(), m.GetTlsDisableSystemCas(), m.GetTlsCaCertPath())
		if m.GetTlsCaCertPath() != "" && !filepath.IsAbs(m.GetTlsCaCertPath()) {
			return cfg, fmt.Errorf("model TLS CA path must be absolute")
		}
		if p.GetTokenExchange() != nil {
			gdch := p.GetTokenExchange().GetGdchServiceAccount()
			if gdch == nil || !filepath.IsAbs(gdch.ServiceAccountPath) || gdch.Audience == "" || cfg.APIKeyPassthrough {
				return cfg, fmt.Errorf("GDCH token exchange requires an absolute service-account path and audience, without API key passthrough")
			}
			cfg.Credential = &CredentialSettings{Kind: "gdch", ServiceAccountPath: gdch.ServiceAccountPath, Audience: gdch.Audience, Executable: cfg.HelperExecutable}
		}
		if p != nil {
			if p.StrictOutputSchema {
				return cfg, fmt.Errorf("strict output schema is not supported")
			}
			if p.N != nil {
				if p.GetN() < 1 || p.GetN() > 16 {
					return cfg, fmt.Errorf("model n must be 1..16")
				}
				cfg.Choices = p.GetN()
				cfg.RequestParams["n"] = p.GetN()
			}
			if p.MaxTokens != nil && p.MaxCompletionTokens != nil {
				return cfg, fmt.Errorf("set only one of maxTokens and maxCompletionTokens")
			}
			if p.Temperature != nil {
				cfg.Controls["temperature"] = p.GetTemperature()
			}
			if p.MaxTokens != nil {
				cfg.Controls["maxTokens"] = p.GetMaxTokens()
				cfg.RequestParams["max_tokens"] = p.GetMaxTokens()
			}
			if p.MaxCompletionTokens != nil {
				cfg.Controls["maxTokens"] = p.GetMaxCompletionTokens()
				cfg.RequestParams["max_completion_tokens"] = p.GetMaxCompletionTokens()
			}
			if p.TopP != nil {
				cfg.RequestParams["top_p"] = p.GetTopP()
			}
			if p.FrequencyPenalty != nil {
				cfg.RequestParams["frequency_penalty"] = p.GetFrequencyPenalty()
			}
			if p.PresencePenalty != nil {
				cfg.RequestParams["presence_penalty"] = p.GetPresencePenalty()
			}
			if p.Seed != nil {
				cfg.RequestParams["seed"] = p.GetSeed()
			}
			if p.ReasoningEffort != nil {
				cfg.Reasoning = p.GetReasoningEffort()
				switch cfg.Reasoning {
				case "none", "off", "minimal", "low", "medium", "high", "xhigh", "max":
				default:
					return cfg, fmt.Errorf("unsupported reasoningEffort")
				}
				cfg.RequestParams["reasoning_effort"] = cfg.Reasoning
			}
			if p.Timeout != nil {
				if err := p.Timeout.CheckValid(); err != nil || p.Timeout.AsDuration() <= 0 {
					return cfg, fmt.Errorf("model timeout must be a positive duration")
				}
				cfg.RequestTimeoutMS = max(1, p.Timeout.AsDuration().Milliseconds())
			}
			cfg.Model, cfg.ModelURL, cfg.Headers = m.Model, p.BaseUrl, m.Headers
			if cfg.ModelURL == "" {
				cfg.ModelURL = "https://api.openai.com/v1"
			}
			switch p.ApiFormat {
			case "", "chatCompletions", "chat_completions", "chat-completions":
			case "responses":
				cfg.API = "openai-responses"
			default:
				return cfg, fmt.Errorf("unsupported OpenAI api_format")
			}
			if cfg.API == "openai-responses" {
				if cfg.Choices > 1 {
					return cfg, fmt.Errorf("Responses API does not define n")
				}
				delete(cfg.RequestParams, "n")
				if p.FrequencyPenalty != nil || p.PresencePenalty != nil || p.Seed != nil || p.MaxTokens != nil {
					return cfg, fmt.Errorf("Responses supports temperature, topP, maxCompletionTokens and reasoningEffort; unsupported chat-only overrides supplied")
				}
				if p.MaxCompletionTokens != nil {
					delete(cfg.RequestParams, "max_completion_tokens")
					cfg.RequestParams["max_output_tokens"] = p.GetMaxCompletionTokens()
				}
				if cfg.Reasoning != "" {
					delete(cfg.RequestParams, "reasoning_effort")
					cfg.RequestParams["reasoning"] = map[string]any{"effort": cfg.Reasoning}
				}
			}
		} else if p := m.GetAnthropic(); p != nil {
			cfg.Provider, cfg.API, cfg.Model, cfg.ModelURL, cfg.Headers = "Anthropic", "anthropic-messages", m.Model, p.BaseUrl, m.Headers
			cfg.CacheRetention = "none"
			if cfg.ModelURL == "" {
				cfg.ModelURL = "https://api.anthropic.com"
			}
			if p.Temperature != nil {
				cfg.Controls["temperature"] = p.GetTemperature()
			}
			if p.MaxTokens != nil {
				cfg.Controls["maxTokens"] = p.GetMaxTokens()
				cfg.RequestParams["max_tokens"] = p.GetMaxTokens()
			}
			if p.TopP != nil {
				cfg.RequestParams["top_p"] = p.GetTopP()
			}
			if p.TopK != nil {
				cfg.RequestParams["top_k"] = p.GetTopK()
			}
			if p.Timeout != nil {
				if err := p.Timeout.CheckValid(); err != nil || p.Timeout.AsDuration() <= 0 {
					return cfg, fmt.Errorf("model timeout must be positive")
				}
				cfg.RequestTimeoutMS = max(1, p.Timeout.AsDuration().Milliseconds())
			}
			if p.PromptCaching {
				cfg.CacheRetention = "short"
				if p.CacheTtl == "1h" {
					cfg.CacheRetention = "long"
				} else if p.CacheTtl != "" && p.CacheTtl != "5m" {
					return cfg, fmt.Errorf("unsupported Anthropic cache TTL")
				}
			}
		} else {
			return cfg, fmt.Errorf("DSH adapter currently supports OpenAI-compatible and Anthropic ModelConfig")
		}
	}
	// Opaque BYO agents can also use an explicitly configured endpoint without a
	// ModelConfig. No key is placed in Harness.env; providers use kagent egress.
	if cfg.Model == "" {
		cfg.Model, cfg.ModelURL = getenv("DSH_MODEL_NAME"), getenv("DSH_MODEL_ENDPOINT")
	}
	if (cfg.Model == "") != (cfg.ModelURL == "") {
		return cfg, fmt.Errorf("model name and endpoint must be provided together")
	}
	if cfg.ModelURL != "" {
		if err := validURL(cfg.ModelURL); err != nil {
			return cfg, err
		}
	}
	for key, target := range map[string]*int64{"DSH_MODEL_CONTEXT_WINDOW": &cfg.ContextWindow, "DSH_MODEL_MAX_OUTPUT_TOKENS": &cfg.MaxOutputTokens} {
		if v := getenv(key); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n <= 0 {
				return cfg, fmt.Errorf("%s must be a positive integer", key)
			}
			*target = n
		}
	}
	if v, ok := cfg.Controls["maxTokens"].(int64); ok {
		if v <= 0 {
			return cfg, fmt.Errorf("model token limit must be positive")
		}
		cfg.MaxOutputTokens = v
	}
	if err := configureContext(&cfg, a, getenv); err != nil {
		return cfg, err
	}
	cfg.MCPServers = []map[string]any{}
	for i, s := range a.GetSseTools() {
		p := s.GetParams()
		if err := validateCallerHeaders(s.GetAllowedHeaders()); err != nil {
			return cfg, err
		}
		if p.GetTlsCaCertPath() != "" && !filepath.IsAbs(p.GetTlsCaCertPath()) {
			return cfg, fmt.Errorf("MCP TLS CA path must be absolute")
		}
		if err := validURL(p.GetUrl()); err != nil {
			return cfg, err
		}
		headers := []map[string]string{}
		for k, v := range p.GetHeaders() {
			headers = append(headers, map[string]string{"name": k, "value": v})
		}
		timeout := int64(30000)
		if p.Timeout != nil {
			if err := p.Timeout.CheckValid(); err != nil || p.Timeout.AsDuration() <= 0 {
				return cfg, fmt.Errorf("MCP timeout must be positive")
			}
			timeout = max(1, p.Timeout.AsDuration().Milliseconds())
		}
		readTimeout := int64(300000)
		if p.SseReadTimeout != nil {
			if err := p.SseReadTimeout.CheckValid(); err != nil || p.SseReadTimeout.AsDuration() <= 0 {
				return cfg, fmt.Errorf("MCP SSE read timeout must be positive")
			}
			readTimeout = max(1, p.SseReadTimeout.AsDuration().Milliseconds())
		}
		cfg.MCPServers = append(cfg.MCPServers, map[string]any{"type": "sse", "name": fmt.Sprintf("sse-%d", i), "url": p.GetUrl(), "headers": headers, "allowedTools": s.GetTools(), "timeoutMs": timeout, "readTimeoutMs": readTimeout, "requireApproval": s.GetRequireApproval(), "tokenPassthrough": s.GetTokenPassthrough(), "allowedHeaders": s.GetAllowedHeaders(), "tls": compileTLS(p.GetTlsInsecureSkipVerify(), p.GetTlsDisableSystemCas(), p.GetTlsCaCertPath())})
	}
	for i, s := range a.GetHttpTools() {
		p := s.GetParams()
		if err := validateCallerHeaders(s.GetAllowedHeaders()); err != nil {
			return cfg, err
		}
		if p.GetTlsCaCertPath() != "" && !filepath.IsAbs(p.GetTlsCaCertPath()) {
			return cfg, fmt.Errorf("MCP TLS CA path must be absolute")
		}
		timeout := int64(30000)
		if p.Timeout != nil {
			if err := p.Timeout.CheckValid(); err != nil || p.Timeout.AsDuration() <= 0 {
				return cfg, fmt.Errorf("MCP timeout must be positive")
			}
			timeout = max(1, p.Timeout.AsDuration().Milliseconds())
		}
		readTimeout := int64(300000)
		if p.SseReadTimeout != nil {
			if err := p.SseReadTimeout.CheckValid(); err != nil || p.SseReadTimeout.AsDuration() <= 0 {
				return cfg, fmt.Errorf("MCP SSE read timeout must be positive")
			}
			readTimeout = max(1, p.SseReadTimeout.AsDuration().Milliseconds())
		}
		if err := validURL(p.GetUrl()); err != nil {
			return cfg, err
		}
		headers := []map[string]string{}
		for k, v := range p.GetHeaders() {
			headers = append(headers, map[string]string{"name": k, "value": v})
		}
		cfg.MCPServers = append(cfg.MCPServers, map[string]any{"type": "http", "name": fmt.Sprintf("kagent-%d", i), "url": p.GetUrl(), "headers": headers, "allowedTools": s.GetTools(), "timeoutMs": timeout, "readTimeoutMs": readTimeout, "terminateOnClose": p.TerminateOnClose == nil || p.GetTerminateOnClose(), "requireApproval": s.GetRequireApproval(), "tokenPassthrough": s.GetTokenPassthrough(), "allowedHeaders": s.GetAllowedHeaders(), "tls": compileTLS(p.GetTlsInsecureSkipVerify(), p.GetTlsDisableSystemCas(), p.GetTlsCaCertPath())})
	}
	for i, s := range a.GetStdioTools() {
		if s.GetDir() != "" && !filepath.IsAbs(s.GetDir()) {
			return cfg, fmt.Errorf("stdio MCP working directory must be absolute")
		}
		if !filepath.IsAbs(s.GetCommand()) {
			return cfg, fmt.Errorf("stdio MCP command must be absolute")
		}
		env := []map[string]string{}
		for k, v := range s.GetEnv() {
			env = append(env, map[string]string{"name": k, "value": v})
		}
		cfg.MCPServers = append(cfg.MCPServers, map[string]any{"name": fmt.Sprintf("stdio-%d", i), "command": s.GetCommand(), "args": s.GetArgs(), "env": env, "cwd": s.GetDir()})
	}
	for _, server := range cfg.MCPServers {
		server["extensions"] = cfg.MCPExtensions
		mode := getenv("DSH_MCP_PROTOCOL")
		if mode == "" {
			mode = "legacy"
		}
		if mode != "legacy" && mode != "auto" && mode != "2026-07-28" {
			return cfg, fmt.Errorf("DSH_MCP_PROTOCOL must be legacy,auto,2026-07-28")
		}
		for _, feature := range cfg.MCPExtensions {
			if (feature == "elicitation" || feature == "sampling" || feature == "roots" || feature == "wait") && mode != "2026-07-28" {
				return cfg, fmt.Errorf("durable MCP elicitation requires DSH_MCP_PROTOCOL=2026-07-28")
			}
		}
		server["protocol"] = mode
		roots := []map[string]string{{"uri": (&url.URL{Scheme: "file", Path: filepath.Join(cfg.DataDir, "workspace")}).String(), "name": "Actor workspace"}}
		if value := getenv("DSH_MCP_ROOTS"); value != "" {
			if json.Unmarshal([]byte(value), &roots) != nil || len(roots) > 16 {
				return cfg, fmt.Errorf("DSH_MCP_ROOTS requires at most 16 file roots")
			}
			for _, root := range roots {
				u, err := url.Parse(root["uri"])
				if err != nil || u.Scheme != "file" || u.Host != "" || !filepath.IsAbs(u.Path) || u.RawQuery != "" || u.Fragment != "" || len(root["uri"]) > 2048 || len(root["name"]) > 256 {
					return cfg, fmt.Errorf("MCP roots must be explicit local file URIs")
				}
			}
		}
		server["inputRoots"] = roots
		server["sampling"] = map[string]any{"model": cfg.Model, "maxTokens": cfg.MaxOutputTokens, "headers": cfg.Headers, "policy": cfg.modelPolicy()}

	}
	seen := map[string]bool{}
	for _, child := range a.GetSubAgents() {
		name := child.GetName()
		if !regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,63}$`).MatchString(name) || seen[name] {
			return cfg, fmt.Errorf("subagent names must be unique sibling tool names (ASCII letter followed by up to 63 letters, digits, underscores or hyphens)")
		}
		seen[name] = true
		if child.GetModel() == nil {
			return cfg, fmt.Errorf("subagent %q requires an explicit compiled model", name)
		}
		cc, err := configure(&configv1.ADKConfig{Agent: child}, getenv, depth+1)
		if err != nil {
			return cfg, fmt.Errorf("subagent %q: %w", name, err)
		}
		cfg.SubAgents = append(cfg.SubAgents, SubAgent{Name: name, Description: child.GetDescription(), Config: cc})
	}
	return cfg, nil
}

func validURL(value string) error {
	u, err := url.Parse(value)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return fmt.Errorf("model and MCP endpoints must be absolute HTTP(S) URLs without embedded credentials")
	}
	return nil
}

func (c Config) Prepare() (string, error) {
	if mode := c.ptcContinuation(); mode != "report-only" && mode != "continue" {
		return "", fmt.Errorf("invalid PTC approval continuation policy")
	}
	for _, name := range []string{"home/.dsh", "workspace", "adapter", "adapter/approval", "adapter/questions", "adapter/external"} {
		if err := os.MkdirAll(filepath.Join(c.DataDir, name), 0o700); err != nil {
			return "", err
		}
	}
	if err := atomicJSON(filepath.Join(c.DataDir, "adapter/questions/config.json"), map[string]any{"enabled": c.UserQuestions}); err != nil {
		return "", err
	}
	if err := atomicJSON(filepath.Join(c.DataDir, "adapter/file-tools.json"), c.FileTools); err != nil {
		return "", err
	}
	if !c.needsProfiles() {
		if err := os.Remove(filepath.Join(c.DataDir, "adapter/subagents.json")); err != nil && !os.IsNotExist(err) {
			return "", err
		}
	}
	instruction := filepath.Join(c.DataDir, "adapter", "instruction.txt")
	if err := os.WriteFile(instruction, []byte(c.Instruction), 0o600); err != nil {
		return "", err
	}
	nativePolicy, err := json.Marshal(map[string]any{"tools": c.NativeApprovalTools, "hookAgentMaxSteps": c.HookAgentMaxSteps, "approvalRoot": filepath.Join(c.DataDir, "adapter/approval")})
	if err != nil {
		return "", err
	}
	if err = os.WriteFile(filepath.Join(c.DataDir, "adapter/native-approval.json"), nativePolicy, 0600); err != nil {
		return "", err
	}
	policy := c.modelPolicy()
	policyBytes, err := json.Marshal(policy)
	if err != nil {
		return "", err
	}
	if err = os.WriteFile(filepath.Join(c.DataDir, "adapter/model-policy.json"), policyBytes, 0o600); err != nil {
		return "", err
	}
	for i, server := range c.MCPServers {
		spec := map[string]any{}
		for k, v := range server {
			spec[k] = v
		}
		spec["approvalRoot"] = filepath.Join(c.DataDir, "adapter/approval")
		spec["approvalToolsPath"] = filepath.Join(c.DataDir, fmt.Sprintf("adapter/mcp-%d-tools.json", i))
		spec["statePath"] = filepath.Join(c.DataDir, "adapter/mcp-state", server["name"].(string)+".sqlite")
		spec["authPath"] = c.callerPath()
		spec["sampling"] = c.samplingSpec(c)
		b, err := json.Marshal(spec)
		if err != nil {
			return "", err
		}
		if err = os.WriteFile(filepath.Join(c.DataDir, fmt.Sprintf("adapter/mcp-%d.json", i)), b, 0o600); err != nil {
			return "", err
		}
	}
	patch := []map[string]any{
		{"id": "llm-deepseek", "disabled": true}, {"id": "llm-deepseek-account", "disabled": true},
		{"id": "session-telemetry-otel", "disabled": true},
		{"id": "plugin-manager", "disabled": true}, {"id": "hmr", "disabled": true},
		{"id": "acp", "config": map[string]any{"provider": "kagent", "model": c.Model}},
		{"id": "agent-default-model", "config": map[string]any{"provider": "kagent", "model": c.Model}},
		{"id": "system-prompt", "config": map[string]any{"personaPrefix": "", "includeHarnessIdentity": true, "includeRuntimeContext": true}},
		{"id": "attachment-local", "config": map[string]any{"dshHome": filepath.Join(c.DataDir, "home/.dsh"), "maxImageBytes": 4 << 20, "maxImagesPerMessage": 8, "maxMessageImageBytes": 8 << 20}},
		{"insert": []map[string]any{{"id": "kagent-instructions", "name": c.PluginPath}}},
	}
	if c.ToolMode == "ptc" {
		patch = append(patch, map[string]any{"id": "ptc-runtime", "config": map[string]any{"executionMode": "per-call"}}, map[string]any{"id": "tools", "config": map[string]any{"mode": "ptc", "maxParallelSubCalls": 1, "toolOrder": []string{}}})
	}
	if len(c.NativeApprovalTools) > 0 {
		patch = append(patch, map[string]any{"id": "tool-bash", "config": map[string]any{"enableRunInBackground": false, "promoteOnTimeout": false}})
	}
	if c.Model != "" {
		model := map[string]any{"id": c.Model, "contextWindow": max(c.ContextWindow, 131072), "maxTokens": max(c.MaxOutputTokens, 8192), "input": []string{"text"}}
		if c.ImageInput {
			model["input"] = []string{"text", "image"}
		}
		if c.ContextWindow > 0 {
			model["contextWindow"] = c.ContextWindow
		}
		if c.MaxOutputTokens > 0 {
			model["maxTokens"] = c.MaxOutputTokens
		}
		profile := map[string]any{"api": c.API, "baseURL": c.ModelURL, "apiKeyEnv": "DSH_KAGENT_GATEWAY_TOKEN", "models": []map[string]any{model}, "retryPolicy": map[string]any{"mode": "normal", "maxRetries": 0}}
		if c.RequestTimeoutMS > 0 {
			profile["timeoutMs"] = c.RequestTimeoutMS
			profile["streamIdleTimeoutMs"] = c.RequestTimeoutMS
		}
		if c.CacheRetention != "" {
			profile["cacheRetention"] = c.CacheRetention
		}
		if len(c.Headers) > 0 {
			profile["headers"] = c.Headers
		}
		patch = append(patch, map[string]any{"id": "llm-pi-ai", "config": map[string]any{"providers": map[string]any{"kagent": profile}}})
	}
	if c.needsProfiles() {
		if err := c.prepareSubAgents(&patch, policy); err != nil {
			return "", err
		}
		// The subagent route policies are added during composition.
		policyBytes, err = json.Marshal(policy)
		if err != nil {
			return "", err
		}
		if err = os.WriteFile(filepath.Join(c.DataDir, "adapter/model-policy.json"), policyBytes, 0o600); err != nil {
			return "", err
		}
	}

	if c.hasContext() {
		patch = append(patch, map[string]any{"id": "compaction-basic", "disabled": true}, map[string]any{"insert": []map[string]any{{"id": "kagent-compaction", "name": c.runtimeFile("plugins/compaction.mjs"), "config": map[string]any{"nodesPath": filepath.Join(c.DataDir, "adapter/subagents.json")}}}})
	}
	b, err := json.MarshalIndent(patch, "", "  ")
	if err != nil {
		return "", err
	}
	path := filepath.Join(c.DataDir, "adapter", "dsh.patch.json")
	if err = os.WriteFile(path, b, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

func (c Config) SessionMCPServers() ([]map[string]any, error) {
	servers := []map[string]any{}
	if len(c.MCPServers) == 0 {
		return servers, nil
	}
	node, err := exec.LookPath("node")
	if err != nil {
		return nil, err
	}
	for i, s := range c.MCPServers {
		env := []map[string]string{}
		for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "no_proxy", "all_proxy", "NODE_USE_ENV_PROXY", "NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "SSL_CERT_DIR", "CURL_CA_BUNDLE"} {
			if value := os.Getenv(key); value != "" {
				env = append(env, map[string]string{"name": key, "value": value})
			}
		}
		servers = append(servers, map[string]any{"name": s["name"], "command": node, "args": []string{c.runtimeFile("helpers/mcp-bridge.mjs"), filepath.Join(c.DataDir, fmt.Sprintf("adapter/mcp-%d.json", i))}, "env": env})
	}
	return servers, nil
}

func (c Config) Environment(base []string) []string {
	owned := map[string]string{"DSH_KAGENT_FILE_INPUT": "", "DSH_KAGENT_PUBLIC_CONTEXT_ID": "", "DSH_KAGENT_PTC_REPORT_ONLY": "", "DSH_KAGENT_QUESTION_REPLY_FILE": "", "DSH_KAGENT_CHILD_CONTINUATION_FILE": "", "DSH_KAGENT_NATIVE_REPLAY_FILE": "", "HOME": filepath.Join(c.DataDir, "home"), "DSH_HOME": filepath.Join(c.DataDir, "home/.dsh"), "DSH_AGENTS_HOME": filepath.Join(c.DataDir, "home/.agents"), "DSH_TELEMETRY_DISABLED": "1", "DSH_KAGENT_GATEWAY_TOKEN": "kagent-egress-placeholder", "DSH_KAGENT_INSTRUCTIONS_FILE": filepath.Join(c.DataDir, "adapter/instruction.txt"), "DSH_KAGENT_MODEL_POLICY": filepath.Join(c.DataDir, "adapter/model-policy.json"), "DSH_KAGENT_USAGE_FILE": filepath.Join(c.DataDir, "adapter/model-calls.jsonl")}
	var env []string
	for _, v := range base {
		k, _, _ := strings.Cut(v, "=")
		if _, ok := owned[k]; !ok {
			env = append(env, v)
		}
	}
	for k, v := range owned {
		env = append(env, k+"="+v)
	}
	return env
}

func compileTLS(insecure, disableSystem bool, ca string) map[string]any {
	if !insecure && !disableSystem && ca == "" {
		return nil
	}
	return map[string]any{"insecureSkipVerify": insecure, "disableSystemCAs": disableSystem, "caPath": ca}
}
func validateCallerHeaders(names []string) error {
	blocked := map[string]bool{"host": true, "content-length": true, "connection": true, "transfer-encoding": true, "proxy-authorization": true, "proxy-connection": true, "upgrade": true, "keep-alive": true, "te": true, "trailer": true, "mcp-session-id": true, "mcp-protocol-version": true, "last-event-id": true}
	seen := map[string]bool{}
	for _, name := range names {
		lower := strings.ToLower(name)
		if !regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_\\x60|~-]+$").MatchString(name) || blocked[lower] || seen[lower] {
			return fmt.Errorf("invalid, duplicate, or transport-owned caller header")
		}
		seen[lower] = true
	}
	return nil
}
