package tangle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	core "github.com/openclaw/crabbox/internal/cli"
)

func TestTangleLifecycleSyncRunAndDelete(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("tar not available")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	if err := os.WriteFile(root+"/hello.txt", []byte("from-checkout\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "init")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}

	var mu sync.Mutex
	var uploaded []byte
	var commands []string
	created, deleted := false, false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes":
			created = true
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "sbx_sync", "name": "crabbox-repo-bbbbbb", "status": "running",
				"metadata": map[string]any{"crabbox": "true", "provider": "tangle"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes/sbx_sync":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "sbx_sync", "name": "crabbox-repo-bbbbbb", "status": "running",
				"metadata": map[string]any{"crabbox": "true", "provider": "tangle"},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/runtime/fs/upload-session"):
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"uploadId": "up_sync", "partSize": 1048576}})
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/parts/"):
			body, _ := io.ReadAll(r.Body)
			uploaded = append(uploaded, body...)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/commit"):
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"ok": true}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/runtime/process/spawn"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			args, _ := body["args"].([]any)
			if len(args) >= 2 {
				if command, ok := args[1].(string); ok {
					commands = append(commands, command)
				}
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"pid": 11}})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/logs"):
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: stdout\ndata: {\"data\":\"synced-ok\\n\",\"timestamp\":1}\n\nevent: exit\ndata: {\"exitCode\":0}\n\n")
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/runtime/process/11"):
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"pid": 11, "running": false, "exitCode": 0}})
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/sandboxes/sbx_sync":
			deleted = true
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"outcome":"deleted"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	old := newTangleClient
	newTangleClient = func(core.Config, core.Runtime) (tangleAPI, error) {
		return testTangleClient(server), nil
	}
	t.Cleanup(func() { newTangleClient = old })

	var stdout bytes.Buffer
	backend := &tangleBackend{
		spec: Provider{}.Spec(),
		cfg:  core.Config{Tangle: core.TangleConfig{Workdir: "crabbox"}},
		rt:   core.Runtime{Stdout: &stdout, Stderr: io.Discard},
	}
	result, err := backend.Run(t.Context(), core.RunRequest{
		Repo: core.Repo{Root: root, Name: "repo"}, Command: []string{"cat", "hello.txt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !created || !deleted {
		t.Fatalf("created=%t deleted=%t", created, deleted)
	}
	if result.ExitCode != 0 {
		t.Fatalf("exit=%d", result.ExitCode)
	}
	if !archiveContains(t, uploaded, "hello.txt", "from-checkout\n") {
		t.Fatalf("uploaded archive missing checkout file, bytes=%d", len(uploaded))
	}
	joined := strings.Join(commands, "\n")
	if !strings.Contains(joined, "tar -xzf") || !strings.Contains(joined, "/home/agent/crabbox") {
		t.Fatalf("sync commands=%v", commands)
	}
	if !strings.Contains(joined, "'cat' 'hello.txt'") && !strings.Contains(joined, "cat hello.txt") {
		t.Fatalf("user command missing: %v", commands)
	}
}

func archiveContains(t *testing.T, data []byte, name, content string) bool {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("gzip: %v", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return false
		}
		if err != nil {
			t.Fatalf("tar: %v", err)
		}
		if hdr.Name != name && !strings.HasSuffix(hdr.Name, "/"+name) {
			continue
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return string(body) == content
	}
}
