package adapter

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	a2atype "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	apia2a "github.com/kagent-dev/kagent/go/api/a2a"
	"github.com/kagent-dev/kagent/go/harness/runtime"
	runtimea2a "github.com/kagent-dev/kagent/go/harness/runtime/a2a"
	"github.com/kagent-dev/kagent/go/harness/runtime/continuation"
	"github.com/kagent-dev/kagent/go/pkg/tracing"
)

type contractPending struct {
	request           runtime.AskUserRequest
	resumed, canceled int
	answer            runtime.InputResponse
}

func (p *contractPending) Request() runtime.InputRequest { return &p.request }
func (p *contractPending) Resume(_ context.Context, answer runtime.InputResponse, _ runtime.EventSink) (runtime.Outcome, error) {
	p.resumed++
	p.answer = answer
	return runtime.Outcome{}, nil
}
func (p *contractPending) Cancel(context.Context, runtime.ModelCallSink) error {
	p.canceled++
	return nil
}

type contractRunner struct{ pending *contractPending }

func (r contractRunner) Run(_ context.Context, _ runtime.Turn, sink runtime.EventSink) (runtime.Outcome, error) {
	if err := sink.SessionStarted(runtime.SessionStarted{ContinuationID: "contract-native"}); err != nil {
		return runtime.Outcome{}, err
	}
	return runtime.Outcome{Pending: r.pending}, nil
}

func contractEvents(executor *InputExecutor, request *a2asrv.ExecutorContext) ([]a2atype.Event, []error) {
	var events []a2atype.Event
	var failures []error
	for event, err := range executor.Execute(context.Background(), request) {
		if event != nil {
			events = append(events, event)
		}
		if err != nil {
			failures = append(failures, err)
		}
	}
	return events, failures
}
func contractTask(t *testing.T, request *a2asrv.ExecutorContext, events []a2atype.Event) *a2atype.Task {
	t.Helper()
	task := &a2atype.Task{ID: request.TaskID, ContextID: request.ContextID}
	for _, event := range events {
		if update, ok := event.(*a2atype.TaskStatusUpdateEvent); ok {
			task.Status = update.Status
		}
	}
	return task
}
func contractAnswer(t *testing.T, task *a2atype.Task, id string, answers [][]string) *a2asrv.ExecutorContext {
	t.Helper()
	message := a2atype.NewMessageForTask(a2atype.MessageRoleUser, task, a2atype.NewTextPart("Actual user answer"))
	response := apia2a.AskUserResponse{Type: apia2a.HITLTypeAskUserResponse, ID: id}
	for _, answer := range answers {
		response.Answers = append(response.Answers, apia2a.AskUserAnswer{Answer: answer})
	}
	if err := apia2a.AttachHITL(message, response); err != nil {
		t.Fatal(err)
	}
	return &a2asrv.ExecutorContext{TaskID: task.ID, ContextID: task.ContextID, StoredTask: task, Message: message}
}

