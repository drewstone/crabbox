package tangle

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/providers/shared"
)

const (
	tangleProvider      = "tangle"
	tangleLeasePrefix   = "tgl_"
	tangleNamePrefix    = "crabbox-"
	tangleWorkspaceRoot = "/home/agent"
)

var tangleCleanupTimeout = 30 * time.Second

func RegisterTangleProviderFlags(fs *flag.FlagSet, defaults core.Config) any {
	return core.RegisterTangleConfigFlags(fs, defaults.Tangle)
}

func ApplyTangleProviderFlags(cfg *core.Config, fs *flag.FlagSet, values any) error {
	_, err := core.ApplyProviderConfigFlags[core.TangleConfigFlagValues](cfg, fs, values, &cfg.Tangle, tangleProvider)
	return err
}

func NewTangleBackend(spec core.ProviderSpec, cfg core.Config, rt core.Runtime) core.Backend {
	cfg.Provider = tangleProvider
	return &tangleBackend{spec: spec, cfg: cfg, rt: rt}
}

type tangleBackend struct {
	spec core.ProviderSpec
	cfg  core.Config
	rt   core.Runtime
}

func (b *tangleBackend) Spec() core.ProviderSpec { return b.spec }

func (b *tangleBackend) Warmup(ctx context.Context, req core.WarmupRequest) error {
	if req.ActionsRunner {
		return core.Exit(2, "--actions-runner is not supported for provider=%s", tangleProvider)
	}
	if err := b.validateCreateConfig(); err != nil {
		return err
	}
	started := b.now()
	client, err := newTangleClient(b.cfg, b.rt)
	if err != nil {
		return err
	}
	leaseID, sandboxID, slug, err := b.createSandbox(ctx, client, req.Repo, req.Reclaim, req.RequestedSlug)
	if err != nil {
		return err
	}
	fmt.Fprintf(b.rt.Stdout, "leased %s slug=%s provider=tangle sandbox=%s\n", leaseID, slug, sandboxID)
	if !req.Keep {
		fmt.Fprintf(b.rt.Stderr, "warning: tangle warmup keeps the sandbox until explicit stop\n")
	}
	total := b.now().Sub(started)
	return shared.CompleteWarmup(b.rt, req.TimingJSON, shared.WarmupCompletion{
		Provider: tangleProvider,
		LeaseID:  leaseID,
		Slug:     slug,
		Total:    total,
	})
}

