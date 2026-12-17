package adapter

import (
	"context"
	"os"
	"sync/atomic"
	"testing"

	a2atype "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	apia2a "github.com/kagent-dev/kagent/go/api/a2a"
	runtimea2a "github.com/kagent-dev/kagent/go/harness/runtime/a2a"
	"github.com/kagent-dev/kagent/go/harness/runtime/continuation"
	"github.com/kagent-dev/kagent/go/pkg/tracing"
)

func verifyA2AMCPInputRetry(t *testing.T, cfg Config, models, originals, replies *atomic.Int64) {
	t.Helper()
	executor := func() *InputExecutor {
		runner, err := New(cfg, os.Environ())
		if err != nil {
			t.Fatal(err)
		}
		store, err := continuation.New(cfg.DataDir+"/adapter", "mcp-a2a-retry", func(string) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		inner, err := runtimea2a.New(runner, store, tracing.RuntimeTelemetry{})
		if err != nil {
			t.Fatal(err)
		}
		return NewInputExecutor(inner, false)
	}
	run := func(stored *a2atype.Task, message *a2atype.Message) *a2atype.Task {
		request := &a2asrv.ExecutorContext{TaskID: "input-task", ContextID: "input-context", StoredTask: stored, Message: message}
		result := &a2atype.Task{ID: request.TaskID, ContextID: request.ContextID}
		for event, err := range executor().Execute(context.Background(), request) {
			if err != nil {
				t.Fatal(err)
			}
			if update, ok := event.(*a2atype.TaskStatusUpdateEvent); ok {
				result.Status = update.Status
			}
		}
		return result
	}
	task := run(nil, a2atype.NewMessage(a2atype.MessageRoleUser, a2atype.NewTextPart("Perform the MCP operation and ask for missing inputs.")))
	if task.Status.State != a2atype.TaskStateInputRequired {
		t.Fatalf("initial question absent: %+v", task.Status)
	}
	question, err := apia2a.ParseAskUserRequest(task.Status.Message)
	if err != nil || question == nil {
		t.Fatalf("question missing: %v", err)
	}
	answer := func(task *a2atype.Task, count string) *a2atype.Message {
		message := a2atype.NewMessageForTask(a2atype.MessageRoleUser, task, a2atype.NewTextPart("Actual form reply"))
		err := apia2a.AttachHITL(message, apia2a.AskUserResponse{Type: apia2a.HITLTypeAskUserResponse, ID: question.ID, Answers: []apia2a.AskUserAnswer{{Answer: []string{"blue"}}, {Answer: []string{count}}}})
		if err != nil {
			t.Fatal(err)
		}
		return message
	}
	rejected := run(task, answer(task, "0"))
	if originals.Load() != 1 || replies.Load() != 0 || models.Load() != 1 {
		t.Fatal("invalid reply reached upstream or the model")
	}
	if rejected.Status.State != a2atype.TaskStateInputRequired {
		t.Fatalf("invalid form terminated the public A2A task: %s", rejected.Status.State)
	}
	again, err := apia2a.ParseAskUserRequest(rejected.Status.Message)
	if err != nil || again == nil || again.ID != question.ID {
		t.Fatalf("invalid form lost question identity: %v", err)
	}
	completed := run(rejected, answer(rejected, "2"))
	if completed.Status.State != a2atype.TaskStateCompleted || originals.Load() != 1 || replies.Load() != 1 || models.Load() != 2 {
		t.Fatalf("corrected reply did not complete once: %s originals=%d replies=%d models=%d", completed.Status.State, originals.Load(), replies.Load(), models.Load())
	}
}
