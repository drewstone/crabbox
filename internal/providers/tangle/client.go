package tangle

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/providers/shared"
)

const (
	tangleControlTimeout     = 60 * time.Second
	tangleListPageSize       = 100
	tangleUploadPartMaxBytes = 1 << 20
	tangleReadyPollInterval  = 500 * time.Millisecond
	tangleReadyTimeout       = 2 * time.Minute
)

type tangleAPI interface {
	CreateSandbox(ctx context.Context, req tangleCreateRequest) (tangleSandbox, error)
	GetSandbox(ctx context.Context, id string) (tangleSandbox, error)
	ListSandboxes(ctx context.Context) ([]tangleSandbox, error)
	DeleteSandbox(ctx context.Context, id string) error
	ResumeSandbox(ctx context.Context, id string) error
	UploadFile(ctx context.Context, sandboxID, remotePath string, body io.Reader) error
	Exec(ctx context.Context, sandboxID, command, cwd string, env map[string]string, stdout, stderr io.Writer) (int, error)
}

type tangleSandbox struct {
	ID       string         `json:"id"`
	Name     string         `json:"name"`
	Status   string         `json:"status"`
	Runtime  string         `json:"runtime"`
	Metadata map[string]any `json:"metadata"`
	Error    string         `json:"error"`
}

type tangleCreateRequest struct {
	Name               string
	Runtime            string
	CPUCores           float64
	MemoryMB           int
	DiskGB             int
	IdleTimeoutSeconds float64
	MaxLifetimeSeconds float64
	Metadata           map[string]string
}

type tangleHTTPClient struct {
	apiKey         string
	apiURL         string
	httpClient     *http.Client
	dataHTTPClient *http.Client
}

type tangleRuntimeEnvelope struct {
	Success bool            `json:"success"`
	Data    json.RawMessage `json:"data"`
	Error   json.RawMessage `json:"error"`
}

