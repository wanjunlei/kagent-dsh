package adapter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"syscall"
	"time"

	"github.com/google/uuid"
	adka2a "github.com/kagent-dev/kagent/go/adk/pkg/a2a"
	apia2a "github.com/kagent-dev/kagent/go/api/a2a"
	"github.com/kagent-dev/kagent/go/harness/runtime"
)

type remoteReply struct {
	Status    string                  `json:"status"`
	TaskID    string                  `json:"task_id"`
	ContextID string                  `json:"subagent_session_id"`
	Result    string                  `json:"result"`
	HITL      *adka2a.RemoteHitlState `json:"hitl"`
}
type externalGate struct {
	Server     string               `json:"server,omitempty"`
	Version    int                  `json:"version"`
	Kind       string               `json:"kind"`
	Segment    string               `json:"segment"`
	NativeID   string               `json:"native_id"`
	TargetID   string               `json:"target_id"`
	CallID     string               `json:"call_id"`
	Tool       string               `json:"tool"`
	NativePath []nativeApprovalNode `json:"native_path,omitempty"`
	Program    *interruptedProgram  `json:"program,omitempty"`
	Result     json.RawMessage      `json:"result"`
}
type pendingExternal struct {
	KnownResult      json.RawMessage     `json:"known_result,omitempty"`
	ResolutionCallID string              `json:"resolution_call_id,omitempty"`
	Gate             externalGate        `json:"gate"`
	Phase            string              `json:"phase"`
	RequestID        string              `json:"request_id"`
	TaskID           string              `json:"task_id"`
	ContextID        string              `json:"context_id"`
	Fingerprint      string              `json:"fingerprint"`
	Origin           runtime.TraceOrigin `json:"origin"`
	LastResponse     json.RawMessage     `json:"last_response,omitempty"`
}

func (r *Runner) externalPath() string {
	return filepath.Join(r.cfg.DataDir, "adapter/external/pending.json")
}
func (r *Runner) externalFingerprint() string {
	data, _ := json.Marshal(r.cfg)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}
