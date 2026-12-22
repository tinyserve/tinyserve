# TinyServe

Host your project from home.

TinyServe is a local host manager targeted for a single Mac mini running small Docker services. The daemon stays on `127.0.0.1`, fronts everything through Traefik and Cloudflare Tunnel, and keeps all generated state under `~/Library/Application Support/tinyserve/`.

```
brew install tinyserve/tap/tinyserve
brew services start tinyserve
tinyserve checklist
```


## Project layout

- `cmd/tinyserved` — background daemon exposing the localhost REST API and serving the web UI.
- `cmd/tinyserve` — CLI that talks to the daemon over HTTP.
- `internal/state` — state model plus SQLite-backed store with migrations and concurrent access handling.
- `internal/generate` — compose/cloudflared/Traefik file generation (staging-first apply flow).
- `internal/docker` — thin wrapper around `docker compose` execution.
- `internal/api` — REST handlers for daemon endpoints.
- `webui/` — embedded static dashboard (status + services list pulled from the REST API).
- `docs/launchd/tinyserved.plist` — LaunchAgent example for user-level startup.
- `docs/README.md` — notes on the docs folder layout.

## Development quick start

```
go run ./cmd/tinyserved
```

In a second terminal, query the daemon via the CLI:

```
go run ./cmd/tinyserve status
```

Generated and runtime files live at `~/Library/Application Support/tinyserve/` (created on first run).

## CLI (current)

- `tinyserve status` — daemon + proxy/tunnel health snapshot.
- `tinyserve service add --name svc --image ghcr.io/user/svc:prod --hostname svc.example.com --port 8080 [--env K=V] [--mem 256]`
- `tinyserve deploy [--service NAME]` — regenerate compose config and `docker compose up -d`.
- `tinyserve logs --service NAME [--tail N]`
- `tinyserve rollback` — restore the last promoted compose config (best-effort).
- `tinyserve backup config --bucket BUCKET [--prefix P] [--endpoint URL]` — configure S3-compatible artifact storage via AWS CLI.
- `tinyserve backup create [--partial | --full] [--no-upload]` — create a native backup artifact and optionally upload it.
- `tinyserve backup list [--all | --partial | --full]`
- `tinyserve backup restore <timestamp> [--partial | --full]` — restore after stopping the daemon.

## Next steps

- Enhance Web UI with forms for service management and live logs view.
- Add documentation for non-Cloudflare Tunnel setups (reverse proxy + firewall).
- Add deployment workflow documentation (GitHub Actions → registry → pull).

## Externally managed services

The legacy `keinemagie` registry entry reserves its data mounts and, when
enabled, keeps its Cloudflare ingress. TinyServe omits the backend from new
Compose files. The external owner supplies the Traefik labels and joins the
edge network. Startup, deploy and rollback filter old Compose bundles using
the current registry, protected names and Docker mount information. Keep the
registry entry and record stable, absolute data paths there. TinyServe cannot
identify an unregistered, unrelated-looking mount while its container is absent.

The old publication webhook is closed, including for unrestricted tokens.
A local admin can opt an existing service into the [standard scoped webhook
for a separate Compose project](docs/REMOTE.md#separate-compose-projects).
This does not change shared startup, apply or rollback policy.
Other services keep their bearer-authenticated deploy webhook. New token
scopes survive restarts. Earlier databases did not store restrictions, so
review and replace any older tokens that were meant to be scoped.

A normal Homebrew installation needs no enrollment. Evidence of a previous
delivery installation (including a lone identity, acknowledgment, system job
or legacy environment setting) stops startup before registry creation and
autorecovery. Preserve the registry, queues, anchors, handover files and
application history. Disable old dispatch, identify the active writer and
reconcile queued, busy, running and uncertain work offline before retiring
the old installation. Never reset a queue or retry an unknown result.
The ordinary install marker remains until explicit `ack-install-handover`.

Rollback restores Compose configuration only. Keep persistent data outside
generated and backup directories. Inspect failed staging directories before
cleanup because a partial start may have written to a relative bind mount.
External delivery requires a separate authenticated trigger to the application's
standalone adapter and verification of its final result.
