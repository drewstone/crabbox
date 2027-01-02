package tangle

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	core "github.com/openclaw/crabbox/internal/cli"
)

func TestTangleProviderSpec(t *testing.T) {
	spec := Provider{}.Spec()
	if spec.Name != "tangle" || spec.Kind != core.ProviderKindDelegatedRun {
		t.Fatalf("spec=%#v", spec)
	}
	for _, feature := range []core.Feature{core.FeatureArchiveSync, core.FeatureRunSession} {
		if !spec.Features.Has(feature) {
			t.Fatalf("missing feature %s in %#v", feature, spec.Features)
		}
	}
	if spec.Features.Has(core.FeatureSSH) {
		t.Fatal("SSH is not advertised until the WebSocket proxy path is implemented")
	}
}

func TestTangleAPIKeyFlagIsNotRegistered(t *testing.T) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	RegisterTangleProviderFlags(fs, core.Config{})
	for _, name := range []string{"tangle-api-key", "tangle-api-token", "tangle-key"} {
		if fs.Lookup(name) != nil {
			t.Fatalf("API key surfaced as --%s", name)
		}
	}
	for _, name := range []string{"tangle-api-url", "tangle-workdir", "tangle-runtime", "tangle-cpu-cores", "tangle-memory-mb", "tangle-disk-gb"} {
		if fs.Lookup(name) == nil {
			t.Fatalf("missing --%s", name)
		}
	}
}

func TestTangleWorkspacePath(t *testing.T) {
	got, err := tangleWorkspacePath(core.Config{Tangle: core.TangleConfig{Workdir: "repo"}})
	if err != nil || got != "/home/agent/repo" {
		t.Fatalf("path=%q err=%v", got, err)
	}
	if _, err := tangleWorkspacePath(core.Config{Tangle: core.TangleConfig{Workdir: "../etc"}}); err == nil {
		t.Fatal("expected escape rejection")
	}
	if _, err := tangleWorkspacePath(core.Config{Tangle: core.TangleConfig{Workdir: "/tmp/work"}}); err == nil {
		t.Fatal("expected absolute path rejection")
	}
}

func TestTangleCreateSendsDocumentedFields(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("auth=%q", r.Header.Get("Authorization"))
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes":
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
				t.Fatal(err)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "sbx_1", "name": got["name"], "status": "running"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes/sbx_1":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "sbx_1", "name": "crabbox", "status": "running"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := testTangleClient(server)
	sandbox, err := client.CreateSandbox(t.Context(), tangleCreateRequest{
		Name: "crabbox-repo-abc", Runtime: "firecracker", CPUCores: 2, MemoryMB: 4096, DiskGB: 20,
		Metadata: map[string]string{"crabbox": "true", "provider": "tangle"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sandbox.ID != "sbx_1" {
		t.Fatalf("id=%q", sandbox.ID)
	}
	if got["agent"] != false {
		t.Fatalf("agent=%v, want false so Crabbox does not provision model credentials", got["agent"])
	}
	if got["runtime"] != "firecracker" {
		t.Fatalf("runtime=%v", got["runtime"])
	}
	resources, _ := got["resources"].(map[string]any)
	if resources["cpuCores"] != 2.0 || resources["memoryMB"] != 4096.0 || resources["diskGB"] != 20.0 {
		t.Fatalf("resources=%v", resources)
	}
}

func TestTangleExecStreamsLogsAndReadsExitCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/runtime/process/spawn"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["executable"] != "bash" || body["blocking"] != false {
				t.Errorf("spawn body=%v", body)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"pid": 42, "logsUrl": "/process/42/logs"}})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/runtime/process/42/logs"):
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: stdout\ndata: {\"data\":\"hello\\n\",\"timestamp\":1}\n\n")
			_, _ = io.WriteString(w, "event: stderr\ndata: {\"data\":\"warn\\n\",\"timestamp\":2}\n\n")
			_, _ = io.WriteString(w, "event: exit\ndata: {\"exitCode\":7}\n\n")
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/runtime/process/42"):
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"pid": 42, "running": false, "exitCode": 7}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	var stdout, stderr bytes.Buffer
	code, err := testTangleClient(server).Exec(t.Context(), "sbx_1", "echo hello", "/home/agent/crabbox", map[string]string{"CI": "true"}, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if code != 7 || stdout.String() != "hello\n" || stderr.String() != "warn\n" {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestTangleUploadUsesChunkedSession(t *testing.T) {
	var parts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/runtime/fs/upload-session"):
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"uploadId": "up_1", "partSize": 4}})
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/parts/"):
			parts++
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/commit"):
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"ok": true}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	if err := testTangleClient(server).UploadFile(t.Context(), "sbx_1", "/tmp/archive.tgz", strings.NewReader("abcdef")); err != nil {
		t.Fatal(err)
	}
	if parts != 2 {
		t.Fatalf("parts=%d want 2", parts)
	}
}

