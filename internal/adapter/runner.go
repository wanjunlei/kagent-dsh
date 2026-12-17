package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/kagent-dev/kagent/go/harness/runtime"

	"example.com/dsh-kagent/internal/acp"
)

// Runner opens and cleanly closes DSH on every turn. Only /data, never a golden
// snapshot's in-memory process, owns the native session identity and history.
type Runner struct {
	cfg         Config
	patch       string
	environment []string
	mu          sync.Mutex
}

func New(cfg Config, environment []string) (*Runner, error) {
	patch, err := cfg.Prepare()
	if err != nil {
		return nil, err
	}
	return &Runner{cfg: cfg, patch: patch, environment: cfg.Environment(environment)}, nil
}

func (r *Runner) Validate(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.cfg.Executable, "--version")
	cmd.Env = r.environment
	value, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("validate DSH executable: %w", err)
	}
	if strings.TrimSpace(string(value)) != DSHVersion {
		return fmt.Errorf("DSH version mismatch: require %s", DSHVersion)
	}
	if _, err = os.Stat(r.cfg.PluginPath); err != nil {
		return fmt.Errorf("instruction plugin is unavailable: %w", err)
	}
	return nil
}

func (r *Runner) abandoned() string { return filepath.Join(r.cfg.DataDir, "adapter", "abandoned") }
func (r *Runner) abandon() error {
	return os.WriteFile(r.abandoned(), []byte("Native turn could not be safely settled. Start a new kagent session.\n"), 0o600)
}

func (r *Runner) Run(ctx context.Context, turn runtime.Turn, sink runtime.EventSink) (out runtime.Outcome, retErr error) {
	if !r.mu.TryLock() {
		return out, fmt.Errorf("DSH already has an active turn")
	}
	defer r.mu.Unlock()
	if pending, err := r.loadExternal(); err != nil {
		return out, err
	} else if pending != nil && pending.Phase != "complete" && pending.Phase != "canceled" {
		return out, fmt.Errorf("resolve the pending external input before a new task")
	}
	if pending, err := r.loadQuestion(); err != nil {
		return out, err
	} else if pending != nil && pending.Phase != "complete" && pending.Phase != "canceled" {
		return out, fmt.Errorf("resolve the pending questions before starting a new task")
	}
	if pending, err := r.loadPending(); err != nil {
		return out, err
	} else if pending != nil && pending.Phase != "complete" && pending.Phase != "canceled" {
		return out, fmt.Errorf("resolve the pending approval before starting a new task")
	}
	return r.run(ctx, turn, sink)
}

