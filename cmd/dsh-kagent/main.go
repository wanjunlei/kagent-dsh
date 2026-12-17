// dsh-kagent connects the official kagent A2A runtime to DSH ACP.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/kagent-dev/kagent/go/adk/pkg/app"
	"github.com/kagent-dev/kagent/go/adk/pkg/config"
	apia2a "github.com/kagent-dev/kagent/go/api/a2a"
	runtimea2a "github.com/kagent-dev/kagent/go/harness/runtime/a2a"
	"github.com/kagent-dev/kagent/go/harness/runtime/continuation"
	"github.com/kagent-dev/kagent/go/pkg/tracing"

	"example.com/dsh-kagent/internal/adapter"
)

func main() {
	credential := flag.Bool("credential", false, "acquire one private provider token and exit")
	embedding := flag.String("embedding-config", "", "execute one private embedding request and exit")
	remote := flag.String("remote-agent-config", "", "execute one private A2A request and exit")
	check := flag.Bool("check", false, "validate adapter configuration and pinned DSH version")
	standalone := flag.String("config-dir", "", "read local config files instead of a kagent bootstrap descriptor (development only)")
	flag.Parse()
	if *credential {
		if err := adapter.RunCredentialHelper(os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if *remote != "" {
		if err := adapter.RunRemoteHelper(*remote, os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if *embedding != "" {
		if err := adapter.RunEmbeddingHelper(*embedding, os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if err := run(*check, *standalone); err != nil {
		slog.Error("dsh adapter stopped", "error", err)
		os.Exit(1)
	}
}

func run(check bool, directory string) error {
	if directory == "" {
		directory = "/config"
		if err := config.MaterializeFromBootstrap(context.Background(), directory); err != nil {
			return err
		}
	}
	compiled, err := config.LoadAgentConfig(filepath.Join(directory, "config.json"))
	if err != nil {
		return err
	}
	prepareCtx, prepareCancel := context.WithTimeout(context.Background(), 3*time.Minute)
	cfg, err := adapter.ConfigureRuntime(prepareCtx, compiled, os.Getenv)
	prepareCancel()
	if err != nil {
		return err
	}
	runner, err := adapter.New(cfg, os.Environ())
	if err != nil {
		return err
	}
	if err = runner.Validate(context.Background()); err != nil {
		return err
	}
	if check {
		fmt.Println("dsh 0.2.1-rc.5 adapter configuration valid")
		return nil
	}
	card, err := config.LoadAgentCard(filepath.Join(directory, "agent-card.json"))
	if err != nil {
		return err
	}
	card.Capabilities.Streaming = true
	card.Capabilities.Extensions = append(card.Capabilities.Extensions, apia2a.HITLExtension())
	card.DefaultInputModes = []string{"text", "text/plain", "text/markdown", "application/json", "text/csv"}
	if cfg.FileTools != nil {
		card.DefaultOutputModes = append(card.DefaultOutputModes, "image/png", "image/jpeg", "image/gif", "image/webp")
	}
	if cfg.FileInput {
		card.DefaultInputModes = append(card.DefaultInputModes, "application/pdf", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", "application/vnd.openxmlformats-officedocument.presentationml.presentation", "audio/wav", "audio/mpeg", "audio/ogg", "video/mp4", "video/webm", "application/octet-stream")
		card.DefaultInputModes = append(card.DefaultInputModes, "application/msword", "application/vnd.ms-excel", "application/vnd.ms-powerpoint")
		if !cfg.ImageInput && cfg.FileTools != nil {
			card.DefaultInputModes = append(card.DefaultInputModes, "image/png", "image/jpeg", "image/gif", "image/webp")
		}
	}
	if cfg.ImageInput {
		card.DefaultInputModes = append(card.DefaultInputModes, "image/png", "image/jpeg", "image/gif", "image/webp")
	}
	state, err := continuation.New(filepath.Join(cfg.DataDir, "adapter"), "dsh", func(id string) error { _, err := uuid.Parse(id); return err })
	if err != nil {
		return err
	}
	executor, err := runtimea2a.New(runner, state, tracing.RuntimeTelemetry{})
	if err != nil {
		return err
	}
	runtime := config.ProcessConfig(compiled)
	if runtime.ControlPlaneUrl == "" {
		return fmt.Errorf("runtime.control_plane_url is required")
	}
	application, err := app.New(app.AppConfig{AgentCard: *card, Port: "80", AppName: runtime.Name, ControlPlaneURL: runtime.ControlPlaneUrl, MaxContentLength: runtime.MaxContentLength}, adapter.NewInputExecutor(executor, cfg.ImageInput, cfg.FileInput))
	if err != nil {
		return err
	}
	return application.Run()
}