func (b *tangleBackend) Run(ctx context.Context, req core.RunRequest) (core.RunResult, error) {
	workspace, workspaceErr := tangleWorkspacePath(b.cfg)
	var client tangleAPI
	var leaseID, sandboxID, slug string
	session := func() shared.DelegatedSandbox {
		return shared.DelegatedSandbox{LeaseID: leaseID, Slug: slug, CleanupCommand: tangleCleanupCommand(leaseID)}
	}
	return shared.RunDelegatedSandbox(ctx, req, shared.DelegatedSandboxLifecycle{
		Provider: tangleProvider, Runtime: b.rt, Workdir: workspace,
		IdleTimeout: b.cfg.IdleTimeout, TTL: b.cfg.TTL, CleanupTimeout: tangleCleanupTimeout,
		Preflight: func(context.Context) error {
			if err := core.RejectDelegatedSyncOptionsForSpec(b.spec, req); err != nil {
				return err
			}
			if workspaceErr != nil {
				return workspaceErr
			}
			if req.ID == "" {
				if err := b.validateCreateConfig(); err != nil {
					return err
				}
			}
			if !req.SyncOnly && (len(req.Command) == 0 || (len(req.Command) == 1 && strings.TrimSpace(req.Command[0]) == "")) {
				return core.Exit(2, "missing command")
			}
			var err error
			client, err = newTangleClient(b.cfg, b.rt)
			return err
		},
		Workspace: func() shared.SandboxWorkspace {
			return shared.WorkspaceOperations{
				PrepareArchiveFunc: func(ctx context.Context) (*core.PreparedArchive, error) {
					return b.prepareArchive(ctx, req)
				},
				SyncFunc: func(ctx context.Context, archive *core.PreparedArchive) ([]core.TimingPhase, time.Duration, error) {
					return b.syncWorkspace(ctx, client, sandboxID, req, archive)
				},
				EnsureFunc: func(ctx context.Context) error {
					return b.execShell(ctx, client, sandboxID, "mkdir -p "+core.ShellQuote(workspace))
				},
			}
		},
		Acquire: func(ctx context.Context) (shared.DelegatedSandbox, error) {
			var err error
			leaseID, sandboxID, slug, err = b.createSandbox(ctx, client, req.Repo, req.Reclaim, req.RequestedSlug)
			if err != nil {
				return shared.DelegatedSandbox{}, err
			}
			fmt.Fprintf(b.rt.Stderr, "leased %s slug=%s provider=tangle sandbox=%s\n", leaseID, slug, sandboxID)
			return session(), nil
		},
		Resolve: func(ctx context.Context) (shared.DelegatedSandbox, error) {
			var err error
			leaseID, sandboxID, err = b.resolveLeaseID(ctx, client, req.ID, req.Repo.Root, req.Reclaim)
			if err != nil {
				return shared.DelegatedSandbox{}, err
			}
			slug = tangleClaimSlug(leaseID)
			return session(), nil
		},
		Setup: func(ctx context.Context) error {
			return b.ensureRunning(ctx, client, sandboxID)
		},
		Command: func(context.Context) (shared.DelegatedSandboxCommand, error) {
			if req.EnvSummary {
				core.PrintEnvForwardingSummary(b.rt.Stderr, tangleProvider, "forwarded", req.Options.EnvAllow, req.Env)
			}
			return shared.DelegatedSandboxCommand{Run: func(ctx context.Context, stdout, stderr io.Writer) (int, error) {
				intent, err := core.ParseCommandIntent(req.Command, req.ShellMode, req.CommandLiteralArgs)
				if err != nil {
					return 0, err
				}
				return client.Exec(ctx, sandboxID, intent.ShellScript(), workspace, req.Env, stdout, stderr)
			}}, nil
		},
		Cleanup: func(ctx context.Context) error {
			if err := client.DeleteSandbox(ctx, sandboxID); err != nil {
				return err
			}
			core.RemoveLeaseClaim(leaseID)
			return nil
		},
	})
}

func (b *tangleBackend) List(ctx context.Context, _ core.ListRequest) ([]core.LeaseView, error) {
	client, err := newTangleClient(b.cfg, b.rt)
	if err != nil {
		return nil, err
	}
	sandboxes, err := client.ListSandboxes(ctx)
	if err != nil {
		return nil, err
	}
	servers := make([]core.Server, 0, len(sandboxes))
	for _, sandbox := range sandboxes {
		if !isCrabboxTangleSandbox(sandbox) {
			continue
		}
		servers = append(servers, tangleSandboxToServer(sandbox))
	}
	return servers, nil
}

func (b *tangleBackend) Doctor(ctx context.Context, _ core.DoctorRequest) (core.DoctorResult, error) {
	servers, err := b.List(ctx, core.ListRequest{})
	if err != nil {
		return core.DoctorResult{}, err
	}
	return core.InventoryDoctorResult(tangleProvider, len(servers)), nil
}

