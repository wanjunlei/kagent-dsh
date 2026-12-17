package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/kagent-dev/kagent/go/harness/runtime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRealDSHPtcApproval(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	for _, mode := range []string{"approve", "deny", "cancel", "cached-result", "uncertain", "replay-blocked", "new-program-blocked", "summary-loop", "continue-opt-in", "changed-continuation", "edit", "prior-error", "child", "child-new-program"} {
		t.Run(mode, func(t *testing.T) {
			tool := "write"
			args := map[string]any{"file_path": "ptc-proof.txt", "content": "APPROVED_PTC"}
			before := ""
			policy := []string{"write"}
			if mode == "edit" {
				tool = "edit"
				args = map[string]any{"file_path": "ptc-proof.txt", "old_string": "INITIAL", "new_string": "APPROVED_PTC"}
				before = "INITIAL"
				policy = []string{"edit"}
			}
			argumentJSON, _ := json.Marshal(args)
			code := `const fs = await import("node:fs"); fs.appendFileSync("ptc-prefix.txt", "PREFIX\n"); `
			if mode == "edit" {
				code += `await tools.write({file_path:"ptc-proof.txt",content:"INITIAL"}); await tools.read({file_path:"ptc-proof.txt"}); `
			}
			if mode == "prior-error" {
				code += `try { await tools.read({file_path:"does-not-exist.txt"}); } catch (e) {} `
			}
			code += "await tools." + tool + "(" + string(argumentJSON) + "); fs.appendFileSync(\"ptc-tail.txt\",\"TAIL\\n\"); return \"OUTER_COMPLETED\";"
			var spawned atomic.Bool
			var childResolved atomic.Bool
			var replay atomic.Bool
			var initial atomic.Int64
			var resumedCalls atomic.Int64
			var nextTask atomic.Bool
			newCode := `const fs = await import("node:fs"); fs.appendFileSync("ptc-tail.txt","TAIL"); return "NEW_PROGRAM_RAN";`
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				if nextTask.Load() {
					if v, ok := body["tools"].([]any); !ok || len(v) != 1 {
						t.Error("PTC tools were not restored for next user task")
					}
					if replay.CompareAndSwap(false, true) {
						subAgentToolReply(w, "run_code", map[string]any{"description": "Execute the next user task", "code": `const fs=await import("node:fs");fs.writeFileSync("next-task.txt","NEW_USER_TASK");return "NEXT_TASK_RAN";`})
						return
					}
					chatReply(w, true, true)
					return
				}
				if body["model"] == "parent-model" {
					if spawned.CompareAndSwap(false, true) {
						subAgentToolReply(w, "run_code", map[string]any{"description": "Start child", "code": `return await tools.researcher({description:"PTC verification",prompt:"Use the test program"});`})
						return
					}
					chatReply(w, true, true)
					return
				}
				text, _ := json.Marshal(body["messages"])
				if strings.Contains(string(text), "Resolution:") {
					childResolved.Store(true)
					n := resumedCalls.Add(1)
					if mode == "new-program-blocked" || mode == "child-new-program" || mode == "continue-opt-in" || mode == "summary-loop" {
						tools, _ := body["tools"].([]any)
						if mode != "continue-opt-in" && len(tools) > 0 {
							t.Error("summary model still sees tool capabilities")
						}
						if n == 1 || mode == "summary-loop" {
							subAgentToolReply(w, "run_code", map[string]any{"code": newCode, "description": "Try to reconstruct the missing tail"})
							return
						}
					}
					if mode == "replay-blocked" && replay.CompareAndSwap(false, true) {
						subAgentToolReply(w, "run_code", map[string]any{"code": code, "description": "Attempt exact interrupted program again"})
						return
					}
					chatReply(w, true, true)
					return
				}
				if initial.Add(1) > 1 {
					chatReply(w, true, true)
					return
				}
				subAgentToolReply(w, "run_code", map[string]any{"code": code, "description": "PTC approval verification"})
			}))
			defer model.Close()
			cfg := testConfig(t)
			cfg.Executable = binary
			cfg.ModelURL = model.URL + "/v1"
			cfg.ToolMode = "ptc"
			cfg.NativeApprovalTools = policy
			if mode == "continue-opt-in" {
				cfg.PTCContinuation = "continue"
			}
			if mode == "child" || mode == "child-new-program" {
				cfg.Model = "child-model"
				cfg.ContextWindow = 131072
				cfg.MaxOutputTokens = 8192
				cfg.Provider = "OpenAI"
				leaf := cfg
				cfg.Model = "parent-model"
				cfg.SubAgents = []SubAgent{{Name: "researcher", Config: leaf}}
			}
			runner, err := New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			sink := &captureSink{}
			out, err := runner.Run(context.Background(), runtime.Turn{TaskID: "ptc-task", ContextID: "ptc-context", Prompt: "Use the exact test program"}, sink)
			if mode == "prior-error" {
				if !errors.Is(err, runtime.ErrSessionAbandoned) || out.Pending != nil {
					t.Fatalf("uncertain prefix did not fail closed: %v %+v", err, out)
				}
				return
			}
			if err != nil || out.Pending == nil || out.Failure != nil {
				t.Fatalf("PTC did not park: %v %+v", err, out)
			}
			proof := filepath.Join(cfg.DataDir, "workspace/ptc-proof.txt")
			prefix := filepath.Join(cfg.DataDir, "workspace/ptc-prefix.txt")
			tail := filepath.Join(cfg.DataDir, "workspace/ptc-tail.txt")
			check := func(expected string) {
				t.Helper()
				actual, _ := os.ReadFile(proof)
				p, _ := os.ReadFile(prefix)
				if string(actual) != expected || string(p) != "PREFIX\n" {
					t.Fatalf("program effects changed: proof=%q prefix=%q", actual, p)
				}
				if _, e := os.Stat(tail); !os.IsNotExist(e) && mode != "continue-opt-in" {
					t.Fatal("interrupted program tail ran")
				}
			}
			check(before)
			runner, err = New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			_, _, pending, err := runner.RestorePending()
			if err != nil || pending == nil {
				t.Fatalf("restore %v", err)
			}
			record, _ := runner.loadPending()
			child := mode == "child" || mode == "child-new-program"
			if record.Program == nil || record.Program.Arguments["code"] != code || (!child && record.Program.NativeID != sink.id) || (child && (record.Kind != "child-native" || record.Program.NativeID != record.NativePath[len(record.NativePath)-1].ID)) {
				t.Fatal("program identity or source lost")
			}
			if mode == "edit" && len(record.Program.Completed) != 2 {
				t.Fatalf("completed operations missing: %+v", record.Program.Completed)
			}
			if mode == "cancel" {
				if err := pending.Cancel(context.Background(), sink); err != nil {
					t.Fatal(err)
				}
				check(before)
				return
			}
			if mode == "changed-continuation" {
				cfg.PTCContinuation = "continue"
				runner, _ = New(cfg, os.Environ())
				if _, _, _, err := runner.RestorePending(); !errors.Is(err, runtime.ErrSessionAbandoned) {
					t.Fatal("pending approval changed continuation capability")
				}
				check(before)
				return
			}
			decision := &runtime.ApprovalDecision{ID: pending.Request().(*runtime.ApprovalRequest).ID, Approved: mode != "deny", RejectionReason: "PTC test denial"}
			if mode == "uncertain" {
				record.Phase = "executing"
				record.Decision = decision
				atomicJSON(runner.pendingPath(), record)
				_, _, _, err = runner.RestorePending()
				if !errors.Is(err, runtime.ErrSessionAbandoned) {
					t.Fatal("uncertain operation replayed")
				}
				return
			}
			if mode == "cached-result" {
				record.Phase = "result"
				record.Decision = decision
				record.Result = json.RawMessage(`{"isError":false,"content":[{"type":"text","text":"saved actual result"}]}`)
				atomicJSON(runner.pendingPath(), record)
			}
			resumed := &captureSink{}
			out, err = pending.Resume(context.Background(), decision, resumed)
			if err != nil || out.Pending != nil || out.Failure != nil || mode != "summary-loop" && !strings.Contains(resumed.text, "WIRE_OK") || mode == "summary-loop" && !strings.Contains(resumed.text, "Additional operations require a new user message") {
				t.Fatalf("resume: %v %+v %q", err, out, resumed.text)
			}
			expected := "APPROVED_PTC"
			if mode == "deny" || mode == "cached-result" {
				expected = before
			}
			check(expected)
			if mode == "continue-opt-in" {
				b, _ := os.ReadFile(tail)
				if string(b) != "TAIL" {
					t.Fatal("explicit continue mode lost new-program capability")
				}
			}
			if mode == "summary-loop" && resumedCalls.Load() != 2 {
				t.Fatalf("noncompliant model was not bounded: %d", resumedCalls.Load())
			}
			if mode == "summary-loop" && len(resumed.models) != 2 {
				t.Fatal("adapter fallback was incorrectly charged as a model call")
			}
			if mode == "new-program-blocked" {
				nextTask.Store(true)
				replay.Store(false)
				sink := &captureSink{}
				out, err = runner.Run(context.Background(), runtime.Turn{TaskID: "new-user-task", ContextID: "ptc-context", ContinuationID: record.NativeID, Prompt: "Execute my next requested program."}, sink)
				b, _ := os.ReadFile(filepath.Join(cfg.DataDir, "workspace/next-task.txt"))
				if err != nil || out.Failure != nil || out.Pending != nil || string(b) != "NEW_USER_TASK" {
					t.Fatalf("summary restriction leaked into next user task: %v %+v", err, out)
				}
			}
			if initial.Load() != 1 || !childResolved.Load() {
				t.Fatal("model reconstructed the interrupted program")
			}
		})
	}
}