func TestTangleDeleteTreatsNotFoundAsSuccess(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer server.Close()
	if err := testTangleClient(server).DeleteSandbox(t.Context(), "missing"); err != nil {
		t.Fatal(err)
	}
}

func TestTangleRunNoSyncCreatesExecutesAndDeletes(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var created, deleted bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes":
			created = true
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "sbx_run", "name": "crabbox-repo-aaaaaa", "status": "running",
				"metadata": map[string]any{"crabbox": "true", "provider": "tangle"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes/sbx_run":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "sbx_run", "name": "crabbox-repo-aaaaaa", "status": "running",
				"metadata": map[string]any{"crabbox": "true", "provider": "tangle"},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/runtime/process/spawn"):
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"pid": 9}})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/logs"):
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: stdout\ndata: {\"data\":\"ok\\n\",\"timestamp\":1}\n\nevent: exit\ndata: {\"exitCode\":0}\n\n")
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/runtime/process/9"):
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"pid": 9, "running": false, "exitCode": 0}})
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/sandboxes/sbx_run":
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
		Repo: core.Repo{Root: t.TempDir(), Name: "repo"}, NoSync: true, Command: []string{"true"},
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
	if !strings.Contains(stdout.String(), "ok") {
		t.Fatalf("stdout=%q", stdout.String())
	}
}

func TestTangleRejectsMissingAPIKey(t *testing.T) {
	_, err := newTangleClient(core.Config{Tangle: core.TangleConfig{APIURL: "https://sandbox.tangle.tools"}}, core.Runtime{})
	if err == nil || !strings.Contains(err.Error(), "TANGLE_API_KEY") {
		t.Fatalf("err=%v", err)
	}
}

func TestTangleRejectsInvalidRuntime(t *testing.T) {
	backend := &tangleBackend{cfg: core.Config{Tangle: core.TangleConfig{Runtime: "qemu", Workdir: "crabbox"}}}
	if err := backend.validateCreateConfig(); err == nil || !strings.Contains(err.Error(), "docker or firecracker") {
		t.Fatalf("err=%v", err)
	}
}

func TestTangleListFiltersOwnedSandboxes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		complete := true
		_ = json.NewEncoder(w).Encode(map[string]any{
			"listingComplete": complete,
			"sandboxes": []map[string]any{
				{"id": "owned", "name": "crabbox-repo-abc", "status": "running", "metadata": map[string]any{"crabbox": "true", "provider": "tangle"}},
				{"id": "other", "name": "personal", "status": "running"},
			},
		})
	}))
	defer server.Close()
	old := newTangleClient
	newTangleClient = func(core.Config, core.Runtime) (tangleAPI, error) {
		return testTangleClient(server), nil
	}
	t.Cleanup(func() { newTangleClient = old })
	backend := &tangleBackend{cfg: core.Config{}, rt: core.Runtime{}}
	views, err := backend.List(context.Background(), core.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(views) != 1 || views[0].CloudID != "owned" {
		t.Fatalf("views=%#v", views)
	}
}

func testTangleClient(server *httptest.Server) *tangleHTTPClient {
	return &tangleHTTPClient{
		apiKey:         "test-key",
		apiURL:         server.URL,
		httpClient:     server.Client(),
		dataHTTPClient: server.Client(),
	}
}