func (b *tangleBackend) Status(ctx context.Context, req core.StatusRequest) (core.StatusView, error) {
	client, err := newTangleClient(b.cfg, b.rt)
	if err != nil {
		return core.StatusView{}, err
	}
	leaseID, sandboxID, err := b.resolveLeaseID(ctx, client, req.ID, "", false)
	if err != nil {
		return core.StatusView{}, err
	}
	return shared.PollStatus(ctx, req, b.now, func(ctx context.Context) (core.StatusView, bool, error) {
		sandbox, err := client.GetSandbox(ctx, sandboxID)
		if err != nil {
			return core.StatusView{}, false, err
		}
		view := tangleStatusView(leaseID, sandbox)
		if req.Wait && !view.Ready && tangleStatusTerminal(sandbox.Status) {
			return core.StatusView{}, false, core.Exit(5, "tangle sandbox %s entered terminal state %q before becoming ready", sandboxID, sandbox.Status)
		}
		return view, false, nil
	}, func() error {
		return core.Exit(5, "timed out waiting for sandbox %s to become ready", sandboxID)
	})
}

func (b *tangleBackend) Stop(ctx context.Context, req core.StopRequest) error {
	client, err := newTangleClient(b.cfg, b.rt)
	if err != nil {
		return err
	}
	leaseID, sandboxID, err := b.resolveLeaseID(ctx, client, req.ID, "", false)
	if err != nil {
		return err
	}
	if err := requireTangleLeaseClaim(leaseID); err != nil {
		return err
	}
	if err := client.DeleteSandbox(ctx, sandboxID); err != nil {
		return err
	}
	core.RemoveLeaseClaim(leaseID)
	fmt.Fprintf(b.rt.Stderr, "released lease=%s sandbox=%s\n", leaseID, sandboxID)
	return nil
}

func (b *tangleBackend) createSandbox(ctx context.Context, client tangleAPI, repo core.Repo, reclaim bool, requestedSlug string) (string, string, string, error) {
	if err := b.validateCreateConfig(); err != nil {
		return "", "", "", err
	}
	name := newTangleSandboxName(repo)
	create := tangleCreateRequest{
		Name:               name,
		Runtime:            strings.TrimSpace(b.cfg.Tangle.Runtime),
		CPUCores:           b.cfg.Tangle.CPUCores,
		MemoryMB:           b.cfg.Tangle.MemoryMB,
		DiskGB:             b.cfg.Tangle.DiskGB,
		IdleTimeoutSeconds: b.cfg.IdleTimeout.Seconds(),
		MaxLifetimeSeconds: b.cfg.TTL.Seconds(),
		Metadata: map[string]string{
			"crabbox":  "true",
			"provider": tangleProvider,
			"name":     name,
		},
	}
	sandbox, err := client.CreateSandbox(ctx, create)
	if err != nil {
		if sandbox.ID != "" {
			return "", "", "", b.rollbackCreatedSandbox(client, sandbox.ID, err)
		}
		return "", "", "", err
	}
	if err := waitForTangleSandbox(ctx, client, sandbox.ID); err != nil {
		return "", "", "", b.rollbackCreatedSandbox(client, sandbox.ID, err)
	}
	leaseID := tangleLeasePrefix + sandbox.ID
	slug, err := core.AllocateClaimLeaseSlug(leaseID, requestedSlug)
	if err != nil {
		return "", "", "", b.rollbackCreatedSandbox(client, sandbox.ID, err)
	}
	if err := claimLeaseForRepoProviderPond(leaseID, slug, tangleProvider, b.cfg.Pond, repo.Root, b.cfg.IdleTimeout, reclaim); err != nil {
		return "", "", "", b.rollbackCreatedSandbox(client, sandbox.ID, err)
	}
	return leaseID, sandbox.ID, slug, nil
}

func waitForTangleSandbox(ctx context.Context, client tangleAPI, id string) error {
	waitCtx, cancel := context.WithTimeout(ctx, tangleReadyTimeout)
	defer cancel()
	for {
		sandbox, err := client.GetSandbox(waitCtx, id)
		if err != nil {
			return err
		}
		if tangleStatusReady(sandbox.Status) {
			return nil
		}
		if tangleStatusTerminal(sandbox.Status) {
			detail := sandbox.Status
			if sandbox.Error != "" {
				detail = sandbox.Status + ": " + sandbox.Error
			}
			return fmt.Errorf("tangle sandbox %s entered state %q before becoming ready", id, detail)
		}
		timer := time.NewTimer(tangleReadyPollInterval)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return tangleError("wait for sandbox", waitCtx.Err())
		case <-timer.C:
		}
	}
}

