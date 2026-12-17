package adapter

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/kagent-dev/kagent/go/harness/runtime"
)

type nativeQuestion struct {
	ID       string           `json:"id"`
	Question string           `json:"question"`
	Header   string           `json:"header,omitempty"`
	Options  []questionOption `json:"options,omitempty"`
	Multiple bool             `json:"multi_select,omitempty"`
}
type questionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}
type nativeAnswer struct {
	ID       string   `json:"id"`
	Selected []string `json:"selected"`
	Custom   string   `json:"custom,omitempty"`
}
type questionJob struct {
	TargetID     string               `json:"target_id,omitempty"`
	AdapterOwned bool                 `json:"adapter_owned,omitempty"`
	NativePath   []nativeApprovalNode `json:"native_path,omitempty"`
	Program      *interruptedProgram  `json:"program,omitempty"`
	Version      int                  `json:"version"`
	Segment      string               `json:"segment"`
	NativeID     string               `json:"native_id"`
	CallID       string               `json:"call_id"`
	Questions    []nativeQuestion     `json:"questions"`
}
type pendingQuestion struct {
	TargetID     string                 `json:"target_id,omitempty"`
	AdapterOwned bool                   `json:"adapter_owned,omitempty"`
	NativePath   []nativeApprovalNode   `json:"native_path,omitempty"`
	Program      *interruptedProgram    `json:"program,omitempty"`
	Version      int                    `json:"version"`
	Phase        string                 `json:"phase"`
	TaskID       string                 `json:"task_id"`
	ContextID    string                 `json:"context_id"`
	NativeID     string                 `json:"native_id"`
	CallID       string                 `json:"call_id"`
	Fingerprint  string                 `json:"fingerprint"`
	Origin       runtime.TraceOrigin    `json:"origin,omitzero"`
	Questions    []nativeQuestion       `json:"questions"`
	Request      runtime.AskUserRequest `json:"request"`
}
type questionTurn struct {
	runner *Runner
	record pendingQuestion
}
type questionReplyKey struct{}

func (r *Runner) questionRoot() string { return filepath.Join(r.cfg.DataDir, "adapter/questions") }
func (r *Runner) questionPath() string { return filepath.Join(r.questionRoot(), "pending.json") }
func (r *Runner) questionFingerprint() string {
	b, _ := json.Marshal(r.cfg)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}