func (r *Runner) run(ctx context.Context, turn runtime.Turn, sink runtime.EventSink) (out runtime.Outcome, retErr error) {
	if _, err := os.Stat(r.abandoned()); err == nil {
		return out, runtime.ErrSessionAbandoned
	} else if !os.IsNotExist(err) {
		return out, err
	}
	if r.cfg.Model == "" {
		return runtime.Outcome{Failure: &runtime.Failure{Message: "DSH model is not configured. Select an OpenAI-compatible ModelConfig for this agent."}}, nil
	}
	clearCaller, err := r.prepareCaller(ctx)
	if err != nil {
		return out, err
	}
	defer clearCaller()
	turnCtx, cancel := context.WithTimeout(ctx, r.cfg.TurnTimeout)
	defer cancel()
	if err := os.WriteFile(filepath.Join(r.cfg.DataDir, "adapter/model-calls.jsonl"), nil, 0o600); err != nil {
		return out, err
	}
	servers, err := r.cfg.SessionMCPServers()
	if err != nil {
		return out, err
	}
	blocks, files, err := r.cfg.fileBlocks(promptBlocks(ctx, turn.Prompt))
	if err != nil {
		return out, err
	}
	fileManifest := ""
	if len(files) > 0 {
		fileManifest = r.cfg.fileManifestPath()
	}
	environment := fileInputEnv(append([]string(nil), r.environment...), fileManifest)
	for i, entry := range environment {
		if strings.HasPrefix(entry, "DSH_KAGENT_PUBLIC_CONTEXT_ID=") {
			environment[i] = "DSH_KAGENT_PUBLIC_CONTEXT_ID=" + turn.ContextID
		}
	}
	if enabled, _ := ctx.Value(ptcReportOnlyKey{}).(bool); enabled {
		for i, entry := range environment {
			if strings.HasPrefix(entry, "DSH_KAGENT_PTC_REPORT_ONLY=") {
				environment[i] = "DSH_KAGENT_PTC_REPORT_ONLY=1"
			}
		}
	}
	if path, ok := ctx.Value(questionReplyKey{}).(string); ok {
		for i, entry := range environment {
			if strings.HasPrefix(entry, "DSH_KAGENT_QUESTION_REPLY_FILE=") {
				environment[i] = "DSH_KAGENT_QUESTION_REPLY_FILE=" + path
			}
		}
	}
	if path, ok := ctx.Value(nativeReplayKey{}).(string); ok {
		for i, entry := range environment {
			if strings.HasPrefix(entry, "DSH_KAGENT_NATIVE_REPLAY_FILE=") {
				environment[i] = "DSH_KAGENT_NATIVE_REPLAY_FILE=" + path
			}
		}
	}
	if path, ok := ctx.Value(childContinuationKey{}).(string); ok {
		for i, entry := range environment {
			if strings.HasPrefix(entry, "DSH_KAGENT_CHILD_CONTINUATION_FILE=") {
				environment[i] = "DSH_KAGENT_CHILD_CONTINUATION_FILE=" + path
			}
		}
	}
	hookCycle := uuid.NewString()
	environment = append(environment, "DSH_KAGENT_HOOK_RUN="+hookCycle)
	c, err := acp.Start([]string{r.cfg.Executable, "--profile", "acp", "--patch", r.patch}, environment, filepath.Join(r.cfg.DataDir, "workspace"))
	if err != nil {
		return out, err
	}
	nativeID := ""
	segmentDirectory := ""
	// Always settle native ownership before the official supervisor publishes a
	// terminal A2A event, which can immediately trigger Actor suspension.
	defer func() {
		var closeErr error
		if nativeID != "" {
			budget := r.cfg.CloseTimeout
			if budget <= 0 {
				budget = 8 * time.Second
			}
			closeCtx, stop := context.WithTimeout(context.Background(), budget)
			closeErr = c.Call(closeCtx, "session/close", map[string]any{"sessionId": nativeID}, nil)
			stop()
		}
		closeErr = errors.Join(closeErr, c.Close())
		if closeErr == nil && retErr == nil {
			closeErr = r.verifyHookCycle(hookCycle, nativeID)
		}
		if segmentDirectory != "" && closeErr == nil && retErr == nil {
			closeErr = r.collectPublishedImages(ctx, filepath.Base(segmentDirectory), nativeID)
		}
		if segmentDirectory != "" {
			_ = os.RemoveAll(filepath.Join(r.cfg.DataDir, "adapter/published", filepath.Base(segmentDirectory)))
			_ = os.RemoveAll(filepath.Join(r.cfg.DataDir, "adapter/external", filepath.Base(segmentDirectory)))
			_ = os.RemoveAll(segmentDirectory)
			_ = os.RemoveAll(filepath.Join(r.questionRoot(), filepath.Base(segmentDirectory)))
		}
		if usageErr := r.emitModelCalls(sink); usageErr != nil {
			closeErr = errors.Join(closeErr, usageErr)
		}
		if closeErr != nil {
			_ = r.abandon()
			cleanup := &runtime.CancellationError{Err: fmt.Errorf("DSH close/flush did not complete cleanly")}
			retErr = errors.Join(retErr, cleanup)
		}
	}()
	var initialized struct {
		AgentCapabilities struct {
			SessionCapabilities map[string]json.RawMessage `json:"sessionCapabilities"`
			PromptCapabilities  struct {
				Image bool `json:"image"`
			} `json:"promptCapabilities"`
		} `json:"agentCapabilities"`
	}
	if err = c.Call(turnCtx, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}, "clientInfo": map[string]any{"name": "kagent-dsh", "version": "0.1.0"}}, &initialized); err != nil {
		return out, fmt.Errorf("DSH ACP initialize failed: %w", err)
	}
	for _, name := range []string{"resume", "close"} {
		if _, ok := initialized.AgentCapabilities.SessionCapabilities[name]; !ok {
			return out, fmt.Errorf("DSH does not advertise session/%s", name)
		}
	}
	for _, block := range blocks {
		if block["type"] == "image" && !initialized.AgentCapabilities.PromptCapabilities.Image {
			return out, fmt.Errorf("DSH did not advertise image input for the selected model")
		}
	}
	params := map[string]any{"cwd": filepath.Join(r.cfg.DataDir, "workspace"), "mcpServers": servers}
	if turn.ContinuationID == "" {
		var created struct {
			SessionID string `json:"sessionId"`
		}
		if err = c.Call(turnCtx, "session/new", params, &created); err != nil {
			return out, fmt.Errorf("DSH session/new failed: %w", err)
		}
		if _, err = uuid.Parse(created.SessionID); err != nil {
			return out, fmt.Errorf("DSH returned an invalid session ID")
		}
		nativeID = created.SessionID
	} else {
		if _, err = uuid.Parse(turn.ContinuationID); err != nil {
			return out, runtime.ErrSessionAbandoned
		}
		params["sessionId"] = turn.ContinuationID
		if err = c.Call(turnCtx, "session/resume", params, nil); err != nil {
			return out, fmt.Errorf("native session restore failed (no new session was created): %w", err)
		}
		nativeID = turn.ContinuationID
	}
	if err = sink.SessionStarted(runtime.SessionStarted{ContinuationID: nativeID}); err != nil {
		return out, err
	}
	if fileManifest != "" {
		if err = atomicJSON(fileManifest, map[string]any{"version": 1, "native_id": nativeID, "files": files}); err != nil {
			return out, err
		}
		defer func() {
			if retErr == nil && out.Failure == nil {
				retErr = verifyFileReceipt(fileManifest, nativeID, files)
				if retErr != nil {
					_ = r.abandon()
				}
			}
			removeFileManifest(fileManifest)
		}()
	}
	segment := uuid.NewString()
	directory := filepath.Join(r.approvalRoot(), segment)
	segmentDirectory = directory
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return out, err
	}
	if err := atomicJSON(filepath.Join(r.approvalRoot(), "active.json"), map[string]string{"segment": segment, "native_id": nativeID}); err != nil {
		return out, err
	}
	future, err := c.Begin("session/prompt", map[string]any{"sessionId": nativeID, "prompt": blocks})
	if err != nil {
		return out, err
	}
	artifacts, _ := ctx.Value(artifactContextKey{}).(*artifactBuffer)
	events := eventProjection{sink: sink, sessionID: nativeID, tools: map[string]*toolState{}, permission: r.cfg.PermissionDecision, artifacts: artifacts}
	poll := time.NewTicker(25 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case <-poll.C:
			external, e := r.findExternal(segment, nativeID, &events)
			if e != nil {
				_ = cancelPrompt(c, nativeID, future)
				_ = r.abandon()
				return out, fmt.Errorf("external input gate state is unsafe: %w", runtime.ErrSessionAbandoned)
			}
			if external != nil {
				if err := cancelPrompt(c, nativeID, future); err != nil {
					_ = r.abandon()
					return out, &runtime.CancellationError{Err: err}
				}
				return r.saveExternal(turn, external)
			}
			question, e := r.findQuestion(segment, nativeID)
			if e != nil {
				_ = cancelPrompt(c, nativeID, future)
				_ = r.abandon()
				return out, fmt.Errorf("question gate state is unsafe: %w", runtime.ErrSessionAbandoned)
			}
			if question != nil {
				if e := cancelPrompt(c, nativeID, future); e != nil {
					_ = r.abandon()
					return out, &runtime.CancellationError{Err: e}
				}
				return r.saveQuestion(turn, question)
			}
			job, callID, e := r.findApproval(segment, &events)
			if e != nil {
				if settleErr := cancelPrompt(c, nativeID, future); settleErr != nil {
					_ = r.abandon()
					return out, &runtime.CancellationError{Err: settleErr}
				}
				_ = r.abandon()
				return out, fmt.Errorf("approval gate state is unsafe: %w", runtime.ErrSessionAbandoned)
			}
			if job != nil {
				if e := cancelPrompt(c, nativeID, future); e != nil {
					_ = r.abandon()
					return out, &runtime.CancellationError{Err: e}
				}
				if isChildApproval(job.Kind) || job.Program != nil {
					if isChildApproval(job.Kind) && job.NativePath[0].ID != nativeID {
						return out, fmt.Errorf("child approval root identity mismatch")
					}
					parentID := programPublicID(job.Program, isChildApproval(job.Kind))
					if job.Program != nil {
						if isChildApproval(job.Kind) {
							if err := sink.ToolCall(runtime.ToolCall{ID: parentID, Name: job.Program.outerTool(), Arguments: job.Program.Arguments}); err != nil {
								return out, err
							}
						}
						if err := sink.ToolResult(runtime.ToolResult{ID: parentID, Name: job.Program.outerTool(), Result: map[string]any{"interrupted": true, "completed_operations": job.Program.Completed, "remaining_code_resumed": false}, IsError: true, Status: runtime.ToolUnfinished}); err != nil {
							return out, err
						}
					}
					activity := runtime.ToolCall{ParentToolID: parentID, ID: callID, Name: approvalName(job.Kind, job.Server, job.Tool), Arguments: job.Arguments}
					if job.Kind == "child-mcp" || job.Kind == "" {
						activity.MCPServer, activity.MCPTool = job.Server, job.Tool
					}
					if e := sink.ToolCall(activity); e != nil {
						return out, e
					}
				}
				return r.saveWaiting(turn, nativeID, job, callID)
			}
		case f, ok := <-c.Events():
			if !ok {
				return out, fmt.Errorf("DSH exited before settling its prompt")
			}
			if err = events.frame(c, f); err != nil {
				if settleErr := cancelPrompt(c, nativeID, future); settleErr != nil {
					_ = r.abandon()
					return out, &runtime.CancellationError{Err: settleErr}
				}
				return out, err
			}
		case response := <-future:
			// Reader order is preserved, but notifications and replies use different
			// channels; drain all preceding updates before publishing completion.
			draining := true
			for draining {
				select {
				case f, ok := <-c.Events():
					if !ok {
						draining = false
						break
					}
					if err = events.frame(c, f); err != nil {
						return out, err
					}
				default:
					draining = false
				}
			}
			if response.Err != nil {
				// DSH documents that an errored prompt may still be queued. Never retry it
				// on a later wake under the guise of an ordinary clean continuation.
				_ = r.abandon()
				return out, fmt.Errorf("DSH prompt response failed: %w", runtime.ErrSessionAbandoned)
			}
			var settled struct {
				StopReason string `json:"stopReason"`
			}
			if err = json.Unmarshal(response.Result, &settled); err != nil {
				return out, err
			}
			switch settled.StopReason {
			case "end_turn", "max_tokens":
				return out, nil
			case "cancelled":
				return runtime.Outcome{Failure: &runtime.Failure{Message: "DSH canceled this turn."}}, nil
			default:
				return runtime.Outcome{Failure: &runtime.Failure{Message: "DSH stopped without completing the turn (" + settled.StopReason + ")."}}, nil
			}
		case <-turnCtx.Done():
			if err = cancelPrompt(c, nativeID, future); err != nil {
				_ = r.abandon()
				return out, &runtime.CancellationError{Err: err}
			}
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			return runtime.Outcome{Failure: &runtime.Failure{Message: "DSH turn exceeded the configured time limit."}}, nil
		}
	}
}

