package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/kagent-dev/kagent/go/harness/runtime"
)

func TestQuestionAnswerValidation(t *testing.T) {
	qs := []nativeQuestion{{ID: "single", Question: "Choose", Options: []questionOption{{Label: "A"}}}, {ID: "multi", Question: "Choose several", Multiple: true, Options: []questionOption{{Label: "B"}}}, {ID: "text", Question: "Text"}}
	answers, err := questionAnswers(qs, &runtime.AskUserResponse{Answers: [][]string{{"A"}, {"B", "custom"}, {}}})
	if err != nil || len(answers) != 3 || answers[0].Selected[0] != "A" || answers[1].Custom != "custom" || len(answers[2].Selected) != 0 {
		t.Fatalf("answer mapping: %v %+v", err, answers)
	}
	for _, bad := range [][][]string{nil, {{"A", "other"}, {}, {}}, {{}, {"B", "B"}, {}}, {{}, {"x", "y"}, {}}, {{}, {}, {" "}}} {
		if _, err := questionAnswers(qs, &runtime.AskUserResponse{Answers: bad}); err == nil {
			t.Fatal("invalid answers accepted")
		}
	}
	if _, err := questionRequest("id", []nativeQuestion{{ID: "x", Question: "One"}, {ID: "x", Question: "Two"}}); err == nil {
		t.Fatal("duplicate question accepted")
	}
}

