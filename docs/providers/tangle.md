# Tangle Provider

Read when:

- choosing `provider: tangle`;
- configuring Tangle sandbox runtime, size, or workdir;
- changing `internal/providers/tangle`.

Tangle is a delegated-run provider. Crabbox uses the [Tangle Sandbox REST API](https://docs.tangle.tools/sandbox/api-reference)
at `https://sandbox.tangle.tools` for sandbox lifecycle, chunked file upload,
and command execution. There is no official Go SDK. The TypeScript package
`@tangle-network/sandbox` and the Python package `tangle-sandbox` call the same
HTTP API. Tangle owns sandbox state and process transport; Crabbox owns local
config, repo claims, sync manifests and guardrails, slugs, timing summaries, and
normalized `list`/`status` rendering.

## When to use

Use Tangle when the remote Linux sandbox should be owned by Tangle and commands
can run through the sandbox runtime API. Choose AWS, Hetzner, Static SSH, or
Daytona when you need Crabbox-managed SSH access.

Tangle is Linux-only. Desktop, browser, code, Actions hydration, and SSH-based
run options are not available in this adapter.

## Commands

```sh
crabbox warmup --provider tangle --keep
crabbox run --provider tangle -- pnpm test
crabbox run --provider tangle --id swift-crab --shell 'pnpm install && pnpm test'
crabbox status --provider tangle --id swift-crab --wait
crabbox stop --provider tangle swift-crab
crabbox list --provider tangle --json
crabbox doctor --provider tangle
```

`warmup` always keeps the sandbox until an explicit `stop`. The lease ID, slug,
or Tangle sandbox ID printed by `warmup`/`run` can be passed to later commands
via `--id`.

## Auth

```sh
export TANGLE_API_KEY=sk-tan-...
```

`CRABBOX_TANGLE_API_KEY` is also accepted and takes precedence over
`TANGLE_API_KEY`. Do not pass the key as a command-line argument.

The key remains environment-only: neither user nor repository YAML has an
API-key field, and no key flag is registered.

Endpoint overrides:

- `CRABBOX_TANGLE_API_URL` / `TANGLE_BASE_URL` or `tangle.apiUrl` override the
  default API URL `https://sandbox.tangle.tools`. Overrides must use HTTPS;
  plain HTTP is accepted only for localhost or loopback development endpoints.
  Repository config cannot override this credential destination.

## Config

```yaml
provider: tangle
target: linux
tangle:
  apiUrl: https://sandbox.tangle.tools
  workdir: crabbox
  runtime: firecracker
  cpuCores: 2
  memoryMB: 4096
  diskGB: 20
```

Provider flags:

```text
--tangle-api-url
--tangle-workdir
--tangle-runtime
--tangle-cpu-cores
--tangle-memory-mb
--tangle-disk-gb
```

`--tangle-workdir` / `tangle.workdir` is a relative directory below
`/home/agent`, the documented sandbox workspace root. Absolute paths and `..`
escapes are rejected.

`runtime` may be `docker` or `firecracker`. Omit it to use the platform default.
Create requests send `agent: false` so the sandbox keeps process execution
without provisioning a coding-agent backend or model credentials.

## Lifecycle

1. Validate workdir, runtime, and sizing, then create a sandbox with
   `POST /v1/sandboxes`.
2. Poll `GET /v1/sandboxes/{id}` until `status` is `running`.
3. Store a local lease ID with the `tgl_` prefix and a friendly slug.
4. Upload the Crabbox archive with the documented chunked upload session
   (`POST /runtime/fs/upload-session`, `PUT .../parts/{index}`,
   `POST .../commit`) and extract it into `/home/agent/<workdir>`.
5. Spawn `bash -c` through `POST /runtime/process/spawn`, stream
   `GET /runtime/process/{pid}/logs`, then read the exit code from
   `GET /runtime/process/{pid}`.
6. Stop deletes the sandbox with `DELETE /v1/sandboxes/{id}` and removes the
   local claim. A missing sandbox is treated as already released.

Reuse of a stopped sandbox calls `POST /v1/sandboxes/{id}/resume` and waits
until the sandbox is running again.

Crabbox stamps create metadata `crabbox=true` and `provider=tangle`. List and
status only treat sandboxes with that metadata, or a canonical `crabbox-...`
name, as Crabbox-owned. Reuse and deletion still require an exact local claim
unless `--reclaim` is set.

## Sync

Tangle advertises archive sync (`FeatureArchiveSync`). Crabbox supports
`--sync-only`, `--force-sync-large`, and `--no-sync`. `--checksum` is not
supported.

The runtime archive upload route `POST /runtime/fs/upload-dir` is documented,
but the request body shape is not. This adapter uploads the prepared `.tgz`
through the documented chunked file session and extracts it with `tar`.

## Limitations

- `--actions-runner` is not supported.
- `--checksum` is not supported.
- No Crabbox SSH lease path. Tangle documents SSH through a WebSocket proxy at
  `GET /v1/sandboxes/{id}/runtime/ssh`. That path is not implemented here.
- Snapshot, branch, preview-link, GPU lease, and coding-agent session APIs are
  unused.
- API keys are env-only.

## Doctor

`crabbox doctor --provider tangle` checks auth and lists Crabbox-owned
sandboxes. It does not create a sandbox during the check.

## Gaps

- TODO: document and implement Tangle SSH lease support after the WebSocket
  proxy framing, host-key policy, and credential handling are specified for a
  Crabbox SSH target.
- TODO: `POST /v1/sandboxes/{id}/runtime/fs/upload-dir` request encoding is not
  published beyond "uploads a tar archive and extracts it to the target path".
- TODO: live create/run/delete proof against a funded Tangle account is not
  part of this change.
