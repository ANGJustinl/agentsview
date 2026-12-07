# Personal instance (fork)

Build the Hub from this fork and test it with an isolated data directory before
opening an existing archive. Keep production credentials, transcripts and
signing seeds outside the repository.

The personal settings page persists instance page and provider choices on the
server. The worker checks in when its normal schedule runs, not when someone
opens the device list. Last contact and operating-system uptime are distinct:
neither measures continuous connectivity. Keep the settings recovery route
accessible even when no business pages are enabled.

## Hosted PostgreSQL and Raw Sync

Use the [official hosted setup](hosted-raw-sync.md) to provision the tenant,
object directory, and restricted runtime role. Set
`AGENTSVIEW_PERSONAL_HOSTED_FLEET=1` for hosted provisioning and serving.
Provisioning adds the personal Fleet control table in the
`agentsview_personal` schema. Give a separate login role access to that table:

```sql
GRANT USAGE ON SCHEMA agentsview_personal TO fleet_control;
GRANT SELECT, INSERT, UPDATE ON agentsview_personal.fleet_state TO fleet_control;
```

Set `AGENTSVIEW_PERSONAL_FLEET_DATABASE_URL` in the server's private environment
to that role's connection URL. It must point to the same database and endpoint
as the official hosted runtime. Keep the official runtime role's grants limited
to its hosted schema. The personal role does not need hosted table grants.

Enroll each device using the official Raw Sync device registry. Use the
enrolled ID in the worker's private `Device` setting and supply the issued
credential as `RawCredential`. In this mode the worker uses that credential
for both device control and official scoped Raw Sync authentication. Enable
the desired providers in the device's collection settings. The worker reports
only providers which implement official raw capture and keeps their local
checkpoints under its state directory. Use a disk-backed state directory for
large SQLite captures. Keep this directory across worker upgrades.

Forward `/api/v1/raw-sync/*`, `/api/v1/fleet/*` and the viewer to the hosted
server over the configured HTTPS origin. Hosted mode serves the Fleet control
API and uses official Raw Sync for all accepted content. The SQLite Fleet
collection and repull endpoints are available only in the local archive mode.

For Codex and Claude, the device projects embedded images out of JSONL before
creating Raw Sync objects. An appendable plain JSONL keeps its source offset
and bounded checksum separately from uploaded object lengths. If the current
file ends in a partial line, the worker waits for a later pass. Compressed
rollouts are projected as whole files. Confirm raw capture capability and
image behavior for each provider before changing the active collection mode.

On the device page, live contact, object acceptance and successful parsing
are distinct. The source status reports the current heads in PostgreSQL.
Worker log counters for uploaded object bytes count acknowledged objects,
excluding request headers and bytes from interrupted transfers.

## Maintain the Hub archive from Settings

Open **Settings → Data → Database maintenance** on the Hub to inspect
SQLite space, queued imports, and archive upgrades. **Refresh storage and
tasks** measures source mirrors and backups on demand. Deployments that keep
backup files outside the Hub data directory can set
`AGENTSVIEW_MAINTENANCE_BACKUP_DIR` to their operator-managed backup directory.
For directories readable only by the operator, set
`AGENTSVIEW_MAINTENANCE_BACKUP_STATS` to a readable JSON file containing
`bytes` and an RFC 3339 `measured_at` timestamp. The Hub displays both values
without accessing the backup directory.

On a writable SQLite Hub with authentication enabled, the Hub bearer token
also grants permission to start compaction remotely. Preview the space
estimate and confirm the target and backup choice. Archive writes pause while
the Hub compacts the archive. Accepted Fleet batches wait for writes to
resume.

The Hub keeps running the job after the browser closes. Reopen the panel
to see the phase, write availability, and the measured space reclaimed.
If the Hub stops during compaction, its existing SQLite recovery runs at
startup and the unfinished job is marked interrupted.

## Device enrollment for the local archive