func TestQuestionHotPendingEmptyOptions(t *testing.T) {
	cfg := testConfig(t)
	cfg.UserQuestions = true
	runner, err := New(cfg, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	job := &questionJob{Version: 1, NativeID: uuid.NewString(), CallID: "empty-options", Questions: []nativeQuestion{{ID: "note", Question: "Which note?", Options: []questionOption{}}}}
	out, err := runner.saveQuestion(runtime.Turn{TaskID: "hot-task", ContextID: "hot-context"}, job)
	if err != nil {
		t.Fatal(err)
	}
	p := out.Pending.(*questionTurn)
	if _, err := p.current(); err != nil {
		t.Fatalf("valid hot question identity differs after JSON persistence: %v", err)
	}
	request := p.Request().(*runtime.AskUserRequest)
	if len(request.Questions) != 1 || len(request.Questions[0].Choices) != 0 {
		t.Fatal("empty options did not retain text question semantics")
	}
}

func TestRealDSHUserQuestions(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	for _, mode := range []string{"answer", "skip", "cancel", "changed-policy", "uncertain", "chain"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int64
			questions := []nativeQuestion{{ID: "mode", Header: "Deployment", Question: "Which mode?", Options: []questionOption{{Label: "PVC", Description: "Keep a volume"}, {Label: "OCI"}}}, {ID: "features", Question: "Which features?", Multiple: true, Options: []questionOption{{Label: "UI"}, {Label: "A2A"}}}, {ID: "note", Question: "Any note?"}}
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}
				n := calls.Add(1)
				if n == 1 || mode == "chain" && n == 2 {
					subAgentToolReply(w, "ask_user_question", map[string]any{"questions": questions})
					return
				}
				messages, _ := json.Marshal(body["messages"])
				if !strings.Contains(string(messages), "answer_to_pending_question") {
					t.Error("authentic native answer absent before resumed model request")
				}
				if mode != "skip" && !strings.Contains(string(messages), "ANSWER_NOTE") {
					t.Error("free-form answer lost")
				}
				chatReply(w, true, true)
			}))
			defer model.Close()
			cfg := testConfig(t)
			cfg.Executable = binary
			cfg.ModelURL = model.URL + "/v1"
			cfg.UserQuestions = true
			runner, err := New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			sink := &captureSink{}
			out, err := runner.Run(context.Background(), runtime.Turn{TaskID: "question-task", ContextID: "question-context", Prompt: "Ask the missing information."}, sink)
			if err != nil || out.Pending == nil || out.Failure != nil {
				t.Fatalf("did not park: %v %+v", err, out)
			}
			if calls.Load() != 1 {
				t.Fatalf("model ran while waiting for answer: %d", calls.Load())
			}
			id := sink.id
			runner, err = New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			task, contextID, pending, err := runner.RestorePending()
			if err != nil || pending == nil || task != "question-task" || contextID != "question-context" {
				t.Fatalf("cold restore: %v", err)
			}
			req := pending.Request().(*runtime.AskUserRequest)
			if len(req.Questions) != 3 || req.Questions[0].Choices[0] != "PVC" || !strings.Contains(req.Questions[0].Question, "Keep a volume") || !req.Questions[1].Multiple {
				t.Fatalf("question presentation changed: %+v", req)
			}
			if _, err := runner.Run(context.Background(), runtime.Turn{Prompt: "unrelated"}, sink); err == nil {
				t.Fatal("new task bypassed waiting question")
			}
			if mode == "cancel" {
				if err := pending.Cancel(context.Background(), sink); err != nil {
					t.Fatal(err)
				}
				if _, err := pending.Resume(context.Background(), &runtime.AskUserResponse{ID: req.ID, Answers: [][]string{{}, {}, {}}}, sink); err == nil {
					t.Fatal("canceled question accepted answer")
				}
				if _, _, p, err := runner.RestorePending(); err != nil || p != nil {
					t.Fatal("canceled question restored")
				}
				return
			}
			if mode == "changed-policy" {
				cfg.Instruction = "changed"
				runner, _ = New(cfg, os.Environ())
				if _, _, _, err := runner.RestorePending(); !errors.Is(err, runtime.ErrSessionAbandoned) {
					t.Fatal("changed question policy accepted")
				}
				return
			}
			if mode == "uncertain" {
				record, _ := runner.loadQuestion()
				record.Phase = "continuing"
				atomicJSON(runner.questionPath(), record)
				if _, _, _, err := runner.RestorePending(); !errors.Is(err, runtime.ErrSessionAbandoned) {
					t.Fatal("ambiguous question replayed")
				}
				return
			}
			for _, bad := range []*runtime.AskUserResponse{{ID: "wrong", Answers: [][]string{{}, {}, {}}}, {ID: req.ID, Answers: [][]string{{"PVC"}}}, {ID: req.ID, Answers: [][]string{{"PVC", "OCI"}, {}, {}}}} {
				if _, err := pending.Resume(context.Background(), bad, sink); err == nil {
					t.Fatal("invalid reply accepted")
				}
				if calls.Load() != 1 {
					t.Fatal("invalid reply invoked model")
				}
			}
			values := [][]string{{"PVC"}, {"UI", "A2A", "custom feature"}, {"ANSWER_NOTE"}}
			if mode == "skip" {
				values = [][]string{{}, {}, {}}
			}
			resumed := &captureSink{}
			out, err = pending.Resume(context.Background(), &runtime.AskUserResponse{ID: req.ID, Answers: values}, resumed)
			if err != nil || out.Failure != nil {
				t.Fatalf("native answer resume: %v %+v", err, out)
			}
			if mode == "chain" {
				if out.Pending == nil {
					t.Fatal("second question did not park")
				}
				runner, _ = New(cfg, os.Environ())
				_, _, next, err := runner.RestorePending()
				if err != nil || next == nil {
					t.Fatalf("second question restore: %v", err)
				}
				nextReq := next.Request().(*runtime.AskUserRequest)
				if nextReq.ID == req.ID {
					t.Fatal("question request ID reused")
				}
				out, err = next.Resume(context.Background(), &runtime.AskUserResponse{ID: nextReq.ID, Answers: values}, resumed)
			}
			if err != nil || out.Pending != nil || out.Failure != nil || !strings.Contains(resumed.text, "WIRE_OK") || resumed.id != id {
				t.Fatalf("completion/session: %v %+v %+v", err, out, resumed)
			}
			if _, err := pending.Resume(context.Background(), &runtime.AskUserResponse{ID: req.ID, Answers: values}, resumed); err == nil {
				t.Fatal("duplicate answer accepted")
			}
			if _, _, p, err := runner.RestorePending(); err != nil || p != nil {
				t.Fatalf("completed question remains pending: %v", err)
			}
			want := 1
			if mode == "chain" {
				want = 2
			}
			if calls.Load() != int64(want+1) || len(resumed.models) != want {
				t.Fatalf("synthetic step contacted model or recorded usage: calls=%d records=%d", calls.Load(), len(resumed.models))
			}
			// A third process must restore the actual native answer history.
			runner, err = New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			cold := &captureSink{}
			out, err = runner.Run(context.Background(), runtime.Turn{TaskID: "follow-up", ContextID: "question-context", ContinuationID: id, Prompt: "Recall the structured answer already given; do not ask again."}, cold)
			if err != nil || out.Pending != nil || out.Failure != nil || cold.id != id || calls.Load() != int64(want+2) {
				t.Fatalf("answer history cold restore: %v %+v", err, out)
			}

		})
	}
}

