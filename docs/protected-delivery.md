# KeineMagie protected delivery — adapter v2 (disabled by default)

For an **already running, independently verified** `km-standalone-backend-1`,
use [standalone enrollment](standalone-delivery.md) instead of the managed
installation instructions below. The same HTTP and flat adapter contract applies.

For unconfigured Homebrew 0.1.24, see [new epoch enrollment](brew-epoch.md).
This is not pre-queue commissioning or authorization for the first writer.

Fixed operator-installed executable, **no arguments**, cwd `/`, environment only
`PATH=/usr/bin:/bin`. Stdin is one compact UTF-8 JSON object followed by LF and
EOF: exactly the eight fields in the 70c5d256 Tinyserve POST (no envelope,
command, paths, bearer or host credentials). Stdout: exactly the same fields
plus `state`, and **only for verified** `generation_sha256` (64 lowercase hex).
Maximum 8192 bytes. No other keys, duplicates, coercions, diagnostics or extra
objects. Exit **0** for a conclusive structured outcome:

* `verified`: exact live digest, revision, generation and probes verified and
  durable receipt read back. Already live must be verified without a new swap.
* `busy`: fully authenticated and current but deferred BEFORE any attempt or
  admission; safe to revalidate from scratch later. Only retryable result.
* `stale`: superseded/ineligible publication, definitely no attempt.
* `rejected`: invalid evidence or policy denial, definitely no attempt.

For the recurring host, the exact single-field stdout `{"state":"deferred"}`
with exit 0 also means busy, bound to that single invocation. This requires a
signed pre-disruption busy refusal and durable disarming under the host lock.
Never send the adapter a generic retry command: resubmit the exact publication.
A bare `blocked` cannot prove absence of mutation and therefore fences the queue.

Every nonzero exit, other state, interrupted dispatch, malformed or mismatched
output fences the entire queue as uncertain for offline operator reconciliation.
Never return busy/stale/rejected after a possibly mutating attempt. Stderr is
discarded. The adapter owns deadlines; Tinyserve must not kill a running swap.

The pinned adapter MUST authenticate host authority independently of stdin,
serialize under the lifecycle lock, verify exact successful main push run,
workflow ID 230136481, path .github/workflows/server-docker.yml, latest exact
attempt, unique artifact + digest, ARM64 OCI revision and approved installed
pins. Check runtime eligibility, monotonic ancestry vs live and current main
again immediately before mutation; never order by delivery time or run ID.
Only the newest eligible runtime may proceed. Native and lifecycle-only changes
do not supersede it. Require durable deployed-identity deduplication, canonical
transition already complete, drain, preservation, held startup and admission
proofs. No migration, rollback, restore, force stop, paid replay, request-supplied
code or retry of uncertain work. This executable is a trust boundary, not a
shell wrapper around a generic deploy command.

## HTTP and operator contract

Only the webhook listener registers these exact POSTs, with `Content-Type:
application/json`, `Authorization: Bearer <dedicated token>` and no query.
POST `/webhook/deploy/keinemagie` submits; POST
`/webhook/deploy/keinemagie/status` with the **same body** reads only. Example
shape (synthetic identities, not deployable evidence):

```json
{"repository":"ptmt/KeineMagie","workflow":"Build server docker image","source_sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","image":"ghcr.io/ptmt/diktat-server@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","run_id":42,"run_attempt":1,"service":"keinemagie","protocol":"managedCompose-v2"}
```

