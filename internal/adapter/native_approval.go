package adapter

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/kagent-dev/kagent/go/harness/runtime"
)

type nativeReplayKey struct{}

func approvalName(kind, server, tool string) string {
	if isNativeApproval(kind) {
		return tool
	}
	return "mcp__" + server + "__" + tool
}
func (r *Runner) approvalFingerprint(kind, server, tool string) (string, error) {
	if kind == "" || kind == "child-mcp" {
		_, _, presets, err := r.approvalServer(server, tool)
		if err != nil {
			return "", err
		}
		if (kind == "child-mcp") != (len(presets) > 0) {
			return "", fmt.Errorf("approval server scope mismatch")
		}
		return r.serverFingerprint(server, tool)
	}
	if !isNativeApproval(kind) || (kind == "native" && server != "@native") || (kind == "child-native" && !strings.HasPrefix(server, "@native:")) {
		return "", fmt.Errorf("unknown approval operation")
	}
	found := false
	names := append([]string(nil), r.cfg.NativeApprovalTools...)
	sort.Strings(names)
	for _, name := range names {
		if name == tool {
			found = true
		}
	}
	if !found || !nativeApprovalName(tool) {
		return "", fmt.Errorf("native tool is not approval protected")
	}
	scope := map[string]any{"version": DSHVersion, "tools": names, "data": r.cfg.DataDir, "executable": r.cfg.Executable, "plugin": r.cfg.PluginPath, "runtime_dir": r.cfg.runtimeDir(), "native_plugins": r.cfg.NativePlugins, "claude_plugins": r.cfg.ClaudePlugins, "file_tools": r.cfg.FileTools}
	if kind == "child-native" {
		child, path, err := r.declaredChild(strings.TrimPrefix(server, "@native:"))
		if err != nil {
			return "", err
		}
		scope["child"], scope["presets"] = child, path
	}
	data, _ := json.Marshal(scope)
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}
func (r *Runner) executeApproved(ctx context.Context, p *pendingApproval) (json.RawMessage, bool, error) {
	if !isNativeApproval(p.Kind) {
		return r.callApproved(ctx, p)
	}
	path := filepath.Join(r.approvalRoot(), "native-execution-"+uuid.NewString()+".json")
	callID := "approved-" + uuid.NewString()
	targetID := p.NativeID
	execution := map[string]any{"version": 1, "native_id": targetID, "call_id": callID, "tool": p.Tool, "arguments": p.Request.Args, "file_state": p.FileState}
	if p.Kind == "child-native" {
		if err := r.validateChildPath(p.Kind, p.Server, p.Tool, p.NativeID, p.NativePath); err != nil {
			return nil, false, err
		}
		targetID = p.NativePath[len(p.NativePath)-1].ID
		execution["native_id"], execution["native_path"], execution["result_path"] = targetID, p.NativePath, path+".result.json"
	}
	if err := atomicJSON(path, execution); err != nil {
		return nil, false, err
	}
	defer os.Remove(path)
	defer os.Remove(path + ".result.json")

	sink := &nativeExecutionSink{expected: p, callID: callID}
	turn := runtime.Turn{TaskID: p.TaskID, ContextID: p.ContextID, ContinuationID: p.NativeID, Origin: p.Origin, Prompt: "Execute the exact saved, approved native operation. This execution is supplied by the adapter; no model request is needed."}
	executionCtx := context.WithValue(ctx, nativeReplayKey{}, path)
	executionCtx, cleanup, err := r.childContinuation(executionCtx, p, turn.Prompt)
	if err != nil {
		return nil, false, err
	}
	defer cleanup()
	out, err := r.run(executionCtx, turn, sink)
	if p.Kind == "child-native" {
		if err != nil || out.Failure != nil || out.Pending != nil || sink.calls != 0 {
			return nil, true, fmt.Errorf("child native execution did not settle")
		}
		var reply struct {
			Version   int             `json:"version"`
			NativeID  string          `json:"native_id"`
			CallID    string          `json:"call_id"`
			Tool      string          `json:"tool"`
			Arguments map[string]any  `json:"arguments"`
			Result    json.RawMessage `json:"result"`
		}
		if err := readPrivateJSON(path+".result.json", &reply); err != nil {
			return nil, true, fmt.Errorf("child native result is unavailable")
		}
		if reply.Version != 1 || reply.NativeID != targetID || reply.CallID != callID || reply.Tool != p.Tool || !reflect.DeepEqual(reply.Arguments, p.Request.Args) || len(reply.Result) == 0 {
			return nil, true, fmt.Errorf("child native result identity changed")
		}
		return reply.Result, true, nil
	}
	if err != nil || out.Failure != nil || out.Pending != nil || sink.result == nil || sink.calls != 1 {
		return nil, true, fmt.Errorf("native execution did not confirm a settled result")
	}
	result, err := json.Marshal(map[string]any{"isError": sink.result.IsError, "content": sink.result.Result})
	return result, true, err
}

type nativeExecutionSink struct {
	expected   *pendingApproval
	callID     string
	probeCalls int
	calls      int
	result     *runtime.ToolResult
}

func (s *nativeExecutionSink) SessionStarted(event runtime.SessionStarted) error {
	if event.ContinuationID != s.expected.NativeID {
		return fmt.Errorf("native approval changed session")
	}
	return nil
}
func (s *nativeExecutionSink) TextDelta(runtime.TextDelta) error { return nil }
func (s *nativeExecutionSink) ModelCall(runtime.ModelCall)       {}
func (s *nativeExecutionSink) ToolCall(event runtime.ToolCall) error {
	if event.ID == s.callID+"-read" && event.Name == "read" && (s.expected.Tool == "edit" || s.expected.Tool == "write") && reflect.DeepEqual(event.Arguments, map[string]any{"file_path": s.expected.Request.Args["file_path"]}) && s.probeCalls == 0 && s.calls == 0 {
		s.probeCalls++
		return nil
	}

	if event.ID != s.callID || event.Name != s.expected.Tool || !reflect.DeepEqual(event.Arguments, s.expected.Request.Args) || s.calls != 0 {
		return fmt.Errorf("native execution changed approved arguments")
	}
	s.calls++
	return nil
}
func (s *nativeExecutionSink) ToolResult(event runtime.ToolResult) error {
	if event.ID == s.callID+"-read" && event.Name == "read" && s.probeCalls == 1 && s.calls == 0 {
		return nil
	}

	if event.ID != s.callID || event.Name != s.expected.Tool || s.result != nil || s.calls != 1 {
		return fmt.Errorf("native execution result identity mismatch")
	}
	s.result = &event
	return nil
}

func nativeApprovalName(name string) bool {
	switch name {
	case "bash", "write", "edit", "read", "read_image", "grep", "glob", "web_search", "web_fetch", "todo_write", "skill", "save_memory", "load_memory", "extract_document", "inspect_media", "publish_image":
		return true
	}
	return false
}