func validQuestionText(s string, max int) bool {
	return utf8.ValidString(s) && strings.TrimSpace(s) != "" && len(s) <= max
}
func questionRequest(id string, questions []nativeQuestion) (runtime.AskUserRequest, error) {
	req := runtime.AskUserRequest{ID: id, Hint: "Answer these questions to continue the same task."}
	if len(questions) < 1 || len(questions) > 8 {
		return req, fmt.Errorf("invalid native question count")
	}
	seen := map[string]bool{}
	for _, q := range questions {
		if !validQuestionText(q.ID, 128) || seen[q.ID] || !validQuestionText(q.Question, 8192) || len(q.Header) > 512 || len(q.Options) > 32 {
			return req, fmt.Errorf("invalid native question")
		}
		seen[q.ID] = true
		text := q.Question
		if q.Header != "" {
			text = q.Header + "\n" + text
		}
		item := runtime.AskUserQuestion{ID: q.ID, Question: text, Multiple: q.Multiple}
		labels := map[string]bool{}
		for _, option := range q.Options {
			if !validQuestionText(option.Label, 512) || labels[option.Label] || len(option.Description) > 2048 {
				return req, fmt.Errorf("invalid native question choice")
			}
			labels[option.Label] = true
			item.Choices = append(item.Choices, option.Label)
			if option.Description != "" {
				item.Question += "\n" + option.Label + ": " + option.Description
			}
		}
		req.Questions = append(req.Questions, item)
	}
	b, _ := json.Marshal(questions)
	if len(b) > 65536 {
		return req, fmt.Errorf("native questions exceed 64 KiB")
	}
	return req, nil
}
func (r *Runner) loadQuestion() (*pendingQuestion, error) {
	var p pendingQuestion
	if err := readPrivateJSON(r.questionPath(), &p); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if p.Version != 1 || p.TaskID == "" || p.ContextID == "" || p.CallID == "" || p.Request.ID == "" {
		return nil, fmt.Errorf("invalid pending question identity")
	}
	if _, err := uuid.Parse(p.NativeID); err != nil {
		return nil, fmt.Errorf("invalid question session")
	}
	if err := r.validateQuestionOwnership(p.NativeID, p.TargetID, p.CallID, p.AdapterOwned, p.NativePath, p.Program); err != nil {
		return nil, err
	}
	req, err := questionRequest(p.Request.ID, p.Questions)
	if err != nil || !reflect.DeepEqual(req, p.Request) {
		return nil, fmt.Errorf("pending question payload changed")
	}
	switch p.Phase {
	case "waiting", "continuing", "complete", "canceled", "abandoned":
	default:
		return nil, fmt.Errorf("invalid question phase")
	}
	return &p, nil
}
func (r *Runner) findQuestion(segment, native string) (*questionJob, error) {
	var job questionJob
	if err := readPrivateJSON(filepath.Join(r.questionRoot(), segment, "question.json"), &job); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if !r.cfg.UserQuestions || job.Version != 1 || job.Segment != segment || job.NativeID != native || job.CallID == "" {
		return nil, fmt.Errorf("invalid native question gate")
	}
	if err := r.validateQuestionOwnership(job.NativeID, job.TargetID, job.CallID, job.AdapterOwned, job.NativePath, job.Program); err != nil {
		return nil, err
	}
	if _, err := questionRequest("validation", job.Questions); err != nil {
		return nil, err
	}
	return &job, nil
}
func (r *Runner) saveQuestion(turn runtime.Turn, job *questionJob) (runtime.Outcome, error) {
	if turn.TaskID == "" || turn.ContextID == "" {
		return runtime.Outcome{}, fmt.Errorf("user question requires A2A task ownership")
	}
	// Match the private JSON's omitempty representation before retaining a hot
	// continuation. An explicit options:[] has the same meaning as no options.
	for i := range job.Questions {
		if len(job.Questions[i].Options) == 0 {
			job.Questions[i].Options = nil
		}
	}
	req, err := questionRequest(uuid.NewString(), job.Questions)
	if err != nil {
		return runtime.Outcome{}, err
	}
	p := pendingQuestion{TargetID: job.TargetID, AdapterOwned: job.AdapterOwned, NativePath: job.NativePath, Program: job.Program, Version: 1, Phase: "waiting", TaskID: turn.TaskID, ContextID: turn.ContextID, NativeID: job.NativeID, CallID: job.CallID, Fingerprint: r.questionFingerprint(), Questions: job.Questions, Request: req, Origin: turn.Origin}
	if err := atomicJSON(r.questionPath(), p); err != nil {
		return runtime.Outcome{}, err
	}
	return runtime.Outcome{Pending: &questionTurn{runner: r, record: p}}, nil
}
func (p *questionTurn) Request() runtime.InputRequest {
	b, _ := json.Marshal(p.record.Request)
	var request runtime.AskUserRequest
	_ = json.Unmarshal(b, &request)
	return &request
}
func (p *questionTurn) TraceOrigin() runtime.TraceOrigin { return p.record.Origin }
func (p *questionTurn) current() (*pendingQuestion, error) {
	r, err := p.runner.loadQuestion()
	if err != nil {
		return nil, err
	}
	if r == nil || r.TaskID != p.record.TaskID || r.ContextID != p.record.ContextID || r.NativeID != p.record.NativeID || r.CallID != p.record.CallID || !reflect.DeepEqual(r.Request, p.record.Request) || !reflect.DeepEqual(r.Questions, p.record.Questions) || r.TargetID != p.record.TargetID || r.AdapterOwned != p.record.AdapterOwned || !reflect.DeepEqual(r.NativePath, p.record.NativePath) || !reflect.DeepEqual(r.Program, p.record.Program) {
		return nil, fmt.Errorf("pending question ownership changed")
	}
	return r, nil
}
func (p *questionTurn) fail(r *pendingQuestion, cause error) error {
	r.Phase = "abandoned"
	return errors.Join(cause, atomicJSON(p.runner.questionPath(), r), p.runner.abandon())
}
func (p *questionTurn) Cancel(_ context.Context, _ runtime.ModelCallSink) error {
	if !p.runner.mu.TryLock() {
		return fmt.Errorf("DSH question is active")
	}
	defer p.runner.mu.Unlock()
	r, err := p.current()
	if err != nil {
		return err
	}
	if r.Phase == "continuing" || r.Phase == "abandoned" {
		return p.fail(r, runtime.ErrSessionAbandoned)
	}
	if r.Phase != "waiting" && r.Phase != "canceled" {
		return fmt.Errorf("question is already resolved")
	}
	// DSH has no public dismiss API. Preserve the unanswered native question as
	// history; cancel the platform continuation without fabricating an answer.
	r.Phase = "canceled"
	return atomicJSON(p.runner.questionPath(), r)
}
func questionAnswers(questions []nativeQuestion, response *runtime.AskUserResponse) ([]nativeAnswer, error) {
	if len(response.Answers) != len(questions) {
		return nil, fmt.Errorf("answer count does not match questions")
	}
	answers := make([]nativeAnswer, len(questions))
	for i, q := range questions {
		values := response.Answers[i]
		if len(values) > 33 || !q.Multiple && len(values) > 1 {
			return nil, fmt.Errorf("invalid answer cardinality")
		}
		answer := nativeAnswer{ID: q.ID, Selected: []string{}}
		seen := map[string]bool{}
		for _, value := range values {
			if !validQuestionText(value, 8192) || seen[value] {
				return nil, fmt.Errorf("invalid or duplicate answer")
			}
			seen[value] = true
			known := false
			for _, option := range q.Options {
				if value == option.Label {
					known = true
					break
				}
			}
			if known {
				answer.Selected = append(answer.Selected, value)
			} else if answer.Custom == "" {
				answer.Custom = value
			} else {
				return nil, fmt.Errorf("only one free-form answer is allowed per question")
			}
		}
		answers[i] = answer
	}
	return answers, nil
}
func (p *questionTurn) Resume(ctx context.Context, response runtime.InputResponse, sink runtime.EventSink) (runtime.Outcome, error) {
	if !p.runner.mu.TryLock() {
		return runtime.Outcome{}, fmt.Errorf("DSH question is active")
	}
	defer p.runner.mu.Unlock()
	r, err := p.current()
	if err != nil {
		return runtime.Outcome{}, err
	}
	reply, ok := response.(*runtime.AskUserResponse)
	if !ok || reply == nil || reply.ID != r.Request.ID {
		return runtime.Outcome{}, fmt.Errorf("question response does not match request")
	}
	if r.Phase != "waiting" {
		return runtime.Outcome{}, fmt.Errorf("question is already resolved")
	}
	if !p.runner.cfg.UserQuestions || r.Fingerprint != p.runner.questionFingerprint() {
		return runtime.Outcome{}, p.fail(r, runtime.ErrSessionAbandoned)
	}
	answers, err := questionAnswers(r.Questions, reply)
	if err != nil {
		return runtime.Outcome{}, err
	}
	if err := ctx.Err(); err != nil {
		return runtime.Outcome{}, err
	}
	clearCaller, err := p.runner.prepareCaller(ctx)
	if err != nil {
		return runtime.Outcome{}, err
	}
	defer clearCaller()
	token := uuid.NewString()
	path := filepath.Join(p.runner.questionRoot(), token+"-reply.json")
	ack := filepath.Join(p.runner.questionRoot(), token+"-ack.json")
	defer os.Remove(path)
	defer os.Remove(ack)
	if err := atomicJSON(path, map[string]any{"version": 1, "request_id": token, "native_id": r.NativeID, "target_id": questionTarget(r.NativeID, r.TargetID), "adapter_owned": r.AdapterOwned, "native_path": r.NativePath, "program": r.Program, "questions": r.Questions, "call_id": r.CallID, "answers": answers, "ack_path": ack}); err != nil {
		return runtime.Outcome{}, err
	}
	r.Phase = "continuing"
	if err := atomicJSON(p.runner.questionPath(), r); err != nil {
		return runtime.Outcome{}, err
	}
	turn := runtime.Turn{TaskID: r.TaskID, ContextID: r.ContextID, ContinuationID: r.NativeID, Origin: r.Origin, Prompt: "Continue the original task using the user structured answer supplied to the existing native conversation. Do not ask the same question or replay an interrupted program."}
	out, err := p.runner.run(context.WithValue(ctx, questionReplyKey{}, path), turn, sink)
	if err != nil {
		if ctx.Err() != nil {
			r.Phase = "canceled"
			return runtime.Outcome{}, errors.Join(ctx.Err(), atomicJSON(p.runner.questionPath(), r))
		}
		return runtime.Outcome{}, p.fail(r, err)
	}
	var receipt struct {
		Version  int    `json:"version"`
		NativeID string `json:"native_id"`
		TargetID string `json:"target_id"`
		CallID   string `json:"call_id"`
	}
	if err := readPrivateJSON(ack, &receipt); err != nil || receipt.Version != 1 || receipt.NativeID != r.NativeID || receipt.TargetID != questionTarget(r.NativeID, r.TargetID) || receipt.CallID != r.CallID {
		return runtime.Outcome{}, p.fail(r, runtime.ErrSessionAbandoned)
	}
	// A subsequent question replaces this record. A subsequent approval has
	// separate storage and must not leave the old question in continuing phase.
	if _, ok := out.Pending.(*questionTurn); !ok {
		r.Phase = "complete"
		if err := atomicJSON(p.runner.questionPath(), r); err != nil {
			return runtime.Outcome{}, p.fail(r, err)
		}
	}
	return out, nil
}