200 is a durable exact verified receipt, including generation hash. A duplicate
gets the recorded outcome, not a fresh live probe. It is not proof of continued
health; verify public health/auth separately. Replacement dispatch suppresses
previous success, and a verified replacement supersedes it. 202 means queued,
running or busy; poll the status route, **not** the submit route. 409 includes
conflict, superseded, stale, rejected or uncertain; 404 unknown; 503 queue
unavailable/full. Only 200 plus exact readback counts. Submit waits up to 45s;
client disconnection does not cancel accepted work. Require the polling client, not the original 70c5d256
sender. It polls authenticated POST status only, never re-enqueues on 202.
The recurring launcher requires a build-time absolute `main.installDir` because
its running path is a queue snapshot. Follow KeineMagie `ops/TINYSERVE_DEPLOY.md`.
Only compatible web assets after a separately accepted idle-fence-capable
transitional writer qualify; this protocol cannot install that first writer.

All three process settings are required together. Absent settings leave all
existing exclusions intact; partial/invalid configuration fails startup:

* `TINYSERVE_KM_TOKEN_SHA256`: lowercase SHA-256 of a **new**, high entropy
  bearer (at least 32 non-whitespace ASCII bytes), used only for these two
  operations. Never reuse or register it as a generic API token. Only this
  service-specific hash is used; broad browser/API privileges do not qualify.
* `TINYSERVE_KM_ADAPTER`: absolute path to a standalone executable, not a
  command line or checkout. Use a trusted, operator-maintained launcher with
  fixed absolute paths to reviewed pinned dependencies and host-only credential
  sources. Do not rely on `$0` for resources, `$HOME`, caller environment or
  inherited credentials. Provision PATH for required tools inside the launcher.
* `TINYSERVE_KM_ADAPTER_SHA256`: lowercase SHA-256 of that executable. A
  0500 copy of the exact hashed bytes is executed from the private queue dir.
  Keep directory ancestry, service UID, executable and dependencies trusted;
  untrusted code must have no write access. Use a dedicated local filesystem
  supporting SQLite durability, execution and flock. Disable competing schedulers.

