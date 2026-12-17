package adapter

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"iter"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"unicode/utf8"

	a2atype "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

const maxAttachmentBytes = 8 << 20

type promptContextKey struct{}

// InputExecutor preserves typed input alongside the official supervisor's
// text Turn. Only a request-local context carries it; user metadata cannot
// inject private ACP blocks or native session identities.
type InputExecutor struct {
	inner      a2asrv.AgentExecutor
	imageInput bool
	fileInput  bool
}

func NewInputExecutor(inner a2asrv.AgentExecutor, imageInput bool, fileInput ...bool) *InputExecutor {
	return &InputExecutor{inner: inner, imageInput: imageInput, fileInput: len(fileInput) > 0 && fileInput[0]}
}
func (e *InputExecutor) Execute(ctx context.Context, request *a2asrv.ExecutorContext) iter.Seq2[a2atype.Event, error] {
	if request == nil || request.Message == nil || request.StoredTask != nil && (request.StoredTask.Status.State == a2atype.TaskStateInputRequired || request.StoredTask.Status.State == a2atype.TaskStateAuthRequired) {
		return e.output(ctx, request)
	}
	blocks, err := inputBlocks(request.Message.Parts, e.imageInput, e.fileInput)
	if err != nil {
		return func(yield func(a2atype.Event, error) bool) {
			message := a2atype.NewMessageForTask(a2atype.MessageRoleAgent, request, a2atype.NewTextPart(err.Error()))
			yield(a2atype.NewStatusUpdateEvent(request, a2atype.TaskStateFailed, message), nil)
		}
	}
	normalized := *request
	message := *request.Message
	normalized.Message = &message
	message.Parts = a2atype.ContentParts{a2atype.NewTextPart("Attached user message")}
	if len(blocks) == 1 && blocks[0]["type"] == "text" {
		message.Parts = a2atype.ContentParts{a2atype.NewTextPart(blocks[0]["text"].(string))}
	}
	return e.output(context.WithValue(ctx, promptContextKey{}, blocks), &normalized)
}
func (e *InputExecutor) Cancel(ctx context.Context, request *a2asrv.ExecutorContext) iter.Seq2[a2atype.Event, error] {
	return e.inner.Cancel(ctx, request)
}
func promptBlocks(ctx context.Context, text string) []map[string]any {
	if blocks, ok := ctx.Value(promptContextKey{}).([]map[string]any); ok {
		return blocks
	}
	return []map[string]any{{"type": "text", "text": text}}
}