1. On the host, provision a unique high-entropy bearer token per device. Put
   only its lowercase hexadecimal SHA-256 digest in the private file
   `fleet-identities.json` beside the instance configuration. The format is
   `{"stable-machine-id":{"name":"Laptop","token_sha256":"digest"}}`. Use the
   existing archive machine ID. Removing the entry revokes future device requests.
2. On the device, save a private JSON configuration in a per-user directory:
   `{"Host":"https://your-hub","Device":"stable-machine-id","Token":"private-device-token"}`.
   Run the worker as the account that owns the session files. Source locations
   come from AgentsView's usual per-provider configuration and defaults.
   The Hub chooses what the enrolled worker collects. Any separate local
   AgentsView instance continues to use its own archive settings.
3. Install the initial trusted worker on each enrolled machine. Replace the
   existing uploader schedule's command with `agentsview-device -launch -config
   <absolute-config-path>`. Keep the existing cadence and disable overlapping
   executions. In the Hub's Devices settings, select allowed providers and
   enable collection. New devices start paused with an empty selection.
4. Package release assets from the repo root with
   `go run ./cmd/agentsview-device-release -version v1.0.0 -key <private-seed> -out <new-directory>`.
   The seed file contains exactly one base64-encoded 32-byte Ed25519 seed. Keep it
   offline and reuse the same trust root for subsequent versions. Review and
   publish the resulting files to the fork's release tag `worker-v1.0.0`. This
   command builds and signs locally; it does not publish, enroll, or deploy.
   Workers use CGO for SQLite-backed providers. Use `-platform` to build and
   sign on a native Windows or Linux host. For cross-builds set
   `AGENTSVIEW_DEVICE_CC_WINDOWS_AMD64`, `AGENTSVIEW_DEVICE_CC_LINUX_AMD64`, or
   `AGENTSVIEW_DEVICE_CC_LINUX_ARM64` to the corresponding cross compiler.
   Pin the initial trusted launcher manually; downloaded versions live beside
   the configuration. A batch names a version, never an arbitrary download URL,
   shell command or install path. An update result is confirmed on a later run.

## Collection policy

The Hub stores each device's settings in `fleet-state.json`. The effective
selection is the intersection of the device selection, globally enabled
providers, and the worker's reported support. The provider directory shows the
upstream capabilities, including providers limited to local use. New providers
require an explicit selection. Save applies at the Hub immediately. The device
acknowledges the revision on its next scheduled run or during an active run.
While collecting, the worker checks the Hub every 30 seconds, with a
five-second check-in deadline. A changed policy or an unreachable Hub stops
the current collection. A paused worker acknowledges after that work stops.
If the new policy still allows some sources, the next scheduled run applies
that selection. Pause preserves the selection and last reported sync. The
scheduled worker still reports its version and can install signed updates.

With HTTPS and Hub authentication enabled, the device token grants the worker
check-in, its own collection submissions, and the device side of image relay.
The Hub must serve a writable SQLite archive. It extracts one provider batch
into a private stage, validates scope and policy again, then saves a durable
job. The worker advances its local checkpoint after the Hub acknowledges the
job. One Hub background worker indexes accepted jobs, including work queued
before a restart. Source mirrors are outside the daemon's normal watch and
audit roots. A new policy revision reconfirms files with the Hub because
accepted jobs from the previous revision may have been superseded.

A worker reports an individual file missing only if its source directory
chain still matches the checkpoint created at upload. A missing or
replacement directory withholds that report. Checkpoints created before
this proof was recorded cannot authorize removals.

In **Archive content**, **Upload embedded Fleet images** defaults to off.
It applies to Codex and Claude on managed workers. A current worker removes
embedded image bytes from its upload copy and preserves original file
references. The source log stays on the device. A base64-only image becomes
a transcript placeholder. Update older workers before collecting Codex or
Claude under this policy. The setting applies on the next check-in. The
separate **Tool-result images** setting controls what the Hub stores when
parsing results and retains its usual restart behavior.

Changed files are normally sent in batches of up to 64 files and about
32 MiB after projection. A regular submission allows up to 80 MiB on the
wire and less than 512 MiB expanded. A larger submission can resume with
4 MiB requests and allows up to 1 GiB on the wire and less than 2 GiB
expanded. A changed policy or payload starts a new upload.

`GET /api/v1/fleet/devices` returns the saved `collection` and current
`policy`. A change is confirmed when the device's `applied_policy` matches
`policy.revision`. The administrator updates a device with
`PUT /api/v1/fleet/devices/{id}/collection` and the complete selection, for
example `{"enabled":false,"providers":["claude","codex"]}`. This pauses both
transcript uploads and on-demand images while retaining the two selections.

Only the worker calls `POST /api/v1/fleet/collection`. Each multipart
submission carries a JSON `targets` part and a gzip tar `archive` part.
The `X-Device-ID` and device bearer identify the enrollment, while
`X-Fleet-Provider` and `X-Fleet-Policy` identify the authorized scope.
A 204 acknowledges durable receipt. On the device page, the worker's
upload result and the Hub's per-provider import status appear separately.
A Codex fork can stay readable while waiting for its parent. If the parent
arrives in the same mirror, the Hub reprocesses the child from the accepted
source. A 403 leaves the checkpoint in place so the next valid policy can
resume collection.

## Verify a full repull on a candidate Hub

Run the candidate Hub with its own data directory and a consistent copy of
the current SQLite archive. Keep the existing Hub serving its archive. In
the candidate's data directory, create `fleet-repull.json` with a new
generation, the enrolled device IDs, and their exact enabled source roots.
Use the worker's resolved paths, including any archived session roots
that should participate. For example:

```json
{
  "generation": "candidate-1",
  "devices": {
    "device-a": { "codex": ["C:/work/codex/sessions"] },
    "device-b": { "claude": ["/home/worker/.claude/projects"] }
  }
}
```

Enable the listed providers on the candidate and run the updated workers
against it as one batch. The candidate gives each worker a fresh collection
revision. The worker stages changed batches locally and checks discovery
again before transfer. When both scans agree, it uploads the sealed bytes
and then their inventory. Later appends belong to the next collection.
The candidate checks that every
expected root was reported, processes the uploads, and compares the
inventory against that generation's source mirror before recording proof.
Sanitized sources that cannot produce file inventories stay incomplete.
The candidate retains the confirmed inventory and its checksum for the
archive comparison.

Read `GET /api/v1/fleet/repull` with the candidate's operator credentials.
The response gives the generation, `ready`, and each device and provider's
status and verified file count. A scope needs a recent successful worker
check-in under the current policy, a verified mirror, and a drained import
queue. An unavailable device, disabled provider, or failed data batch keeps
the generation incomplete. Change the generation if retrying with a fresh
mirror.

`ready` confirms source inventory and import completion.

## Review and switch the archive

Keep the previous Hub running and serve it through the existing proxy
until the switch. Use a consistent read-only baseline copy from the
previous Hub. Stop baseline archive writes before taking the final
copy so it includes current pins, annotations and trash state. If needed,
upgrade the isolated baseline copy's schema to match the candidate.

In the candidate data directory, set `fleet-repull-archive.json` to the
baseline path and explicit mappings from verified worker roots to archived
paths on the previous Hub. A source with no mapping stays in the archive.

```json
{
  "baseline": "/srv/staging/baseline.db",
  "roots": [
    {
      "device": "device-a",
      "provider": "codex",
      "source_root": "C:/work/codex/sessions",
      "archive_root": "/srv/previous-mirror/device-a/sessions"
    }
  ]
}
```

1. Call `GET /api/v1/fleet/repull/archive` on the candidate. Review the
   session IDs in `retire` and save the `review_sha256` value. Only Codex
   and Claude sessions with a single proven root mapping can be retired.
   The same provider must have a verified inventory on every device in the
   batch. The check keeps annotated and related sessions and blocks the
   switch when a native session appears on multiple devices.
2. Send `{"confirm_sha256":"<review_sha256>"}` to
   `POST /api/v1/fleet/repull/archive`. The candidate runs SQLite
   `quick_check`, checks the review again inside the write transaction
   and applies the retirement only to the candidate. Retired sessions go
   to Trash with their history intact. Read the review back and check
   `applied`.
3. On the Hub host run the nginx switch helper with the approved digest.
   Both backends must respond locally with the administrator credential.
   The helper checks the current route, saves the old include, reloads
   nginx and verifies the candidate route and applied review. It restores
   the old include if the route or review check fails.

   ```sh
   sudo python3 scripts/personal/fleet-cutover.py \
     --include /etc/nginx/conf.d/hub.conf \
     --from-port 18001 --to-port 18002 --route-port 8080 \
     --host hub.example.com --token-file /run/secrets/hub-admin \
     --backup /var/backups/hub-before-switch.conf \
     --review "<review_sha256>"
   ```

4. After the route is verified, send the same checksum to
   `POST /api/v1/fleet/repull/promote` to resume incremental collection
   for both workers. Keep the candidate data directory and
   `fleet-repull.json` in place so source paths still resolve to the
   imported mirrors.
5. For rollback, keep the previous service and archive available. Run the
   same helper with from and to ports reversed, a new backup path, and
   `--rollback` in place of `--review`. Writes received by the candidate
   after the switch remain in the candidate archive.

## Migrate from the rsync uploader

1. Inspect the actual authorized keys and forced commands on the Hub. Revoke
   the legacy upload keys, or install the deny-only receiver and helper from
   `scripts/personal` if the deployed configuration uses them. Drain legacy
   transfers and timers before enabling collection. An old SSH route remains
   independent of Fleet until this step.
2. Remove the old inboxes from `session_sources` once writes have stopped.
   Preserve the inboxes and SQLite archive. New imports use the same device
   machine ID and native session IDs. To keep serving original images for
   sessions indexed from the old inbox, record its exact absolute path in
   `fleet-legacy-sources.json` beside the Hub configuration, keyed by device
   and provider. For example,
   `{"stable-machine-id":{"codex":["/srv/retired-device-inbox/sessions","/srv/retired-device-inbox/archived_sessions"]}}`.
   Keep the original inbox files and source directory names so existing
   session paths can be matched during cutover. This mapping creates no
   watcher or scheduled ingestion job.
3. Upgrade or enroll a single device, then enable its sources. Check session
   attribution, original image access, pause and resume and a signed update
   before enabling the remaining devices.

## Serve original images when a reader clicks

Run an image worker on each device whose images you want to open. The hub
and the device both need a build with image relay support. The image worker
runs separately from the scheduled collector under the account that owns the
images and connects outbound to the same HTTPS Hub. Pause or disable the
session's provider to stop serving its images.

1. Add `ImageRoots` to the device's private enrollment JSON. Give absolute
   paths to the directories you want to share, such as
   `{"ImageRoots":["C:\\work\\screenshots"]}` on Windows or
   `{"ImageRoots":["/work/screenshots"]}` on Linux. To share pasted
   Codex images named `codex-clipboard-<UUID>` in the user's temporary
   directory, set `"ShareCodexClipboard": true`. This option can be used
   on its own and grants access only to matching image files.
2. For a filesystem inbox, set its `session_sources.machine` on the hub to
   the enrolled machine key or a known archive alias.
3. Run `agentsview-device -image-relay -config <device-config.json>` as a
   long-lived process. A user-level service or a task started at sign-in
   can own this process. Use the image-capable binary directly. After a
   worker upgrade, restart the image process with the updated binary.
4. A reverse proxy in front of the hub must pass the streaming response
   for `GET /api/v1/fleet/image-requests` without buffering. The worker
   authenticates with its device bearer and receives a blank keepalive line
   every 25 seconds. Each click delivers one JSON line with an ID, original
   path, and optional working directory. The worker posts the result to
   `/api/v1/fleet/image-result` with the same credential and request ID.

The worker accepts PNG, JPEG, WebP and GIF files up to 16 MiB. The hub
streams the response to the reader and stores no image. A disconnected
worker has no pending images to upload when it reconnects. See the
[desk reader contract](personal-desk-backend.md) for reader error codes.

## Continue sessions from the Hub

An enrolled device can opt in to receiving the next prompt of an archived
Codex or Claude session. In Desk, open the session and choose its source
device. The device must be running the control worker and the session must be
idle. Close the original session before resuming it if it is open in a separate
native process. Keep using the regular client for ongoing conversations.

Add the control settings to the device's private worker configuration. Keep its
existing enrollment and HTTPS Hub URL. Use absolute paths and approve only the
workspace roots the worker may open.

```json
{
  "ControlRoots": ["/home/developer/projects/example"],
  "ControlCodexPath": "/home/developer/bin/codex",
  "ControlClaudePath": "/home/developer/bin/claude",
  "ControlClaudeSettings": "/home/developer/.config/agentsview/claude-hooks.json"
}
```

Set only the provider you use. Run `agentsview-device -config <device-config>
-session-control` as the same user who runs the native client. It runs separately
from collection. The Hub offers work only for sources enabled on that device.
The control worker takes two turns at a time across different sessions.
To opt in to all native working directories, set `ControlAllWorkspaces` to
`true`. The worker still checks the native session ID and canonical working
directory. Close a session open in an independent Codex client before
continuing it in Desk.

On Linux, run control as a user service. On Windows, use a scheduled task in
the native client's user session. Set `HTTP_PROXY`, `HTTPS_PROXY` and
`NO_PROXY` in the service or launcher's environment when the device requires
its existing proxy. Native clients inherit that environment. Keep the device
enrollment file private.

Codex uses its App Server. Set `ControlCodexProxy` only if the
session belongs to a local App Server daemon that this user can reach with
`codex app-server proxy`. The control worker uses read-only sandboxing and
on-request approval for turns it starts. Approval requests owned by an
independent Codex client remain in that client.

For ordinary Codex launch paths, merge the following hooks into the user's
Codex `hooks.json` and approve the commands in Codex. Use absolute paths and
shell-appropriate quoting. The observer reports permission requests without
returning a decision. `Stop` and `Interrupt` close observed approvals.
A failed `PostModelRequest` schedules a check in the worker. The worker reports
a failure only when App Server confirms the matching turn failed.

```json
{
  "hooks": {
    "PermissionRequest": [{
      "hooks": [{
        "type": "command",
        "command": "/path/to/agentsview-device -config /path/to/device.json -codex-control-hook",
        "timeout": 5
      }]
    }],
    "Stop": [{
      "hooks": [{
        "type": "command",
        "command": "/path/to/agentsview-device -config /path/to/device.json -codex-control-hook",
        "timeout": 8
      }]
    }],
    "PostModelRequest": [{
      "hooks": [{
        "type": "command",
        "command": "/path/to/agentsview-device -config /path/to/device.json -codex-control-hook",
        "timeout": 5
      }]
    }],
    "Interrupt": [{
      "hooks": [{
        "type": "command",
        "command": "/path/to/agentsview-device -config /path/to/device.json -codex-control-hook",
        "timeout": 5
      }]
    }]
  }
}
```

Claude uses `--resume` in default permission mode. Put the official
`PermissionRequest` hook in the settings file selected by
`ControlClaudeSettings`. Adapt the paths and quoting for the device's shell.

```json
{
  "hooks": {
    "PermissionRequest": [{
      "hooks": [{
        "type": "command",
        "command": "/path/to/agentsview-device -config /path/to/device.json -claude-permission-hook",
        "timeout": 270
      }]
    }]
  }
}
```

To receive approvals from ordinary Claude sessions, use this same hook in the
settings of the relevant project and approve the hook in Claude where required.
The session must already be indexed and the workspace must match the device
configuration. If the hook cannot deliver a decision, Claude can use its normal
local permission flow. Desk labels the return of the hook separately from
confirmation that the turn finished.

The Desk approval list shows work across devices. Allow applies to one request.
Check a run with an unknown outcome in the original client. The worker never
automatically sends the same prompt again after an uncertain start.

### Agent access

Create a token in **Settings → Personal instance → Agent access tokens**.
Choose a device and project to narrow access. The default scope is `read`.
Grant `resume` for sending prompts and `approve` for decisions. Supply the
token as `Authorization: Bearer <token>` to the HTTPS Hub. The MCP URL is
`/api/v1/control/mcp` and uses Streamable HTTP.

| Method and path | Inputs and result |
| --- | --- |
| `GET /api/v1/control/sessions` | Required `provider=codex` or `provider=claude`, optional `cursor`. Returns scoped session metadata and the next cursor. |
| `GET /api/v1/sessions/{id}/control` | Returns eligible devices, recent runs, and approvals. `online` refers to the control worker. |
| `GET /api/v1/control/history/{id}` | Optional `from` ordinal. Returns up to 40 archived messages. |
| `POST /api/v1/sessions/{id}/turns` | JSON `prompt`, `idempotency_key`, and optional `device_id`. Returns HTTP 202 and the run. Reuse the same key, device, and prompt after a lost response. |
| `GET /api/v1/runs/{id}` | Optional `after` event sequence. Returns state, newer events, and the message ordinal once the prompt has been matched in the archive. |
| `GET /api/v1/approvals` | Returns live and awaiting-delivery requests, with `session_id`, `device_id`, and `can_decide`. |
| `POST /api/v1/approvals/{id}/decision` | JSON `{"decision":"allow"}` or `{"decision":"deny"}`. Returns the stored decision. |
| `GET /api/v1/control/attention` | By default returns pending events. Use `after` for revisions, `id` for one event, or `session` for that session's recent attention history. |
| `POST /api/v1/control/attention/{id}/ack` | Marks a failed turn as seen. Scoped agent tokens need `approve` access. |

### Guide a session from an Akari watch

Set `AKARI_AGENT_URL` and `AKARI_AGENT_TOKEN` in the Hub's private service
environment. Use the Akari origin and its device-bound **Agent** credential.
Choose **Guide from watch** on an idle Codex session. The watch displays the
source device, project and a unique card code. Choose a next step or dictate
a message. The Hub matches the task, card and reply, checks the session is
still eligible and queues one turn on the original device. Open the event in
Desk to see the reply, progress and a link to the indexed turn.

When a Desk-managed Codex turn issues a native question, Akari shows that
question and its choices. Longer choices keep their full text in the card
body. The chosen label returns to the original question ID inside the same
turn. Voice is accepted for questions that allow free text. Private questions
stay out of the relay. Questions too large for the watch can be answered in
Desk.

Guidance cards remain available for twelve hours. Approval cards use the
original deadline. Only explicit allow or deny buttons can decide an approval.
Long operations and operations containing sensitive text open for review in
Desk. Original-client approvals stay in the original client.

For optional PushPlus delivery, set `AGENTSVIEW_CONTROL_PUSHPLUS_TOKEN` in the
Hub's private service environment and set its public HTTPS URL. With systemd,
one option is a root-owned mode-0600 environment file loaded with
`EnvironmentFile=/etc/agentsview/desk-control.env` in the Hub service.
Set
`AGENTSVIEW_CONTROL_PUSHPLUS_ACCESS_KEY` to check the final delivery result.
PushPlus receives a Desk link for a new approval or a failed turn. Desk stores
the receipt and distinguishes acceptance from confirmed delivery. The Hub
keeps the event if PushPlus is unavailable or the send result is unknown.
