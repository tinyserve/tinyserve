# Homebrew: standalone KeineMagie webhook

Only for the new, independently operated `km-standalone-backend-1`. This
is not an upgrade or recovery path for a managed writer. Do not remove any
managed evidence to enable it. There is no first authority, maintenance
credential, administrator service, automatic conversion, or reset command.

1. Independently verify the running standalone identity, baseline Git commit
   and immutable image. Provision an executable pinned to that installation
   and baseline. The executable must check live identity, predecessor ancestry,
   GitHub freshness, safe handoff and readback on every attempt. TinyServe
   rejects the baseline commit or image as a candidate; it does not certify
   the predecessor or infer ancestry from the first request.
2. As the existing Homebrew service user, stop **only** the TinyServe daemon
   for installation. Keep the existing installer handover barrier (a private,
   regular, durably created `generated/skip-autorecover-once` under
   `~/Library/Application Support/tinyserve`) in place through verification.
   Do not run apply, Compose up or restart any application. Use the released
   Homebrew `tinyserved` binary, not a separate launcher. The existing
   `state.db` must be present. No `TINYSERVE_KM_*` or `TINYSERVE_FIRST_*`
   variables, managed ledger history, first installation or system job may
   coexist with this mode.
3. Run `tinyserved enroll-standalone-keinemagie < private-config.json` **once**.
   Input is one exact JSON object, at most 8192 bytes. Replace placeholders:

   ```json
   {
     "container": "km-standalone-backend-1",
     "source_sha": "<40 lowercase hex>",
     "image": "ghcr.io/ptmt/diktat-server@sha256:<64 lowercase hex>",
     "adapter": "/absolute/path/to/standalone-adapter",
     "adapter_sha256": "<64 lowercase hex>",
     "token_sha256": "<64 lowercase hex>"
   }
   ```

   Hash the exact high-entropy bearer (at least 32 characters) without a
   trailing newline. Do not put the bearer itself in the config. The adapter
   runs from a private verified copy; see [adapter v2](protected-delivery.md)
   for its environment, flat eight-field `managedCompose-v2` stdin and results.
4. Start the existing Homebrew user daemon. Check local `/status`, the
   unchanged protected lifecycle exclusion, unrelated services and the
   authenticated `POST /webhook/deploy/keinemagie/status` on the webhook
   listener (404 for a valid unknown publication). Then run
   `tinyserved ack-install-handover` to restore filtered recovery on future
   starts. Preserve `km-delivery-handover.ack` beside the identity. Startup
   requires the existing registry and a barrier or matching acknowledgment.
   Whole-registry rollback includes protected entries and stays locked;
   unrelated filtered deployments remain available.
   Only `POST /webhook/deploy/keinemagie` submits work; there is no
   standalone URL, global deploy or synthetic initial receipt.

Enrollment writes the baseline, adapter pin and token hash to a separate
`standalone-keinemagie/queue.db` (0600 in a user-owned 0700 directory).
The sibling `standalone-keinemagie.identity` binds the configuration, schema,
nonce and ledger inode. Preserve both in place. This protects against partial
loss or replacement, not a malicious account owner or full data-directory
rollback. Missing or conflicting evidence, interrupted enrollment, or an
uncertain outcome requires investigation, not re-enrollment. A verified busy
refusal is retried by the worker, also across daemon restarts. An interrupted
running attempt becomes uncertain; never infer success from a prior receipt.
