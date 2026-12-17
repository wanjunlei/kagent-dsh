package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/kagent-dev/kagent/go/adk/pkg/models"
	apia2a "github.com/kagent-dev/kagent/go/api/a2a"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"github.com/kagent-dev/kagent/go/harness/runtime"
)

type rejectingResultSink struct{ captureSink }

func (s *rejectingResultSink) ToolResult(runtime.ToolResult) error {
	return fmt.Errorf("controlled result delivery failure")
}
func TestRealDSHRemoteHumanInput(t *testing.T) {
	binary, helper := os.Getenv("DSH_REAL_EXECUTABLE"), os.Getenv("DSH_EMBEDDING_TEST_EXECUTABLE")
	if binary == "" || helper == "" {
		t.Skip("set native and helper executables")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	for _, mode := range []string{"approve", "deny", "ask", "skip", "repeat", "child-ask", "ptc-approve", "cancel", "unknown", "changed-binding", "cached-known", "caller-token"} {
		t.Run(mode, func(t *testing.T) {
			ask := mode == "ask" || mode == "skip" || mode == "repeat" || mode == "child-ask"
			var initial, answers, cancels, modelCalls, parentCalls, stage atomic.Int64
			stage.Store(1)
			var remoteURL string
			remoteTask := func(state a2a.TaskState) *a2a.Task {
				task := &a2a.Task{ID: "owned-remote-task", ContextID: "actual-remote-context", Status: a2a.TaskStatus{State: state}}
				if state == a2a.TaskStateInputRequired {
					message := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("Human input required"))
					if ask {
						apia2a.AttachHITL(message, &apia2a.AskUserRequest{Type: apia2a.HITLTypeAskUserRequest, ID: fmt.Sprintf("remote-question-%d", stage.Load()), Questions: []apia2a.HITLQuestion{{Question: "Which direction?", Choices: []string{"North", "South"}}}})
					} else {
						apia2a.AttachHITL(message, &apia2a.ToolApprovalRequest{Type: apia2a.HITLTypeToolApprovalRequest, Hint: "Approve exact remote operations", Tools: []apia2a.HITLTool{{ID: "remote-op-a", CallID: "real-call-a", Name: "remote_write", Args: map[string]any{"value": "EXACT"}}, {ID: "remote-op-b", CallID: "real-call-b", Name: "remote_update", Args: map[string]any{"version": 1}}}})
					}
					task.Status.Message = message
				} else {
					task.Artifacts = []*a2a.Artifact{{ID: "actual-artifact", Parts: a2a.ContentParts{a2a.NewTextPart("REMOTE_ACTUAL_COMPLETION")}}}
				}
				return task
			}
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if mode == "caller-token" {
					want := "Bearer CALLER_FIRST"
					if initial.Load() > 0 {
						want = "Bearer CALLER_REPLY"
					}
					if r.Header.Get("Authorization") != want {
						t.Error("Remote A2A did not use current caller credential")
					}
				}
				if r.Method == "GET" {
					json.NewEncoder(w).Encode(map[string]any{"name": "remote", "version": "1", "supportedInterfaces": []any{map[string]any{"url": remoteURL + "/rpc", "protocolBinding": "JSONRPC", "protocolVersion": "1.0"}}, "capabilities": map[string]any{"extensions": []any{map[string]any{"uri": apia2a.HITLExtensionURI}}}, "defaultInputModes": []string{"text/plain"}, "defaultOutputModes": []string{"text/plain"}, "skills": []any{}})
					return
				}
				var frame struct {
					ID     any    `json:"id"`
					Method string `json:"method"`
					Params struct {
						ID      string       `json:"id"`
						Message *a2a.Message `json:"message"`
					} `json:"params"`
				}
				json.NewDecoder(r.Body).Decode(&frame)
				var result any
				switch frame.Method {
				case "SendMessage":
					message := frame.Params.Message
					if message.TaskID == "" {
						initial.Add(1)
						if message.ContextID != "" {
							t.Error("Initial remote context was invented")
						}
						result = map[string]any{"task": remoteTask(a2a.TaskStateInputRequired)}
					} else {
						answers.Add(1)
						if message.TaskID != "owned-remote-task" || message.ContextID != "actual-remote-context" {
							t.Error("Remote human input changed task/context")
						}
						if ask {
							response, err := apia2a.ParseAskUserResponse(message)
							if err != nil || response.ID != fmt.Sprintf("remote-question-%d", stage.Load()) || len(response.Answers) != 1 {
								t.Errorf("Remote question correlation: %v %+v", err, response)
							} else if mode == "skip" && len(response.Answers[0].Answer) != 0 || mode != "skip" && (len(response.Answers[0].Answer) != 1 || response.Answers[0].Answer[0] != "North") {
								t.Error("Actual user answer changed")
							}
						} else {
							response, err := apia2a.ParseToolApprovalResponse(message)
							if err != nil || len(response.Approvals) != 2 {
								t.Errorf("Remote approvals missing: %v", err)
							} else {
								for i, id := range []string{"remote-op-a", "remote-op-b"} {
									if response.Approvals[i].ID != id || response.Approvals[i].Approved != (mode != "deny") {
										t.Error("Actual user decision changed")
									}
								}
							}
						}
						if mode == "unknown" {
							hijacked, _, _ := w.(http.Hijacker).Hijack()
							hijacked.Close()
							return
						}
						if mode == "repeat" && stage.Load() == 1 {
							stage.Store(2)
							result = map[string]any{"task": remoteTask(a2a.TaskStateInputRequired)}
						} else {
							result = map[string]any{"task": remoteTask(a2a.TaskStateCompleted)}
						}
					}
				case "GetTask":
					if frame.Params.ID != "owned-remote-task" {
						t.Error("Wrong remote query ID")
					}
					result = remoteTask(a2a.TaskStateInputRequired)
				case "CancelTask":
					cancels.Add(1)
					if frame.Params.ID != "owned-remote-task" {
						t.Error("Wrong remote cancel ID")
					}
					result = remoteTask(a2a.TaskStateCanceled)
				default:
					t.Errorf("Unknown A2A method %s", frame.Method)
				}
				json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": result})
			}))
			defer remote.Close()
			remoteURL = remote.URL
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				if mode == "child-ask" && body["model"] == "parent" {
					if parentCalls.Add(1) == 1 {
						subAgentToolReply(w, "researcher", map[string]any{"description": "remote question", "prompt": "Call remote."})
					} else {
						chatReply(w, true, true)
					}
					return
				}
				if modelCalls.Add(1) == 1 {
					if mode == "ptc-approve" {
						subAgentToolReply(w, "run_code", map[string]any{"description": "remote nested approval", "code": "await tools.write({file_path:'remote-prefix.txt',content:'PREFIX'}); await tools.remote_researcher({request:'Do remote work'}); await tools.write({file_path:'remote-tail.txt',content:'TAIL'});"})
					} else {
						subAgentToolReply(w, "remote_researcher", map[string]any{"request": "Do remote work"})
					}
					return
				}
				raw, _ := json.Marshal(body["messages"])
				if !strings.Contains(string(raw), "REMOTE_ACTUAL_COMPLETION") {
					t.Error("Actual remote result absent from original native history")
				}
				chatReply(w, true, true)
			}))
			defer model.Close()
			makeModel := func(name string) *configv1.ADKModelConfig { return pluginModel(name, model.URL+"/v1") }
			root := &configv1.ADKAgentConfig{Model: makeModel("parent"), RemoteAgents: []*configv1.ADKRemoteAgentConfig{{Name: "remote_researcher", Url: remote.URL}}}
			if mode == "child-ask" {
				root.RemoteAgents = nil
				root.SubAgents = []*configv1.ADKAgentConfig{{Name: "researcher", Model: makeModel("child"), RemoteAgents: []*configv1.ADKRemoteAgentConfig{{Name: "remote_researcher", Url: remote.URL}}}}
			}
			cfg, err := Configure(&configv1.ADKConfig{Agent: root}, func(name string) string {
				if name == "DSH_REMOTE_TOKEN_PASSTHROUGH" && mode == "caller-token" {
					return "true"
				}
				if name == "DSH_TOOL_MODE" && mode == "ptc-approve" {
					return "ptc"
				}
				return ""
			})
			if err != nil {
				t.Fatal(err)
			}
			local := testConfig(t)
			cfg.DataDir, cfg.Executable, cfg.PluginPath, cfg.HelperExecutable = local.DataDir, binary, local.PluginPath, helper
			runner, err := New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			sink := &captureSink{}
			firstCtx := context.Background()
			if mode == "caller-token" {
				firstCtx = context.WithValue(firstCtx, models.BearerTokenKey, "CALLER_FIRST")
			}
			out, err := runner.Run(firstCtx, runtime.Turn{TaskID: "local-task", ContextID: "local-context", Prompt: "Call remote and wait for human input."}, sink)
			if err != nil || out.Failure != nil || out.Pending == nil || modelCalls.Load() != 1 || initial.Load() != 1 || answers.Load() != 0 {
				t.Fatalf("Remote did not park safely: %v %+v models %d initial %d answers %d", err, out, modelCalls.Load(), initial.Load(), answers.Load())
			}
			if mode == "changed-binding" {
				cfg.RemoteAgents[0].URL += "/changed"
			}
			runner, err = New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			task, contextID, pending, err := runner.RestorePending()
			if mode == "changed-binding" {
				if err == nil {
					t.Fatal("Changed remote binding accepted old decision")
				}
				return
			}
			if err != nil || task != "local-task" || contextID != "local-context" || pending == nil {
				t.Fatalf("Remote cold restore: %v", err)
			}
			if mode == "cancel" {
				if err = pending.Cancel(context.Background(), sink); err != nil || cancels.Load() != 1 || answers.Load() != 0 {
					t.Fatalf("Remote cancellation: %v cancels %d", err, cancels.Load())
				}
				return
			}
			var response runtime.InputResponse
			respond := func(p runtime.PendingTurn) runtime.InputResponse {
				switch req := p.Request().(type) {
				case *runtime.ApprovalRequest:
					return &runtime.ApprovalDecision{ID: req.ID, Approved: mode != "deny"}
				case *runtime.AskUserRequest:
					values := []string{"North"}
					if mode == "skip" {
						values = []string{}
					}
					return &runtime.AskUserResponse{ID: req.ID, Answers: [][]string{values}}
				}
				t.Fatal("Wrong remote input type")
				return nil
			}
			response = respond(pending)
			if mode == "cached-known" {
				_, err = pending.Resume(context.Background(), response, &rejectingResultSink{})
				if err == nil {
					t.Fatal("Controlled delivery failure did not occur")
				}
				runner, err = New(cfg, os.Environ())
				if err != nil {
					t.Fatal(err)
				}
				_, _, pending, err = runner.RestorePending()
				if err != nil || pending == nil {
					t.Fatalf("Known remote result lost: %v", err)
				}
			}
			resumed := &captureSink{}
			replyCtx := context.Background()
			if mode == "caller-token" {
				replyCtx = context.WithValue(replyCtx, models.BearerTokenKey, "CALLER_REPLY")
			}
			out, err = pending.Resume(replyCtx, response, resumed)
			if mode == "unknown" {
				if err == nil {
					t.Fatal("Unknown send accepted")
				}
				runner, _ = New(cfg, os.Environ())
				if _, _, _, err = runner.RestorePending(); !errors.Is(err, runtime.ErrSessionAbandoned) {
					t.Fatalf("Uncertain send not blocked: %v", err)
				}
				if answers.Load() != 1 {
					t.Fatal("Unknown remote input resent")
				}
				return
			}
			if mode == "repeat" {
				if err != nil || out.Pending == nil {
					t.Fatalf("Repeated remote question lost: %v %+v", err, out)
				}
				runner, _ = New(cfg, os.Environ())
				_, _, pending, err = runner.RestorePending()
				if err != nil {
					t.Fatal(err)
				}
				out, err = pending.Resume(context.Background(), respond(pending), resumed)
			}
			if err != nil || out.Failure != nil || out.Pending != nil || !strings.Contains(resumed.text, "WIRE_OK") || resumed.id != sink.id {
				t.Fatalf("Remote input resume: %v %+v %s", err, out, resumed.text)
			}
			expected := int64(1)
			if mode == "repeat" {
				expected = 2
			}
			if answers.Load() != expected || initial.Load() != 1 {
				t.Fatalf("Remote input replayed: initial %d answers %d", initial.Load(), answers.Load())
			}
			if mode == "ptc-approve" {
				if b, e := os.ReadFile(filepath.Join(cfg.DataDir, "workspace/remote-prefix.txt")); e != nil || string(b) != "PREFIX" {
					t.Fatal("Native prefix lost")
				}
				if _, e := os.Stat(filepath.Join(cfg.DataDir, "workspace/remote-tail.txt")); !os.IsNotExist(e) {
					t.Fatal("Interrupted remote program tail ran")
				}
			}
		})
	}
}