func TestRealDSHQuestionApprovalHandoff(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	for _, mode := range []string{"approval-first", "question-first"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int64
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				calls.Add(1)
				b, _ := json.Marshal(body["messages"])
				hasAnswer := strings.Contains(string(b), "answer_to_pending_question") && strings.Contains(string(b), "HANDOFF_ANSWER")
				hasApproval := strings.Contains(string(b), "Resolution:")
				if hasAnswer && hasApproval {
					chatReply(w, true, true)
					return
				}
				if mode == "approval-first" && !hasApproval || mode == "question-first" && hasAnswer {
					subAgentToolReply(w, "write", map[string]string{"file_path": "handoff.txt", "content": "HANDOFF_EFFECT"})
					return
				}
				subAgentToolReply(w, "ask_user_question", map[string]any{"questions": []map[string]string{{"id": "note", "question": "Provide the test note"}}})
			}))
			defer model.Close()
			cfg := testConfig(t)
			cfg.Executable = binary
			cfg.ModelURL = model.URL + "/v1"
			cfg.UserQuestions = true
			cfg.NativeApprovalTools = []string{"write"}
			runner, err := New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			sink := &captureSink{}
			out, err := runner.Run(context.Background(), runtime.Turn{TaskID: "handoff-task", ContextID: "handoff-context", Prompt: "Execute the verification"}, sink)
			if err != nil || out.Pending == nil {
				t.Fatalf("first park: %v %+v", err, out)
			}
			for step := 0; step < 2; step++ {
				runner, err = New(cfg, os.Environ())
				if err != nil {
					t.Fatal(err)
				}
				task, contextID, pending, err := runner.RestorePending()
				if err != nil || pending == nil || task != "handoff-task" || contextID != "handoff-context" {
					t.Fatalf("handoff restore %d: %v", step, err)
				}
				var response runtime.InputResponse
				switch req := pending.Request().(type) {
				case *runtime.ApprovalRequest:
					response = &runtime.ApprovalDecision{ID: req.ID, Approved: true}
				case *runtime.AskUserRequest:
					response = &runtime.AskUserResponse{ID: req.ID, Answers: [][]string{{"HANDOFF_ANSWER"}}}
				default:
					t.Fatal("unexpected request")
				}
				out, err = pending.Resume(context.Background(), response, sink)
				if err != nil || out.Failure != nil {
					t.Fatalf("handoff resume %d: %v %+v", step, err, out)
				}
				if step == 0 && out.Pending == nil || step == 1 && out.Pending != nil {
					t.Fatalf("handoff phase %d: %+v", step, out)
				}
			}
			if _, _, p, err := runner.RestorePending(); err != nil || p != nil {
				t.Fatalf("old continuation remained active: %v", err)
			}
			b, err := os.ReadFile(filepath.Join(cfg.DataDir, "workspace/handoff.txt"))
			if err != nil || string(b) != "HANDOFF_EFFECT" || calls.Load() != 3 {
				t.Fatalf("handoff execution: %v calls=%d", err, calls.Load())
			}
		})
	}
}