func (b *tangleBackend) ensureRunning(ctx context.Context, client tangleAPI, id string) error {
	sandbox, err := client.GetSandbox(ctx, id)
	if err != nil {
		return err
	}
	if tangleStatusReady(sandbox.Status) {
		return nil
	}
	if strings.EqualFold(sandbox.Status, "stopped") {
		if err := client.ResumeSandbox(ctx, id); err != nil {
			return err
		}
		return waitForTangleSandbox(ctx, client, id)
	}
	if tangleStatusTerminal(sandbox.Status) {
		return core.Exit(5, "tangle sandbox %s is %s", id, sandbox.Status)
	}
	return waitForTangleSandbox(ctx, client, id)
}

func (b *tangleBackend) rollbackCreatedSandbox(client tangleAPI, sandboxID string, cause error) error {
	ctx, cancel := context.WithTimeout(context.Background(), tangleCleanupTimeout)
	defer cancel()
	if cleanupErr := client.DeleteSandbox(ctx, sandboxID); cleanupErr != nil {
		leaseID := tangleLeasePrefix + sandboxID
		leakErr := fmt.Errorf("cleanup tangle sandbox %s after acquire failure: %w; first run `%s`, then run `%s` to retry cleanup", sandboxID, cleanupErr, tangleAdoptCommand(leaseID), tangleCleanupCommand(leaseID))
		if b.rt.Stderr != nil {
			fmt.Fprintf(b.rt.Stderr, "warning: %v\n", leakErr)
		}
		return errors.Join(cause, leakErr)
	}
	return cause
}

func (b *tangleBackend) resolveLeaseID(ctx context.Context, client tangleAPI, id, repoRoot string, reclaim bool) (string, string, error) {
	if id == "" {
		return "", "", core.Exit(2, "provider=tangle requires a Crabbox-created sandbox id, lease id, or slug")
	}
	if claim, ok, err := core.ResolveLeaseClaim(id); err != nil {
		return "", "", err
	} else if ok && claim.Provider == tangleProvider {
		if repoRoot != "" {
			if err := claimLeaseForRepoProviderPond(claim.LeaseID, claim.Slug, tangleProvider, claim.Pond, repoRoot, time.Duration(claim.IdleTimeoutSeconds)*time.Second, reclaim); err != nil {
				return "", "", err
			}
		}
		return claim.LeaseID, strings.TrimPrefix(claim.LeaseID, tangleLeasePrefix), nil
	}
	leaseID := id
	sandboxID := ""
	var sandbox tangleSandbox
	if strings.HasPrefix(leaseID, tangleLeasePrefix) {
		sandboxID = strings.TrimPrefix(leaseID, tangleLeasePrefix)
		if sandboxID == "" {
			return "", "", core.Exit(4, "tangle sandbox %q is not claimed by Crabbox", id)
		}
		var err error
		sandbox, err = client.GetSandbox(ctx, sandboxID)
		if err != nil {
			return "", "", err
		}
	} else {
		sandboxes, err := client.ListSandboxes(ctx)
		if err != nil {
			return "", "", err
		}
		normalizedID := core.NormalizeLeaseSlug(id)
		for _, candidate := range sandboxes {
			if !isCrabboxTangleSandbox(candidate) {
				continue
			}
			candidateLeaseID := tangleLeasePrefix + candidate.ID
			if candidate.ID != id && candidate.Name != id && core.NewLeaseSlug(candidateLeaseID) != normalizedID {
				continue
			}
			if sandboxID != "" {
				return "", "", core.Exit(4, "tangle identifier %q is ambiguous", id)
			}
			sandbox = candidate
			sandboxID = candidate.ID
			leaseID = candidateLeaseID
		}
		if sandboxID == "" {
			return "", "", core.Exit(4, "tangle sandbox %q is not claimed by Crabbox; use an id, name, slug, or claimed lease from `crabbox list --provider tangle`", id)
		}
	}
	if !isCrabboxTangleSandbox(sandbox) {
		return "", "", core.Exit(4, "tangle sandbox %q is not claimed by Crabbox", id)
	}
	if repoRoot != "" {
		claim, ok, err := resolveExactTangleLeaseClaim(leaseID)
		if err != nil {
			return "", "", err
		}
		if ok {
			if err := claimLeaseForRepoProviderPond(claim.LeaseID, claim.Slug, tangleProvider, claim.Pond, repoRoot, time.Duration(claim.IdleTimeoutSeconds)*time.Second, reclaim); err != nil {
				return "", "", err
			}
		} else if !reclaim {
			return "", "", core.Exit(4, "tangle sandbox %q has no exact local claim; use --reclaim to adopt it before reuse", id)
		} else if err := claimLeaseForRepoProviderPond(leaseID, core.NewLeaseSlug(leaseID), tangleProvider, b.cfg.Pond, repoRoot, b.cfg.IdleTimeout, true); err != nil {
			return "", "", err
		}
	}
	return leaseID, core.Blank(sandbox.ID, sandboxID), nil
}

