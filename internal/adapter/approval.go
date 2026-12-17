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
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/kagent-dev/kagent/go/harness/runtime"
)

type approvalJob struct {
	Program    *interruptedProgram  `json:"program,omitempty"`
	NativePath []nativeApprovalNode `json:"native_path,omitempty"`
	FileState  json.RawMessage      `json:"file_state,omitempty"`
	Kind       string               `json:"kind,omitempty"`
	CallID     string               `json:"call_id,omitempty"`
	Version    int                  `json:"version"`
	Segment    string               `json:"segment"`
	Server     string               `json:"server"`
	Tool       string               `json:"tool"`
	Arguments  map[string]any       `json:"arguments"`
}
type pendingApproval struct {
	ProgramContinuation string                    `json:"program_continuation,omitempty"`
	Program             *interruptedProgram       `json:"program,omitempty"`
	NativeCallID        string                    `json:"native_call_id,omitempty"`
	NativePath          []nativeApprovalNode      `json:"native_path,omitempty"`
	FileState           json.RawMessage           `json:"file_state,omitempty"`
	Kind                string                    `json:"kind,omitempty"`
	Version             int                       `json:"version"`
	Phase               string                    `json:"phase"`
	TaskID              string                    `json:"task_id"`
	ContextID           string                    `json:"context_id"`
	NativeID            string                    `json:"native_id"`
	Server              string                    `json:"server"`
	ServerFingerprint   string                    `json:"server_fingerprint"`
	Tool                string                    `json:"tool"`
	Origin              runtime.TraceOrigin       `json:"origin,omitzero"`
	Request             runtime.ApprovalRequest   `json:"request"`
	Decision            *runtime.ApprovalDecision `json:"decision,omitempty"`
	Result              json.RawMessage           `json:"result,omitempty"`
}
type approvalTurn struct {
	runner *Runner
	record pendingApproval
}

func (r *Runner) approvalRoot() string { return filepath.Join(r.cfg.DataDir, "adapter/approval") }
func (r *Runner) pendingPath() string  { return filepath.Join(r.approvalRoot(), "pending.json") }

func atomicJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}
func readPrivateJSON(path string, value any) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > 16<<20 {
		return fmt.Errorf("invalid private continuation file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err = d.Decode(value); err != nil {
		return fmt.Errorf("invalid private continuation encoding")
	}
	if err := d.Decode(&struct{}{}); err != io.EOF {
		return fmt.Errorf("trailing private continuation data")
	}
	return nil
}
func (r *Runner) loadPending() (*pendingApproval, error) {
	var p pendingApproval
	if err := readPrivateJSON(r.pendingPath(), &p); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if (p.Kind != "" && p.Kind != "native" && p.Kind != "child-mcp" && p.Kind != "child-native") || p.Version != 1 || p.TaskID == "" || p.ContextID == "" || p.Request.ID == "" || p.Request.CallID == "" || p.Server == "" || p.Tool == "" {
		return nil, fmt.Errorf("invalid pending approval identity")
	}
	if _, err := uuid.Parse(p.NativeID); err != nil {
		return nil, fmt.Errorf("invalid pending native identity")
	}
	if isChildApproval(p.Kind) && p.NativeCallID == "" {
		return nil, fmt.Errorf("child native call identity missing")
	}
	if err := r.validateChildPath(p.Kind, p.Server, p.Tool, p.NativeID, p.NativePath); err != nil {
		return nil, err
	}
	if p.Program != nil && p.Program.Version == 1 && r.cfg.ToolMode != "ptc" {
		return nil, fmt.Errorf("program approval requires the original PTC mode")
	}
	if p.Program != nil && (p.ProgramContinuation != "report-only" && p.ProgramContinuation != "continue" || p.ProgramContinuation != r.cfg.ptcContinuation()) {
		return nil, runtime.ErrSessionAbandoned
	}
	if p.Program == nil && p.ProgramContinuation != "" {
		return nil, fmt.Errorf("unexpected PTC continuation policy")
	}
	owner := p.NativeID
	if isChildApproval(p.Kind) {
		owner = p.NativePath[len(p.NativePath)-1].ID
	}
	if err := validateProgram(p.Program, p.NativeCallID, owner); err != nil {
		return nil, err
	}
	switch p.Phase {
	case "waiting":
		if p.Decision != nil || len(p.Result) > 0 {
			return nil, fmt.Errorf("waiting approval already resolved")
		}
	case "executing":
		if p.Decision == nil || !p.Decision.Approved {
			return nil, fmt.Errorf("invalid executing approval")
		}
	case "result", "continuing", "complete":
		if p.Decision == nil || len(p.Result) == 0 {
			return nil, fmt.Errorf("approval result is unavailable")
		}
	case "canceled", "abandoned":
	default:
		return nil, fmt.Errorf("unknown approval phase")
	}
	return &p, nil
}
func (r *Runner) RestorePending() (string, string, runtime.PendingTurn, error) {
	if _, err := os.Stat(r.abandoned()); err == nil {
		return "", "", nil, runtime.ErrSessionAbandoned
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", "", nil, err
	}
	external, err := r.loadExternal()
	if err != nil {
		return "", "", nil, err
	}
	if external != nil && external.Phase != "complete" && external.Phase != "canceled" {
		if (external.Phase != "waiting" && external.Phase != "known") || external.Fingerprint != r.externalFingerprint() {
			return "", "", nil, runtime.ErrSessionAbandoned
		}
		return external.TaskID, external.ContextID, &externalTurn{runner: r, record: *external}, nil
	}
	question, err := r.loadQuestion()
	if err != nil {
		return "", "", nil, err
	}
	if question != nil && question.Phase != "complete" && question.Phase != "canceled" {
		if question.Phase != "waiting" || !r.cfg.UserQuestions || question.Fingerprint != r.questionFingerprint() {
			return "", "", nil, runtime.ErrSessionAbandoned
		}
		return question.TaskID, question.ContextID, &questionTurn{runner: r, record: *question}, nil
	}
	p, err := r.loadPending()
	if err != nil || p == nil {
		return "", "", nil, err
	}
	if fingerprint, err := r.approvalFingerprint(p.Kind, p.Server, p.Tool); err != nil || fingerprint != p.ServerFingerprint {
		return "", "", nil, runtime.ErrSessionAbandoned
	}
	switch p.Phase {
	case "complete", "canceled":
		return "", "", nil, nil
	case "executing", "continuing", "abandoned":
		return "", "", nil, runtime.ErrSessionAbandoned
	}
	return p.TaskID, p.ContextID, &approvalTurn{runner: r, record: *p}, nil
}
func (r *Runner) protectedServer(name, tool string) (int, error) {
	for i, s := range r.cfg.MCPServers {
		if s["name"] != name {
			continue
		}
		if s["requireApproval"] != true {
			return 0, fmt.Errorf("server is not approval protected")
		}
		if !allowedMCPName(s, tool) {
			return 0, fmt.Errorf("tool is outside the configured allowlist")
		}
		return i, nil
	}
	return 0, fmt.Errorf("approval server no longer configured")
}