func inputBlocks(parts a2atype.ContentParts, vision bool, fileInput ...bool) ([]map[string]any, error) {
	binary := len(fileInput) > 0 && fileInput[0]
	if len(parts) == 0 || len(parts) > 24 {
		return nil, fmt.Errorf("A message must contain 1..24 content parts")
	}
	blocks := []map[string]any{}
	total, images := 0, 0
	meaningful := false
	for _, part := range parts {
		if part == nil {
			return nil, fmt.Errorf("A content part is missing")
		}
		if len(part.Filename) > 255 {
			return nil, fmt.Errorf("Attachment filename is too long")
		}
		media := part.MediaType
		if media != "" {
			parsed, _, err := mime.ParseMediaType(media)
			if err != nil {
				return nil, fmt.Errorf("Invalid attachment media type")
			}
			media = strings.ToLower(parsed)
		}
		switch value := part.Content.(type) {
		case a2atype.Text:
			text := string(value)
			if !utf8.ValidString(text) {
				return nil, fmt.Errorf("Text input must be UTF-8")
			}
			total += len(text)
			if strings.TrimSpace(text) != "" {
				meaningful = true
			}
			blocks = append(blocks, map[string]any{"type": "text", "text": text})
		case a2atype.Raw:
			raw := []byte(value)
			total += len(raw)
			if total > maxAttachmentBytes {
				return nil, fmt.Errorf("Message attachments exceed the 8 MiB limit")
			}
			if media == "" {
				media = http.DetectContentType(raw)
				media, _, _ = mime.ParseMediaType(media)
			}
			if strings.HasPrefix(media, "image/") {
				if len(raw) == 0 || len(raw) > 4<<20 {
					return nil, fmt.Errorf("An image must contain at most 4 MiB")
				}
				if media != "image/png" && media != "image/jpeg" && media != "image/gif" && media != "image/webp" {
					return nil, fmt.Errorf("Supported image types are PNG, JPEG, GIF and WebP")
				}
				if http.DetectContentType(raw) != media {
					return nil, fmt.Errorf("Image bytes do not match the declared media type")
				}
				if media != "image/webp" {
					info, _, err := image.DecodeConfig(bytes.NewReader(raw))
					if err != nil || info.Width <= 0 || info.Height <= 0 || info.Width > 8192 || info.Height > 8192 || int64(info.Width)*int64(info.Height) > 64000000 {
						return nil, fmt.Errorf("Invalid or oversized image dimensions")
					}
				}
				// WebP decoding, complete image validation and normalization are owned
				// by DSH's durable attachment admission, before it queues the prompt.
				images++
				if images > 8 {
					return nil, fmt.Errorf("At most 8 images are allowed in a message")
				}
				if vision {
					blocks = append(blocks, map[string]any{"type": "image", "mimeType": media, "data": base64.StdEncoding.EncodeToString(raw)})
				} else if binary {
					name := filepath.Base(part.Filename)
					if name == "" || name == "." || name == "/" {
						name = "attachment." + strings.TrimPrefix(media, "image/")
					}
					blocks = append(blocks, map[string]any{"type": "file", "mimeType": media, "name": name, "data": base64.StdEncoding.EncodeToString(raw)})
				} else {
					return nil, fmt.Errorf("The selected model has no image input and file admission is disabled")
				}
				meaningful = true
			} else if strings.HasPrefix(media, "text/") || media == "application/json" || media == "application/xml" || media == "application/yaml" || media == "application/x-yaml" {
				if len(raw) > 256<<10 || !utf8.Valid(raw) {
					return nil, fmt.Errorf("Text attachments must be UTF-8 and at most 256 KiB")
				}
				filename := filepath.Base(part.Filename)
				name, _ := json.Marshal(filename)
				blocks = append(blocks, map[string]any{"type": "text", "text": "[Attached file " + string(name) + "]\n" + string(raw)})
				meaningful = true
			} else if binary {
				if len(raw) == 0 {
					return nil, fmt.Errorf("File attachment must contain bytes")
				}
				name := filepath.Base(part.Filename)
				if name == "" || name == "." || name == "/" {
					name = "attachment"
				}
				blocks = append(blocks, map[string]any{"type": "file", "data": base64.StdEncoding.EncodeToString(raw), "name": name, "mimeType": media})
				meaningful = true
			} else {
				return nil, fmt.Errorf("Unsupported attachment media type: %s", media)
			}
		case a2atype.Data:
			data, err := json.Marshal(value.Value)
			if err != nil {
				return nil, fmt.Errorf("Invalid JSON content")
			}
			total += len(data)
			blocks = append(blocks, map[string]any{"type": "text", "text": string(data)})
			meaningful = true
		case a2atype.URL:
			target, err := url.Parse(string(value))
			if err != nil || target.User != nil {
				return nil, fmt.Errorf("Invalid attachment URL")
			}
			if target.Scheme == "data" {
				header, payload, ok := strings.Cut(strings.TrimPrefix(string(value), "data:"), ",")
				if !ok || !strings.HasSuffix(header, ";base64") || len(payload) > 6<<20 {
					return nil, fmt.Errorf("Invalid inline attachment URL")
				}
				data, err := base64.StdEncoding.Strict().DecodeString(payload)
				if err != nil {
					return nil, fmt.Errorf("Invalid inline attachment encoding")
				}
				nested := a2atype.NewRawPart(data)
				nested.MediaType = strings.TrimSuffix(header, ";base64")
				nested.Filename = part.Filename
				converted, err := inputBlocks(a2atype.ContentParts{nested}, vision, binary)
				if err != nil {
					return nil, err
				}
				blocks = append(blocks, converted...)
				total += len(data)
				if strings.HasPrefix(nested.MediaType, "image/") {
					images++
				}
				meaningful = true
			} else {
				if (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" {
					return nil, fmt.Errorf("Attachment links must be HTTP(S)")
				}
				if strings.HasPrefix(media, "image/") {
					return nil, fmt.Errorf("Image URLs must be sent as inline image bytes")
				}
				name := part.Filename
				if name == "" {
					name = "Attached resource"
				}
				blocks = append(blocks, map[string]any{"type": "resource_link", "name": name, "uri": target.String()})
				total += len(target.String())
				meaningful = true
			}
		default:
			return nil, fmt.Errorf("Unsupported message content")
		}
		if total > maxAttachmentBytes || images > 8 {
			return nil, fmt.Errorf("Message attachments exceed the 8 MiB or 8-image limit")
		}
	}
	if !meaningful {
		return nil, fmt.Errorf("The message is empty")
	}
	return blocks, nil
}