// Exercise the actual stock executor through our ingress wrapper. Invalid input
// must stay invalid and must not invoke either native Resume or Cancel.
func TestA2AQuestionContract(t *testing.T) {
	for _, tc := range []struct {
		name, id        string
		answers         [][]string
		invalid, cancel bool
	}{
		{"standard", "q", [][]string{{"Standard"}, {"PUBLIC_NOTE"}}, false, false},
		{"custom-text", "q", [][]string{{"Custom answer"}, {"PUBLIC_NOTE"}}, false, false},
		{"partial-empty", "q", [][]string{{"Standard"}, {}}, true, false},
		{"all-empty", "q", [][]string{{}, {}}, true, false},
		{"wrong-request", "other", [][]string{{"Standard"}, {"PUBLIC_NOTE"}}, true, false},
		{"missing-answer", "q", [][]string{{"Standard"}}, true, false},
		{"extra-answer", "q", [][]string{{"Standard"}, {"PUBLIC_NOTE"}, {"extra"}}, true, false},
		{"single-choice-cardinality", "q", [][]string{{"Standard", "Other"}, {"PUBLIC_NOTE"}}, true, false},
		{"cancel", "q", nil, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pending := &contractPending{request: runtime.AskUserRequest{ID: "q", Questions: []runtime.AskUserQuestion{{ID: "choice", Question: "Choice?", Choices: []string{"Standard"}}, {ID: "note", Question: "Note?"}}}}
			store, err := continuation.New(t.TempDir(), "question-contract", func(string) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			inner, err := runtimea2a.New(contractRunner{pending}, store, tracing.RuntimeTelemetry{})
			if err != nil {
				t.Fatal(err)
			}
			executor := NewInputExecutor(inner, false)
			first := &a2asrv.ExecutorContext{TaskID: "contract-task", ContextID: "contract-context", Message: a2atype.NewMessage(a2atype.MessageRoleUser, a2atype.NewTextPart("Ask"))}
			events, failures := contractEvents(executor, first)
			if len(failures) != 0 {
				t.Fatal(failures)
			}
			task := contractTask(t, first, events)
			if task.Status.State != a2atype.TaskStateInputRequired {
				t.Fatalf("question not pending: %+v", task.Status)
			}
			if tc.cancel {
				for event, err := range executor.Cancel(context.Background(), &a2asrv.ExecutorContext{TaskID: task.ID, ContextID: task.ContextID, StoredTask: task}) {
					if err != nil {
						t.Fatal(err)
					}
					if update, ok := event.(*a2atype.TaskStatusUpdateEvent); ok {
						task.Status = update.Status
					}
				}
				if task.Status.State != a2atype.TaskStateCanceled || pending.resumed != 0 || pending.canceled != 1 {
					t.Fatalf("cancel changed semantics: %+v %+v", task.Status, pending)
				}
				return
			}
			request := contractAnswer(t, task, tc.id, tc.answers)
			before, _ := json.Marshal(request)
			events, failures = contractEvents(executor, request)
			after, _ := json.Marshal(request)
			if string(before) != string(after) {
				t.Fatal("public input was rewritten")
			}
			if tc.invalid {
				if len(events) != 0 || len(failures) != 1 || pending.resumed != 0 || pending.canceled != 0 {
					t.Fatalf("invalid input reached native execution: events=%d failures=%v pending=%+v", len(events), failures, pending)
				}
				reserved, err := inner.ReservedTaskID()
				if err != nil || reserved != task.ID {
					t.Fatalf("invalid input lost reserved task: %s %v", reserved, err)
				}
				request = contractAnswer(t, task, "q", [][]string{{"Standard"}, {"PUBLIC_NOTE"}})
				events, failures = contractEvents(executor, request)
			}
			if len(failures) != 0 || contractTask(t, request, events).Status.State != a2atype.TaskStateCompleted || pending.resumed != 1 {
				t.Fatalf("valid answer did not resume once: %v %+v", failures, pending)
			}
			want := tc.answers
			if tc.invalid {
				want = [][]string{{"Standard"}, {"PUBLIC_NOTE"}}
			}
			if !reflect.DeepEqual(pending.answer, &runtime.AskUserResponse{ID: "q", Answers: want}) {
				t.Fatalf("answers were changed: %#v", pending.answer)
			}
		})
	}
}