type tangleSpawnData struct {
	PID      int    `json:"pid"`
	LogsURL  string `json:"logsUrl"`
	ExitCode *int   `json:"exitCode"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
}

type tangleProcessStatus struct {
	PID      int  `json:"pid"`
	Running  bool `json:"running"`
	ExitCode *int `json:"exitCode"`
}

type tangleUploadSession struct {
	UploadID string `json:"uploadId"`
	PartSize int    `json:"partSize"`
}

type tangleListResponse struct {
	Sandboxes       []tangleSandbox `json:"sandboxes"`
	ListingComplete *bool           `json:"listingComplete"`
}

var newTangleClient = func(cfg core.Config, rt core.Runtime) (tangleAPI, error) {
	apiKey := strings.TrimSpace(cfg.Tangle.APIKey)
	if apiKey == "" {
		return nil, core.Exit(2, "provider=tangle requires TANGLE_API_KEY")
	}
	apiURL, err := validateTangleAPIURL(core.Blank(cfg.Tangle.APIURL, core.TangleConfigDefaultAPIURL))
	if err != nil {
		return nil, err
	}
	httpClient, dataHTTPClient := shared.ControlAndDataHTTPClients(rt.HTTP, tangleControlTimeout)
	trusted, _ := url.Parse(apiURL)
	return &tangleHTTPClient{
		apiKey:         apiKey,
		apiURL:         apiURL,
		httpClient:     shared.SecureHTTPClient(httpClient, trusted, tangleRedirectError),
		dataHTTPClient: shared.SecureHTTPClient(dataHTTPClient, trusted, tangleRedirectError),
	}, nil
}

func validateTangleAPIURL(raw string) (string, error) {
	return shared.NormalizeHTTPSURL(raw, shared.EndpointURLErrors{
		Invalid:    core.Exit(2, "provider=tangle API URL must be an absolute HTTPS URL"),
		Components: core.Exit(2, "provider=tangle API URL must not contain userinfo, query parameters, or a fragment"),
		Insecure:   core.Exit(2, "provider=tangle API URL must use HTTPS except for loopback development endpoints"),
	})
}

func tangleRedirectError(destination *url.URL) error {
	return fmt.Errorf("tangle refused cross-origin redirect to %s", destination.Redacted())
}

func (c *tangleHTTPClient) do(ctx context.Context, method, urlPath string, body io.Reader, contentType string) (*http.Response, error) {
	return c.doWithClient(ctx, c.httpClient, method, urlPath, body, contentType)
}

func (c *tangleHTTPClient) doData(ctx context.Context, method, urlPath string, body io.Reader, contentType string) (*http.Response, error) {
	httpClient := c.dataHTTPClient
	if httpClient == nil {
		httpClient = c.httpClient
	}
	return c.doWithClient(ctx, httpClient, method, urlPath, body, contentType)
}

func (c *tangleHTTPClient) doWithClient(ctx context.Context, httpClient *http.Client, method, urlPath string, body io.Reader, contentType string) (*http.Response, error) {
	u, err := url.Parse(c.apiURL + urlPath)
	if err != nil {
		return nil, core.HTTPRequestError("tangle", err)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, core.HTTPRequestError("tangle", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Accept", "application/json")
	if body != nil && contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := httpClient.Do(req)
	return resp, core.HTTPRequestError("tangle", err)
}

func (c *tangleHTTPClient) CreateSandbox(ctx context.Context, req tangleCreateRequest) (tangleSandbox, error) {
	payload := map[string]any{
		"name":  req.Name,
		"agent": false,
	}
	if req.Runtime != "" {
		payload["runtime"] = req.Runtime
	}
	resources := map[string]any{}
	if req.CPUCores > 0 {
		resources["cpuCores"] = req.CPUCores
	}
	if req.MemoryMB > 0 {
		resources["memoryMB"] = req.MemoryMB
	}
	if req.DiskGB > 0 {
		resources["diskGB"] = req.DiskGB
	}
	if len(resources) > 0 {
		payload["resources"] = resources
	}
	if req.IdleTimeoutSeconds > 0 {
		payload["idleTimeoutSeconds"] = req.IdleTimeoutSeconds
	}
	if req.MaxLifetimeSeconds > 0 {
		payload["maxLifetimeSeconds"] = req.MaxLifetimeSeconds
	}
	if len(req.Metadata) > 0 {
		payload["metadata"] = req.Metadata
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return tangleSandbox{}, err
	}
	resp, err := c.do(ctx, http.MethodPost, "/v1/sandboxes", bytes.NewReader(body), "application/json")
	if err != nil {
		return tangleSandbox{}, tangleError("create sandbox", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return tangleSandbox{}, c.responseError("create sandbox", resp)
	}
	var sandbox tangleSandbox
	if err := json.NewDecoder(resp.Body).Decode(&sandbox); err != nil {
		return tangleSandbox{}, tangleError("create sandbox", err)
	}
	if sandbox.ID == "" {
		return tangleSandbox{}, tangleError("create sandbox", fmt.Errorf("response missing id"))
	}
	return sandbox, nil
}

func (c *tangleHTTPClient) GetSandbox(ctx context.Context, id string) (tangleSandbox, error) {
	resp, err := c.do(ctx, http.MethodGet, "/v1/sandboxes/"+url.PathEscape(id), nil, "")
	if err != nil {
		return tangleSandbox{}, tangleError("get sandbox", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return tangleSandbox{}, c.responseError("get sandbox", resp)
	}
	var sandbox tangleSandbox
	if err := json.NewDecoder(resp.Body).Decode(&sandbox); err != nil {
		return tangleSandbox{}, tangleError("get sandbox", err)
	}
	return sandbox, nil
}

func (c *tangleHTTPClient) ListSandboxes(ctx context.Context) ([]tangleSandbox, error) {
	var sandboxes []tangleSandbox
	for offset := 0; ; offset += tangleListPageSize {
		urlPath := fmt.Sprintf("/v1/sandboxes?limit=%d&offset=%d", tangleListPageSize, offset)
		resp, err := c.do(ctx, http.MethodGet, urlPath, nil, "")
		if err != nil {
			return nil, tangleError("list sandboxes", err)
		}
		if resp.StatusCode >= 400 {
			responseErr := c.responseError("list sandboxes", resp)
			_ = resp.Body.Close()
			return nil, responseErr
		}
		var parsed tangleListResponse
		decodeErr := json.NewDecoder(resp.Body).Decode(&parsed)
		closeErr := resp.Body.Close()
		if decodeErr != nil {
			return nil, tangleError("list sandboxes", decodeErr)
		}
		if closeErr != nil {
			return nil, tangleError("list sandboxes", closeErr)
		}
		sandboxes = append(sandboxes, parsed.Sandboxes...)
		if parsed.ListingComplete != nil && *parsed.ListingComplete {
			return sandboxes, nil
		}
		if len(parsed.Sandboxes) < tangleListPageSize {
			if parsed.ListingComplete != nil && !*parsed.ListingComplete {
				return nil, tangleError("list sandboxes", fmt.Errorf("listingComplete=false"))
			}
			return sandboxes, nil
		}
	}
}

func (c *tangleHTTPClient) DeleteSandbox(ctx context.Context, id string) error {
	resp, err := c.do(ctx, http.MethodDelete, "/v1/sandboxes/"+url.PathEscape(id), nil, "")
	if err != nil {
		return tangleError("delete sandbox", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode == http.StatusAccepted {
		return tangleError("delete sandbox", fmt.Errorf("delete accepted asynchronously; retry stop"))
	}
	if resp.StatusCode >= 400 {
		return c.responseError("delete sandbox", resp)
	}
	return nil
}

func (c *tangleHTTPClient) ResumeSandbox(ctx context.Context, id string) error {
	resp, err := c.do(ctx, http.MethodPost, "/v1/sandboxes/"+url.PathEscape(id)+"/resume", bytes.NewReader([]byte("{}")), "application/json")
	if err != nil {
		return tangleError("resume sandbox", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return c.responseError("resume sandbox", resp)
	}
	return nil
}

func (c *tangleHTTPClient) UploadFile(ctx context.Context, sandboxID, remotePath string, body io.Reader) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return tangleError("upload file", err)
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	initBody, err := json.Marshal(map[string]any{
		"path":       remotePath,
		"totalBytes": len(data),
		"sha256":     digest,
	})
	if err != nil {
		return err
	}
	resp, err := c.doData(ctx, http.MethodPost, runtimePath(sandboxID, "/fs/upload-session"), bytes.NewReader(initBody), "application/json")
	if err != nil {
		return tangleError("upload file", err)
	}
	session, err := decodeRuntimeData[tangleUploadSession](c, "upload file", resp)
	if err != nil {
		return err
	}
	if session.UploadID == "" {
		return tangleError("upload file", fmt.Errorf("upload session returned no uploadId"))
	}
	partSize := session.PartSize
	if partSize <= 0 || partSize > tangleUploadPartMaxBytes {
		partSize = tangleUploadPartMaxBytes
	}
	totalParts := 0
	if len(data) > 0 {
		totalParts = (len(data) + partSize - 1) / partSize
	}
	for index := 0; index < totalParts; index++ {
		start := index * partSize
		end := start + partSize
		if end > len(data) {
			end = len(data)
		}
		partPath := runtimePath(sandboxID, "/fs/upload-session/"+url.PathEscape(session.UploadID)+"/parts/"+strconv.Itoa(index))
		partResp, err := c.doData(ctx, http.MethodPut, partPath, bytes.NewReader(data[start:end]), "application/octet-stream")
		if err != nil {
			_ = c.abortUpload(ctx, sandboxID, session.UploadID)
			return tangleError("upload file", err)
		}
		if partResp.StatusCode >= 400 {
			responseErr := c.responseError("upload file", partResp)
			_ = partResp.Body.Close()
			_ = c.abortUpload(ctx, sandboxID, session.UploadID)
			return responseErr
		}
		_ = partResp.Body.Close()
	}
	commitBody, err := json.Marshal(map[string]any{"totalParts": totalParts, "sha256": digest})
	if err != nil {
		return err
	}
	commitResp, err := c.doData(ctx, http.MethodPost, runtimePath(sandboxID, "/fs/upload-session/"+url.PathEscape(session.UploadID)+"/commit"), bytes.NewReader(commitBody), "application/json")
	if err != nil {
		_ = c.abortUpload(ctx, sandboxID, session.UploadID)
		return tangleError("upload file", err)
	}
	defer commitResp.Body.Close()
	if commitResp.StatusCode >= 400 {
		_ = c.abortUpload(ctx, sandboxID, session.UploadID)
		return c.responseError("upload file", commitResp)
	}
	return nil
}

func (c *tangleHTTPClient) abortUpload(ctx context.Context, sandboxID, uploadID string) error {
	resp, err := c.doData(ctx, http.MethodDelete, runtimePath(sandboxID, "/fs/upload-session/"+url.PathEscape(uploadID)), nil, "")
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

func (c *tangleHTTPClient) Exec(ctx context.Context, sandboxID, command, cwd string, env map[string]string, stdout, stderr io.Writer) (int, error) {
	payload := map[string]any{
		"executable": "bash",
		"args":       []string{"-c", command},
		"blocking":   false,
	}
	if cwd != "" {
		payload["cwd"] = cwd
	}
	if len(env) > 0 {
		payload["env"] = env
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return 1, err
	}
	resp, err := c.doData(ctx, http.MethodPost, runtimePath(sandboxID, "/process/spawn"), bytes.NewReader(body), "application/json")
	if err != nil {
		return 1, tangleError("exec", err)
	}
	spawned, err := decodeRuntimeData[tangleSpawnData](c, "exec", resp)
	if err != nil {
		return 1, err
	}
	if spawned.PID <= 0 {
		return 1, tangleError("exec", fmt.Errorf("spawn returned no pid"))
	}
	if err := c.streamProcessLogs(ctx, sandboxID, spawned.PID, stdout, stderr); err != nil {
		return 1, err
	}
	status, err := c.processStatus(ctx, sandboxID, spawned.PID)
	if err != nil {
		return 1, err
	}
	if status.ExitCode == nil {
		return 1, tangleError("exec", fmt.Errorf("process %d exited without an exit code", spawned.PID))
	}
	return *status.ExitCode, nil
}

func (c *tangleHTTPClient) streamProcessLogs(ctx context.Context, sandboxID string, pid int, stdout, stderr io.Writer) error {
	resp, err := c.doData(ctx, http.MethodGet, runtimePath(sandboxID, "/process/"+strconv.Itoa(pid)+"/logs"), nil, "")
	if err != nil {
		return tangleError("exec logs", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return c.responseError("exec logs", resp)
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	event := ""
	var data strings.Builder
	flush := func() error {
		if event == "" && data.Len() == 0 {
			return nil
		}
		defer func() {
			event = ""
			data.Reset()
		}()
		name := event
		if name == "" {
			name = "message"
		}
		if name == "exit" {
			return errTangleProcessExit
		}
		if name != "stdout" && name != "stderr" && name != "gap" {
			return nil
		}
		var payload struct {
			Data        string `json:"data"`
			MissedBytes int    `json:"missedBytes"`
		}
		if err := json.Unmarshal([]byte(data.String()), &payload); err != nil {
			return tangleError("exec logs", err)
		}
		switch name {
		case "stdout":
			_, err := io.WriteString(stdout, payload.Data)
			return err
		case "stderr":
			_, err := io.WriteString(stderr, payload.Data)
			return err
		default:
			return nil
		}
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := flush(); err != nil {
				if err == errTangleProcessExit {
					return nil
				}
				return err
			}
			continue
		}
		if strings.HasPrefix(line, "event:") {
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if strings.HasPrefix(line, "data:") {
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := scanner.Err(); err != nil {
		return tangleError("exec logs", err)
	}
	if err := flush(); err != nil {
		if err == errTangleProcessExit {
			return nil
		}
		return err
	}
	return tangleError("exec logs", fmt.Errorf("process log stream ended before its exit event"))
}

func (c *tangleHTTPClient) processStatus(ctx context.Context, sandboxID string, pid int) (tangleProcessStatus, error) {
	resp, err := c.do(ctx, http.MethodGet, runtimePath(sandboxID, "/process/"+strconv.Itoa(pid)), nil, "")
	if err != nil {
		return tangleProcessStatus{}, tangleError("process status", err)
	}
	return decodeRuntimeData[tangleProcessStatus](c, "process status", resp)
}

func runtimePath(sandboxID, runtime string) string {
	return "/v1/sandboxes/" + url.PathEscape(sandboxID) + "/runtime" + runtime
}

func decodeRuntimeData[T any](c *tangleHTTPClient, action string, resp *http.Response) (T, error) {
	var zero T
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return zero, c.responseError(action, resp)
	}
	var envelope tangleRuntimeEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return zero, tangleError(action, err)
	}
	if !envelope.Success && len(envelope.Data) == 0 {
		return zero, tangleError(action, fmt.Errorf("runtime response was not successful"))
	}
	var parsed T
	if len(envelope.Data) == 0 {
		return zero, tangleError(action, fmt.Errorf("runtime response missing data"))
	}
	if err := json.Unmarshal(envelope.Data, &parsed); err != nil {
		return zero, tangleError(action, err)
	}
	return parsed, nil
}

func (c *tangleHTTPClient) responseError(action string, resp *http.Response) error {
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	detail := redactTangleSecret(strings.TrimSpace(string(snippet)), c.apiKey)
	return tangleError(action, fmt.Errorf("%s: %s", resp.Status, detail))
}

func redactTangleSecret(value, apiKey string) string {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return value
	}
	return strings.NewReplacer(
		"Bearer "+apiKey, "Bearer [redacted]",
		apiKey, "[redacted]",
	).Replace(value)
}

func tangleError(action string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("tangle %s: %w", action, err)
}

var errTangleProcessExit = fmt.Errorf("tangle process exit")