func (b *tangleBackend) validateCreateConfig() error {
	if _, err := tangleWorkspacePath(b.cfg); err != nil {
		return err
	}
	runtime := strings.TrimSpace(b.cfg.Tangle.Runtime)
	if runtime != "" && runtime != "docker" && runtime != "firecracker" {
		return core.Exit(2, "tangle runtime must be docker or firecracker")
	}
	if b.cfg.Tangle.CPUCores < 0 {
		return core.Exit(2, "tangle cpuCores must be non-negative")
	}
	if b.cfg.Tangle.MemoryMB < 0 {
		return core.Exit(2, "tangle memoryMB must be non-negative")
	}
	if b.cfg.Tangle.DiskGB < 0 {
		return core.Exit(2, "tangle diskGB must be non-negative")
	}
	return nil
}

func tangleWorkspacePath(cfg core.Config) (string, error) {
	workdir := strings.TrimSpace(cfg.Tangle.Workdir)
	if workdir == "" {
		workdir = core.TangleConfigDefaultWorkdir
	}
	if path.IsAbs(workdir) || strings.Contains(workdir, "..") {
		return "", core.Exit(2, "tangle workdir must be a relative path below %s", tangleWorkspaceRoot)
	}
	cleaned := path.Clean("/" + workdir)
	if cleaned == "/" {
		return "", core.Exit(2, "tangle workdir must be a relative path below %s", tangleWorkspaceRoot)
	}
	return path.Join(tangleWorkspaceRoot, strings.TrimPrefix(cleaned, "/")), nil
}

func tangleSandboxToServer(sandbox tangleSandbox) core.Server {
	leaseID := tangleLeasePrefix + sandbox.ID
	return core.Server{
		Provider: tangleProvider,
		CloudID:  sandbox.ID,
		Name:     sandbox.Name,
		Status:   sandbox.Status,
		Labels:   tangleClaimLabels(leaseID, sandbox),
	}
}

func tangleStatusView(leaseID string, sandbox tangleSandbox) core.StatusView {
	labels := tangleClaimLabels(leaseID, sandbox)
	return core.StatusView{
		ID:       leaseID,
		Slug:     labels["slug"],
		Provider: tangleProvider,
		TargetOS: core.TargetLinux,
		State:    sandbox.Status,
		ServerID: sandbox.ID,
		Network:  core.NetworkPublic,
		Ready:    tangleStatusReady(sandbox.Status),
		Labels:   labels,
	}
}

