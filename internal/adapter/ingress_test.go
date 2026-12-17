package adapter

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"iter"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	a2atype "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/kagent-dev/kagent/go/harness/runtime"
	runtimea2a "github.com/kagent-dev/kagent/go/harness/runtime/a2a"
	"github.com/kagent-dev/kagent/go/harness/runtime/continuation"
	"github.com/kagent-dev/kagent/go/pkg/tracing"
)

func samplePNG() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.Set(x, y, color.RGBA{R: 255, A: 255})
		}
	}
	var b bytes.Buffer
	png.Encode(&b, img)
	return b.Bytes()
}
func TestInputAttachmentValidation(t *testing.T) {
	imagePart := a2atype.NewRawPart(samplePNG())
	imagePart.MediaType = "image/png"
	file := a2atype.NewRawPart([]byte("FILE_TOKEN"))
	file.MediaType = "text/plain"
	file.Filename = "notes.txt"
	parts := a2atype.ContentParts{a2atype.NewTextPart("LOOK"), file, imagePart, a2atype.NewTextPart("END")}
	blocks, err := inputBlocks(parts, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 4 || blocks[0]["text"] != "LOOK" || !strings.Contains(blocks[1]["text"].(string), "FILE_TOKEN") || blocks[2]["type"] != "image" || blocks[3]["text"] != "END" {
		t.Fatalf("typed order lost: %+v", blocks)
	}
	if _, err := inputBlocks(parts, false); err == nil {
		t.Fatal("text-only model accepted image")
	}
	fallback, err := inputBlocks(a2atype.ContentParts{imagePart}, false, true)
	if err != nil || len(fallback) != 1 || fallback[0]["type"] != "file" || fallback[0]["data"] != base64.StdEncoding.EncodeToString(samplePNG()) {
		t.Fatalf("Image OCR file admission lost original bytes: %v %+v", err, fallback)
	}
	bad := a2atype.NewRawPart([]byte("not a PNG"))
	bad.MediaType = "image/png"
	if _, err := inputBlocks(a2atype.ContentParts{bad}, true); err == nil {
		t.Fatal("forged image accepted")
	}
	link := a2atype.NewFileURLPart(a2atype.URL("http://example.invalid/image.png"), "image/png")
	if _, err := inputBlocks(a2atype.ContentParts{link}, true); err == nil {
		t.Fatal("remote image URL was treated as image bytes")
	}
	inline := a2atype.NewFileURLPart(a2atype.URL("data:image/png;base64,"+base64.StdEncoding.EncodeToString(samplePNG())), "image/png")
	if _, err := inputBlocks(a2atype.ContentParts{inline}, true); err != nil {
		t.Fatal(err)
	}
	oversized := a2atype.NewRawPart(bytes.Repeat([]byte("x"), 256<<10+1))
	oversized.MediaType = "text/plain"
	if _, err := inputBlocks(a2atype.ContentParts{oversized}, false); err == nil {
		t.Fatal("oversized text was admitted")
	}
	original := a2atype.NewMessage(a2atype.MessageRoleUser, parts...)
	called := false
	inner := a2asrv.AgentExecutorFunc(func(ctx context.Context, request *a2asrv.ExecutorContext) iter.Seq2[a2atype.Event, error] {
		called = true
		if len(promptBlocks(ctx, "")) != 4 || len(request.Message.Parts) != 1 {
			t.Error("wrapper did not preserve typed private content")
		}
		return func(func(a2atype.Event, error) bool) {}
	})
	for range NewInputExecutor(inner, true).Execute(context.Background(), &a2asrv.ExecutorContext{Message: original}) {
	}
	if !called || len(original.Parts) != 4 {
		t.Fatal("original A2A message was modified")
	}
}

func TestRealDSHImageHistory(t *testing.T) {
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
	cfg.ImageInput = true
	runner, err := New(cfg, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	store, err := continuation.New(cfg.DataDir+"/adapter", "dsh-image-test", func(string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	executor, err := runtimea2a.New(runner, store, tracing.RuntimeTelemetry{})
	if err != nil {
		t.Fatal(err)
	}
	imagePart := a2atype.NewRawPart(samplePNG())
	imagePart.MediaType = "image/png"
	imagePart.Filename = "red.png"
	file := a2atype.NewRawPart([]byte("FILE_TOKEN"))
	file.MediaType = "text/plain"
	file.Filename = "notes.txt"
	request := &a2asrv.ExecutorContext{TaskID: "image-task", ContextID: "image-context", Message: a2atype.NewMessage(a2atype.MessageRoleUser, a2atype.NewTextPart("LOOK"), file, imagePart, a2atype.NewTextPart("END"))}
	completed := false
	for event, err := range NewInputExecutor(executor, true).Execute(context.Background(), request) {
		if err != nil {
			t.Fatal(err)
		}
		if update, ok := event.(*a2atype.TaskStatusUpdateEvent); ok {
			if update.Status.State == a2atype.TaskStateCompleted {
				completed = true
			} else if update.Status.State == a2atype.TaskStateFailed {
				t.Fatalf("image A2A failed: %+v", update.Status.Message)
			}
		}
	}
	if !completed {
		t.Fatal("image task did not complete")
	}
	native, _, err := store.Load()
	if err != nil || native == "" {
		t.Fatalf("native session not persisted: %v", err)
	}
	runner, err = New(cfg, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	out, err := runner.Run(context.Background(), runtime.Turn{Prompt: "REMEMBER", ContinuationID: native}, &captureSink{})
	if err != nil || out.Failure != nil {
		t.Fatalf("native image restore failed: %v %+v", err, out)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("expected two model requests, got %d", len(requests))
	}
	for _, body := range requests {
		b, _ := json.Marshal(body)
		text := string(b)
		if !strings.Contains(text, "image_url") || !strings.Contains(text, "data:image/") || !strings.Contains(text, "FILE_TOKEN") {
			t.Fatal("native model request lost actual image or file history")
		}
		images := 0
		for _, message := range body["messages"].([]any) {
			parts, ok := message.(map[string]any)["content"].([]any)
			if !ok {
				continue
			}
			for _, raw := range parts {
				part, ok := raw.(map[string]any)
				if !ok || part["type"] != "image_url" {
					continue
				}
				url := part["image_url"].(map[string]any)["url"].(string)
				_, encoded, ok := strings.Cut(url, ",")
				if !ok {
					t.Fatal("model image is not inline")
				}
				data, err := base64.StdEncoding.DecodeString(encoded)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(data, samplePNG()) {
					t.Fatal("actual model image bytes changed across ingress or cold restore")
				}
				decoded, err := png.Decode(bytes.NewReader(data))
				if err != nil {
					t.Fatal(err)
				}
				r, g, b, a := decoded.At(0, 0).RGBA()
				if r != 65535 || g != 0 || b != 0 || a != 65535 {
					t.Fatal("actual model image pixel is not pure red")
				}
				images++
			}
		}
		if images != 1 {
			t.Fatalf("expected one actual image per model request, got %d", images)
		}
	}
}
