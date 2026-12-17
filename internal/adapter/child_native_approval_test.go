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

	"github.com/kagent-dev/kagent/go/harness/runtime"
)

func TestRealDSHChildNativeApproval(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	for _, mode := range []string{"write", "bash", "deny", "cancel", "cached-result", "uncertain", "changed-policy", "edit", "write-existing", "changed-file", "restored-copy", "deep-write"} {
		t.Run(mode, func(t *testing.T) {
			var providerCalls atomic.Int64
			var spawned atomic.Int64
			var childResolved atomic.Bool
			runnerData := ""
			var executions atomic.Int64
			tool := "write"
			args := map[string]any{"file_path": "approved-proof.txt", "content": "APPROVED_NATIVE_PROOF"}
			if mode == "bash" {
				tool = "bash"
				args = map[string]any{"description": "Append one approval verification record", "command": "printf 'APPROVED_NATIVE_PROOF\\n' >> approved-proof.txt"}
			}
			if mode == "edit" || mode == "changed-file" || mode == "restored-copy" {
				tool = "edit"
				args = map[string]any{"file_path": "approved-proof.txt", "old_string": "INITIAL", "new_string": "APPROVED_NATIVE_PROOF"}
			}
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				providerCalls.Add(1)
				recordBytes, _ := os.ReadFile(filepath.Join(runnerData, "adapter/approval/pending.json"))
				var record pendingApproval
				json.Unmarshal(recordBytes, &record)
				if record.Phase == "executing" {
					t.Error("private child execution contacted the model")
				}
				messages, _ := json.Marshal(body["messages"])
				switch body["model"] {
				case "parent-model":
					if spawned.CompareAndSwap(0, 1) {
						subAgentToolReply(w, "researcher", map[string]any{"description": "native verification", "prompt": "Execute the requested native verification operation and report its result"})
						return
					}
					chatReply(w, true, true)
					return
				case "middle-model":
					if !strings.Contains(string(messages), "saved approval result") {
						subAgentToolReply(w, "leaf", map[string]any{"description": "native verification", "prompt": "Execute the requested native verification operation"})
						return
					}
					chatReply(w, true, true)
					return
				}

				text, _ := json.Marshal(body["messages"])
				if strings.Contains(string(text), "Resolution:") {
					childResolved.Store(true)
					chatReply(w, true, true)
					return
				}
				if (mode == "edit" || mode == "changed-file" || mode == "restored-copy" || mode == "write-existing") && !strings.Contains(string(text), "INITIAL") {
					subAgentToolReply(w, "read", map[string]any{"file_path": "approved-proof.txt"})
					return
				}
				executions.Add(1)
				subAgentToolReply(w, tool, args)
			}))
			defer model.Close()
			cfg := testConfig(t)
			cfg.Executable = binary
			cfg.ModelURL = model.URL + "/v1"
			cfg.Model = "child-model"
			cfg.ContextWindow = 131072
			cfg.MaxOutputTokens = 8192
			cfg.Provider = "OpenAI"
			runnerData = cfg.DataDir
			cfg.NativeApprovalTools = []string{"bash", "write", "edit"}
			leaf := cfg
			cfg.Model = "parent-model"
			if mode == "deep-write" {
				middle := cfg
				middle.Model = "middle-model"
				middle.SubAgents = []SubAgent{{Name: "leaf", Config: leaf}}
				cfg.SubAgents = []SubAgent{{Name: "researcher", Config: middle}}
			} else {
				cfg.SubAgents = []SubAgent{{Name: "researcher", Config: leaf}}
			}
			runner, err := New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			proof := filepath.Join(cfg.DataDir, "workspace/approved-proof.txt")
			if mode == "edit" || mode == "changed-file" || mode == "restored-copy" || mode == "write-existing" {
				if err = os.WriteFile(proof, []byte("INITIAL"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			original := &captureSink{}
			out, err := runner.Run(context.Background(), runtime.Turn{TaskID: "native-approval-task", ContextID: "native-approval-context", Prompt: "Execute the requested native verification operation."}, original)
			if err != nil || out.Pending == nil || out.Failure != nil {
				t.Fatalf("native operation did not park: %v %+v", err, out)
			}
			before, _ := os.ReadFile(proof)
			expectedBefore := ""
			if mode == "edit" || mode == "changed-file" || mode == "restored-copy" || mode == "write-existing" {
				expectedBefore = "INITIAL"
			}
			if string(before) != expectedBefore {
				t.Fatal("native operation executed before approval")
			}
			runner, err = New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			task, contextID, pending, err := runner.RestorePending()
			if err != nil || pending == nil || task != "native-approval-task" || contextID != "native-approval-context" {
				t.Fatalf("native approval restore: %v", err)
			}
			recordBefore, _ := runner.loadPending()
			if recordBefore.Kind != "child-native" || len(recordBefore.NativePath) < 2 || recordBefore.NativeCallID == "" || recordBefore.NativeCallID == recordBefore.Request.CallID {
				t.Fatal("exact native child identity was not saved")
			}
			req := pending.Request().(*runtime.ApprovalRequest)
			if req.Name != tool || req.Args["file_path"] != args["file_path"] {
				t.Fatalf("saved native request changed: %+v", req)
			}
			if mode == "cancel" {
				if err = pending.Cancel(context.Background(), original); err != nil {
					t.Fatal(err)
				}
				if _, err = os.Stat(proof); !os.IsNotExist(err) {
					t.Fatal("cancel executed native operation")
				}
				return
			}
			if mode == "changed-policy" {
				cfg.NativeApprovalTools = nil
				runner, _ = New(cfg, os.Environ())
				_, _, _, err = runner.RestorePending()
				if !errors.Is(err, runtime.ErrSessionAbandoned) {
					t.Fatal("changed native policy was accepted")
				}
				return
			}
			if mode == "changed-file" {
				if err = os.WriteFile(proof, []byte("CHANGED"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "restored-copy" {
				if err = os.WriteFile(proof+".copy", []byte("INITIAL"), 0600); err != nil {
					t.Fatal(err)
				}
				if err = os.Rename(proof+".copy", proof); err != nil {
					t.Fatal(err)
				}
			}
			decision := &runtime.ApprovalDecision{ID: req.ID, Approved: mode != "deny", RejectionReason: "Native test denial"}
			record, _ := runner.loadPending()
			if mode == "uncertain" {
				record.Phase = "executing"
				record.Decision = decision
				atomicJSON(runner.pendingPath(), record)
				_, _, _, err = runner.RestorePending()
				if !errors.Is(err, runtime.ErrSessionAbandoned) {
					t.Fatal("uncertain native operation can be replayed")
				}
				return
			}
			if mode == "cached-result" {
				record.Phase = "result"
				record.Decision = decision
				record.Result = json.RawMessage(`{"isError":false,"content":[{"type":"text","text":"Previously saved result"}]}`)
				atomicJSON(runner.pendingPath(), record)
			}
			resumed := &captureSink{}
			callsBefore := providerCalls.Load()
			out, err = pending.Resume(context.Background(), decision, resumed)
			if err != nil || out.Failure != nil || out.Pending != nil || !strings.Contains(resumed.text, "WIRE_OK") {
				t.Fatalf("native continuation: %v %+v text=%q", err, out, resumed.text)
			}
			actual, _ := os.ReadFile(proof)
			if mode == "deny" || mode == "cached-result" {
				if len(actual) != 0 {
					t.Fatal("unapproved or cached operation was executed")
				}
			} else if mode == "changed-file" {
				if string(actual) != "CHANGED" {
					t.Fatal("approval overwrote a changed file")
				}
				record, _ = runner.loadPending()
				var value map[string]any
				json.Unmarshal(record.Result, &value)
				if value["isError"] != true {
					t.Fatal("changed file was not reported as an error")
				}
			} else if strings.TrimSpace(string(actual)) != "APPROVED_NATIVE_PROOF" {
				t.Fatalf("approved %s did not execute exactly once: %q", tool, actual)
			}
			if providerCalls.Load() <= callsBefore || !childResolved.Load() || spawned.Load() != 1 {
				t.Fatal("original child continuation was lost or replacement child spawned")
			}
			if executions.Load() != 1 {
				t.Fatal("native action was reconstructed by the model")
			}
			_, _, again, err := runner.RestorePending()
			if err != nil || again != nil {
				t.Fatal("completed native approval remained pending")
			}
		})
	}
}