func (r *Runner) serverFingerprint(server, tool string) (string, error) {
	spec, _, _, err := r.approvalServer(server, tool)
	if err != nil {
		return "", err
	}

	for _, key := range []string{"headers", "env"} {
		if entries, ok := spec[key].([]map[string]string); ok {
			values := map[string]string{}
			for _, entry := range entries {
				values[entry["name"]] = entry["value"]
			}
			spec[key] = values
		}
	}
	if tools, ok := spec["allowedTools"].([]string); ok {
		tools = append([]string(nil), tools...)
		sort.Strings(tools)
		spec["allowedTools"] = tools
	}
	data, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}
func (r *Runner) findApproval(segment string, events *eventProjection) (*approvalJob, string, error) {
	files, err := os.ReadDir(filepath.Join(r.approvalRoot(), segment))
	if err != nil {
		return nil, "", err
	}
	for _, file := range files {
		if !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		var job approvalJob
		if err := readPrivateJSON(filepath.Join(r.approvalRoot(), segment, file.Name()), &job); err != nil {
			return nil, "", err
		}
		if job.Version != 1 || job.Segment != segment || job.Tool == "" {
			return nil, "", fmt.Errorf("invalid approval gate")
		}
		if _, err := r.approvalFingerprint(job.Kind, job.Server, job.Tool); err != nil {
			return nil, "", err
		}
		if isChildApproval(job.Kind) || job.Program != nil {
			if job.CallID == "" || isChildApproval(job.Kind) && len(job.NativePath) == 0 {
				return nil, "", fmt.Errorf("child approval call identity missing")
			}
			if err := r.validateChildPath(job.Kind, job.Server, job.Tool, events.sessionID, job.NativePath); err != nil {
				return nil, "", err
			}
			owner := events.sessionID
			if isChildApproval(job.Kind) {
				owner = job.NativePath[len(job.NativePath)-1].ID
			}
			if err := validateProgram(job.Program, job.CallID, owner); err != nil {
				return nil, "", err
			}
			if job.Program != nil && !isChildApproval(job.Kind) {
				outer := events.tools[job.Program.CallID]
				if outer == nil {
					continue
				}
				if outer.name != job.Program.outerTool() || !reflect.DeepEqual(outer.args, job.Program.Arguments) {
					return nil, "", fmt.Errorf("outer program identity mismatch")
				}
			}
			return &job, uuid.NewSHA1(uuid.NameSpaceOID, []byte(segment+"\x00"+owner+"\x00"+job.CallID)).String(), nil
		}
		matched := ""
		for id, tool := range events.tools {
			if tool.name == approvalName(job.Kind, job.Server, job.Tool) && reflect.DeepEqual(tool.args, job.Arguments) && (job.Kind != "native" || id == job.CallID) {
				if matched != "" {
					return nil, "", fmt.Errorf("ambiguous approval call identity")
				}
				matched = id
			}
		}
		if matched != "" {
			return &job, matched, nil
		}
	}
	return nil, "", nil
}
func (r *Runner) saveWaiting(turn runtime.Turn, native string, job *approvalJob, callID string) (runtime.Outcome, error) {
	fingerprint, err := r.approvalFingerprint(job.Kind, job.Server, job.Tool)
	if err != nil {
		return runtime.Outcome{}, err
	}
	p := pendingApproval{Program: job.Program, NativeCallID: job.CallID, NativePath: job.NativePath, FileState: job.FileState, Kind: job.Kind, Version: 1, Phase: "waiting", TaskID: turn.TaskID, ContextID: turn.ContextID, NativeID: native, Server: job.Server, Tool: job.Tool, Origin: turn.Origin,
		ServerFingerprint: fingerprint,
		Request:           runtime.ApprovalRequest{ID: uuid.NewString(), CallID: callID, Name: approvalName(job.Kind, job.Server, job.Tool), Args: job.Arguments, Hint: "Approve this exact tool operation?"}}
	if job.Program != nil {
		p.Request.Hint = "Approve only this exact nested operation. The outer tool has stopped and its remaining execution will not resume; previous effects remain."
		p.ProgramContinuation = r.cfg.ptcContinuation()
		if p.ProgramContinuation == "report-only" {
			p.Request.Hint += " This task will report the result only; additional tools require a new user message."
		}
	}
	if p.TaskID == "" || p.ContextID == "" {
		return runtime.Outcome{}, fmt.Errorf("approval requires A2A task ownership")
	}
	if err := atomicJSON(r.pendingPath(), p); err != nil {
		return runtime.Outcome{}, err
	}
	return runtime.Outcome{Pending: &approvalTurn{runner: r, record: p}}, nil
}
func (p *approvalTurn) Request() runtime.InputRequest    { return &p.record.Request }
func (p *approvalTurn) TraceOrigin() runtime.TraceOrigin { return p.record.Origin }
func (p *approvalTurn) current() (*pendingApproval, error) {
	r, err := p.runner.loadPending()
	if err != nil {
		return nil, err
	}
	if r == nil || r.TaskID != p.record.TaskID || r.ContextID != p.record.ContextID || r.NativeID != p.record.NativeID || r.NativeCallID != p.record.NativeCallID || r.ProgramContinuation != p.record.ProgramContinuation || !reflect.DeepEqual(r.NativePath, p.record.NativePath) || !reflect.DeepEqual(r.Program, p.record.Program) || !reflect.DeepEqual(r.Request, p.record.Request) {
		return nil, fmt.Errorf("pending approval ownership changed")
	}
	return r, nil
}
func (p *approvalTurn) Cancel(_ context.Context, _ runtime.ModelCallSink) error {
	if !p.runner.mu.TryLock() {
		return fmt.Errorf("DSH approval is active")
	}
	defer p.runner.mu.Unlock()
	r, err := p.current()
	if err != nil {
		return err
	}
	if r.Phase == "executing" || r.Phase == "continuing" {
		return p.fail(r, runtime.ErrSessionAbandoned)
	}
	r.Phase = "canceled"
	return atomicJSON(p.runner.pendingPath(), r)
}
func (p *approvalTurn) fail(r *pendingApproval, cause error) error {
	r.Phase = "abandoned"
	return errors.Join(cause, atomicJSON(p.runner.pendingPath(), r), p.runner.abandon())
}

