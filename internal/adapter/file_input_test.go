package adapter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	a2atype "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/kagent-dev/kagent/go/harness/runtime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestFileInputValidation(t *testing.T) {
	for _, media := range []string{"application/pdf", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", "audio/wav", "video/mp4", "application/octet-stream"} {
		part := a2atype.NewRawPart([]byte{0, 1, 2, 3, 255})
		part.MediaType = media
		part.Filename = "../../original.bin"
		if _, err := inputBlocks(a2atype.ContentParts{part}, false); err == nil {
			t.Fatal("Binary accepted without opt-in")
		}
		blocks, err := inputBlocks(a2atype.ContentParts{part}, false, true)
		if err != nil {
			t.Fatal(err)
		}
		cfg := Config{FileInput: true}
		wire, files, err := cfg.fileBlocks(blocks)
		if err != nil || len(files) != 1 || len(wire) != 1 || files[0].Name != "original.bin" || files[0].MediaType != media || files[0].Digest != fmt.Sprintf("%x", sha256.Sum256([]byte{0, 1, 2, 3, 255})) {
			t.Fatalf("File identity changed: %v %+v", err, files)
		}
	}
	part := a2atype.NewRawPart(make([]byte, maxAttachmentBytes+1))
	part.MediaType = "application/octet-stream"
	if _, err := inputBlocks(a2atype.ContentParts{part}, false, true); err == nil {
		t.Fatal("Oversized file accepted")
	}
}

func TestRealDSHFileInput(t *testing.T) {
	binary := os.Getenv("DSH_REAL_EXECUTABLE")
	if binary == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	var mu sync.Mutex
	var requests []map[string]any
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		requests = append(requests, body)
		mu.Unlock()
		chatReply(w, true, true)
	}))
	defer model.Close()
	cfg := testConfig(t)
	cfg.Executable = binary
	cfg.ModelURL = model.URL + "/v1"
	cfg.FileInput = true
	runner, err := New(cfg, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte("%PDF-1.7\nVERBATIM_BINARY\x00\xff\n%%EOF")
	part := a2atype.NewRawPart(raw)
	part.MediaType = "application/pdf"
	part.Filename = "report.pdf"
	blocks, err := inputBlocks(a2atype.ContentParts{a2atype.NewTextPart("Inspect the actual uploaded file when needed."), part}, false, true)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), promptContextKey{}, blocks)
	sink := &captureSink{}
	out, err := runner.Run(ctx, runtime.Turn{Prompt: "FILE", TaskID: "file-task", ContextID: "file-context"}, sink)
	if err != nil || out.Failure != nil {
		t.Fatalf("Admission: %v %+v", err, out)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(raw))
	stored := filepath.Join(cfg.DataDir, "home/.dsh/attachments/v1/files", digest[:2], digest, "report.pdf")
	actual, err := os.ReadFile(stored)
	if err != nil || !bytes.Equal(actual, raw) {
		t.Fatalf("Native original lost: %v path=%s", err, stored)
	}
	private, _ := filepath.Glob(filepath.Join(cfg.DataDir, "adapter/file-admission-*"))
	if len(private) != 0 {
		t.Fatal("Transient manifest leaked after terminal")
	}
	runner, err = New(cfg, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	second := &captureSink{}
	out, err = runner.Run(context.Background(), runtime.Turn{Prompt: "Recall the original file.", ContinuationID: sink.id}, second)
	if err != nil || out.Failure != nil || second.id != sink.id {
		t.Fatalf("Cold native file history: %v %+v", err, out)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("Unexpected model request count %d", len(requests))
	}
	for _, request := range requests {
		data, _ := json.Marshal(request["messages"])
		text := string(data)
		if !strings.Contains(text, "report.pdf") || !strings.Contains(text, "verbatim read-only copy saved at") || strings.Contains(text, "VERBATIM_BINARY") {
			t.Fatalf("Native model handle lost or binary fabricated as interpreted text: %.1200s", text)
		}
	}
}