func tangleClaimLabels(leaseID string, sandbox tangleSandbox) map[string]string {
	labels := map[string]string{
		"provider": tangleProvider,
		"lease":    leaseID,
		"slug":     tangleClaimSlug(leaseID),
		"target":   core.TargetLinux,
		"state":    sandbox.Status,
	}
	if sandbox.Runtime != "" {
		labels["runtime"] = sandbox.Runtime
	}
	return labels
}

func tangleClaimSlug(leaseID string) string {
	if claim, ok, err := core.ResolveLeaseClaim(leaseID); err == nil && ok && claim.Provider == tangleProvider && strings.TrimSpace(claim.Slug) != "" {
		return claim.Slug
	}
	return core.NewLeaseSlug(leaseID)
}

func resolveExactTangleLeaseClaim(leaseID string) (core.LeaseClaim, bool, error) {
	claim, ok, err := core.ResolveLeaseClaim(leaseID)
	if err != nil {
		return claim, ok, err
	}
	if ok && claim.Provider == tangleProvider && claim.LeaseID == leaseID {
		return claim, true, nil
	}
	return core.LeaseClaim{}, false, nil
}

func requireTangleLeaseClaim(leaseID string) error {
	if _, ok, err := resolveExactTangleLeaseClaim(leaseID); err != nil {
		return err
	} else if !ok {
		return core.Exit(4, "tangle lease %q has no exact local claim; adopt it with an explicit --reclaim reuse before stop", leaseID)
	}
	return nil
}

func tangleStatusReady(status string) bool {
	return strings.EqualFold(strings.TrimSpace(status), "running")
}

func tangleStatusTerminal(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "failed", "expired", "deleted":
		return true
	default:
		return false
	}
}

func newTangleSandboxName(repo core.Repo) string {
	base := core.NormalizeLeaseSlug(repo.Name)
	if base == "" {
		base = "crabbox"
	}
	base = strings.TrimPrefix(base, tangleNamePrefix)
	suffix := shared.RandomSuffix()
	const maxNameLength = 63
	maxBase := maxNameLength - len(tangleNamePrefix) - 1 - len(suffix)
	if maxBase < 1 {
		maxBase = 1
	}
	if len(base) > maxBase {
		base = strings.TrimRight(base[:maxBase], "-")
	}
	return tangleNamePrefix + base + "-" + suffix
}

func isCrabboxTangleSandbox(sandbox tangleSandbox) bool {
	if metadataString(sandbox.Metadata, "provider") == tangleProvider && metadataString(sandbox.Metadata, "crabbox") == "true" {
		return true
	}
	return sandbox.Name == core.NormalizeLeaseSlug(sandbox.Name) && strings.HasPrefix(sandbox.Name, tangleNamePrefix)
}

func metadataString(metadata map[string]any, key string) string {
	if metadata == nil {
		return ""
	}
	value, ok := metadata[key]
	if !ok {
		return ""
	}
	text, _ := value.(string)
	return text
}

func tangleCleanupCommand(leaseID string) string {
	return fmt.Sprintf("crabbox stop --provider %s --id %s", tangleProvider, core.ShellQuote(leaseID))
}

func tangleAdoptCommand(leaseID string) string {
	return fmt.Sprintf("crabbox run --provider %s --id %s --reclaim --no-sync -- true", tangleProvider, core.ShellQuote(leaseID))
}

func (b *tangleBackend) now() time.Time {
	return core.ClockNow(b.rt.Clock)
}

func (b *tangleBackend) execShell(ctx context.Context, client tangleAPI, sandboxID, command string) error {
	var stderr strings.Builder
	code, err := client.Exec(ctx, sandboxID, command, "", nil, io.Discard, &stderr)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("tangle guest command exited %d: %s", code, strings.TrimSpace(stderr.String()))
	}
	return nil
}