func (p *approvalTurn) Resume(ctx context.Context, response runtime.InputResponse, sink runtime.EventSink) (runtime.Outcome, error) {
	if !p.runner.mu.TryLock() {
		return runtime.Outcome{}, fmt.Errorf("DSH approval is active")
	}
	defer p.runner.mu.Unlock()
	r, err := p.current()
	if err != nil {
		return runtime.Outcome{}, err
	}
	decision, ok := response.(*runtime.ApprovalDecision)
	if !ok || decision.ID != r.Request.ID {
		return runtime.Outcome{}, fmt.Errorf("approval response does not match request")
	}
	if r.Phase != "waiting" && r.Phase != "result" {
		return runtime.Outcome{}, fmt.Errorf("approval is already resolved")
	}
	if r.Decision != nil && !reflect.DeepEqual(r.Decision, decision) {
		return runtime.Outcome{}, fmt.Errorf("approval decision changed after resolution")
	}
	if fingerprint, err := p.runner.approvalFingerprint(r.Kind, r.Server, r.Tool); err != nil || fingerprint != r.ServerFingerprint {
		return runtime.Outcome{}, p.fail(r, runtime.ErrSessionAbandoned)
	}
	clearCaller, callerErr := p.runner.prepareCaller(ctx)
	if callerErr != nil {
		return runtime.Outcome{}, callerErr
	}
	defer clearCaller()

	if r.Phase == "waiting" {
		r.Decision = decision
		if decision.Approved {
			r.Phase = "executing"
			if err := atomicJSON(p.runner.pendingPath(), r); err != nil {
				return runtime.Outcome{}, err
			}
			if observer, ok := sink.(runtime.ToolExecutionSink); ok {
				activity := runtime.ToolCall{ParentToolID: programPublicID(r.Program, isChildApproval(r.Kind)), ID: r.Request.CallID, Name: r.Request.Name, Arguments: r.Request.Args}
				if r.Kind == "" || r.Kind == "child-mcp" {
					activity.MCPServer = r.Server
					activity.MCPTool = r.Tool
				}
				observer.ToolExecutionStarted(activity)
			}
			result, sent, callErr := p.runner.executeApproved(ctx, r)
			if observer, ok := sink.(runtime.ToolExecutionSink); ok {
				observer.ToolExecutionFinished(runtime.ToolResult{ID: r.Request.CallID, Name: r.Request.Name, Result: json.RawMessage(result), IsError: callErr != nil})
			}
			if callErr != nil {
				if !sent && ctx.Err() == nil {
					r.Phase = "waiting"
					r.Decision = nil
					if err := atomicJSON(p.runner.pendingPath(), r); err != nil {
						return runtime.Outcome{}, err
					}
					return runtime.Outcome{Pending: &approvalTurn{runner: p.runner, record: *r}}, nil
				}
				return runtime.Outcome{}, p.fail(r, fmt.Errorf("approved tool call outcome is uncertain: %w", runtime.ErrSessionAbandoned))
			}
			r.Result = result
		} else {
			r.Result, _ = json.Marshal(map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": "Tool call denied by the user: " + decision.RejectionReason}}})
		}
		r.Phase = "result"
		if err := atomicJSON(p.runner.pendingPath(), r); err != nil {
			return runtime.Outcome{}, p.fail(r, err)
		}
	}
	var result struct {
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(r.Result, &result); err != nil {
		return runtime.Outcome{}, p.fail(r, err)
	}
	status := runtime.ToolRan
	if !r.Decision.Approved {
		status = runtime.ToolDeclined
	}
	if err := sink.ToolResult(runtime.ToolResult{ID: r.Request.CallID, Name: r.Request.Name, Result: r.Result, IsError: result.IsError, Status: status}); err != nil {
		return runtime.Outcome{}, p.fail(r, err)
	}
	r.Phase = "continuing"
	if err := atomicJSON(p.runner.pendingPath(), r); err != nil {
		return runtime.Outcome{}, p.fail(r, err)
	}
	// ACP has no inject-tool-result API. The original native call was canceled
	// without execution. Explicitly record this external approved/denied result
	// as a new native user context, preserving honest native history.
	payload, _ := json.Marshal(map[string]any{"tool": r.Request.Name, "arguments": r.Request.Args, "approved": r.Decision.Approved, "result": r.Result, "interrupted_program": r.Program})
	turn := runtime.Turn{TaskID: r.TaskID, ContextID: r.ContextID, ContinuationID: r.NativeID, Origin: r.Origin,
		Prompt: "Continue the interrupted task. The adapter resolved the human approval and, only if approved, executed the exact saved operation through its native runtime. Use this actual result; do not repeat this operation. Resolution: " + string(payload)}
	if !isNativeApproval(r.Kind) && r.Decision.Approved {
		if out, handled, err := p.runner.externalFromApproved(turn, r, r.Result); handled {
			if err != nil {
				return out, p.fail(r, err)
			}
			r.Phase = "complete"
			if err = atomicJSON(p.runner.pendingPath(), r); err != nil {
				return out, p.fail(r, err)
			}
			return out, nil
		}
	}
	if r.Program != nil {
		turn.Prompt += " The original outer tool was interrupted and closed. Its memory and remaining code are not resumed. Use the recorded completed operations and this exact resolved operation. Do not replay the interrupted outer tool or repeat completed effects; continue the Agent task with new explicit steps if needed. The recorded operations cover tool calls only. Direct file, network or process effects are not journaled; inspect actual state before new steps and do not infer a rollback."
		if r.ProgramContinuation == "report-only" {
			turn.Prompt = "Report the actual approval result to the user and finish this task. The adapter has resolved only the exact saved operation; this turn cannot execute any additional tools or programs. Do not recreate the interrupted program's tail, inspect files, or perform follow-up steps. A new user message is required for further operations. Resolution: " + string(payload)
		}
	}
	continuationCtx, cleanup, err := p.runner.childContinuation(ptcReportContext(ctx, r), r, turn.Prompt)
	if err != nil {
		return runtime.Outcome{}, p.fail(r, err)
	}
	defer cleanup()
	if isChildApproval(r.Kind) {
		turn.Prompt = "The adapter is delivering a saved approval result to the original child session. Wait for its actual result and report it. Do not repeat the operation or create a replacement child."
	}
	out, err := p.runner.run(continuationCtx, turn, sink)
	if err != nil {
		if ctx.Err() != nil {
			r.Phase = "canceled"
			if e := atomicJSON(p.runner.pendingPath(), r); e != nil {
				return runtime.Outcome{}, p.fail(r, e)
			}
			return runtime.Outcome{}, ctx.Err()
		}
		return runtime.Outcome{}, p.fail(r, err)
	}
	if out.Pending != nil {
		if _, ok := out.Pending.(*questionTurn); ok {
			r.Phase = "complete"
			if err := atomicJSON(p.runner.pendingPath(), r); err != nil {
				return runtime.Outcome{}, p.fail(r, err)
			}
		}
		return out, nil
	}
	r.Phase = "complete"
	if err := atomicJSON(p.runner.pendingPath(), r); err != nil {
		return runtime.Outcome{}, p.fail(r, err)
	}
	return out, nil
}

func (r *Runner) callApproved(ctx context.Context, p *pendingApproval) (json.RawMessage, bool, error) {
	_, specPath, _, err := r.approvalServer(p.Server, p.Tool)
	if err != nil {
		return nil, false, err
	}
	node, err := exec.LookPath("node")
	if err != nil {
		return nil, false, err
	}
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	command := exec.CommandContext(callCtx, node, r.cfg.runtimeFile("helpers/mcp-bridge.mjs"), specPath, "--approved-call")
	command.Env = r.environment
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.WaitDelay = 2 * time.Second
	command.Cancel = func() error { return syscall.Kill(-command.Process.Pid, syscall.SIGKILL) }
	job, _ := json.Marshal(map[string]any{"name": p.Tool, "arguments": p.Request.Args})
	command.Stdin = bytes.NewReader(job)
	var output boundedOutput
	command.Stdout = &output
	callErr := command.Run()
	var reply struct {
		OK     bool            `json:"ok"`
		Sent   bool            `json:"sent"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(output.Bytes(), &reply); err != nil {
		return nil, true, fmt.Errorf("approved MCP caller did not confirm an outcome")
	}
	if reply.OK && len(reply.Result) > 0 {
		return reply.Result, true, nil
	}
	if callErr == nil {
		callErr = fmt.Errorf("approved MCP request failed")
	}
	return nil, reply.Sent, callErr
}

type boundedOutput struct{ bytes.Buffer }

func (b *boundedOutput) Write(value []byte) (int, error) {
	if b.Len()+len(value) > 16<<20 {
		return 0, fmt.Errorf("approved MCP result too large")
	}
	return b.Buffer.Write(value)
}

func allowedMCPName(spec map[string]any, tool string) bool {
	feature := map[string]string{"kagent_list_prompts": "prompts", "kagent_get_prompt": "prompts", "kagent_subscribe_resource": "resources", "kagent_unsubscribe_resource": "resources", "kagent_task_start": "tasks", "kagent_task_get": "tasks", "kagent_task_result": "tasks", "kagent_task_cancel": "tasks", "kagent_task_list": "tasks"}[tool]
	if feature != "" {
		extensions, _ := spec["extensions"].([]string)
		for _, enabled := range extensions {
			if enabled == feature {
				return true
			}
		}
	}
	allowed, _ := spec["allowedTools"].([]string)
	if len(allowed) == 0 {
		return true
	}
	for _, name := range allowed {
		if name == tool || name == "*" {
			return true
		}
	}
	return false
}
