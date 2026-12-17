package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/kagent-dev/kagent/go/harness/runtime"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type mcpInputMarker struct {
	Kind      string           `json:"kind"`
	ID        string           `json:"id"`
	Round     int              `json:"round"`
	Server    string           `json:"server"`
	Questions []nativeQuestion `json:"questions"`
}
type mcpSamplingSinkKey struct{}

func (r *Runner) mcpInputBinding(g externalGate, cfg Config, preset string) (string, error) {
	for i, spec := range cfg.MCPServers {
		name, _ := spec["name"].(string)
		if preset != "kagent-root" {
			name = fmt.Sprintf("sub%s-mcp%d", strings.TrimPrefix(preset, "kagent-sub-"), i)
		}
		if name != g.Server {
			continue
		}
		enabled := false
		features, _ := spec["extensions"].([]string)
		for _, feature := range features {
			enabled = enabled || feature == "elicitation" || feature == "sampling" || feature == "roots" || feature == "wait"
		}
		if !enabled || spec["protocol"] != "2026-07-28" {
			return "", fmt.Errorf("durable MCP input is no longer enabled")
		}
		if preset != "kagent-root" {
			return filepath.Join(r.cfg.DataDir, "adapter", name+".json"), nil
		}
		return filepath.Join(r.cfg.DataDir, "adapter", fmt.Sprintf("mcp-%d.json", i)), nil
	}
	return "", fmt.Errorf("MCP input binding is no longer configured")
}
func mcpInputRequest(g externalGate, id string) (runtime.InputRequest, error) {
	var marker mcpInputMarker
	if json.Unmarshal(g.Result, &marker) != nil || marker.Kind != "kagent_mcp_input_required" || marker.ID == "" || len(marker.ID) > 128 || marker.Round < 1 || marker.Round > 32 || marker.Server != g.Server {
		return nil, fmt.Errorf("invalid MCP input continuation")
	}
	request, err := questionRequest(id, marker.Questions)
	return &request, err
}
func (p *externalTurn) mcpInputResponse(record *pendingExternal, response runtime.InputResponse) (json.RawMessage, error) {
	reply, ok := response.(*runtime.AskUserResponse)
	if !ok || reply == nil || reply.ID != record.RequestID {
		return nil, fmt.Errorf("MCP question response mismatch")
	}
	var marker mcpInputMarker
	json.Unmarshal(record.Gate.Result, &marker)
	if _, err := questionAnswers(marker.Questions, reply); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"answers": reply.Answers})
}
func (p *externalTurn) invokeMCPInput(ctx context.Context, record *pendingExternal, response json.RawMessage, cancel, validate bool) (json.RawMessage, error) {
	path, err := p.runner.externalBinding(record.Gate)
	if err != nil {
		return nil, err
	}
	node, err := exec.LookPath("node")
	if err != nil {
		return nil, err
	}
	var marker mcpInputMarker
	json.Unmarshal(record.Gate.Result, &marker)
	job := map[string]any{"id": marker.ID, "round": marker.Round, "operation_id": "human-" + record.RequestID, "cancel": cancel}
	if len(response) > 0 {
		var value map[string]any
		if json.Unmarshal(response, &value) != nil {
			return nil, fmt.Errorf("invalid MCP input response")
		}
		job["answers"] = value["answers"]
	}
	payload, _ := json.Marshal(job)
	mode := "--resume-input"
	if validate {
		mode = "--input-validate"
	}
	cmd := exec.CommandContext(ctx, node, p.runner.cfg.runtimeFile("helpers/mcp-bridge.mjs"), path, mode)
	cmd.Env = p.runner.environment
	cmd.Stdin = bytes.NewReader(payload)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 3 * time.Second
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	var output limitedOutput
	cmd.Stdout = &output
	cmd.Stderr = io.Discard
	if cmd.Run() != nil {
		return nil, fmt.Errorf("MCP input helper did not settle")
	}
	var result struct {
		OK         bool              `json:"ok"`
		Valid      bool              `json:"valid"`
		Result     json.RawMessage   `json:"result"`
		ModelCalls []json.RawMessage `json:"modelCalls"`
	}
	if json.Unmarshal(output.Bytes(), &result) != nil {
		return nil, fmt.Errorf("MCP input helper returned invalid output")
	}
	if validate {
		if !result.Valid {
			return nil, fmt.Errorf("MCP answer does not satisfy the upstream form; correct the answer and retry")
		}
		return nil, nil
	}
	if !result.OK || len(result.Result) == 0 {
		return nil, fmt.Errorf("MCP input send outcome may be uncertain; do not replay")
	}
	if sink, ok := ctx.Value(mcpSamplingSinkKey{}).(runtime.ModelCallSink); ok {
		for _, row := range result.ModelCalls {
			if err := emitModelCallRows(bytes.NewReader(row), sink); err != nil {
				return nil, err
			}
		}
	}
	return result.Result, nil
}
func externalIsPending(kind string, result json.RawMessage) bool {
	if kind == "mcp" {
		var marker mcpInputMarker
		return json.Unmarshal(result, &marker) == nil && marker.Kind == "kagent_mcp_input_required"
	}
	var remote remoteReply
	return json.Unmarshal(result, &remote) == nil && remote.Status == "input-required"
}

// Locate only the explicit protocol marker in native MCP content envelopes.
// Decode JSON text recursively; never execute or interpolate upstream data.
func findMCPInput(value any, depth int) (json.RawMessage, bool) {
	if depth > 8 {
		return nil, false
	}
	switch v := value.(type) {
	case map[string]any:
		if v["kind"] == "kagent_mcp_input_required" {
			raw, err := json.Marshal(v)
			return raw, err == nil
		}
		for _, key := range []string{"content", "structuredContent", "contents", "text", "value", "result"} {
			if raw, ok := findMCPInput(v[key], depth+1); ok {
				return raw, true
			}
		}
	case []any:
		for _, item := range v {
			if raw, ok := findMCPInput(item, depth+1); ok {
				return raw, true
			}
		}
	case string:
		if len(v) <= 4<<20 {
			var decoded any
			if json.Unmarshal([]byte(v), &decoded) == nil {
				return findMCPInput(decoded, depth+1)
			}
		}
	}
	return nil, false
}
func (r *Runner) externalFromApproved(turn runtime.Turn, p *pendingApproval, result json.RawMessage) (runtime.Outcome, bool, error) {
	var value any
	if json.Unmarshal(result, &value) != nil {
		return runtime.Outcome{}, false, nil
	}
	marker, ok := findMCPInput(value, 0)
	if !ok {
		return runtime.Outcome{}, false, nil
	}
	callID := p.NativeCallID
	if callID == "" {
		callID = p.Request.CallID
	}
	gate := externalGate{Version: 1, Kind: "mcp", Server: p.Server, NativeID: p.NativeID, TargetID: p.NativeID, CallID: callID, Tool: p.Request.Name, NativePath: p.NativePath, Program: p.Program, Result: marker}
	if len(p.NativePath) > 0 {
		gate.TargetID = p.NativePath[len(p.NativePath)-1].ID
	}
	if err := r.validateExternal(gate); err != nil {
		return runtime.Outcome{}, true, err
	}
	out, err := r.saveExternal(turn, &gate)
	return out, true, err
}