func (r *Runner) externalBinding(g externalGate) (string, error) {
	cfg, preset := r.cfg, "kagent-root"
	if len(g.NativePath) > 0 {
		preset = g.NativePath[len(g.NativePath)-1].Preset
		child, _, err := r.declaredChild(preset)
		if err != nil {
			return "", err
		}
		cfg = child.Config
	}
	if g.Kind == "mcp" {
		return r.mcpInputBinding(g, cfg, preset)
	}
	for i, remote := range cfg.RemoteAgents {
		if remote.Name == g.Tool {
			return filepath.Join(r.cfg.DataDir, "adapter", fmt.Sprintf("%s-remote-%d.json", preset, i)), nil
		}
	}
	return "", fmt.Errorf("remote binding is no longer configured")
}
func (r *Runner) validateExternal(g externalGate) error {
	if g.Version != 1 || (g.Kind != "remote" && g.Kind != "mcp") || g.CallID == "" || len(g.CallID) > 2048 || len(g.Result) > 4<<20 {
		return fmt.Errorf("invalid external input gate")
	}
	if _, err := uuid.Parse(g.NativeID); err != nil {
		return fmt.Errorf("invalid external native owner")
	}
	if err := r.validateQuestionOwnership(g.NativeID, g.TargetID, g.CallID, true, g.NativePath, g.Program); err != nil {
		return err
	}
	if _, err := r.externalBinding(g); err != nil {
		return err
	}
	if g.Kind == "mcp" {
		_, err := mcpInputRequest(g, "validate")
		return err
	}
	var result remoteReply
	if json.Unmarshal(g.Result, &result) != nil || result.Status != "input-required" || result.TaskID == "" || result.ContextID == "" || result.HITL == nil || result.HITL.TaskID != result.TaskID || result.HITL.ContextID != result.ContextID || result.HITL.SubagentName != g.Tool {
		return fmt.Errorf("invalid remote HITL correlation")
	}
	_, err := externalRequest(g, "validate")
	return err
}
func externalRequest(g externalGate, id string) (runtime.InputRequest, error) {
	if g.Kind == "mcp" {
		return mcpInputRequest(g, id)
	}
	var result remoteReply
	if json.Unmarshal(g.Result, &result) != nil || result.HITL == nil {
		return nil, fmt.Errorf("remote input state absent")
	}
	state := result.HITL
	if state.ToolApprovalRequest != nil && state.AskUserRequest == nil {
		tools := adka2a.VisibleTools(state.ToolApprovalRequest, nil)
		if len(tools) < 1 || len(tools) > 32 {
			return nil, fmt.Errorf("invalid remote approval batch")
		}
		seen := map[string]bool{}
		for _, tool := range tools {
			if tool.ID == "" || seen[tool.ID] || tool.Name == "" {
				return nil, fmt.Errorf("invalid remote tool approval identity")
			}
			seen[tool.ID] = true
		}
		return &runtime.ApprovalRequest{ID: id, CallID: g.CallID + "-remote-input", Name: g.Tool, Args: map[string]any{"remote_task_id": result.TaskID, "remote_context_id": result.ContextID, "tools": tools}, Hint: adka2a.RemoteHitlHint(state) + " Approve or reject this exact remote batch."}, nil
	}
	if state.AskUserRequest != nil && state.ToolApprovalRequest == nil {
		request := state.AskUserRequest
		if request.ID == "" {
			return nil, fmt.Errorf("remote question ID absent")
		}
		questions := []nativeQuestion{}
		for i, q := range request.Questions {
			n := nativeQuestion{ID: "remote-question-" + strconv.Itoa(i+1), Question: q.Question, Multiple: q.Multiple}
			for _, label := range q.Choices {
				n.Options = append(n.Options, questionOption{Label: label})
			}
			questions = append(questions, n)
		}
		localRequest, err := questionRequest(id, questions)
		return &localRequest, err
	}
	return nil, fmt.Errorf("remote input requires exactly one supported HITL request")
}
func (r *Runner) loadExternal() (*pendingExternal, error) {
	var record pendingExternal
	if err := readPrivateJSON(r.externalPath(), &record); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if record.RequestID == "" || record.TaskID == "" || record.ContextID == "" {
		return nil, fmt.Errorf("invalid external pending identity")
	}
	if err := r.validateExternal(record.Gate); err != nil {
		return nil, err
	}
	switch record.Phase {
	case "waiting", "executing", "known", "continuing", "complete", "canceled", "abandoned":
	default:
		return nil, fmt.Errorf("invalid external pending phase")
	}
	return &record, nil
}
func (r *Runner) findExternal(segment, native string, events *eventProjection) (*externalGate, error) {
	var gate externalGate
	if err := readPrivateJSON(filepath.Join(r.cfg.DataDir, "adapter/external", segment, "gate.json"), &gate); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if gate.Segment != segment || gate.NativeID != native {
		return nil, fmt.Errorf("external input segment mismatch")
	}
	if err := r.validateExternal(gate); err != nil {
		return nil, err
	}
	if len(gate.NativePath) == 0 {
		callID, tool := gate.CallID, gate.Tool
		if gate.Program != nil {
			callID, tool = gate.Program.CallID, gate.Program.outerTool()
		}
		call := events.tools[callID]
		if call == nil {
			return nil, nil
		}
		if call.name != tool {
			return nil, fmt.Errorf("external native tool identity mismatch")
		}
	}
	return &gate, nil
}
func (r *Runner) saveExternal(turn runtime.Turn, gate *externalGate) (runtime.Outcome, error) {
	if turn.TaskID == "" || turn.ContextID == "" {
		return runtime.Outcome{}, fmt.Errorf("external input requires A2A task ownership")
	}
	p := pendingExternal{Gate: *gate, Phase: "waiting", RequestID: uuid.NewString(), TaskID: turn.TaskID, ContextID: turn.ContextID, Fingerprint: r.externalFingerprint(), Origin: turn.Origin}
	if err := atomicJSON(r.externalPath(), p); err != nil {
		return runtime.Outcome{}, err
	}
	return runtime.Outcome{Pending: &externalTurn{runner: r, record: p}}, nil
}

type externalTurn struct {
	runner *Runner
	record pendingExternal
}

