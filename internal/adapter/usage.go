package adapter

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/kagent-dev/kagent/go/harness/runtime"
)

// Native plugin records one bounded, private row per model request. Clear it
// before each turn so an Actor restore cannot publish the same usage twice.
func (r *Runner) emitModelCalls(sink runtime.ModelCallSink) error {
	f, err := os.Open(filepath.Join(r.cfg.DataDir, "adapter/model-calls.jsonl"))
	if err != nil {
		return err
	}
	defer f.Close()
	return emitModelCallRows(f, sink)
}
func emitModelCallRows(reader io.Reader, sink runtime.ModelCallSink) error {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), 64<<10)
	for scanner.Scan() {
		var row struct {
			Provider, Model, StopReason, ErrorType string
			ResponseID, ResponseModel, RequestID   string
			ReasoningOutputTokens                  int64
			Start, End                             time.Time
			Partial, Canceled                      bool
			Usage                                  struct{ InputTokens, OutputTokens, CacheReadTokens, CacheWriteTokens int64 }
		}
		if err := json.Unmarshal(scanner.Bytes(), &row); err != nil {
			return fmt.Errorf("invalid private model usage record")
		}
		u := row.Usage
		if u.InputTokens < 0 || u.OutputTokens < 0 || u.CacheReadTokens < 0 || u.CacheWriteTokens < 0 || row.ReasoningOutputTokens < 0 {
			return fmt.Errorf("negative native usage count")
		}
		sink.ModelCall(runtime.ModelCall{Provider: row.Provider, RequestModel: row.Model, ResponseID: row.ResponseID, ResponseModel: row.ResponseModel, RequestID: row.RequestID, ReasoningOutputTokens: row.ReasoningOutputTokens, InputTokens: u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens, OutputTokens: u.OutputTokens, CacheReadTokens: u.CacheReadTokens, CacheWriteTokens: u.CacheWriteTokens, StopReason: row.StopReason, ErrorType: row.ErrorType, Start: row.Start, End: row.End, UsagePartial: row.Partial, Canceled: row.Canceled})
	}
	return scanner.Err()
}