func TestRealDSHA2AQuestionContract(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	for _, mode := range []string{"standard", "custom", "reject-partial-empty", "reject-all-empty", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int64
			questions := []nativeQuestion{{ID: "choice", Question: "Choice?", Options: []questionOption{{Label: "Standard"}}}, {ID: "note", Question: "Note?"}}
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}
				if calls.Add(1) == 1 {
					subAgentToolReply(w, "ask_user_question", map[string]any{"questions": questions})
					return
				}
				raw, _ := json.Marshal(body["messages"])
				if !strings.Contains(string(raw), "answer_to_pending_question") || !strings.Contains(string(raw), "PUBLIC_NOTE") {
					t.Error("actual user answer absent from native history")
				}
				if mode == "custom" && !strings.Contains(string(raw), "Custom answer") {
					t.Error("SDK-valid custom text changed")
				}
				chatReply(w, true, true)
			}))
			defer model.Close()
			cfg := testConfig(t)
			cfg.Executable = binary
			cfg.ModelURL = model.URL + "/v1"
			cfg.UserQuestions = true
			store, err := continuation.New(cfg.DataDir+"/adapter", "question-contract", func(string) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			makeExecutor := func() (*InputExecutor, *runtimea2a.Executor, *Runner) {
				runner, err := New(cfg, os.Environ())
				if err != nil {
					t.Fatal(err)
				}
				inner, err := runtimea2a.New(runner, store, tracing.RuntimeTelemetry{})
				if err != nil {
					t.Fatal(err)
				}
				return NewInputExecutor(inner, false), inner, runner
			}
			executor, _, _ := makeExecutor()
			first := &a2asrv.ExecutorContext{TaskID: "native-question-task", ContextID: "native-question-context", Message: a2atype.NewMessage(a2atype.MessageRoleUser, a2atype.NewTextPart("Ask the user"))}
			events, failures := contractEvents(executor, first)
			if len(failures) != 0 {
				t.Fatal(failures)
			}
			task := contractTask(t, first, events)
			if task.Status.State != a2atype.TaskStateInputRequired {
				t.Fatalf("question not pending: %+v", task.Status)
			}
			question, err := apia2a.ParseAskUserRequest(task.Status.Message)
			if err != nil || question == nil {
				t.Fatalf("question absent: %v", err)
			}
			// A fresh runner/executor loads the pending state, as after Actor restore.
			executor, inner, runner := makeExecutor()
			if mode == "cancel" {
				for event, err := range executor.Cancel(context.Background(), &a2asrv.ExecutorContext{TaskID: task.ID, ContextID: task.ContextID, StoredTask: task}) {
					if err != nil {
						t.Fatal(err)
					}
					if update, ok := event.(*a2atype.TaskStatusUpdateEvent); ok {
						task.Status = update.Status
					}
				}
				if task.Status.State != a2atype.TaskStateCanceled || calls.Load() != 1 {
					t.Fatalf("cancel resumed model: %s calls=%d", task.Status.State, calls.Load())
				}
				return
			}
			if strings.HasPrefix(mode, "reject-") {
				answers := [][]string{{"Standard"}, {}}
				if mode == "reject-all-empty" {
					answers[0] = []string{}
				}
				before, err := os.ReadFile(runner.questionPath())
				if err != nil {
					t.Fatal(err)
				}
				events, failures = contractEvents(executor, contractAnswer(t, task, question.ID, answers))
				after, err := os.ReadFile(runner.questionPath())
				if err != nil {
					t.Fatal(err)
				}
				if len(events) != 0 || len(failures) != 1 || calls.Load() != 1 || string(before) != string(after) {
					t.Fatalf("empty answer bypassed SDK or changed pending state: events=%d errors=%v calls=%d", len(events), failures, calls.Load())
				}
				reserved, err := inner.ReservedTaskID()
				if err != nil || reserved != task.ID {
					t.Fatalf("pending task changed: %s %v", reserved, err)
				}
			}
			choice := "Standard"
			if mode == "custom" {
				choice = "Custom answer"
			}
			request := contractAnswer(t, task, question.ID, [][]string{{choice}, {"PUBLIC_NOTE"}})
			events, failures = contractEvents(executor, request)
			if len(failures) != 0 || contractTask(t, request, events).Status.State != a2atype.TaskStateCompleted || calls.Load() != 2 {
				t.Fatalf("valid answer did not complete once: %v calls=%d", failures, calls.Load())
			}
		})
	}
}