func (p *externalTurn) Request() runtime.InputRequest {
	request, err := externalRequest(p.record.Gate, p.record.RequestID)
	if err != nil {
		panic("validated external pending request became invalid")
	}
	return request
}
func (p *externalTurn) TraceOrigin() runtime.TraceOrigin { return p.record.Origin }
func (p *externalTurn) current() (*pendingExternal, error) {
	record, err := p.runner.loadExternal()
	if err != nil {
		return nil, err
	}
	if record == nil || record.RequestID != p.record.RequestID || record.TaskID != p.record.TaskID || record.ContextID != p.record.ContextID || !reflect.DeepEqual(record.Gate, p.record.Gate) || record.Fingerprint != p.runner.externalFingerprint() {
		return nil, runtime.ErrSessionAbandoned
	}
	if record.Phase != "waiting" && record.Phase != "known" {
		return nil, runtime.ErrSessionAbandoned
	}
	return record, nil
}
func (p *externalTurn) fail(record *pendingExternal, err error) error {
	record.Phase = "abandoned"
	_ = atomicJSON(p.runner.externalPath(), record)
	return err
}
func (p *externalTurn) response(record *pendingExternal, response runtime.InputResponse) (json.RawMessage, error) {
	if record.Gate.Kind == "mcp" {
		return p.mcpInputResponse(record, response)
	}
	request, _ := externalRequest(record.Gate, record.RequestID)
	var remote remoteReply
	json.Unmarshal(record.Gate.Result, &remote)
	switch local := request.(type) {
	case *runtime.ApprovalRequest:
		decision, ok := response.(*runtime.ApprovalDecision)
		if !ok || decision == nil || decision.ID != local.ID || len(decision.RejectionReason) > 8192 {
			return nil, fmt.Errorf("remote approval response mismatch")
		}
		out := apia2a.ToolApprovalResponse{Type: apia2a.HITLTypeToolApprovalResponse}
		for _, tool := range adka2a.VisibleTools(remote.HITL.ToolApprovalRequest, nil) {
			out.Approvals = append(out.Approvals, apia2a.ToolApproval{ID: tool.ID, Approved: decision.Approved, RejectionReason: decision.RejectionReason})
		}
		return json.Marshal(out)
	case *runtime.AskUserRequest:
		answer, ok := response.(*runtime.AskUserResponse)
		if !ok || answer == nil || answer.ID != local.ID {
			return nil, fmt.Errorf("remote question response mismatch")
		}
		questions := []nativeQuestion{}
		for _, q := range local.Questions {
			n := nativeQuestion{ID: q.ID, Question: q.Question, Multiple: q.Multiple}
			for _, label := range q.Choices {
				n.Options = append(n.Options, questionOption{Label: label})
			}
			questions = append(questions, n)
		}
		if _, err := questionAnswers(questions, answer); err != nil {
			return nil, err
		}
		req := remote.HITL.AskUserRequest
		id := req.ID
		if req.Nested != nil {
			if len(req.Nested.Tools) != 1 || req.Nested.Tools[0].ID == "" {
				return nil, fmt.Errorf("remote nested question correlation absent")
			}
			id = req.Nested.Tools[0].ID
		}
		out := apia2a.AskUserResponse{Type: apia2a.HITLTypeAskUserResponse, ID: id}
		for _, values := range answer.Answers {
			out.Answers = append(out.Answers, apia2a.AskUserAnswer{Answer: values})
		}
		return json.Marshal(out)
	}
	return nil, fmt.Errorf("unsupported remote input type")
}

type limitedOutput struct{ bytes.Buffer }

