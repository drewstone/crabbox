package tangle

import (
	"context"
	"io"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
)

func (b *tangleBackend) prepareArchive(ctx context.Context, req core.RunRequest) (*core.PreparedArchive, error) {
	return core.PrepareDelegatedArchive(ctx, core.DelegatedArchivePreparationRequest{
		Config: b.cfg, Repo: req.Repo, ForceSyncLarge: req.ForceSyncLarge,
		TempPattern: "crabbox-tangle-sync-*.tgz", Stderr: b.rt.Stderr, Now: b.now,
	})
}

func (b *tangleBackend) syncWorkspace(ctx context.Context, client tangleAPI, sandboxID string, req core.RunRequest, prepared *core.PreparedArchive) ([]core.TimingPhase, time.Duration, error) {
	workspace, err := tangleWorkspacePath(b.cfg)
	if err != nil {
		return nil, 0, err
	}
	if prepared == nil {
		prepared, err = b.prepareArchive(ctx, req)
		if err != nil {
			return nil, 0, err
		}
	}
	return (core.ArchiveWorkspace{
		Config: b.cfg, Repo: req.Repo, ForceSyncLarge: req.ForceSyncLarge,
		Workdir: workspace, TempPattern: "crabbox-tangle-sync-*.tgz",
		RemoteArchiveDir: "/tmp", RemoteArchivePrefix: "crabbox-tangle-sync-",
		Provider: tangleProvider, PhaseName: "tangle_sync", Stderr: b.rt.Stderr, Now: b.now,
		Upload: func(ctx context.Context, remotePath string, body io.Reader) error {
			return client.UploadFile(ctx, sandboxID, remotePath, body)
		},
		Exec: func(ctx context.Context, command string) error {
			return b.execShell(ctx, client, sandboxID, command)
		},
	}).Sync(ctx, prepared)
}