The local ledger is `protected-keinemagie/queue.db` under the daemon data dir,
separate from generic state and rollback. Keep its private directory intact:
daemon startup now creates it even without delivery enabled; an existing
directory without its ledger fails closed. Preserve the sibling identity anchor
too. See [Persistent maintenance](#persistent-maintenance).
Do not delete or restore this directory. One flock owner serializes dispatch
with the daemon lifecycle mutex and the adapter's independent host lock. Up to
64 unresolved submissions; only authenticated current busy/verified decisions
displace prior busy work. Unchecked submissions never evict it. Busy rechecks
after one minute or on restart. A committed running intent after a crash fences
all dispatch, including on restart. Reconcile under independent offline recovery;
never clear a fence, restore a snapshot or replay to force progress. Disabling
removes routes and pauses pending work after restart, not an in-flight swap.

No installation, credentials, migration or activation are part of this change.
Run `go test -race ./...` and `go vet ./...` with a disposable HOME and real
Docker integration disabled. Tests use synthetic shell executables and SQLite.
For the opt-in cross-repository gate set `KM_TEST_CHECKOUT` to an absolute
reviewed KeineMagie checkout and run `GOPROXY=off go test -race ./internal/api
-run '^TestProtectedPythonLoopback$' -count=1 -v`. This exercises a minute of
real queue retry and the copied pinned launcher with synthetic dispatch and
public probes, not a live replacement or provider call.

## Persistent maintenance

One trusted administrator; no global exclusion or deployment authority. The
managedCompose v1 restrictions remain unconditional. Every daemon now locks
the queue directory before recovery and serving, even with delivery disabled.
First open upgrades a jobs-only ledger to SQLite user_version 3 and syncs a
sibling `protected-keinemagie.identity` anchor. Preserve both on durable
trusted storage outside rollback. Missing/inconsistent state or interrupted
initialization requires offline investigation, never deletion. This does not
prevent whole-root loss, snapshot rollback or old software bypassing the hold.

### Local contract

POST `/maintenance/keinemagie` on the API listener (127.0.0.1:7070), not UI
or webhook. Never publish or forward it. Use trusted direct loopback without
redirects or proxies; independently verify the listener, binary, launcher and
data root. A challenge echo is not server attestation. Set only in a separately
approved installation: `TINYSERVE_KM_MAINTENANCE_SHA256`, lowercase SHA-256
of a dedicated high-entropy admin bearer (at least 32 non-whitespace ASCII
bytes). No setting: 404, **not** release. Invalid hash or reuse of configured
CI hash fails startup. Never share with browser, generic tokens or adapter.
One `Authorization: Bearer <admin>`, one `Content-Type: application/json`, no
encoding/query. Exact flat JSON, max 8192 bytes:

```json
{"action":"check","window":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","challenge":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}
```

Generate and durably retain a unique random 32-byte lowercase hex `window`
before acquire; use a fresh random 32-byte lowercase hex `challenge` per call.
Require 200, no-store, exact echoed fields plus expected `state`. Treat every
other result as failure: 403 authentication, 400 malformed, 409 conflict,
503 unavailable. Running/uncertain rows block all three actions.

* `acquire` → `held`: waits behind lifecycle operations including the entire
  synchronous adapter invocation. Commits the hold and retires the ID against
  reuse. Submission and transitions also share the queue mutex. Previously
  admitted jobs can remain queued; dispatch rechecks under the lifecycle lock.
  No TTL or automatic release on disconnect, crash, restart or config removal.
  An ambiguous acquire can still commit; investigate using the saved ID.
* `check` → `held`: authenticates the request and reads the current ledger and
  identity for that exact active window. Recheck throughout and after restart;
  neither `/status` nor historical publication receipts suffice.
* `reconcile` → `reconciled`: only for that active ID, after the admin accounts
  for the controller, adapter, in-flight work, writer/attempt evidence, ingress
  and actual terminal state. Never issue in unconditional cleanup. Queued and
  busy work may resume before the response arrives; timeout is ambiguous.
  This does not invoke startup Up, prove recovery or clear uncertain dispatch.

### Scope for KeineMagie `ops/first_host.py`

The hold is service-specific. Authenticated protected submissions and explicit
KeineMagie mutations return 423. Dispatch and retries wait for reconciliation.
The ordinary managedCompose policy still excludes the service, container and
mount aliases, and transitive dependents from global operations. Explicit
requests that include a protected target fail as a unit. Unrelated deployments
(including generic webhooks) and filtered startup recovery continue. Startup
still skips the initial state rewrite while held and honors installer handover.

During a hold, service edits and purges use read-only Compose and Docker
identity checks before committing changes. An update checks both old and
proposed resources; a failed check does not authorize a write. Whole-state
`/rollback` remains locked because it replaces the registry, including
protected entries. Initialization, remote settings and token management are
not frozen. This is not a guarantee of unchanged shared ingress, cache zones
or host files. A separate same-UID process can write host inputs even while
the daemon holds the ledger. Synchronous handler return does not join orphan
processes or asynchronous Docker/provider side effects.

Do **not** return true from `external_control()` on this check alone. A host
provider must continuously fence other writers through review, consent,
dispatch and confirmed outcome, survive controller death and revalidate at
`fresh()` and both authorization callbacks. Independently control:

* direct Docker/Compose socket and VM/Colima access, restart policies,
  launchd, installers/handover, older daemons, other runners and schedulers;
* ingress, tunnel, proxy, DNS and network attachment/recreation;
* main advancement, workflow publication/reruns, artifact and image selection;
* installation pins, launcher/config, credentials, approvals, private evidence,
  ledger/data roots, mounts, volumes and writer/sidecar identities.

Keep first-host reservation, independent review, console authentication,
expiry and publication checks, six-store validation, durable attempt, matching
drain ACK before TERM, stopped revalidation, held activation and receipt checks.
No first-host provider is installed. `go test -race ./cmd/tinyserved
./internal/api -run TestMaintenance -count=1` exercises disposable state,
loopback listeners, killed controller/daemon processes, a held adapter and fake
Docker only.
