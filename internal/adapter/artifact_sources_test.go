package adapter

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// These tests use the unmodified upstream materializer, real git processes,
// and the official AWS SDK over a controlled HTTP object endpoint.
func TestArtifactSourceIntegration(t *testing.T) {
	if os.Getenv("DSH_ARTIFACT_INTEGRATION") != "true" {
		t.Skip("set DSH_ARTIFACT_INTEGRATION=true with git and loopback networking available")
	}
	for _, mode := range []string{"git", "s3-archive", "s3-prefix", "s3-denied"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("NO_PROXY", "127.0.0.1,localhost")
			data := t.TempDir()
			source := &configv1.ADKPluginSource{}
			var downloads atomic.Int64
			skillText := []byte("---\nname: source-guide\ndescription: Actual source guide\n---\nACTUAL_SOURCE_BYTES\n")
			if mode == "git" {
				repo := t.TempDir()
				os.WriteFile(filepath.Join(repo, "SKILL.md"), skillText, 0644)
				run := func(args ...string) string {
					command := exec.Command("git", args...)
					command.Dir = repo
					command.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Test Fixture", "GIT_AUTHOR_EMAIL=fixture@example.invalid", "GIT_COMMITTER_NAME=Test Fixture", "GIT_COMMITTER_EMAIL=fixture@example.invalid")
					out, err := command.CombinedOutput()
					if err != nil {
						t.Fatalf("Local git fixture: %v %s", err, out)
					}
					return strings.TrimSpace(string(out))
				}
				run("init", "--quiet")
				run("add", "SKILL.md")
				run("commit", "--quiet", "-m", "Fixture immutable source")
				commit := run("rev-parse", "HEAD")
				source.Source = &configv1.ADKPluginSource_Git{Git: &configv1.ADKPluginGitSource{Url: "file://" + repo, Commit: commit}}
			} else {
				t.Setenv("AWS_ACCESS_KEY_ID", "CONTROLLED_TEST_ACCESS")
				t.Setenv("AWS_SECRET_ACCESS_KEY", "controlled-test-secret-not-a-user-key")
				t.Setenv("AWS_SESSION_TOKEN", "")
				t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
				var archive bytes.Buffer
				writer := zip.NewWriter(&archive)
				entry, _ := writer.Create("SKILL.md")
				entry.Write(skillText)
				writer.Close()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					downloads.Add(1)
					if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=CONTROLLED_TEST_ACCESS/") || !strings.Contains(r.Header.Get("Authorization"), "/test-region/s3/aws4_request") {
						t.Error("Official SDK did not sign its real request with the configured region")
					}
					if mode == "s3-denied" {
						w.WriteHeader(403)
						fmt.Fprint(w, "<Error><Code>AccessDenied</Code><Message>Fixture denied</Message></Error>")
						return
					}
					if r.Method != "GET" {
						t.Error("Unexpected object request method")
					}
					switch r.URL.Path {
					case "/fixture-bucket/guide.zip":
						if r.URL.Query().Get("versionId") != "fixture-version" {
							t.Error("Object version identity lost")
						}
						w.Header().Set("Content-Type", "application/zip")
						w.Write(archive.Bytes())
					case "/fixture-bucket":
						if r.URL.Query().Get("list-type") != "2" || r.URL.Query().Get("prefix") != "guide" {
							t.Error("Incorrect prefix listing")
						}
						w.Header().Set("Content-Type", "application/xml")
						fmt.Fprint(w, "<ListBucketResult xmlns=\"http://s3.amazonaws.com/doc/2006-03-01/\"><Name>fixture-bucket</Name><IsTruncated>false</IsTruncated><Contents><Key>guide/SKILL.md</Key></Contents></ListBucketResult>")
					case "/fixture-bucket/guide/SKILL.md":
						w.Write(skillText)
					default:
						t.Errorf("Unexpected object path %s", r.URL.Path)
						http.NotFound(w, r)
					}
				}))
				defer server.Close()
				s3 := &configv1.ADKPluginS3Source{Endpoint: server.URL, Bucket: "fixture-bucket", Key: "guide.zip", VersionId: "fixture-version", Region: "test-region"}
				if mode == "s3-prefix" {
					s3.Key = "guide"
					s3.VersionId = ""
				}
				source.Source = &configv1.ADKPluginSource_S3{S3: s3}
			}
			compiled := &configv1.ADKConfig{Agent: &configv1.ADKAgentConfig{Model: pluginModel("source", "http://localhost/v1"), AgentPlugins: &configv1.ADKAgentPlugins{Skills: []*configv1.ADKSkill{{Name: "source-guide", Source: source}}}}}
			getenv := func(key string) string {
				if key == "DSH_DATA_DIR" {
					return data
				}
				return ""
			}
			cfg, err := ConfigureRuntime(context.Background(), compiled, getenv)
			if mode == "s3-denied" {
				if err == nil {
					t.Fatal("Denied object enabled the plugin")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			actual, err := os.ReadFile(filepath.Join(cfg.SkillsDirectory, "source-guide", "SKILL.md"))
			if err != nil || !bytes.Equal(actual, skillText) {
				t.Fatalf("SDK materialization changed bytes: %v", err)
			}
			before := downloads.Load()
			again, err := ConfigureRuntime(context.Background(), compiled, getenv)
			if err != nil || again.SkillsDirectory != cfg.SkillsDirectory || downloads.Load() != before {
				t.Fatalf("Cold cache changed identity or fetched again: %v", err)
			}
		})
	}
}