func cancelPrompt(c *acp.Client, session string, future <-chan acp.Response) error {
	if err := c.Notify("session/cancel", map[string]any{"sessionId": session}); err != nil {
		return err
	}
	timeout := time.NewTimer(10 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case response := <-future:
			if response.Err != nil {
				return fmt.Errorf("DSH cancellation returned an ambiguous prompt error: %w", response.Err)
			}
			var settled struct {
				StopReason string `json:"stopReason"`
			}
			if err := json.Unmarshal(response.Result, &settled); err != nil {
				return err
			}
			switch settled.StopReason {
			case "cancelled", "end_turn", "max_tokens":
				return nil
			default:
				return fmt.Errorf("DSH cancellation did not confirm a settled prompt")
			}
		case f, ok := <-c.Events():
			if !ok {
				return errors.New("DSH exited during cancellation")
			}
			if len(f.ID) > 0 {
				if f.Method == "session/request_permission" {
					_ = c.Reply(f.ID, map[string]any{"outcome": map[string]string{"outcome": "cancelled"}})
				} else {
					_ = c.Reject(f.ID)
				}
			}
		case <-timeout.C:
			return errors.New("DSH did not settle cancellation within 10 seconds")
		}
	}
}

type toolState struct {
	name     string
	complete bool
	args     map[string]any
}
type eventProjection struct {
	artifacts  *artifactBuffer
	sink       runtime.EventSink
	sessionID  string
	tools      map[string]*toolState
	permission string
}

