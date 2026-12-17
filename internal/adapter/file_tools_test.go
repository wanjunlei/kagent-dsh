package adapter

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	a2atype "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/kagent-dev/kagent/go/harness/runtime"
	runtimea2a "github.com/kagent-dev/kagent/go/harness/runtime/a2a"
	"github.com/kagent-dev/kagent/go/harness/runtime/continuation"
	"github.com/kagent-dev/kagent/go/pkg/tracing"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func samplePDF() []byte {
	var out bytes.Buffer
	out.WriteString("%PDF-1.4\n")
	offsets := []int{0}
	text := "BT /F1 12 Tf 50 700 Td (PDF_ACTUAL_DOCUMENT) Tj ET"
	objects := []string{"<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids [3 0 R] /Count 1 >>", "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>", "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>", fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(text), text)}
	for i, object := range objects {
		offsets = append(offsets, out.Len())
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", i+1, object)
	}
	start := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", len(offsets))
	for _, offset := range offsets[1:] {
		fmt.Fprintf(&out, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF", len(offsets), start)
	return out.Bytes()
}
func sampleWAV() []byte {
	data := make([]byte, 44+3200)
	copy(data, "RIFF")
	binary.LittleEndian.PutUint32(data[4:], uint32(len(data)-8))
	copy(data[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(data[16:], 16)
	binary.LittleEndian.PutUint16(data[20:], 1)
	binary.LittleEndian.PutUint16(data[22:], 1)
	binary.LittleEndian.PutUint32(data[24:], 16000)
	binary.LittleEndian.PutUint32(data[28:], 32000)
	binary.LittleEndian.PutUint16(data[32:], 2)
	binary.LittleEndian.PutUint16(data[34:], 16)
	copy(data[36:], "data")
	binary.LittleEndian.PutUint32(data[40:], 3200)
	return data
}
func TestRealDSHFileTools(t *testing.T) {
	executable := os.Getenv("DSH_REAL_EXECUTABLE")
	if executable == "" {
		t.Skip("set DSH_REAL_EXECUTABLE")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	for _, mode := range []string{"pdf", "docx", "xlsx", "pptx", "audio", "video", "converter", "publish-image", "ocr-image", "ocr-pdf", "legacy-doc", "legacy-xls", "legacy-ppt", "speech", "video-content"} {
		t.Run(mode, func(t *testing.T) {
			cfg := testConfig(t)
			cfg.Executable = executable
			cfg.FileTools = &FileToolSettings{TimeoutMS: 60000}
			name := "sample." + mode
			raw := samplePDF()
			tool := "extract_document"
			want := "PDF_ACTUAL_DOCUMENT"
			args := map[string]any{"file_path": name}
			if mode == "docx" || mode == "xlsx" || mode == "pptx" {
				var out bytes.Buffer
				writer := zip.NewWriter(&out)
				key := "word/document.xml"
				xml := "<document><p><t>OFFICE_ACTUAL_DOCUMENT</t></p></document>"
				if mode == "xlsx" {
					key = "xl/worksheets/sheet1.xml"
					xml = "<worksheet><row><c t=\"inlineStr\"><is><t>OFFICE_ACTUAL_DOCUMENT</t></is></c></row></worksheet>"
				}
				if mode == "pptx" {
					key = "ppt/slides/slide1.xml"
				}
				part, _ := writer.Create(key)
				part.Write([]byte(xml))
				writer.Close()
				raw = out.Bytes()
				want = "OFFICE_ACTUAL_DOCUMENT"
			}
			if mode == "audio" || mode == "converter" {
				name = "sample.wav"
				args["file_path"] = name
				raw = sampleWAV()
				tool = "inspect_media"
				args["kind"] = "audio"
				want = "pcm_s16le"
				if mode == "converter" {
					args["convert"] = true
					cfg.FileTools.MediaConverters = map[string][]string{"audio": {"/usr/bin/ffprobe", "-v", "error", "-show_streams", "-of", "json", "pipe:0"}}
				}
			}
			if mode == "video" {
				name = "sample.webm"
				args["file_path"] = name
				var errVideo error
				raw, errVideo = os.ReadFile("testdata/sample-video.webm")
				if errVideo != nil {
					t.Fatal(errVideo)
				}
				tool = "inspect_media"
				args["kind"] = "video"
				want = "vp8"
			}
			if mode == "publish-image" {
				name = "original.png"
				args["file_path"] = name
				raw = samplePNG()
				tool = "publish_image"
				want = "published"
			}
			newFiles := map[string]string{"ocr-image": "ocr-proof.png", "ocr-pdf": "scanned-proof.pdf", "legacy-doc": "proof.doc", "legacy-xls": "proof.xls", "legacy-ppt": "proof.ppt", "speech": "goforward.wav", "video-content": "speech-and-text.webm"}
			if file, ok := newFiles[mode]; ok {
				var fileErr error
				raw, fileErr = os.ReadFile(filepath.Join("testdata/converters", file))
				if fileErr != nil {
					t.Fatal(fileErr)
				}
				name = file
				args["file_path"] = file
				helper := cfg.runtimeFile("converters/dsh-convert.py")
				cfg.FileTools.DocumentConverters = map[string][]string{"ocr": {"/usr/bin/python3", helper, "--kind", "ocr"}}
				for _, extension := range []string{"doc", "xls", "ppt"} {
					cfg.FileTools.DocumentConverters[extension] = []string{"/usr/bin/python3", helper, "--kind", "office", "--format", extension}
				}
				want = "ADAPTER OCR PROOF"
				if mode == "ocr-pdf" {
					args["ocr"] = true
				}
				if strings.HasPrefix(mode, "legacy-") {
					want = "LEGACY OFFICE PROOF"
				}
				if mode == "speech" || mode == "video-content" {
					kind := "audio"
					want = "go forward ten meters"
					if mode == "video-content" {
						kind = "video"
						want = "ADAPTER OCR PROOF"
					}
					tool = "inspect_media"
					args["kind"] = kind
					args["convert"] = true
					cfg.FileTools.MediaConverters = map[string][]string{kind: {"/usr/bin/python3", helper, "--kind", kind}}
				}
			}
			var calls atomic.Int64
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				if calls.Add(1) == 1 {
					subAgentToolReply(w, tool, args)
					return
				}
				data, _ := json.Marshal(body["messages"])
				if !strings.Contains(string(data), want) {
					t.Errorf("Actual file tool result absent: %s", data[len(data)-min(len(data), 2800):])
				}
				chatReply(w, true, true)
			}))
			defer model.Close()
			cfg.ModelURL = model.URL + "/v1"
			runner, err := New(cfg, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(cfg.DataDir, "workspace", name), raw, 0600); err != nil {
				t.Fatal(err)
			}
			if mode != "publish-image" {
				sink := &captureSink{}
				out, err := runner.Run(context.Background(), runtime.Turn{Prompt: "Read the actual sample."}, sink)
				if err != nil || out.Failure != nil || calls.Load() != 2 {
					t.Fatalf("File tool %s: %v %+v calls=%d", mode, err, out, calls.Load())
				}
				return
			}
			store, err := continuation.New(cfg.DataDir+"/adapter", "image-output-test", func(string) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			executor, err := runtimea2a.New(runner, store, tracing.RuntimeTelemetry{})
			if err != nil {
				t.Fatal(err)
			}
			request := &a2asrv.ExecutorContext{TaskID: "publish-image-task", ContextID: "publish-context", Message: a2atype.NewMessage(a2atype.MessageRoleUser, a2atype.NewTextPart("Return the image."))}
			found, complete := false, false
			for event, err := range NewInputExecutor(executor, false, true).Execute(context.Background(), request) {
				if err != nil {
					t.Fatal(err)
				}
				if update, ok := event.(*a2atype.TaskArtifactUpdateEvent); ok {
					for _, part := range update.Artifact.Parts {
						if data, ok := part.Content.(a2atype.Raw); ok {
							if part.MediaType != "image/png" || !bytes.Equal([]byte(data), raw) {
								t.Fatal("Published image bytes changed")
							}
							found = true
						}
					}
				}
				if update, ok := event.(*a2atype.TaskStatusUpdateEvent); ok {
					if update.Status.State == a2atype.TaskStateCompleted {
						complete = true
					}
					if update.Status.State == a2atype.TaskStateFailed {
						t.Fatalf("A2A publication failed: %+v", update.Status.Message)
					}
				}
			}
			if !found || !complete {
				t.Fatalf("Actual binary artifact or completed state missing: image=%t complete=%t", found, complete)
			}
		})
	}
}
