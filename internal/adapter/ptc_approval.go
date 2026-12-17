package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	"reflect"
	"regexp"
	"strings"
)

type ptcReportOnlyKey struct{}

func (c Config) ptcContinuation() string {
	if c.PTCContinuation == "" {
		return "report-only"
	}
	return c.PTCContinuation
}

func ptcReportContext(ctx context.Context, record *pendingApproval) context.Context {
	if record.Program != nil && record.ProgramContinuation == "report-only" {
		return context.WithValue(ctx, ptcReportOnlyKey{}, true)
	}
	return ctx
}

type interruptedProgram struct {
	Version       int                `json:"version"`
	Tool          string             `json:"tool,omitempty"`
	PendingCallID string             `json:"pending_call_id,omitempty"`
	CallID        string             `json:"call_id"`
	NativeID      string             `json:"native_id"`
	Arguments     map[string]any     `json:"arguments"`
	Completed     []programOperation `json:"completed"`
	Unsafe        bool               `json:"unsafe"`
	Frames        []programFrame     `json:"frames,omitempty"`
}
type programFrame struct {
	Tool          string             `json:"tool"`
	CallID        string             `json:"call_id"`
	PendingCallID string             `json:"pending_call_id"`
	Arguments     map[string]any     `json:"arguments"`
	Completed     []programOperation `json:"completed"`
}
type programOperation struct {
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments map[string]any  `json:"arguments"`
	Result    json.RawMessage `json:"result,omitempty"`
}

func validateProgram(program *interruptedProgram, callID, owner string) error {
	if program == nil {
		return nil
	}
	if program.Version == 3 {
		return validateNestedProgram(program, callID, owner)
	}
	code, ok := program.Arguments["code"].(string)
	generic := program.Version == 2 && regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,127}$`).MatchString(program.Tool) && program.Tool != "run_code" && program.PendingCallID == callID && callID != "" && len(callID) <= 2048
	encoded, _ := json.Marshal(program.Arguments)
	if !(program.Version == 1 && ok && len(code) <= 256*1024 || generic && len(encoded) <= 256*1024) || program.CallID == "" || program.NativeID != owner || len(program.Completed) > 128 || program.Unsafe {
		return fmt.Errorf("interrupted program has uncertain or invalid execution state")
	}
	prefix := program.CallID + ":ptc:"
	valid := func(id string) bool {
		if generic {
			return id != "" && id != program.CallID && len(id) <= 2048
		}
		return strings.HasPrefix(id, prefix) && regexp.MustCompile(`^[1-9][0-9]*$`).MatchString(strings.TrimPrefix(id, prefix))
	}
	if !valid(callID) {
		return fmt.Errorf("nested approval call identity mismatch")
	}
	seen := map[string]bool{callID: true}
	for _, op := range program.Completed {
		if !valid(op.CallID) || seen[op.CallID] || op.Name == "" || len(op.Result) == 0 {
			return fmt.Errorf("interrupted operation outcome is unavailable")
		}
		var result struct {
			IsError bool `json:"isError"`
		}
		if json.Unmarshal(op.Result, &result) != nil || result.IsError {
			return fmt.Errorf("interrupted operation outcome is uncertain")
		}
		seen[op.CallID] = true
	}
	return nil
}

func (p *interruptedProgram) outerTool() string {
	if p != nil && p.Version >= 2 {
		return p.Tool
	}
	return "run_code"
}

func validateNestedProgram(p *interruptedProgram, callID, owner string) error {
	if p.NativeID != owner || p.Unsafe || p.PendingCallID != callID || callID == "" || len(p.Frames) < 2 || len(p.Frames) > 64 {
		return fmt.Errorf("invalid nested approval ownership")
	}
	first := p.Frames[0]
	if first.CallID != p.CallID || first.Tool != p.Tool || !reflect.DeepEqual(first.Arguments, p.Arguments) || !reflect.DeepEqual(first.Completed, p.Completed) {
		return fmt.Errorf("nested approval outer identity changed")
	}
	encoded, err := json.Marshal(p)
	if err != nil || len(encoded) > 4<<20 {
		return fmt.Errorf("nested approval exceeds 4 MiB")
	}
	seen := map[string]bool{callID: true}
	for i, frame := range p.Frames {
		pending := callID
		if i+1 < len(p.Frames) {
			pending = p.Frames[i+1].CallID
		}
		args, _ := json.Marshal(frame.Arguments)
		if frame.CallID == "" || len(frame.CallID) > 2048 || seen[frame.CallID] || frame.PendingCallID != pending || len(args) > 256<<10 || !regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,127}$`).MatchString(frame.Tool) || len(frame.Completed) > 128 {
			return fmt.Errorf("invalid nested approval ancestry")
		}
		seen[frame.CallID] = true
		for _, op := range frame.Completed {
			var result struct {
				IsError bool `json:"isError"`
			}
			if op.CallID == "" || len(op.CallID) > 2048 || seen[op.CallID] || op.CallID == pending || op.Name == "" || len(op.Result) == 0 || json.Unmarshal(op.Result, &result) != nil || result.IsError {
				return fmt.Errorf("nested operation result is uncertain")
			}
			seen[op.CallID] = true
		}
	}
	return nil
}

func programPublicID(program *interruptedProgram, child bool) string {
	if program == nil {
		return ""
	}
	if !child {
		return program.CallID
	}
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("ptc-parent\x00"+program.NativeID+"\x00"+program.CallID)).String()
}
