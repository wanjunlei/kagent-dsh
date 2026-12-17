package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2aclient/agentcard"
	"github.com/a2aproject/a2a-go/v2/a2aext"
	adka2a "github.com/kagent-dev/kagent/go/adk/pkg/a2a"
	apia2a "github.com/kagent-dev/kagent/go/api/a2a"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
)

type RemoteSettings struct {
	Name             string            `json:"name"`
	URL              string            `json:"url"`
	Description      string            `json:"description"`
	Headers          map[string]string `json:"headers"`
	IsolateSessions  bool              `json:"isolateSessions"`
	TimeoutMS        int64             `json:"timeoutMs"`
	Executable       string            `json:"executable"`
	StatePath        string            `json:"statePath"`
	TokenPassthrough bool              `json:"tokenPassthrough"`
	AuthPath         string            `json:"authPath"`
}

func configureRemote(c *Config, a *configv1.ADKAgentConfig, getenv func(string) string, depth int) error {
	list := a.RemoteAgents
	if depth == 0 && getenv("DSH_REMOTE_AGENTS") != "" {
		var extra []*configv1.ADKRemoteAgentConfig
		if json.Unmarshal([]byte(getenv("DSH_REMOTE_AGENTS")), &extra) != nil {
			return fmt.Errorf("invalid DSH_REMOTE_AGENTS JSON")
		}
		list = append(append([]*configv1.ADKRemoteAgentConfig{}, list...), extra...)
	}
	seen := map[string]bool{}
	for _, child := range a.SubAgents {
		seen[child.Name] = true
	}
	for _, r := range list {
		if r == nil || !regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,63}$`).MatchString(r.Name) || seen[r.Name] {
			return fmt.Errorf("invalid or conflicting remote agent tool name")
		}
		seen[r.Name] = true
		if err := validURL(r.Url); err != nil {
			return err
		}
		ms := int64(60000)
		if r.Timeout != nil {
			if r.Timeout.CheckValid() != nil || r.Timeout.AsDuration() <= 0 || r.Timeout.AsDuration() > 24*time.Hour {
				return fmt.Errorf("invalid remote agent timeout")
			}
			ms = max(1, r.Timeout.AsDuration().Milliseconds())
		}
		for k, v := range r.Headers {
			if strings.ContainsAny(k+v, "\r\n") {
				return fmt.Errorf("invalid remote agent header")
			}
		}
		passthrough := getenv("DSH_REMOTE_TOKEN_PASSTHROUGH")
		if passthrough != "" && passthrough != "false" && passthrough != "true" {
			return fmt.Errorf("DSH_REMOTE_TOKEN_PASSTHROUGH must be true or false")
		}
		c.RemoteAgents = append(c.RemoteAgents, RemoteSettings{TokenPassthrough: passthrough == "true", Name: r.Name, URL: r.Url, Description: r.Description, Headers: r.Headers, IsolateSessions: r.IsolateSessions, TimeoutMS: ms})
	}
	if len(c.RemoteAgents) > 32 {
		return fmt.Errorf("at most 32 remote agents per preset")
	}
	return nil
}

type remoteHeaders struct {
	a2aclient.PassthroughInterceptor
	Headers map[string]string
}

type scopedA2ATransport struct{ Origin *url.URL }

func (t scopedA2ATransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != t.Origin.Scheme || !strings.EqualFold(r.URL.Host, t.Origin.Host) {
		return nil, fmt.Errorf("remote agent card advertised an endpoint outside its configured origin")
	}
	return http.DefaultTransport.RoundTrip(r)
}

func (h *remoteHeaders) Before(ctx context.Context, r *a2aclient.Request) (context.Context, any, error) {
	for k, v := range h.Headers {
		if len(r.ServiceParams.Get(k)) == 0 {
			r.ServiceParams.Append(k, v)
		}
	}
	return ctx, nil, nil
}

// RunRemoteHelper uses the pinned public A2A client. Results retain their real
// task state and identity, including input-required and nonterminal tasks.
func RunRemoteHelper(path string, input io.Reader, output io.Writer) error {
	b, err := os.ReadFile(path)
	var cfg RemoteSettings
	if err != nil || len(b) > 65536 || json.Unmarshal(b, &cfg) != nil || validURL(cfg.URL) != nil || cfg.TimeoutMS < 1 || cfg.TimeoutMS > 86400000 {
		return fmt.Errorf("invalid remote agent configuration")
	}
	var request struct {
		Action, Request, ContextID, TaskID, MessageID, ParentContextID string
		Metadata                                                       map[string]any
		HITL                                                           map[string]any
	}
	if json.NewDecoder(io.LimitReader(input, 1<<20)).Decode(&request) != nil {
		return fmt.Errorf("invalid remote agent request")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.TimeoutMS)*time.Millisecond)
	defer cancel()
	origin, _ := url.Parse(cfg.URL)
	clientHTTP := &http.Client{Transport: scopedA2ATransport{Origin: origin}, Timeout: time.Duration(cfg.TimeoutMS) * time.Millisecond, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	headers := map[string]string{"x-kagent-source": "agent"}
	for k, v := range cfg.Headers {
		headers[k] = v
	}
	staticAuth := false
	for key := range headers {
		if strings.EqualFold(key, "authorization") {
			staticAuth = true
		}
	}
	if cfg.TokenPassthrough && !staticAuth {
		data, err := os.ReadFile(cfg.AuthPath)
		var auth struct {
			Bearer string `json:"bearer"`
		}
		if err != nil || len(data) > 131072 || json.Unmarshal(data, &auth) != nil || auth.Bearer == "" || strings.ContainsAny(auth.Bearer, "\r\n \t") {
			return fmt.Errorf("remote A2A requires a current caller credential")
		}
		headers["Authorization"] = "Bearer " + auth.Bearer
	}
	if request.ParentContextID != "" {
		headers["x-kagent-parent-context-id"] = request.ParentContextID
		headers["x-kagent-root-context-id"] = request.ParentContextID
	}
	opts := []agentcard.ResolveOption{}
	for k, v := range headers {
		opts = append(opts, agentcard.WithRequestHeader(k, v))
	}
	card, err := agentcard.NewResolver(clientHTTP).Resolve(ctx, cfg.URL, opts...)
	if err != nil {
		return fmt.Errorf("remote agent card resolution failed")
	}
	client, err := a2aclient.NewFromCard(ctx, card, a2aclient.WithJSONRPCTransport(clientHTTP), a2aclient.WithCallInterceptors(a2aext.NewActivator(apia2a.HITLExtensionURI), &remoteHeaders{Headers: headers}))
	if err != nil {
		return fmt.Errorf("remote A2A client initialization failed")
	}
	var result any
	switch request.Action {
	case "send":
		if len(request.Request) == 0 || len(request.Request) > 65536 || request.MessageID == "" {
			return fmt.Errorf("invalid remote message")
		}
		message := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(request.Request))
		message.ID = request.MessageID
		message.ContextID = request.ContextID
		message.TaskID = a2a.TaskID(request.TaskID)
		message.Metadata = request.Metadata
		if request.HITL != nil {
			if request.TaskID == "" || request.ContextID == "" {
				return fmt.Errorf("remote HITL requires task/context correlation")
			}
			if err := apia2a.AttachHITL(message, request.HITL); err != nil {
				return fmt.Errorf("invalid remote HITL response")
			}
		}
		result, err = client.SendMessage(ctx, &a2a.SendMessageRequest{Message: message})
	case "get":
		result, err = client.GetTask(ctx, &a2a.GetTaskRequest{ID: a2a.TaskID(request.TaskID)})
	case "cancel":
		result, err = client.CancelTask(ctx, &a2a.CancelTaskRequest{ID: a2a.TaskID(request.TaskID)})
	default:
		return fmt.Errorf("invalid remote operation")
	}
	if err != nil {
		return fmt.Errorf("remote agent request failed; outcome may be uncertain")
	}
	var text strings.Builder
	out := map[string]any{"subagent": cfg.Name, "response": result}
	parts := func(list a2a.ContentParts) {
		for _, part := range list {
			if part != nil && part.Text() != "" {
				if text.Len() > 0 {
					text.WriteByte('\n')
				}
				text.WriteString(part.Text())
			}
		}
	}
	switch r := result.(type) {
	case *a2a.Message:
		out["subagent_session_id"] = r.ContextID
		out["status"] = "completed"
		parts(r.Parts)
	case *a2a.Task:
		if r.Status.State == a2a.TaskStateInputRequired {
			out["hitl"] = adka2a.BuildRemoteHitlState(r, cfg.Name)
		}
		out["task_id"], out["subagent_session_id"], out["status"] = r.ID, r.ContextID, strings.ToLower(strings.ReplaceAll(strings.TrimPrefix(string(r.Status.State), "TASK_STATE_"), "_", "-"))
		for _, artifact := range r.Artifacts {
			parts(artifact.Parts)
		}
		if text.Len() == 0 && r.Status.Message != nil {
			parts(r.Status.Message.Parts)
		}
		if r.Metadata != nil {
			out["metadata"] = r.Metadata
		}
	default:
		return fmt.Errorf("remote agent returned no typed result")
	}
	out["result"] = text.String()
	return json.NewEncoder(output).Encode(out)
}
