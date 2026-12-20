# KeineMagie first authority (opt-in, macOS)

This is a listener inside `tinyserved`, not a second daemon, a CLI, an approval
issuer, or a new HTTP route. It implements `ops/policy2_admin.py` at `25be9069b2c0e968c6d0d0eea1f38279465f0029`.
The ordinary per-user LaunchAgent alone cannot provide its root-owned socket.
Nothing here provisions a machine or authorizes a transition.

## Independent installation boundary

* The replacement system launchd job supplies exactly one listening Unix
  stream socket named `FirstAuthority` at `/Library/Keinemagie/first-authority.sock`
  and run the cgo build as the existing **non-root** home administrator, with the
  same HOME, protected ledger and Docker context. Do not run two instances or
  replace a ledger. The offline exception below is for a proven pre-queue installation only. `first-launchd` and `TINYSERVE_KM_FIRST_AUTHORITY=1` must both be present.
  Invalid installation inputs refuse startup before opening state.
  For a legacy ledger, activation failure logs an error and leaves this endpoint
  unavailable; the existing ledger and other services continue. For an
  [enrolled Brew epoch](brew-epoch.md#first-authority-on-the-enrolled-ledger-apple-silicon-macos-cgo)
  use the verified package copy, sealed credentials and handback procedure
  there instead of building another executable; activation failure stops startup. No alternate socket or TCP fallback.
* The socket must be root-owned and connectable by the administrator. Every
  ancestor, **including `/Library`**, must be a real root-owned directory without
  group/other write bits, as required by the client. A group-writable `/Library`
  fails this contract; do not silently relax the check or change host permissions.
  The server compares kernel peer UID to its effective UID, not to request data.
  This trusts that entire account, not the identity of a particular Python process.
* In that directory, an independent administrator must already have provided
  two regular, single-link, root-owned **0444** inputs, `first-publication.json`
  and `first-policy2.json`. The former follows `release_admission.Publication`;
  the latter follows `policy2_first.parse`, including SHA-256 of the sorted compact
  publication, the canonical predecessor, a distinct denied validator and exactly
  five adapter digests. The Go receiver derives the one allowed delivery tuple and
  first policy from those files; Python additionally hashes its actual modules.
  Neither a request nor the ledger supplies missing pins.
* Also require `first.json`: canonical sorted compact JSON without a final newline, containing
  exactly `service`, `adapter`, `binding`, `policy` as in the client's commitment.
  For recovery, `recovery.json` must additionally exist: the same object with the
  independently reviewed `incident` digest added. Neither includes a session or
  nonce. Require root-owned regular files readable by the daemon and not writable
  by group/others. Use restrictive access and no writable ACLs. The server never
  creates or learns trusted records from a connection. It compares exact bytes
  on every step, pins policy and adapter hashes, and enforces binding expiry.
  Independent review of evidence, publication, backup, ownership and drain is
  **not** performed by this listener. The client separately owns its local floor.

## Administrator handover (one replacement, not an additional job)

[The system job template](launchd/first-authority.plist) is intentionally unusable
until customized. Do not copy it into LaunchAgents or use the ordinary agent
installer. No root daemon, shell wrapper, privileged helper or automatic install.

1. **Before stopping anything**, inventory the running `gui/501/homebrew.mxcl.tinyserve`,
   its actual nonroot account, HOME, environment, guard/listener addresses,
   Docker context/engine ID, Compose plugin, service/container IDs, registry,
   ledger and anchor. Require an independently reviewed build and either a verified intact
   ledger or independent proof of the pre-queue history described below.
   Read only the `pid =` field from `launchctl print gui/501/homebrew.mxcl.tinyserve`
   (do not log the environment). Require one PID, matching the entire output of
   `pgrep -x tinyserved`; verify its UID and executable. Enumerate listeners with
   `lsof -nP -a -p "$pid" -iTCP -sTCP:LISTEN`. Require exactly the reviewed
   addresses and ports (API/UI/webhook: 7070/7071/7072 here). For **each** port,
   `lsof -nP -t -iTCP:"$port" -sTCP:LISTEN` must yield only that PID. Repeat the
   PID lookup after enumeration; stop on drift, incomplete visibility or errors.
   Never reuse a recorded PID or assume the replacement label owns the predecessor. Refuse on missing evidence, in-flight work, an unknown supervisor,
   writable `/Library`, ACLs on protected nodes, or if system-domain execution
   cannot preserve the user's existing Docker/Colima and service access. Do not
   change parent permissions, start another VM, or substitute a fresh database.
2. In protected staging, build `CGO_ENABLED=1 go build -o tinyserved ./cmd/tinyserved`
   from reviewed source as a nonroot builder. The administrator verifies the
   exact bytes, creates `/Library/Keinemagie` and its `bin` as root:private-group
   0750 (only the runtime account in that group), installs regular root-owned
   `tinyserved` and `bin/docker` 0550, both independent pins 0444, and separately reviewed `first.json` and
   optional `recovery.json` 0440. Use the same private group, no links or ACLs.
   Verify the entire executable chain including Compose plugins and helpers;
   a user-writable plugin is not protected by copying Docker. Keep this custody
   when replacing records. Socket mode 438 decimal (0666) allows a nonroot
   client to reach a root-owned socket **inside the private directory**;
   kernel peer UID is still mandatory. Do not widen directory access.
3. Set `UserName`, `HOME` and `DOCKER_CONTEXT` to the verified existing values
   (or replace context with the original `DOCKER_HOST`). Preserve any existing
   `DOCKER_CONFIG`, `TINYSERVE_API`, `TINYSERVE_UI_ADDR`, `TINYSERVE_WEBHOOK_ADDR`
   and protected worker/maintenance hash settings exactly. If configured, stage
   the identical pinned adapter directly under the protected directory, update
   `TINYSERVE_KM_ADAPTER` accordingly and verify its dependencies. Do not add
   raw secrets or silently drop unsupported settings. `TINYSERVE_FIRST_IDENTITY`
   is the colon-joined decimal `stat -f %i` of `state.db`, decimal `stat -f %i`
   of `protected-keinemagie/queue.db`, and lowercase `shasum -a 256` digest only
   of `protected-keinemagie.identity`, all relative to the **existing** account's
   `~/Library/Application Support/tinyserve`. Verify these independently against
   the original installation. For proven pre-queue only, defer the final identity
   until offline initialization in step 4. Never repin a discrepancy. Lint with `plutil -lint`.
4. Under exclusive maintenance, suppress automatic deploy/restart paths, quiesce
   the current daemon, disable and boot out **only** `gui/501/homebrew.mxcl.tinyserve`, retain its plist outside auto-load paths,
   and verify process exit, free listeners and no competing owner. Do not stop
   containers. Preserve state, queue directory, anchor and a consistent backup;
   durably create the existing regular `generated/skip-autorecover-once` barrier
   as that user. Recheck that the old job is unloaded, `pgrep -x tinyserved`
   finds nothing and all inventoried listeners are free. **Existing ledger:** skip
   initialization entirely. **Proven pre-queue only:** perform the offline step below
   now, independently capture the resulting identity and finish step 3.
   Install the reviewed plist as root:wheel 0644 at
   `/Library/LaunchDaemons/dev.tinyserve.daemon.plist` only now. As the daemon
   user run `/Library/Keinemagie/tinyserved check-first-install`. This checks
   files, pins, barrier, socket absence and momentary ledger lock availability;
   it neither starts a daemon nor proves the old supervisor disabled. On refusal
   keep the barrier, remove the new plist from auto-load and investigate.
5. The administrator runs `launchctl bootstrap system /Library/LaunchDaemons/dev.tinyserve.daemon.plist`
   once. Check `launchctl print system/dev.tinyserve.daemon`, the sole PID,
   executable and nonroot UID, active Unix listener and root socket ownership,
   loopback `/status` and lifecycle exclusion, original ledger/anchor, engine,
   registry, service IDs and health. A filesystem socket alone is not activation.
   Only after successful readback run `/Library/Keinemagie/tinyserved ack-install-handover`
   as the original user outside the job environment. If any check fails, do not
   acknowledge, start a parallel agent, replay an authority request or downgrade
   the ledger. Fence the failed job and investigate offline. No unrelated jobs,
   Compose operations or approval requests are installation steps.

## Offline first ledger (never a repair or a fresh-machine installer)

Neither startup nor `check-first-install` can commission a ledger. Absence of
both files is indistinguishable from total loss. Require independently retained
installation history, reviewed predecessor build provenance proving it predates
queue support, uninterrupted state custody, no prior queue-capable execution or
commission, a consistent backup and verified exclusive shutdown. The administrator,
not SQLite or the daemon, attests those facts. Unknown history, a jobs-only v0
store, remnants, missing anchors or lost commissioning evidence require offline
investigation, **never** a new record. Existing anchored v1–v3 handovers use
normal checks and migration rules.

Only for that verified predecessor, before installing the replacement plist,
the independent administrator must already have durably provisioned two
single-link regular files without ACLs in protected `/Library/Keinemagie`,
outside the runtime account's rollback domain:

* `commission.spent`: initially empty, root:private-group 0660, Darwin `UF_APPEND`
  enforced before exposure. Only the runtime account belongs to the group. It
  can append but cannot truncate, clear the flag, unlink or replace the inode.
* `commission.record`: root:private-group 0440, exactly this ASCII line plus LF:
  `pre-queue-v1:gui/501/homebrew.mxcl.tinyserve:<state-dev>:<state-ino>:<state-sha256>:<spent-dev>:<spent-ino>`.
  Use decimal device and inode numbers and lowercase SHA-256 of the entire
  verified, cleanly closed existing `state.db` (schema 5, no WAL/SHM/journal).
  Compare inventory independently; do not generate authority from missing files.

As the original nonroot user outside launchd with no first-authority opt-in,
run `/Library/Keinemagie/tinyserved init-first-ledger` once. It checks the barrier,
process snapshot, record and read-only state, locks and syncs consumption **before**
creating an empty ledger and publishing its anchor last. It exits without binding,
recovery, worker dispatch, Docker or acknowledgement. Recheck state identity,
new queue and anchor, spent marker and retained barrier before handover. Never
print state, credentials or anchor bytes. On interruption or ambiguous success,
keep everything fenced; no automatic retry, regeneration, cleanup or reset.
Preserve the independent record permanently; exclude both files from restores.
This does not defend against an administrator reissuing authority or rolling back
the entire trust domain. A PID snapshot cannot replace disabling respawn.

## Ledger and scope

One bounded newline-delimited request per connection. Only success returns the
canonical positive reply bound to the exact request SHA-256. A transport failure
is not evidence that no change occurred. `acquire → check → commit-target-only →
readback` uses the real maintenance transaction, dispatch lock and uncertain-job
checks. The window ID is SHA-256 of `first.json`. `recover-held → check → readback`
requires the same still-held committed window, a new session and an unused trusted
incident. EOF, timeout, success and restart never release the hold. A lost reply
or interrupted precommit may require manual investigation. Do not retry blindly.

The existing authenticated maintenance reconcile clears the active window only.
It must not be used until the administrator has independently established safe
completion. It cannot reset the committed binary floor or rearm first acquisition.
Acquisition binds the full publication digest alongside the window ID. Even a
coordinated change to both pin files with unchanged validator and `first.json`
cannot substitute another CI run after restart. Retain all three files after
reconciliation. Expiry gates transitions, not enforcement of an existing floor.
The v3 protected SQLite ledger is outside generated bundles and state backups;
v1/v2 daemons reject this schema. A started v2 first window cannot be safely
backfilled and refuses migration. Keep it across upgrades. This is not
protection against restoring the entire machine or an older ledger snapshot.

After commitment, only the exact pinned source, immutable image, workflow, run
and attempt can reach the protected adapter after reconciliation. No later image
is implicitly compatible. Incompatible queued/retry work is rejected. The pinned
adapter and host still have to enforce actual binary identity and recovery. No
ordinary Compose path may launch the protected service. Whole-registry rollback
is mixed scope and denied; filtered automatic rollback and startup recovery retain
the managed Compose exclusions. Independent services can still deploy.

The daemon cannot fence direct Docker/VM commands, host writes, ingress, external
jobs or publication. Same-UID tooling can mutate writable inputs during a hold.
There is no claim of exclusive machine custody or protection against a malicious
administrator. No installed policy, launchd job or credentials are provided.

## Isolated verification

On macOS, lint `plutil -lint docs/launchd/first-authority.plist`, build as
above and check `nm -u tinyserved` for `_launch_activate_socket`. The Darwin
fixtures read the template via plutil and test refusal, file protections, inode
replacement, barrier and lock contention without installing a job.

Run `KM_OPS=/absolute/path/to/25be9069b2c0e968c6d0d0eea1f38279465f0029/ops go test -count=1 ./...`. `TestFirstClient`
imports Python `policy2_first.installed()` and the original `_exchange` and uses real Unix sockets, substituting
only the fixture path and root ownership metadata on the client. Go provisions
synthetic trusted tuples independently. Tests reopen the ledger, exercise held
recovery and reconciliation, check stale retries and rollback, and deploy a sibling
with fake Docker. `TestBrewFirstClient` repeats the Python exchange on schema 4,
rejects premature GUI reopen, then checks authenticated pinned submission and
status via a fixture adapter after explicit reconciliation and Brew reopen.
`TestFirstDurability` also runs without the Python checkout.
These are ledger reopens and fresh test processes, not a physical reboot, production launchd activation,
or a migration of real stores.
