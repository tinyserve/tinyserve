# Homebrew → protected KeineMagie delivery (macOS, cgo)

Recurring delivery uses `gui/<uid>/homebrew.mxcl.tinyserve`, the existing HOME,
registry, ports and Docker context. If first authority is required, use the
**temporary replacement** below between steps 5 and 6. Never run both jobs.
The ordinary daemon does not commission anything. Enrollment authorizes **new
work only**, not a claim that no queue ever existed. An intact protected
installation must reopen its ledger instead. Any local protected history,
partial files, competing supervisor or unresolved incident means stop and
preserve evidence; do not move, restore, rename or delete anything to qualify.

## Independent gates

1. An administrator independently identifies the unconfigured 0.1.24 predecessor,
   its executable, owner, listeners, state and absence of competing writers using
   the inventory in [first authority](FIRST_AUTHORITY.md). Review unknown prior
   attempts separately against CI, adapters, runtime, preservation and external
   records. Preserve all prior evidence and fence old credentials, workflows,
   in-flight jobs and retries. Unknown history is not proof of safety: unresolved
   effects or inability to exclude old writers block approval. The review digest
   identifies that external disposition, not an empty filesystem or UI consent.
2. Quiesce the single supervisor and prevent respawn during the package handover.
   Verify the reviewed replacement brew build and the original state.db, closed
   and checkpointed, with the existing `generated/skip-autorecover-once` barrier.
   The process snapshot and advisory locks do not enforce supervisor custody.
   Do not start a second daemon. Do not change host permissions to pass checks.
3. Independent administrator custody: `/private/etc/tinyserve-keinemagie`,
   root:private-runtime-group 0750, outside daemon backups and rollback. Only the
   runtime account in that group. Real safe ancestors, single-link regular files,
   no extended ACLs. Retain the original root-owned 0660 `commission.spent`
   append-only (UF_APPEND) inode permanently; initially empty **only** on
   independent provisioning. Never reset, replace or reprovision on loss.
   Root-owned 0440 records use exactly one LF, decimal stat values and lowercase
   SHA-256. The review and the approval are separate protected inputs:

   ```text
   attempts.review    unknown-attempts-reviewed:keinemagie:gui/<uid>/homebrew.mxcl.tinyserve:<state-dev>:<state-ino>:<state-sha256>:<spent-dev>:<spent-ino>:<review-evidence-sha256>
   commission.record  brew-0.1.24:keinemagie:new-epoch:<sha256 of attempts.review including LF>
   ```

4. Only after these gates, the reviewed Homebrew `tinyserved enroll-keinemagie`
   runs offline as the runtime user without KM environment overrides. It spends
   and syncs before creating anything, creates an empty schema-4 ledger with a
   random 32-byte deployment identity, and publishes the local identity last.
   No import, clearing, automatic retry or fallback to `init-first-ledger`.
   Interruption or lost evidence requires independent incident review, not rerun.
5. Before restarting, the administrator independently verifies a successful
   initialization, original state, marker, empty jobs/windows/incidents and fresh
   identity. Install the reviewed [recurring adapter](protected-delivery.md) as
   `adapter` (root:private-runtime-group 0550). Provision **new** distinct CI and
   maintenance bearer values, each `<64-hex local identity>.<fresh secret>`
   with at least 32 random secret characters. Hash each complete bearer value
   without `Bearer ` or LF. Seal the result with root-owned 0440 `anchor`:

   ```text
   keinemagie-v2:<sha256 of commission.record including LF>:<state-ino>:<queue.db-ino>:<sha256 of protected-keinemagie.identity>:<adapter-sha256>:<CI-bearer-sha256>:<maintenance-bearer-sha256>
   ```

6. The same normal brew service reads this fixed configuration before opening
   application state. No environment token or adapter overrides. Verify service
   identity, listeners, sibling health and handover before acknowledging the
   barrier. Submit only fresh eligible publications via the existing webhook;
   poll status with the same new credential. Old credentials and foreign task
   payloads are refused. Credentials authenticate the sender, not the age of a
   publication: the publisher and adapter must independently exclude historical
   runs, including re-signed retries. Never infer freshness from run ordering.

