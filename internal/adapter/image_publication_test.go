package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	a2atype "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/kagent-dev/kagent/go/harness/runtime"
)

func TestRealDSHImagePublicationApproval(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	for _, mode := range []string{"root-approve", "root-deny", "root-changed", "child-direct", "child-approve", "child-deny", "child-changed", "root-ptc-approve"} {
		t.Run(mode, func(t *testing.T) {
			child := strings.HasPrefix(mode, "child-")
			var rootCalls, childCalls atomic.Int64
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				if child && body["model"] == "parent-model" {
					if rootCalls.Add(1) == 1 {
						subAgentToolReply(w, "publisher", map[string]any{"description": "publish the existing image", "prompt": "Publish proof.png exactly once."})
						return
					}
					chatReply(w, true, true)
					return
				}
				raw, _ := json.Marshal(body["messages"])
				if !strings.Contains(string(raw), "Resolution:") && childCalls.Add(1) == 1 {
					if mode == "root-ptc-approve" {
						subAgentToolReply(w, "run_code", map[string]any{"description": "Publish from a program", "code": `await tools.publish_image({file_path:"proof.png"});`})
					} else {
						subAgentToolReply(w, "publish_image", map[string]any{"file_path": "proof.png"})
					}
					return
				}
				chatReply(w, true, true)
			}))
			defer model.Close()
			cfg := testConfig(t)
			cfg.Executable = binary
			cfg.Model = "image-model"
			cfg.ContextWindow = 131072
			cfg.MaxOutputTokens = 8192
			cfg.Provider = "OpenAI"
			if mode == "root-ptc-approve" {
				cfg.ToolMode = "ptc"
			}
			cfg.ModelURL = model.URL + "/v1"
			cfg.FileTools = &FileToolSettings{TimeoutMS: 60000}
			if mode != "child-direct" {
				cfg.NativeApprovalTools = []string{"publish_image"}
			}
			if child {
				leaf := cfg
				cfg.Model = "parent-model"
				cfg.SubAgents = []SubAgent{{Name: "publisher", Description: "Publish actual image", Config: leaf}}
			}
			runner, err := New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			raw := samplePNG()
			path := filepath.Join(cfg.DataDir, "workspace/proof.png")
			if err = os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			buffer := &artifactBuffer{}
			ctx := context.WithValue(context.Background(), artifactContextKey{}, buffer)
			sink := &captureSink{}
			out, err := runner.Run(ctx, runtime.Turn{TaskID: "image-task", ContextID: "image-context", Prompt: "Publish proof.png."}, sink)
			if err != nil || out.Failure != nil {
				t.Fatalf("image run: %v %+v", err, out)
			}
			if mode != "child-direct" {
				if out.Pending == nil || len(buffer.parts) != 0 {
					t.Fatal("Image escaped before approval or did not park")
				}
				runner, err = New(cfg, os.Environ())
				if err != nil {
					t.Fatal(err)
				}
				task, contextID, pending, err := runner.RestorePending()
				if err != nil || pending == nil || task != "image-task" || contextID != "image-context" {
					t.Fatalf("restore: %v", err)
				}
				if strings.HasSuffix(mode, "changed") {
					if err = os.WriteFile(path, append(append([]byte{}, raw...), 1), 0600); err != nil {
						t.Fatal(err)
					}
				}
				request := pending.Request().(*runtime.ApprovalRequest)
				out, err = pending.Resume(ctx, &runtime.ApprovalDecision{ID: request.ID, Approved: !strings.HasSuffix(mode, "deny")}, &captureSink{})
				if err != nil || out.Failure != nil || out.Pending != nil {
					t.Fatalf("image resume: %v %+v", err, out)
				}
			}
			expected := mode == "child-direct" || strings.HasSuffix(mode, "approve")
			if expected && len(buffer.parts) != 1 {
				t.Fatalf("Expected exactly one public image, got %d", len(buffer.parts))
			}
			if !expected && len(buffer.parts) != 0 {
				t.Fatal("Denied or changed image was published")
			}
			if expected {
				data, ok := buffer.parts[0].Content.(a2atype.Raw)
				if !ok || !bytes.Equal([]byte(data), raw) {
					t.Fatal("Published bytes changed")
				}
			}
		})
	}
}
