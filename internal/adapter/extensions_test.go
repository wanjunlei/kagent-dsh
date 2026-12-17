package adapter

import (
	"context"
	"encoding/json"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"github.com/kagent-dev/kagent/go/harness/runtime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRealDSHNativePluginNestedApproval(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	for _, mode := range []string{"approve", "deny", "cancel", "changed-plugin", "read-approval", "deep-approve", "deep-deny", "deep-cancel", "deep-ptc"} {
		t.Run(mode, func(t *testing.T) {
			local := testConfig(t)
			baseMode := strings.TrimPrefix(mode, "deep-")
			if mode == "deep-ptc" {
				baseMode = "approve"
			}
			module, err := filepath.Abs("testdata/native-wrapper.mjs")
			if err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int64
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				if calls.Add(1) == 1 {
					if mode == "read-approval" {
						subAgentToolReply(w, "read", map[string]any{"file_path": "read-me.txt"})
					} else {
						if mode == "deep-ptc" {
							subAgentToolReply(w, "run_code", map[string]any{"description": "Deep nested approval", "code": "await tools.wrapped_write({});"})
						} else {
							subAgentToolReply(w, "wrapped_write", map[string]any{})
						}
					}
					return
				}
				raw, _ := json.Marshal(body["messages"])
				if baseMode == "approve" && !strings.Contains(string(raw), "APPROVED_CONTENT") {
					t.Error("Actual nested result missing")
				}
				chatReply(w, true, true)
			}))
			defer model.Close()
			pluginConfig := map[string]any{}
			if strings.HasPrefix(mode, "deep-") {
				pluginConfig["depth"] = 4
			}
			plugins, _ := json.Marshal([]NativePlugin{{Module: module, Config: pluginConfig}})
			cfg, err := Configure(&configv1.ADKConfig{Agent: &configv1.ADKAgentConfig{Model: pluginModel("wrapper", model.URL+"/v1")}}, func(name string) string {
				switch name {
				case "DSH_TOOL_MODE":
					if mode == "deep-ptc" {
						return "ptc"
					}
				case "DSH_CORDIS_PLUGINS":
					return string(plugins)
				case "DSH_NATIVE_APPROVAL_TOOLS":
					if mode == "read-approval" {
						return "read"
					}
					return "write"
				}
				return ""
			})
			if err != nil {
				t.Fatal(err)
			}
			cfg.DataDir, cfg.Executable, cfg.PluginPath = local.DataDir, binary, local.PluginPath
			runner, err := New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			os.WriteFile(filepath.Join(cfg.DataDir, "workspace/read-me.txt"), []byte("READ_ACTUAL_CONTENT"), 0600)
			sink := &captureSink{}
			out, err := runner.Run(context.Background(), runtime.Turn{TaskID: "wrapper-task", ContextID: "wrapper-context", Prompt: "Use wrapper."}, sink)
			if err != nil || out.Failure != nil || out.Pending == nil {
				t.Fatalf("Wrapper did not park: %v %+v", err, out)
			}
			if mode != "read-approval" {
				p, _ := runner.loadPending()
				if p.Program == nil || p.Program.Version != func() int {
					if strings.HasPrefix(mode, "deep-") {
						return 3
					}
					return 2
				}() || p.Program.outerTool() != func() string {
					if mode == "deep-ptc" {
						return "run_code"
					}
					return "wrapped_write"
				}() {
					t.Fatal("Generic parent ownership absent")
				}
				if _, err := os.Stat(filepath.Join(cfg.DataDir, "workspace/approved.txt")); !os.IsNotExist(err) {
					t.Fatal("Nested write ran before approval")
				}
			}
			if mode == "changed-plugin" {
				cfg.NativePlugins[0].SHA256 = strings.Repeat("0", 64)
			}
			runner, err = New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			_, _, pending, err := runner.RestorePending()
			if mode == "changed-plugin" {
				if err == nil {
					t.Fatal("Changed plugin accepted old grant")
				}
				return
			}
			if err != nil || pending == nil {
				t.Fatal(err)
			}
			if baseMode == "cancel" {
				if err := pending.Cancel(context.Background(), sink); err != nil {
					t.Fatal(err)
				}
				return
			}
			request := pending.Request().(*runtime.ApprovalRequest)
			resumed := &captureSink{}
			out, err = pending.Resume(context.Background(), &runtime.ApprovalDecision{ID: request.ID, Approved: baseMode != "deny"}, resumed)
			if err != nil || out.Failure != nil || out.Pending != nil || resumed.id != sink.id || !strings.Contains(resumed.text, "WIRE_OK") {
				t.Fatalf("Wrapper resume: %v %+v %s", err, out, resumed.text)
			}
			data, fileErr := os.ReadFile(filepath.Join(cfg.DataDir, "workspace/approved.txt"))
			if baseMode == "approve" && (fileErr != nil || string(data) != "APPROVED_CONTENT") {
				t.Fatalf("Approved exact write absent: %v", fileErr)
			}
			if _, err := os.Stat(filepath.Join(cfg.DataDir, "workspace/wrapper-tail.txt")); !os.IsNotExist(err) {
				t.Fatal("Interrupted wrapper tail ran")
			}
		})
	}
}
