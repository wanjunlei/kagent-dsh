package adapter

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kagent-dev/kagent/go/harness/runtime"
)

func TestRealDSHConverterCancellation(t *testing.T) {
	executable := os.Getenv("DSH_REAL_EXECUTABLE")
	if executable == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		subAgentToolReply(w, "inspect_media", map[string]any{"file_path": "sample.wav", "kind": "audio", "convert": true})
	}))
	defer model.Close()
	cfg := testConfig(t)
	cfg.Executable = executable
	cfg.ModelURL = model.URL + "/v1"
	cfg.FileTools = &FileToolSettings{TimeoutMS: 60000, MediaConverters: map[string][]string{"audio": {"/bin/sh", "-c", "sleep 60 & child=$!; printf '%s %s' $$ $child > converter.pids; wait"}}}
	runner, err := New(cfg, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(cfg.DataDir, "workspace/sample.wav"), sampleWAV(), 0600)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := runner.Run(ctx, runtime.Turn{Prompt: "Run the configured converter."}, &captureSink{})
		done <- err
	}()
	path := filepath.Join(cfg.DataDir, "workspace/converter.pids")
	var pids []string
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		raw, _ := os.ReadFile(path)
		pids = strings.Fields(string(raw))
		if len(pids) == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(pids) != 2 {
		t.Fatal("Actual converter children never started")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("Converter cancellation did not join native shutdown")
	}
	for _, text := range pids {
		pid, err := strconv.Atoi(text)
		if err != nil || pid <= 1 {
			t.Fatal("Invalid owned converter PID")
		}
		if syscall.Kill(pid, 0) == nil {
			t.Fatalf("Owned converter process %d survived cancellation", pid)
		}
	}
}