func (b *limitedOutput) Write(value []byte) (int, error) {
	if b.Len()+len(value) > 4<<20 {
		return 0, fmt.Errorf("remote result exceeds 4 MiB")
	}
	return b.Buffer.Write(value)
}
func (p *externalTurn) invoke(ctx context.Context, record *pendingExternal, response json.RawMessage, cancel bool) (json.RawMessage, error) {
	if record.Gate.Kind == "mcp" {
		return p.invokeMCPInput(ctx, record, response, cancel, false)
	}
	path, err := p.runner.externalBinding(record.Gate)
	if err != nil {
		return nil, err
	}
	node, err := exec.LookPath("node")
	if err != nil {
		return nil, err
	}
	var remote remoteReply
	json.Unmarshal(record.Gate.Result, &remote)
	payload, _ := json.Marshal(map[string]any{"task_id": remote.TaskID, "response": response, "operation_id": "human-" + record.RequestID, "parent_context_id": record.ContextID, "cancel": cancel})
	cmd := exec.CommandContext(ctx, node, p.runner.cfg.runtimeFile("helpers/remote-resume.mjs"), path)
	cmd.Env = p.runner.environment
	cmd.Stdin = bytes.NewReader(payload)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 3 * time.Second
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	var output limitedOutput
	cmd.Stdout = &output
	cmd.Stderr = io.Discard
	if cmd.Run() != nil {
		return nil, fmt.Errorf("remote continuation did not settle; outcome may be uncertain")
	}
	var result remoteReply
	if json.Unmarshal(output.Bytes(), &result) != nil || result.TaskID != remote.TaskID || result.ContextID != remote.ContextID {
		return nil, fmt.Errorf("remote continuation identity changed")
	}
	return append(json.RawMessage(nil), output.Bytes()...), nil
}
func (p *externalTurn) Cancel(ctx context.Context, _ runtime.ModelCallSink) error {
	if !p.runner.mu.TryLock() {
		return fmt.Errorf("external continuation is active")
	}
	defer p.runner.mu.Unlock()
	record, err := p.current()
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	clearCaller, err := p.runner.prepareCaller(ctx)
	if err != nil {
		return err
	}
	defer clearCaller()
	if record.Phase == "known" {
		if record.Gate.Kind == "mcp" && !externalIsPending("mcp", record.KnownResult) {
			record.Phase = "canceled"
			return atomicJSON(p.runner.externalPath(), record)
		}
		var known remoteReply
		if json.Unmarshal(record.KnownResult, &known) == nil && (known.Status == "completed" || known.Status == "failed" || known.Status == "canceled" || known.Status == "rejected") {
			record.Phase = "canceled"
			return atomicJSON(p.runner.externalPath(), record)
		}
	}
	record.Phase = "executing"
	if err = atomicJSON(p.runner.externalPath(), record); err != nil {
		return err
	}
	if _, err = p.invoke(ctx, record, nil, true); err != nil {
		return p.fail(record, err)
	}
	record.Phase = "canceled"
	return atomicJSON(p.runner.externalPath(), record)
}
func (p *externalTurn) Resume(ctx context.Context, response runtime.InputResponse, sink runtime.EventSink) (runtime.Outcome, error) {
	ctx = context.WithValue(ctx, mcpSamplingSinkKey{}, sink)
	if !p.runner.mu.TryLock() {
		return runtime.Outcome{}, fmt.Errorf("external continuation is active")
	}
	defer p.runner.mu.Unlock()
	record, err := p.current()
	if err != nil {
		return runtime.Outcome{}, err
	}
	payload, err := p.response(record, response)
	if err != nil {
		return p.rejectedMCPInput(ctx, record, response, sink, err)
	}
	if err = ctx.Err(); err != nil {
		return runtime.Outcome{}, err
	}
	clearCaller, err := p.runner.prepareCaller(ctx)
	if err != nil {
		return runtime.Outcome{}, err
	}
	defer clearCaller()
	result := record.KnownResult
	if record.Gate.Kind == "mcp" && record.Phase == "waiting" {
		if _, err := p.invokeMCPInput(ctx, record, payload, false, true); err != nil {
			return p.rejectedMCPInput(ctx, record, response, sink, err)
		}
	}
	if record.Phase == "known" {
		if len(result) == 0 || !bytes.Equal(payload, record.LastResponse) || record.ResolutionCallID == "" {
			return runtime.Outcome{}, fmt.Errorf("known remote continuation decision changed")
		}
	} else {
		record.Phase, record.LastResponse, record.ResolutionCallID = "executing", payload, uuid.NewString()
		if err = atomicJSON(p.runner.externalPath(), record); err != nil {
			return runtime.Outcome{}, err
		}
		arguments := map[string]any{"human_input_supplied": true}
		if record.Gate.Kind == "mcp" {
			var marker mcpInputMarker
			json.Unmarshal(record.Gate.Result, &marker)
			arguments["mcp_continuation_id"] = marker.ID
		} else {
			var result remoteReply
			json.Unmarshal(record.Gate.Result, &result)
			arguments["remote_task_id"] = result.TaskID
		}
		if err = sink.ToolCall(runtime.ToolCall{ID: record.ResolutionCallID, Name: record.Gate.Tool, ParentToolID: record.Gate.CallID, Arguments: arguments}); err != nil {
			return runtime.Outcome{}, p.fail(record, err)
		}
		result, err = p.invoke(ctx, record, payload, false)
		if err != nil {
			return runtime.Outcome{}, p.fail(record, err)
		}
		record.Phase, record.KnownResult = "known", result
		if err = atomicJSON(p.runner.externalPath(), record); err != nil {
			return runtime.Outcome{}, err
		}
	}
	var decoded any
	json.Unmarshal(result, &decoded)
	if err = sink.ToolResult(runtime.ToolResult{ID: record.ResolutionCallID, Name: record.Gate.Tool, Result: decoded}); err != nil {
		return runtime.Outcome{}, err
	}
	var remote remoteReply
	json.Unmarshal(result, &remote)
	if externalIsPending(record.Gate.Kind, result) {
		record.Gate.Result = result
		record.RequestID, record.Phase = uuid.NewString(), "waiting"
		record.KnownResult = nil
		record.ResolutionCallID = ""
		if err = p.runner.validateExternal(record.Gate); err != nil {
			return runtime.Outcome{}, p.fail(record, err)
		}
		if err = atomicJSON(p.runner.externalPath(), record); err != nil {
			return runtime.Outcome{}, err
		}
		return runtime.Outcome{Pending: &externalTurn{runner: p.runner, record: *record}}, nil
	}
	record.Phase = "continuing"
	if err = atomicJSON(p.runner.externalPath(), record); err != nil {
		return runtime.Outcome{}, err
	}
	resolution, _ := json.Marshal(map[string]any{"remote_agent": record.Gate.Tool, "human_response": json.RawMessage(payload), "actual_remote_result": json.RawMessage(result)})
	turn := runtime.Turn{TaskID: record.TaskID, ContextID: record.ContextID, ContinuationID: record.Gate.NativeID, Origin: record.Origin, Prompt: "A real human response was sent through the saved upstream continuation. Its actual result follows. The original tool/program was not replayed.\n" + string(resolution)}
	continuationCtx := ctx
	cleanup := func() {}
	if len(record.Gate.NativePath) > 0 {
		path := filepath.Join(p.runner.approvalRoot(), "remote-continuation-"+uuid.NewString()+".json")
		if err = atomicJSON(path, map[string]any{"version": 1, "request_id": record.RequestID, "native_path": record.Gate.NativePath, "resolution": turn.Prompt}); err != nil {
			return runtime.Outcome{}, p.fail(record, err)
		}
		continuationCtx = context.WithValue(ctx, childContinuationKey{}, path)
		cleanup = func() { _ = os.Remove(path) }
	}
	defer cleanup()
	if record.Gate.Program != nil && p.runner.cfg.ptcContinuation() == "report-only" {
		continuationCtx = context.WithValue(continuationCtx, ptcReportOnlyKey{}, true)
	}
	out, err := p.runner.run(continuationCtx, turn, sink)
	if err != nil {
		return out, p.fail(record, err)
	}
	if _, ok := out.Pending.(*externalTurn); ok {
		return out, nil
	}
	record.Phase = "complete"
	if err = atomicJSON(p.runner.externalPath(), record); err != nil {
		return out, err
	}
	return out, nil
}

// A rejected form has not resumed the upstream operation. Keep the public task
// parked: returning an error would make the stock supervisor terminate it.
func (p *externalTurn) rejectedMCPInput(ctx context.Context, record *pendingExternal, response runtime.InputResponse, sink runtime.EventSink, validationError error) (runtime.Outcome, error) {
	if record.Gate.Kind != "mcp" || record.Phase != "waiting" || ctx.Err() != nil {
		return runtime.Outcome{}, validationError
	}
	request, ok := p.Request().(*runtime.AskUserRequest)
	answer, valid := response.(*runtime.AskUserResponse)
	if !ok || !valid || answer == nil || answer.ID != request.ID || len(answer.Answers) != len(request.Questions) {
		return runtime.Outcome{}, validationError
	}
	if err := sink.TextDelta(runtime.TextDelta{Text: "Some answers do not match the requested form. Review the questions and answer again."}); err != nil {
		return runtime.Outcome{}, err
	}
	return runtime.Outcome{Pending: p}, nil
}
