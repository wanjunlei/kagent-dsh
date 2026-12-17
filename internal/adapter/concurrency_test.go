package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/kagent-dev/kagent/go/harness/runtime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestRealDSHConcurrentActors(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	var count atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		data, _ := json.Marshal(body["messages"])
		text := string(data)
		hasA, hasB := strings.Contains(text, "ACTOR_A_ONLY"), strings.Contains(text, "ACTOR_B_ONLY")
		if hasA == hasB {
			t.Error("Actor native context leaked or disappeared")
		}
		if count.Add(1) <= 2 {
			arrived <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		chatReply(w, true, true)
	}))
	defer server.Close()
	runners := []*Runner{}
	configs := []Config{}
	sinks := []*captureSink{{}, {}}
	names := []string{"ACTOR_A_ONLY", "ACTOR_B_ONLY"}
	for range 2 {
		cfg := testConfig(t)
		cfg.Executable = binary
		cfg.ModelURL = server.URL + "/v1"
		runner, err := New(cfg, os.Environ())
		if err != nil {
			t.Fatal(err)
		}
		runners = append(runners, runner)
		configs = append(configs, cfg)
	}
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Go(func() {
			out, err := runners[i].Run(context.Background(), runtime.Turn{TaskID: names[i], ContextID: names[i], Prompt: names[i]}, sinks[i])
			if err != nil || out.Failure != nil {
				t.Errorf("Concurrent Actor: %v %+v", err, out)
			}
		})
	}
	for range 2 {
		select {
		case <-arrived:
		case <-time.After(15 * time.Second):
			close(release)
			wg.Wait()
			t.Fatal("Independent Actor did not reach the model concurrently")
		}
	}
	if _, err := runners[0].Run(context.Background(), runtime.Turn{Prompt: "must not interleave"}, &captureSink{}); err == nil || !strings.Contains(err.Error(), "active turn") {
		t.Error("Same Actor admitted overlapping turns")
	}
	close(release)
	wg.Wait()
	if sinks[0].id == "" || sinks[1].id == "" || sinks[0].id == sinks[1].id {
		t.Fatal("Actor identities collapsed")
	}
	for i := range 2 {
		runner, err := New(configs[i], os.Environ())
		if err != nil {
			t.Fatal(err)
		}
		out, err := runner.Run(context.Background(), runtime.Turn{Prompt: "Recall native context.", ContinuationID: sinks[i].id}, &captureSink{})
		if err != nil || out.Failure != nil {
			t.Fatalf("Actor cold restore: %v %+v", err, out)
		}
	}
	if count.Load() != 4 {
		t.Fatal("Rejected same Actor turn reached the model")
	}
}
func TestRealDSHProcessCrashFailsClosed(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	entered := make(chan struct{}, 1)
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		calls.Add(1)
		entered <- struct{}{}
		<-r.Context().Done()
	}))
	defer server.Close()
	cfg := testConfig(t)
	cfg.Executable = binary
	cfg.ModelURL = server.URL + "/v1"
	runner, err := New(cfg, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	childrenPath := fmt.Sprintf("/proc/%d/task/%d/children", os.Getpid(), os.Getpid())
	before, _ := os.ReadFile(childrenPath)
	old := map[string]bool{}
	for _, id := range strings.Fields(string(before)) {
		old[id] = true
	}
	sink := &captureSink{}
	done := make(chan error, 1)
	go func() {
		out, err := runner.Run(context.Background(), runtime.Turn{Prompt: "Crash the owned native process."}, sink)
		if err == nil && out.Failure == nil {
			err = fmt.Errorf("Killed native process reported successful completion")
		}
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(15 * time.Second):
		t.Fatal("Native process did not reach the fixture")
	}
	// Goroutines may move threads, so collect all Go process task children.
	children, err := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/children", os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	killed := false
	for _, path := range children {
		data, _ := os.ReadFile(path)
		for _, id := range strings.Fields(string(data)) {
			if old[id] {
				continue
			}
			command, _ := os.ReadFile("/proc/" + id + "/cmdline")
			if !strings.Contains(string(command), binary) {
				continue
			}
			pid, _ := strconv.Atoi(id)
			if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			killed = true
		}
	}
	if !killed {
		t.Fatal("No owned DSH child found; no process was killed")
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Crash was not surfaced")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Native crash did not settle")
	}
	restored, err := New(cfg, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	out, err := restored.Run(context.Background(), runtime.Turn{Prompt: "Do not silently replay.", ContinuationID: sink.id}, &captureSink{})
	if err == nil && out.Failure == nil {
		t.Fatal("Unknown crash outcome automatically replayed")
	}
	if calls.Load() != 1 {
		t.Fatal("Crash restore resent a model request")
	}
}