func (p *eventProjection) frame(c *acp.Client, f acp.Frame) error {
	if f.Method == "session/request_permission" && len(f.ID) > 0 {
		var req struct {
			SessionID string `json:"sessionId"`
			Options   []struct {
				OptionID string `json:"optionId"`
				Kind     string `json:"kind"`
			} `json:"options"`
		}
		if err := json.Unmarshal(f.Params, &req); err != nil {
			return err
		}
		outcome := map[string]string{"outcome": "cancelled"}
		if req.SessionID == p.sessionID {
			kind := "reject_once"
			if p.permission == "allow-once" {
				kind = "allow_once"
			}
			for _, o := range req.Options {
				if o.Kind == kind {
					outcome = map[string]string{"outcome": "selected", "optionId": o.OptionID}
					break
				}
			}
		}
		return c.Reply(f.ID, map[string]any{"outcome": outcome})
	}
	if len(f.ID) > 0 {
		return c.Reject(f.ID)
	}
	if f.Method != "session/update" {
		return nil
	}
	var req struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			Kind      string          `json:"sessionUpdate"`
			Content   json.RawMessage `json:"content"`
			ID        string          `json:"toolCallId"`
			Title     string          `json:"title"`
			Status    string          `json:"status"`
			RawInput  json.RawMessage `json:"rawInput"`
			RawOutput json.RawMessage `json:"rawOutput"`
		} `json:"update"`
	}
	if err := json.Unmarshal(f.Params, &req); err != nil {
		return err
	}
	if req.SessionID != p.sessionID {
		return errors.New("DSH sent an update for another session")
	}
	u := req.Update
	switch u.Kind {
	case "agent_message_chunk":
		var content struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(u.Content, &content); err != nil {
			return err
		}
		if content.Type != "text" {
			return p.artifacts.image(u.Content)
		}
		return p.sink.TextDelta(runtime.TextDelta{Text: content.Text})
	case "tool_call", "tool_call_update":
		if u.ID == "" {
			return errors.New("DSH tool update has no ID")
		}
		state := p.tools[u.ID]
		if state == nil {
			args := map[string]any{}
			if len(u.RawInput) > 0 {
				var raw any
				if json.Unmarshal(u.RawInput, &raw) == nil {
					if m, ok := raw.(map[string]any); ok {
						args = m
					} else {
						args["input"] = raw
					}
				}
			}
			name := u.Title
			if name == "" {
				name = "DSH tool"
			}
			state = &toolState{name: name, args: args}
			p.tools[u.ID] = state
			if err := p.sink.ToolCall(runtime.ToolCall{ID: u.ID, Name: name, Arguments: args}); err != nil {
				return err
			}
		}
		if !state.complete && (u.Status == "completed" || u.Status == "failed") {

			var result any
			if len(u.RawOutput) > 0 {
				_ = json.Unmarshal(u.RawOutput, &result)
			} else if len(u.Content) > 0 {
				_ = json.Unmarshal(u.Content, &result)
			}
			if err := p.sink.ToolResult(runtime.ToolResult{ID: u.ID, Name: state.name, Result: result, IsError: u.Status == "failed"}); err != nil {
				return err
			}
			state.complete = true
		}
	}
	// Internal thoughts are deliberately not exposed as assistant text. ACP
	// configuration/context usage updates are not per-model token accounting.
	return nil
}