## Recurring admission (coordinated upgrade only)

The v2 seal deliberately excludes the pre-fence daemon and v1 installations.
Do not relabel an existing seal. Keep schema 4 and the managedCompose-v2 HTTP
body; rebuild and pin the **km-descendant-v1** recurring launcher and its
reviewed modules as part of the first writer. Old launchers cannot consume the
new private stdin envelope. Disable CI until the independently installed first
writer is verified and `KM_FIRST_SOURCE` is set to its exact commit.

Enrollment starts restricted. Neither the bearer nor an ordinary maintenance
cycle can authorize delivery. The independently pinned first authority must
commit the target, confirm readback and retain the hold until separate verified
reconciliation. Homebrew enrollment does **not** provide this authority; absent
a reviewed compatible handover, stop here. Do not edit the database or enable
another supervisor. The legacy non-epoch floor remains exact-target-only.

After reconciliation the daemon passes the pinned first publication and
validator plus a candidate to the sealed adapter. The adapter checks the
installed origin, deployed receipt and strict Git descent under the host lock,
including retries. Queue acceptance is not evidence of descent or deployment.

The root seal authenticates the binding, not arbitrary future SQLite contents.
Trust the administrator, reviewed package, runtime account and durable storage;
this cannot defeat same-UID raw Docker/file access, in-place rollback or loss of
all external custody. It does not grant the separate system socket authority,
prove drain or install the first compatible writer. Those requirements remain.

## First authority on the enrolled ledger (Apple Silicon, macOS cgo)

Enrollment alone cannot supply the socket. Complete steps 1–5 **before**
staging the system job: enrollment refuses an existing first directory or
plist. Keep the GUI job unloaded and unable to respawn. For an already sealed
epoch, do not enroll again. Quiesce work, preserve the original marker or
create the handover barrier as documented, and independently verify the seal,
state and queue identities, backup and absence of unresolved work.

Follow [first authority](FIRST_AUTHORITY.md) with these differences:

* Instead of building another daemon, independently authenticate the reviewed
  release and verify the installed `/opt/homebrew/opt/tinyserve/bin/tinyserved`
  against it. Stage a **byte-for-byte independent copy** at
  `/Library/Keinemagie/tinyserved` under the same root custody (0550, no links,
  wrappers or resigning). Verify both before executing the copy. Freeze package
  upgrades during handover. Add `TINYSERVE_FIRST_BREW_SHA256` to the existing
  system plist environment with the independently verified lowercase SHA-256
  of the executable, not the archive. Keep `TINYSERVE_FIRST_IDENTITY` and all
  socket, account and guard checks. No other `TINYSERVE_KM_*` settings except
  `TINYSERVE_KM_FIRST_AUTHORITY=1`: the sealed epoch supplies the adapter and
  credentials. The prior non-enrolled path omits the Brew digest.
* `check-first-install` and `first-launchd` verify both binaries, enrollment,
  adapter and schema-4 ledger. Use only `system/dev.tinyserve.daemon`, as the
  original nonroot user. Independently pin the system-domain guard with the
  protected binary as both launcher and binary and the final plist digest.
  Verify the real loaded job and listeners; socket activation failure is fatal
  for this mode. Keep recurring submissions paused. This job serves status,
  maintenance and first authority, not the recurring worker.
* After independently verified completion (including any held recovery), use
  the existing authenticated **reconcile** with the epoch maintenance bearer
  and original commitment window. Readback alone never releases it. Preserve
  the complete first installation pins and ledger, including the target floor.
  Fence and unload the system job, remove its plist from automatic loading,
  verify process exit, socket removal, free listeners and no competing owner.
  Recheck exact Brew bytes and barrier; independently verify the **GUI** guard
  record against the actual Brew plist, launcher and daemon before delivery.
  Resume only the normal job in step 6 and repeat health and ownership checks.
  Do not reuse the system guard, change the adapter to bypass it or repin drift.
  The first publication cannot be dispatched again. Only verified compatible
  descendants can replace it. If any gate fails, stop and preserve
  evidence; no automatic fallback or release.