func questionTarget(root, target string) string {
	if target == "" {
		return root
	}
	return target
}
func (r *Runner) validateQuestionOwnership(root, target, callID string, owned bool, path []nativeApprovalNode, program *interruptedProgram) error {
	target = questionTarget(root, target)
	if _, err := uuid.Parse(target); err != nil {
		return fmt.Errorf("invalid question target")
	}
	if !owned && (len(path) > 0 || program != nil || target != root) {
		return fmt.Errorf("unexpected native question route")
	}
	if target != root {
		if !owned || len(path) < 2 || len(path) > 9 || path[0].ID != root || path[0].Preset != "kagent-root" || path[len(path)-1].ID != target {
			return fmt.Errorf("invalid child question route")
		}
		_, presets, err := r.declaredChild(path[len(path)-1].Preset)
		if err != nil || len(presets) != len(path) {
			return fmt.Errorf("question child is no longer declared")
		}
		seen := map[string]bool{}
		for i, node := range path {
			if _, err := uuid.Parse(node.ID); err != nil || seen[node.ID] || node.Preset != presets[i] {
				return fmt.Errorf("child question ownership changed")
			}
			seen[node.ID] = true
		}
	} else if len(path) > 0 {
		return fmt.Errorf("root question has a child route")
	}
	return validateProgram(program, callID, target)
}
