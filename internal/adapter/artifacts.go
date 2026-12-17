package adapter

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"time"

	a2atype "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	apia2a "github.com/kagent-dev/kagent/go/api/a2a"
)

type artifactContextKey struct{}
type artifactBuffer struct {
	parts a2atype.ContentParts
	total int
	count int
}

// Nested/child ACP events are private. All explicit publications use
// an Actor-owned outbox, collected only after all native subprocesses settle.
func (r *Runner) collectPublishedImages(ctx context.Context, segment, native string) error {
	root := filepath.Join(r.cfg.DataDir, "adapter/published", segment)
	defer os.RemoveAll(root)
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(entries) > 8 {
		return fmt.Errorf("Image outputs exceed 8 images")
	}
	buffer, _ := ctx.Value(artifactContextKey{}).(*artifactBuffer)
	for _, entry := range entries {
		var record struct {
			Version int                  `json:"version"`
			Segment string               `json:"segment"`
			Root    string               `json:"root_native_id"`
			Path    []nativeApprovalNode `json:"native_path"`
			CallID  string               `json:"call_id"`
			Content json.RawMessage      `json:"content"`
		}
		if err := readPrivateJSON(filepath.Join(root, entry.Name()), &record); err != nil {
			return err
		}
		if record.Version != 1 || record.Segment != segment || record.Root != native || record.CallID == "" || len(record.Path) < 1 {
			return fmt.Errorf("Invalid child image ownership")
		}
		if len(record.Path) == 1 {
			if record.Path[0].ID != native || record.Path[0].Preset != "kagent-root" {
				return fmt.Errorf("Invalid root image ownership")
			}
		} else if err := r.validateChildPath("child-native", "@native:"+record.Path[len(record.Path)-1].Preset, "publish_image", native, record.Path); err != nil {
			return err
		}
		if err := buffer.image(record.Content); err != nil {
			return err
		}
	}
	return nil
}

func (b *artifactBuffer) image(raw json.RawMessage) error {
	var image struct {
		Type      string `json:"type"`
		Data      string `json:"data"`
		MediaType string `json:"mimeType"`
	}
	if err := json.Unmarshal(raw, &image); err != nil {
		return err
	}
	if image.Type != "image" {
		return nil
	}
	if b == nil {
		return fmt.Errorf("Image output requires the A2A artifact receiver")
	}
	if len(image.Data) > 6<<20 {
		return fmt.Errorf("Image output exceeds 4 MiB")
	}
	data, err := base64.StdEncoding.Strict().DecodeString(image.Data)
	if err != nil || len(data) > 4<<20 {
		return fmt.Errorf("Invalid image output encoding")
	}
	part := a2atype.NewRawPart(data)
	part.MediaType = image.MediaType
	part.Filename = "image"
	if _, err := inputBlocks(a2atype.ContentParts{part}, true); err != nil {
		return fmt.Errorf("Invalid native image output: %w", err)
	}
	b.total += len(data)
	b.count++
	if b.total > maxAttachmentBytes || b.count > 8 {
		return fmt.Errorf("Image outputs exceed 8 MiB or 8 images")
	}
	b.parts = append(b.parts, part)
	return nil
}
func (e *InputExecutor) output(ctx context.Context, request *a2asrv.ExecutorContext) iter.Seq2[a2atype.Event, error] {
	return func(yield func(a2atype.Event, error) bool) {
		buffer := &artifactBuffer{}
		ctx = context.WithValue(ctx, artifactContextKey{}, buffer)
		for event, err := range e.inner.Execute(ctx, request) {
			for _, part := range buffer.parts {
				update := a2atype.NewArtifactEvent(request, part)
				update.LastChunk = true
				apia2a.SetTimelinePosition(update.Artifact, time.Now().UTC())
				if !yield(update, nil) {
					return
				}
			}
			buffer.parts = nil
			if !yield(event, err) {
				return
			}
		}
	}
}
