package adapter

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"github.com/kagent-dev/kagent/go/harness/runtime"
)

func TestRealDSHQuestionOwnership(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	for _, mode := range []string{"root-ptc", "child-native", "child-ptc", "child-cancel"} {
		t.Run(mode, func(t *testing.T) {
			child := strings.HasPrefix(mode, "child-")
			ptc := strings.HasSuffix(mode, "ptc")
			var parentCalls, targetCalls atomic.Int64
			questions := []nativeQuestion{{ID: "direction", Question: "Which direction?", Options: []questionOption{{Label: "North"}, {Label: "South"}}}}
			encoded, _ := json.Marshal(questions)
			program := "await tools.write({file_path:'question-prefix.txt',content:'PREFIX'}); await tools.ask_user_question({questions:" + string(encoded) + "}); await tools.write({file_path:'question-tail.txt',content:'TAIL'});"
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				if child && body["model"] == "parent" {
					if parentCalls.Add(1) == 1 {
						if ptc {
							subAgentToolReply(w, "run_code", map[string]any{"description": "ask child", "code": "return await tools.researcher({description:'Ask missing info',prompt:'Ask which direction before continuing.'});"})
						} else {
							subAgentToolReply(w, "researcher", map[string]any{"description": "ask child", "prompt": "Ask which direction before continuing."})
						}
					} else {
						chatReply(w, true, true)
					}
					return
				}
				n := targetCalls.Add(1)
				if n == 1 {
					if ptc {
						subAgentToolReply(w, "run_code", map[string]any{"description": "ask inside program", "code": program})
					} else {
						subAgentToolReply(w, "ask_user_question", map[string]any{"questions": questions})
					}
					return
				}
				raw, _ := json.Marshal(body["messages"])
				if !strings.Contains(string(raw), "answer_to_pending_question") || !strings.Contains(string(raw), "North") {
					t.Error("Exact user answer absent from original target history")
				}
				chatReply(w, true, true)
			}))
			defer model.Close()
			makeModel := func(name string) *configv1.ADKModelConfig {
				return &configv1.ADKModelConfig{Model: name, Provider: &configv1.ADKModelConfig_Openai{Openai: &configv1.ADKOpenAI{BaseUrl: model.URL + "/v1"}}}
			}
			root := &configv1.ADKAgentConfig{Model: makeModel("parent")}
			if child {
				root.SubAgents = []*configv1.ADKAgentConfig{{Name: "researcher", Model: makeModel("child")}}
			}
			cfg, err := Configure(&configv1.ADKConfig{Agent: root}, func(name string) string {
				if name == "DSH_USER_QUESTIONS" {
					return "true"
				}
				if name == "DSH_TOOL_MODE" && ptc {
					return "ptc"
				}
				return ""
			})
			if err != nil {
				t.Fatal(err)
			}
			local := testConfig(t)
			cfg.DataDir, cfg.PluginPath, cfg.Executable = local.DataDir, local.PluginPath, binary
			runner, err := New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			sink := &captureSink{}
			out, err := runner.Run(context.Background(), runtime.Turn{TaskID: "extended-task", ContextID: "extended-context", Prompt: "Ask missing information."}, sink)
			if err != nil || out.Failure != nil || out.Pending == nil {
				t.Fatalf("Did not park owned question: %v %+v", err, out)
			}
			if targetCalls.Load() != 1 {
				t.Fatal("Target model ran while waiting")
			}
			record, err := runner.loadQuestion()
			if err != nil {
				t.Fatal(err)
			}
			if !record.AdapterOwned || child && (len(record.NativePath) != 2 || record.TargetID == record.NativeID) || ptc && record.Program == nil {
				t.Fatalf("Incorrect owned question route: %+v", record)
			}
			if ptc {
				b, err := os.ReadFile(filepath.Join(cfg.DataDir, "workspace/question-prefix.txt"))
				if err != nil || string(b) != "PREFIX" {
					t.Fatalf("Completed prefix unavailable: %v", err)
				}
				if _, err := os.Stat(filepath.Join(cfg.DataDir, "workspace/question-tail.txt")); !os.IsNotExist(err) {
					t.Fatal("Interrupted program tail ran")
				}
			}
			runner, err = New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			task, contextID, pending, err := runner.RestorePending()
			if err != nil || pending == nil || task != "extended-task" || contextID != "extended-context" {
				t.Fatalf("Cold route restore: %v", err)
			}
			if mode == "child-cancel" {
				if err := pending.Cancel(context.Background(), sink); err != nil {
					t.Fatal(err)
				}
				if _, _, p, err := runner.RestorePending(); err != nil || p != nil {
					t.Fatal("Canceled question restored")
				}
				return
			}
			request := pending.Request().(*runtime.AskUserRequest)
			resumed := &captureSink{}
			out, err = pending.Resume(context.Background(), &runtime.AskUserResponse{ID: request.ID, Answers: [][]string{{"North"}}}, resumed)
			if err != nil || out.Pending != nil || out.Failure != nil || resumed.id != sink.id || !strings.Contains(resumed.text, "WIRE_OK") {
				t.Fatalf("Owned answer resume: %v %+v %s", err, out, resumed.text)
			}
			if targetCalls.Load() != 2 {
				t.Fatalf("Target answer was replayed or not admitted: %d", targetCalls.Load())
			}
			if ptc {
				if _, err := os.Stat(filepath.Join(cfg.DataDir, "workspace/question-tail.txt")); !os.IsNotExist(err) {
					t.Fatal("Answer resumed interrupted JavaScript tail")
				}
			}
		})
	}
}
