# HHC Asset API

`asset-api` owns platform file mechanics: upload sessions, Blob object keys, completion validation, ClamAV malware scan state, grants, and stable downloads. Consumer services retain business ownership of CMS records, LINE context, or desktop sync metadata.

## Local development

1. Create a PostgreSQL database and copy `.env.example` to `.env`.
2. Export the variables; the binary intentionally does not load `.env` itself.
3. Run `go run ./cmd/migrate`, then `go run ./cmd/server`.

Local uploads use a short-lived signed `PUT /dev/uploads/{token}` target and store bytes under `.data/assets`. Production uses Azure Blob Storage with `DefaultAzureCredential` and a single-blob user-delegation SAS. Account keys are not supported.

Set `ASSET_ALLOW_DEV_CALLER_HEADER=true` only for local development. Production
accepts one exact `X-HHC-Caller-App-Id` service value on internal HTTPS; ACA
terminates TLS and only trusted same-environment workloads reach this ingress.
Legacy Dapr callers still require the matching `APP_API_TOKEN`. Platform
principal headers are never used for caller identity, and Easy Auth is explicitly
disabled. Member scopes, ownership, grants and tickets remain enforced. See the
[caller and rollout contract](docs/workload-auth.md).

## CI test scheduling

`python3 scripts/test-go-lanes.py` runs all packages discovered by `go list ./...`
with `-race -count=1 -p=1` in two processes on the same runner. Media packages
(recording validation, recording processing and derivatives) execute serially in
one lane; all remaining and newly added packages execute serially in the other.
This overlaps database waits with media work without adding another runner.

Each lane needs its own disposable logical database: serial tests use
`TEST_DATABASE_URL`; media tests use `TEST_MEDIA_DATABASE_URL`. Per-test schemas
remain separate but do not isolate database-scoped advisory locks. Both URLs must
name different loopback databases; missing configuration, equal database names
and database/routing query overrides fail before tests start. Other environment
settings remain unchanged. Both CI and release verification create `asset_media_test`
in their existing PostgreSQL service before launching the lanes; their shared
workflow policy checks enforce the same setup. No production lock key, conflict
behavior, lease or timeout is changed.

Create `asset_test` and `asset_media_test` on a disposable local server, then run:

```sh
TEST_DATABASE_URL='postgres://postgres:postgres@localhost:5432/asset_test?sslmode=disable' \
TEST_MEDIA_DATABASE_URL='postgres://postgres:postgres@localhost:5432/asset_media_test?sslmode=disable' \
TEST_POSTGRES_DSN='postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable' \
ASSET_ALLOW_DESTRUCTIVE_TEST=1 HHC_REQUIRE_MEDIA_TESTS=1 \
python3 scripts/test-go-lanes.py
```

On PRs limited to unrelated scan, retention or signature-refresh entry points and Markdown, only the 24-segment broadcast range case reports an explicit skip. Normal releases run the complete suite.

The runner publishes `.artifacts/data-governance/test-events.jsonl` only after
both lanes succeed and every package has a terminal result. Failure or cancellation
stops both process groups. `python3 scripts/test-go-lanes_test.py` checks package
coverage, database/environment isolation, event integrity, failure and cancellation.
The direct serial command `go test -race -json ./... -count=1 -p=1` remains useful
for comparison; both paths require disposable PostgreSQL and media tools.
Governance export still runs after the complete event stream is available.

The fixed API, scan and recording image builds overlap at most two Docker
clients on a dedicated runner in parallel with the test suites. API builds first to populate the shared
Go cache; scan and recording then build together. Failure or cancellation stops
and joins owned build process groups; no completion is reported until all three builds
succeed. Existing binary/media/security checks and immutable image handoff run
afterward. Build elapsed times are logged; the required verify check waits for all producers. Runtime deployment never rebuilds these verified images.

## Routes

- `GET /health`
- `GET /ready`
- `GET /api/assets/public/{assetId}`
- `GET /api/assets/public/{assetId}/{small|medium|large}`

The gateway exposes clean public assets canonically as `/assets/{assetId}` and
`/assets/{assetId}/{small|medium|large}`. The `/api/assets/public/*` routes are
the service contract and legacy browser compatibility path.
- `POST /priv/assets/passport-photo` (Account private HTTPS only)
- `POST /priv/assets/upload-sessions`
- `GET /priv/assets/operations`
- `GET /priv/assets/{assetId}`
- `GET /priv/assets/{assetId}/download`
- `POST /priv/assets/{assetId}/complete`
- `POST /priv/assets/{assetId}/scan/requeue`
- `POST /priv/assets/{assetId}/grants`
- `DELETE /priv/assets/{assetId}/grants/{grantId}`
- `GET /priv/assets/{assetId}/public-url`
- `DELETE /priv/assets/{assetId}`

Private routes resolve the exact internal service header (or authenticated Dapr
caller during retirement). Restricted downloads additionally require
`X-Asset-Subject-Type` and `X-Asset-Subject-Id` to match an active grant. The
`hhc-web-bulletin-worker` service is delegated to its existing `hhc-web-api`
owner while worker-only operations retain its original service identity.

## HLS package producer contract

`POST /priv/recording-packages/ready-batch` reads 1–100 distinct recording/package
pairs with the same canonical readiness and owner checks as the single ready
route. It reads all packages in one query, projects only renditions from each inventory,
rechecks each binding in input order and returns
explicit missing/denied results; a store failure fails the entire request.

Slow and failed `capture_confirm` summaries separate `confirm_preflight`,
`confirm_list` and `confirm_commit`. Preflight and commit include the whole
transaction and callback, including any wait for a connection. A receipt
replay can finish at preflight. The final check still accepts a concurrently
committed receipt even if LIST failed.

Capture confirmation performs storage LIST outside its database transaction.
A short preflight preserves accepted receipt replay without accessing storage;
the final transaction rechecks ownership, expiry, state, epoch, deletion and
object declarations before applying evidence. Only newly confirmed media advances
the activity watermark. This removes storage latency from the capture lock and
pool occupancy, but does not eliminate database contention or change idle cutoff.
New broadcast capture creation can opt in with
`recoveryVersion: "common-watermark-v1"`; omission preserves legacy behavior.
An operation cannot change its version on replay. The first successful live
range transaction arms a persisted wall/media baseline using decoded frame rate.
Only contiguous confirmation across all three renditions advances recovery.
After 30 seconds without bounded fresh progress, signal state is interrupted;
at the persisted five-minute deadline, confirmation/close serializes an immutable
cutoff before accepting late supplementation. Old backlog does not receive a
fresh five minutes merely because one more segment arrived. This is bounded
arrival evidence, not proof of a running encoder; pre-activation unknown backlog
cannot be fully distinguished with the existing protocol.

The additive migration leaves existing captures on their legacy clock. Repeated
range writes and process/replica restarts do not rearm. Manual end, revocation,
deletion and terminal state disable recovery. Signal capability and common
watermark fields are optional; consumers must treat missing capability as legacy,
including after server rollback. Neither this policy nor public cutoff controls
native OBS recording; a separately negotiated client policy owns local behavior.

Human CMS administrators can preview and confirm one global retention policy
(1–365 days) through `/priv/recordings/retention-policy`. Active policy uses
immutable accepted upload completion, including browser sources before encoding.
Preview estimates include unfinished accepted uploads without double-counting
materialized sources. Revision, actor-bound five-minute preview, idempotency and
atomic audit protect updates. Migration 034 initially leaves legacy expiry
unchanged; production activation requires a separately approved impact preview.
Terminal cleanup never revives. The owner-only `/priv/recordings/lifecycle`
snapshot lets CMS apply the authoritative expiry before list filtering.

`DELETE /priv/recordings/{recordingID}` is an idempotent owner command available
only to `hhc-web-api` with HLS enabled. A durable recording tombstone rejects
late source/package creation, expires all associated media and fences processing
leases. Existing cleanup jobs remove temporary Blob and R2 HLS/preview objects
with retries; package finals retain the existing one-hour grant safety window.
No public asset deletion permission or extra container is introduced.

`/priv/recording-packages` provides create, paginated status, batched single-object
PUT signing and durable completion handlers. These routes fail closed with 503
unless `ASSET_RECORDING_HLS_ENABLED=true` is set for the API and recording Job.
Upload status uses a strongly consistent, package-scoped R2 object listing
instead of sequential HEAD requests per fragment, so long recordings do not
exhaust the CMS control-request deadline. Listings are bounded to 13,000 objects;
only declared inventory paths with matching remote sizes are confirmed. Provider
errors fail closed. Status paging and owner checks are unchanged, and size
confirmation is not SHA-256/media validation or evidence of `ready`.
The flag defaults off and must remain off until the reviewed HLS cutover.
Package validation renews its fenced lease before persisting display progress.
A progress-write deadline after successful renewal is logged and retried on the
next heartbeat; lease loss and terminal progress/ready commits still fail closed.
`recording_package_stage_totals` reports cumulative worker milliseconds for
immutable freeze/hash, metadata probe and full decode. Parallel worker times
can overlap and must not be summed as wall-clock latency.

Completion means `freezing`, not ready. In HLS mode the recording Job uses two
global DB slots, renewable fenced leases and bounded per-fragment media validation;
it does not re-encode CLI packages. Retention defaults to thirty days, with a one-hour
existing-grant cleanup grace. Staging and failed attempt deletion are retried and
reconciled daily to sweep late writes; provider acceptance remains required.
Single-file recording upload and playback routes are retired; clients must use
HLS packages or browser source sessions. The empty legacy table is retained only
for release rollback and is not used by this runtime. The ordinary Blob scan
lifecycle is unchanged. The Pages function accepts package-scoped
HLS grants and authorizes every playlist/init/segment, including internal cache
hits. Browser source ingest/encode is independently gated; CMS/player integration
and provider acceptance remain subsequent work. Enabling these producers is not
end-to-end readiness.

New timeline preview sprites sample each immutable fragment every ten seconds.
The existing 960×90 JPEG layout and five-second VTT cues remain compatible:
adjacent cues reuse the same sample. Existing live receipts and published sprites
are reused without regeneration; one JPEG is still written per media fragment,
so fewer sampled frames does not imply half as many JPEG objects.
An immutable-image conflict retries that batch with the legacy sampling cadence
to finish any pre-upgrade JPEG left without its receipt; it never overwrites it.

When older ffprobe rejects AAC timing, validation retries against the same
fragment's bounded `trex`/`tfhd`/`trun` sample durations, matched by track ID,
time base and exact packet count. This preserves declared timing across source
audio gaps without widening continuity tolerances. Codec, CFR, IDR and complete
decode checks remain required. Recovered uploads retain their first accepted
completion timestamp so recovery cannot extend an active retention deadline.

Live intake validates the next three closed rendition fragments with at most
two workers inside the existing processing claim. Scratch capacity is checked
for both workers before intake, each decoder retains its two-thread limit, and
failure cancels and joins siblings before cleanup. Immutable copy, exact size,
SHA-256, full decode, approved CFR, cross-rendition continuity and fenced common
publication remain mandatory. This changes no producer API or C1 contract.
`recording_live_rendition` logs immutable freeze/hash and probe/decode elapsed
milliseconds; `recording_live_stage` separates validation, stable publication,
playlist writes and pointer advance. Claim IDs correlate these records; raw
errors, URLs, object keys, titles and credentials are never logged.

A live freeze taking at least five seconds or returning an error emits
`recording_live_freeze` per affected rendition. Correlate by claim, sequence and
rendition. The event records the last successful and first failed I/O, the slowest
individual call, total body-read and scratch-write times, bytes received across
init and segment, milliseconds since the last read (-1 before any data), and
actual HTTP sends across the freeze (including SDK retries). The five-second
threshold only controls logging. A local freeze deadline and cancellation of
the parent claim are reported separately. On validation completion the worker
joins an in-flight bounded renewal before fenced finalization and retry.

During stable publication, each pre-copy HEAD has a two-second deadline.
If that deadline expires and the SDK has made at most one HTTP attempt,
the worker can repeat the same HEAD once. A retry requires an active parent
with over four seconds left in the shared 20-second publication budget.
The SDK retains its own retry policy within each call. Stage logs report
`head_http_attempts`, `head_local_timeouts` and `head_local_retries` alongside
the maximum per-object HEAD elapsed time, including any local retry.
COPY and the database commit use the remaining stage time. The one-minute
validation freeze has its own diagnostics and deadline.

Run `go test ./internal/recordingvalidation -run '^$' -bench '^BenchmarkLiveSegmentValidation$' -benchtime=3x -count=1`
for the 30.03-second, 29.97 fps three-rendition moving-media benchmark. On
macOS/Apple M4 with FFmpeg 8.1.2, serial versus two-worker validation averaged 1.891 versus
1.079 seconds per batch; with 50 ms latency on each storage operation, 3.214
versus 1.748 seconds. These synthetic local measurements exclude the Job
schedule, database and stable publication; they do not prove production latency.
Windows acceptance must still measure a five-minute network outage, confirmed
upload backlog reaching zero, recovery to normal 60–120-second live latency
within ten minutes, and eventual stop/seal publication.

Optional seek previews are generated from ready immutable HLS by the same
recording Job, behind waiting validation/source work and sharing its two global
slots. Migration 031 also queues existing unexpired ready packages. No CLI,
upload inventory, CMS publication, ready state, or source/scanning change is
required. The existing authenticated playback base serves `previews/index.vtt`
and `previews/seg-NNNNNN.jpg`; missing previews return 404 while video plays.
See [the preview contract and acceptance checklist](docs/member-video-operations.md#seek-preview-contract).

Browser source storage primitives use separate `recording-sources/{id}/staging`
Blob keys: 16 MiB blocks, up to 2,981 blocks for the independent 50 GB source
budget, exact block IDs/tail sizes and write-only blob-scoped user-delegation
SAS capped at fifteen minutes. Commit checks the returned ETag and size, without
reading/copying/hashing the whole source in the API request. These primitives
back private `/priv/recording-sources` create/status/sign/complete handlers.
Completion commits only validated block metadata and persists one ETag-pinned
`finalizing` receipt; retries never extend its seven-day retention window.
PostgreSQL enforces one active source per actor. Status pages support all 2,981
blocks without a 1,000-block truncation. Source handlers and processing remain
disabled unless `ASSET_RECORDING_SOURCE_ENABLED=true` and HLS is enabled. Set
`ASSET_RECORDING_SOURCE_ACCOUNT_URL` and `ASSET_RECORDING_SOURCE_CONTAINER` to
an explicitly separate private Blob container; no account key is used. Apply
reviewed managed-identity permissions, browser CORS, lifecycle safeguards and
Job resources before activating either runtime. Defaults do not change.
They do not create normal asset records or invoke the existing malware scanner.
A write SAS can still overwrite its staging blob; immutable ETag-fenced
finalization and server-side SHA-256 validation run before encode. The Job pins
all subsequent range reads to that verified ETag, never downloads the full input
to local disk, and encodes each rendition directly from the original. Native
FFmpeg HTTP PUT backpressure spools one bounded fragment at a time into R2.
Control files use measured bitrates and initialization codecs; the existing
immutable-copy/hash/full-decode validator must pass before an atomic ready commit.

Source processing and CLI package validation share two global DB slots and a
5.5-hour processing deadline, with one long claim per Job execution. Source
attempts are limited to three, including crashes; `retry-processing` reuses the
verified input and never extends the original seven-day deadline. Cleanup runs
before processing: ready sources and expired source sessions are removed from
Blob, failed output attempts are reclaimed after a six-hour stale-worker grace,
and daily repeated sweeps catch late writes. Ready HLS retention remains owned
by the package lifecycle. Metadata receipts are retained; their legal retention
policy is not inferred from byte cleanup. Full 20–50 GB runtime/cost acceptance
and production resource activation are still separate delivery gates.

## Scan lifecycle

The exact authenticated `hhc-web-bulletin-worker` service may complete its controlled
personalized PDF through `/priv/assets/bulletin-derivatives/{assetID}/complete`.
The worker sends `X-HHC-Caller-App-Id: hhc-web-bulletin-worker` on internal
HTTPS; authenticated Dapr remains a temporary alternative. See
[`docs/workload-auth.md`](docs/workload-auth.md).
The original must be an immutable clean private bulletin with matching SHA-256
and locale; output ownership, MIME, size, checksum and immutable Blob commit
remain validated. This records `trusted-bulletin-watermark-v1` plus source
provenance, without claiming a new ClamAV scan or adding a scan queue event.
Browser uploads and ordinary completion retain the full scan lifecycle.
Release this additive producer before the matching CMS worker consumer.

After upload completion, the runtime dispatches a durable queue message. The
queue-scaled `asset-scan-worker` Container App downloads the immutable private
Blob and scans it with a local ClamAV process and a validated signature
snapshot. It scales from zero on scan work or a configured meeting warm window, drains
the durable scan queue until empty, then returns to zero. Clean
results enable the existing grant checks; infected, pending, and failed assets
remain unavailable. Transient failures use bounded retries before becoming
`failed`.
Before each claimed scan it rechecks the current signature manifest and its age.
An unchanged immutable generation reuses local files; a changed generation is
fully downloaded before the serial worker switches and removes the previous
cache. Preparation failure refuses that scan and retains the existing retry
policy. Results record the generation actually prepared for that claim.
Claim, signature preparation, asset download/validation and scanning share the
configured `CLAMAV_SCAN_TIMEOUT`. Result/retry/acknowledgement use the remaining
bounded 30-second reserve within the unchanged timeout-plus-30-second lease.
A shorter caller deadline remains authoritative. Work deadline expiry refuses
clean results and records `attempt_timeout` through existing retries; the retry
delay starts when failed work finishes. A finalization deadline leaves the
message unacknowledged for normal fenced redelivery.

Clean image uploads enqueue a versioned derivative event. The event-triggered
Azure derivative Job processes one immutable asset version into stable 480,
960, and 1440 pixel JPEG variants. Variants inherit the original asset grant
and cannot be downloaded before scanning and processing complete. Queue
delivery is at-least-once; the asset ID and Blob ETag make replay and stale
events safe. Upload-session idempotency keys replay the original asset/session
instead of creating duplicate objects.

Failed scans can be requeued by the owning service. Infected scans cannot be
requeued. `GET /priv/assets/operations` exposes scan backlog and purge backlog
for operational checks.

## Deletion

Owner deletion is a soft-delete command and immediately denies download. A
PostgreSQL-leased worker removes expired staging uploads, deleted assets,
derivatives, and retained terminal scan failures. Blob deletion is idempotent
and retried independently of the database transaction.

## Azure deployment

`infra/main.bicep` provisions the internal Dapr-enabled Container App, migration
job, queue-scaled scan worker, derivative event Job, isolated Key Vault access, and scoped
storage RBAC. The manual GitHub Actions release workflow runs DB-backed tests,
builds an immutable image, applies migrations, and then replaces the runtime
and workers. The legacy `asset-scan` Job remains Manual for one compatibility
release and has no queue trigger. A failed release rolls the API back; the schema-compatible derivative
Job stays on the new immutable image so it can drain events already committed
by that revision. Complete the reviewed one-time cutover in `infra/README.md`
first.

## Application logging

`LOG_LEVEL=debug|info|warn|error` defaults to `info`; invalid values stop
startup. This controls application slog and default standard-log output.
Persisted audit records remain independent of this setting.

Failed/slow child diagnostics carry the validated request ID and fixed route
class, including private recording-package reads. Failed events also record
`context_state=active|canceled|deadline` at logging time; this is not the database
error's cause. Query lifecycle timings include rows consumption and exclude
implicit pool checkout. Raw paths, SQL and error text remain excluded.

Recording cleanup emits `recording_cleanup_start` / `recording_cleanup_phase`
with the fixed phase name, elapsed time and cancellation state. R2 bulk deletion
emits `recording_delete_attempt` for each HTTP attempt (time to response headers,
status code; zero means no response) and `recording_delete_batch` for the whole
SDK operation, including retries, body decoding and per-object failure count.
These aggregate diagnostics omit object keys, bucket names, URLs and raw provider
errors. Compare phase totals, batch totals and attempt timings before attributing
a deadline to cumulative work, retry backoff or a stalled provider request.
They do not establish the network/provider root cause or confirm physical absence
of objects; declared inventory sizes and durable purge receipts are not a storage
measurement. Existing cleanup deadlines, fences and retry schedules are unchanged.


## Progressive capture intake

Private `/priv/recording-captures` routes share the existing HLS runtime gate and
accept only the owning `hhc-web-api` caller with a human uploader UUID. Create,
declare, confirm, seal and abort use body `operationKey` receipts. GET pages
persisted per-object states; a lost PUT/confirm response can be recovered by
replaying confirm or querying status. Only declared paths can be signed, for at
most fifteen minutes and never beyond the original 24-hour capture deadline.

Confirm checks bounded R2 listing size evidence and durably queues declarations;
`queued` never authorizes playback or claims hash/media validity. Signing queued
objects is fenced. Existing signed PUTs can still overwrite staging, so only the
existing immutable-copy/hash/media validator can produce a ready package. CMS
must accept stop before forwarding seal; stop itself has no Asset mutation.
Seal requires normal end, the exact complete three-rendition inventory and every
object queued/verified. Missing objects leave intake open. Seal atomically creates
one `freezing` package using the capture ID and original expiry, and replays its
receipt. Abort fences processing claims. Recording deletion closes captures.
The recording Job repeatedly cleans unsealed terminal/expired staging keys and
expires unfinished sealed captures; ready VOD remains under normal retention.
Capture receipts allow 20,002 producer operations plus one reserved emergency
abort receipt (20,003 total), and are retained with recovery metadata.

The existing recording Job validates each closed 30-second three-rendition batch
from immutable hash-checked copies, then publishes revisioned EVENT playlists
and conditionally advances an R2 common waterline. Sequence zero remains in every
playlist; only a complete normal seal appends ENDLIST. Queued objects are never
playable. Retries resume durable publication without decoding historical media.
The existing two processing slots bound concurrency; live batches receive the
first bounded 50-second scheduling window of each Job execution.

Private progress reports the published revision. Live grants require three common
segments and expire within five minutes, capture expiry and the requested CMS
replay/retention deadline; exchange credentials expire within 60 seconds. The
Worker authorizes each request before cache and restricts segments to the current
waterline. CMS owns membership, registration and post-stop scope renewal.

Remote failed captures retain at least seven days. Background claim/cleanup work
persists authoritative failed/expired package state without a status poll; a
previously unobserved failure starts its recovery hold at first observation.
Protected capture packages are excluded before cleanup batching, so eligible
ordinary packages continue to be swept. Capture media cleanup waits
for capture expiry plus the existing worker's six-hour writer grace, grants and
leases; it never enumerates ready VOD final objects. Candidate copies and old
playlist revisions are discovered from durable metadata and removed in bounded
batches. This conservative grace temporarily retains duplicate bytes; production
cost and cadence measurements remain an integration gate.

Local synthetic HLS/DB/Worker tests are not provider or Windows OBS acceptance.
No production configuration is activated by this change.

## Live covers

CMS-only `/priv/recording-live-covers/{scope}` routes store immutable pre-live
custom uploads, shared references and immutable automatic pictures per capture.
`defaults` is the CMS settings scope; capture scopes require the exact recording
binding. Only normalized, digest-checked private JPEG output can be read.
Migration 038 adds separate jobs/references; existing ready-package constraints
remain in place. The recording worker reads only published verified 480p init
and first public fragment, examines at most five opening frames, and shares the same
two processing slots with a 30-second deadline. Optional cover failure never
rolls back the live pointer. Defaults and active captures keep independent
references; unselected images are reclaimed after 24 hours with fenced retries.
Promotion queues an immutable VOD cover: imported auto candidates preserve the
live JPEG as candidate one and use measured capture boundaries for candidates
two and three. The internal `live-auto` kind projects as the existing `auto`
contract. This adds no OBS/C1 inventory, digest or validation exception.

The additive CMS-only `POST /priv/recording-live-covers/{scope}/refresh-auto`
uses the same recording binding and response as `/auto`, with one immutable job
per five-minute server bucket. It pins the latest published public fragment,
rejects new refresh jobs after End, and rechecks public bounds before reading.
The original `/auto` remains idempotent. CMS keeps its previous selected image
until a refreshed job is ready; custom uploads and references are unchanged.
Optional covers yield to runnable validation and source jobs.

Migration 046 adds incremental live preview progress. Capture sessions expose
`previews/index.vtt` and `previews/seg-NNNNNN.jpg` through the existing media grant.
The same five-second sprites are reused at VOD promotion; only missing images
and the final index are generated. See the preview contract for bounded work,
public range projection, retention, and failure behavior.

## Broadcast media authority

Read-only R2 broadcast policy GETs use a two-second deadline including body
reads. A transient transport failure before the first response byte permits
one retry on a fresh connection after 100–300 ms of jitter, only if the parent
budget covers another two seconds. SDK retries are disabled for this GET.
A response status (including 5xx), invalid data, a partial response or caller
cancellation ends the read without retry. Conditional updates are unchanged.
`broadcast_authority_read` counts HTTP client calls as `sends` and reports
connection acquisitions per call, including transparent transport replays.

The private CMS capture-create request may supply `broadcastEpoch` to opt into
B1 media authority. The same transaction initializes a deny-all range at revision
1, with `memberState: blocked`, before capture bytes can receive member grants.
Omitting the field retains the existing C1 create, inventory, seal, and playback
behavior. B1 epoch recovery retains terminal, never-public prior epochs; it does
not replace or truncate raw C1 media.

CMS uses `/priv/recording-captures/{captureID}/broadcast-range` and
`broadcast-projection` to reconcile immutable `[startSequence,endSequenceExclusive)`
boundaries. A successful PUT has committed the DB policy and synchronously
published its conditional R2 authority object. The projection GET independently
checks the matching R2 policy and measures only the published raw timeline.
Future boundaries remain pending; the media Worker serves the verified
intersection as EVENT until the frozen end is verified. Emergency close sets
`revoked` while preserving the immutable boundaries, including a null end.

The optional private `memberState` field defaults to `blocked`. CMS sets `live`
for public capture playback, `blocked` for an unpublished archive or withdrawal,
and `vod` for a published archive. Package grants require `vod`; capture grants
and compatible capture URLs allow `live` or `vod`. Every media request reads
uncached current authority before any cache, HEAD, manifest, segment, or sprite
response, and checks the signed epoch and range revision. Failed authority
publication remains retryable and is never acknowledged as an applied policy.
Staff preview uses a separate purpose and `/captures/{captureID}/previews/{scope}`
path. Its private grant cannot be exchanged or played on member session paths.

Public HLS retains the original fMP4 segments and measured durations; no cloud
transcode is added. Normalized player time starts at zero and source bookmarks
use the projection's measured `mediaStartSeconds` origin. Auto covers select the
first public fragment; cropped preview cues and sprite checks exclude rehearsal
and post-service sequences. Raw inventory hashes, first sequence zero, and full
validation remain mandatory. Verification scheduling and processing concurrency
are unchanged.

Deploy producers and Worker authority support before enabling B1 CMS commands.
Migrations 039 and 040 retain historical epochs and admission policy. Once more
than one epoch exists for a recording, restoring the former global uniqueness
constraint requires data reconciliation; an automatic destructive down migration
is intentionally absent. Rolling back to a Worker without B1 authority checks is
unsafe while B1 media exists. Local decode, DB, and Worker tests do not establish
provider publication, deployment, or Windows OBS acceptance.

### Opt-in short-segment evaluation

`obs-hls-10s-v1` is a capture-pinned 300-frame / 10.01-second profile at
30000/1001 fps; it requires the CMS S10 opt-in supplement. Legacy captures and
CLI packages retain 900-frame validation. No existing capture changes profile.
The live and final validators count actual video packets as well as checking
CFR, continuity, IDR, SHA-256 and full decode. Normal S10 segments require 300
frames; the existing legal final-tail checks remain.

The benchmark above now reports both `frames_900` and `frames_300`. A bounded
local run on 2026-10-17 (Apple M4, three samples per case, no concurrent full
test suite) measured:

| Profile | Provider delay per operation | Three-rendition batch seconds | Media seconds / wall second |
| --- | ---: | ---: | ---: |
| 900 frames | 0 ms | 3.306 | 9.084 |
| 300 frames | 0 ms | 1.695 | 5.906 |
| 900 frames | 50 ms | 4.106 | 7.314 |
| 300 frames | 50 ms | 1.891 | 5.293 |

A smaller batch finishes sooner, but there are three times as many batches per
media hour. These samples show increased overhead per media second, not a
production price estimate. They exclude queue scheduling, API confirmation
listing, final publication, real NVENC output and viewer startup. An earlier
run competing with the full UI test suite is discarded for comparison. The
new profile still needs Windows/cloud A/B measurements before its latency and
cost acceptance can be claimed.

## Recording Event Jobs (candidate; production activation is separate)

`ASSET_RECORDING_EVENTS_ENABLED` defaults to false. With it off, the existing
scheduled recording worker and producer contracts retain their behavior. The
additive `recording_event_wakes` migration adds three operational dispatch rows;
it carries no media bytes or user identifiers. Existing durable work tables are
the outbox: producers never lock dispatch rows or emit one event per fragment.

When enabled, the API's leased dispatcher probes the **same readiness predicates**
as the existing media claims and sends at most two outstanding lane admissions.
Queue messages only wake the database-owned work. Repeated/stale messages cannot
start the same owner twice; Queue pop receipts and DB ownership are renewed during
long processing. The existing two global processing slots remain authoritative
across every lane. `maxExecutions` is not a global container concurrency guarantee.

The candidate worker modes are `live`, `processing`, `preview`, and `maintenance`;
`legacy` remains the default rollback mode and refuses to run when event mode is
enabled. Media Event Jobs use `minExecutions=0`, visible-message scaling, and one
execution target per lane. Live supports target 1.5 CPU/3 GiB or 2 CPU/4 GiB through
`RECORDING_LIVE_CPU=1.5` or `2`; its staged default remains 4 CPU/8 GiB until the reviewed
rollout selects the reduced tier. Processing is a candidate 2 CPU/4 GiB;
previews are a candidate 1 CPU/2 GiB. Each reduced tier can be reset
to 4 CPU/8 GiB independently of trigger mode. No validation or image-quality
parameter changes with the tier. The hourly maintenance candidate is 0.5 CPU/1 GiB,
bounded to five minutes, and invokes no FFmpeg processing.

Live owns capture thumbnails and live covers, including custom/default covers
before input starts. It drains eligible auxiliary work after each media batch
and before idle exit; existing SQL priority and the two global slots still gate
claims. Preview owns VOD covers and ready-package thumbnail finalization.
Stop/seal keeps capture thumbnails eligible through freezing/validating. Once
the package is ready, VOD waits for an admitted live preview lease to finish or
expire, then resumes durable progress and immutable per-segment receipts.
The worker checks the live preview claim, slot and optional event owner
before each conditional pointer PUT and again before committing progress.
A PUT already accepted by storage can precede a failed database commit.
Retrying the same immutable preview reconciles progress without replacing a
newer pointer. Ten-second image sampling does not set event frequency. See [the handoff and resource verification](docs/reviews/recording-live-handoff-2026-10-25.md).

### Event live worker recovery

`ASSET_RECORDING_LIVE_OWNER_MODE=session` remains the default. Apply migration
059 before deploying the updated API and workers. It adds operational state only.
Keep session and event elections separate, draining the active mode before
switching. Both modes retain the existing two processing slots.

An event admission uses a one-second database lock timeout. After a rollback
on SQLSTATE 55P03, the worker verifies the same active generation and tries one
unlocked alternative capture within the admission deadline. The fallback
checks up to 16 alternative owners with nonblocking locks before taking row
locks. Lease checks, heartbeats and commit errors remain authoritative.
The shared dispatcher uses a transaction-local five-second idle timeout and
a ten-second statement timeout so a frozen API releases the dispatch lock.

The worker tracks retryable failures per capture until its published sequence
advances or its end playlist is published. On the fourth failure or a failed
retry at least 30 seconds after the first, the event worker stops admission,
drains siblings and settles its wake. Before filling each free slot the worker
checks queued completions for a handoff. A replacement can process other captures
while this one backs off in five-second increments up to one minute. Another
handoff for the same stalled publication is suppressed for five minutes. No
input, validated short tails awaiting seal and standalone repairs do not
consume the handoff budget. A repair that blocks a publishable segment or
ENDLIST counts toward the four-failure limit. Only the seal reopens a decoded
short tail, even if another segment arrives. While waiting for the seal it
does not preempt previews, covers or audio. These thresholds govern retries
and do not guarantee an end-to-end recovery time.

`recording_live_acquired` marks election. For an admitted event Job, the single
`recording_live_handoff` summary follows settlement or cancellation. It separates
`shutdown`, lease loss (`lost`), `queue_failed`, watchdog `stalled`,
`retry_handoff` and ordinary outcomes. A retry handoff acknowledges only after
successful fenced release. Queue visibility or DB heartbeat failure cancels
work without acknowledgement.

Stable media uses source-conditional R2 COPY. An in-flight copy can land late
at the same destination. Each publisher checks its validated declaration
(path, size and SHA-256) against the capture before copying the server-owned
attempt. This preserves byte identity without rereading destination media.
Playlist immutability and the monotonic pointer fence remain separate. Deletion
blocks new claims and commits. Cleanup honors existing writer and playback
grace periods and revisits declared keys daily to remove late copies. Verify
delayed COPY and cleanup against the provider before activation.

If a capture becomes terminal during live validation, the worker joins its
in-flight work and rechecks durable terminal authority before releasing only
that claim. It logs `recording_live_claim_cancelled` and continues other work;
active-capture conflicts and cleanup failures still propagate. This cleanup
does not reopen the capture or advance its publication watermark.

Normal retry/lease recovery is handled by the running API dispatcher and Queue
visibility, not hourly maintenance. Keep API min replicas >=1 while this dispatcher
is active. If no media is ready the API performs bounded readiness probes; it does
not start a heavy Job. Cloud execution starts, Queue requests and database load
still belong in cost accounting.

Worker cancellation covers initialization as well as claimed work. Recording
maintenance uses its existing five-minute application budget from before DB
setup; other recording modes have a 355-minute cooperative invocation budget
inside the unchanged 360-minute platform limit. Media attempts retain their
330-minute deadline. Queue receive/admission and completion/acknowledgement each
share a ten-second control budget; that context is never used for media work.
Timed-out unfinished work remains unacknowledged for the existing fenced retry.
Retention handles SIGINT/SIGTERM and uses a fourteen-minute cooperative budget
inside its existing fifteen-minute Job. Both commands defer DB close on return.
These bounds do not certify a global count of starting, idle or draining PG
pools. See [the lifetime evidence and remaining gates](docs/reviews/asset-worker-lifetime-2026-10-20.md).

Provision and activate using the reviewed Bicep/release path only. See
[the implementation plan](docs/superpowers/plans/2026-10-18-recording-event-jobs.md)
and [the candidate handoff](docs/reviews/recording-events-candidate-2026-10-18.md).

### Bounded API diagnostics

The HTTP server emits local `database/sql` pool statistics every 15 seconds
(`db_pool_summary`) and one fixed-schema `media_stage_summary` every 120 seconds
through the existing console logger. `LOG_LEVEL=warn/error` suppresses these
Info summaries; missing records must not be interpreted as zero errors.
No collector, provider query, per-request log or exported ID is added. Requests
only update an in-memory fixed-size aggregate; the logger runs separately.
Shutdown cancels the loop and waits at most one second for a blocked console
sink. Normal cancellation exits the loop; there is no final flush guarantee.

Stage `schema=1` encodes `rows_json` as a JSON matrix with these ordered rows (indices are stable):

| Index | Stage |
| --- | --- |
| 0 | Grant broadcast-epoch SQL |
| 1 | Grant remote authority read (outside transaction) |
| 2 | Capture BeginTx (pool acquisition plus transaction setup) |
| 3 | Capture owner advisory-lock SQL |
| 4 | Capture FOR UPDATE SQL |
| 5 | Capture callback, including grant policy/signing where applicable |
| 6 | Capture commit |
| 7 | Broadcast projection SQL |
| 8 | Broadcast projection remote authority read |
| 9 | Broadcast projection reuses prefetched authority (count, not cache latency) |
| 10 | Capture live-progress FOR UPDATE SQL |

Each row is `[count,error,cancel,sum_ms,max_ms,le10,le100,le1000]`.
Buckets are cumulative; cancellations/deadlines are also included in errors.
`count-le1000` counts durations above one second. Counts cover completed stages,
not all admitted operations or in-flight work; projection validation following
its reads can still fail. Capture stages are shared with non-grant callers and
callback time can overlap projection time. Do not sum nested durations or label
SQL elapsed as exact PostgreSQL lock wait. No request-level correlation is
claimed. Counters reset at each summary; pool wait counters are interval deltas
with a fresh baseline on process start. Use revision/replica log metadata for
attribution. DBStats wait means connection-pool wait, not row-lock wait.

Tests bound each stage line to 2,048 bytes and each pool line to 512 bytes.
At these intervals the incremental raw-log budget is at most 4,423,680 bytes/day
per API replica (35,389,440 at eight replicas), excluding platform envelopes,
indexing and existing logs. No detailed slow/error samples are emitted. Console
backpressure can delay summaries; actual intervals are logged, and absent data
is a telemetry gap. This does not change Application Insights caps, retention,
alert delivery or release configuration. Worker binaries do not start this loop.

### Recording authority transition evidence

After successful PostgreSQL commits, `recording_authority_committed` records only
first recovery activation, first idle cutoff, and explicit range revocation. A
replayed transition, callback rollback or failed commit emits none. These events
are independent of trace sampling, not durable audit. No capture/recording/user ID,
URL, credential, object path, SQL argument or error text is included.

`capture_ref` is SHA256 of `hhc.recording.capture.v1` + NUL + the canonical
32-lowercase-hex capture ID (no UUID hyphen conversion). It is stable, linkable
operational metadata, **not anonymous**; existing log access and retention apply.
Another service must deliberately use the identical algorithm to correlate it.
Validated version00 `traceparent` supplies trace/parent-span IDs even with sampled=0;
missing/invalid context logs null. This does not create a span or prove a complete
CMS/OBS trace. The header is correlation data, never authorization.

The existing diagnostics reporter drains at most16 events per15-second DB tick
from a fixed32-slot queue; no new goroutine, collector or request-time sink write.
Each text/JSON event is tested below1KiB (nominal ceiling64KiB/minute/replica from this
channel, usually three records per capture; ticker scheduling can bunch a pending tick). Existing two-minute cadence emits
`recording_authority_delivery` with written, queue_dropped, write_failed and
filtered_or_shutdown counters. Info-level filtering can suppress both events and
summary; `written` means the local handler accepted it, not collector ingestion.
A stalled sink cannot block request enqueues; it can delay all reporter output.
Existing bounded server shutdown remains, with no guaranteed queue flush.
Commit-to-enqueue crashes, saturation, shutdown, collector failure and ingestion
caps can lose evidence. Durable PostgreSQL authority remains the source of truth.

Migration advisory-lock acquisition and cleanup failures discard the physical
connection. Unlock uses a detached five-second context, reports cleanup errors
and completes before the CLI exits; application facts and published migrations
are unchanged. Local fault tests cover acquisition, unlock errors and a stalled
unlock, using only disposable PostgreSQL.

Active recording grants read a narrow capture projection and only extend the locked live read-grant deadline. They keep owner/revocation/deletion fences without loading producer receipt/object history or rewriting the capture row; terminal/package/recovery paths retain full lifecycle handling.

## Private bulletin illustrations

The CMS-only `GET /priv/assets/{assetID}/bulletin-illustration` requires the exact
`issueId` and `checksumSha256`. Every request checks the authenticated owner,
private `cms.weekly.image` namespace, source-illustration purpose/locale, deletion,
completed upload, clean scan, size and processing state before an ETag-bound Blob
read. It performs no grant writes and never permits PDF/general owner downloads.
Responses remain `private, no-store`. Release this additive route before the
coordinated CMS client; no public routing, media lifecycle or runtime activation
is changed here. Tracking: https://github.com/HallelujahHomeChurch/hhc-web-api/issues/339.

## Application probes and dependency monitoring

Readiness checks local application initialization only; it never pings PostgreSQL
or Dapr. A transient dependency outage therefore does not remove an otherwise
responsive API replica. Existing startup configuration/schema checks and all
request authorization, persistence and payment safety remain authoritative.
Readiness is not a database, media, payment or end-to-end acceptance test.

One process-owned monitor samples `db` and `dapr_outbound` every 30 seconds.
It emits `dependency_health` on initial observation, outcome transitions and
five-minute heartbeats, including healthy baseline/recovery. Each dependency has its
own two-second deadline; checks are sequential and cannot overlap. DB records
separate `acquire` from `ping` failures and include pool counts. Dapr uses only
loopback `/v1.0/healthz/outbound` when `DAPR_HTTP_PORT` is set, with
`DAPR_API_TOKEN` if present; redirects are rejected. Missing dependencies are
reported as `not_configured`, not healthy. Outcomes are bounded to `ok`,
`deadline`, `cancelled`, `unavailable`, and `not_configured`; raw errors, DSNs,
tokens, response bodies and request data are never logged.

The monitor is cancelled and joined on shutdown before closing the DB.
Keep `LOG_LEVEL=info` to retain healthy heartbeats; an absent heartbeat for an
expected active replica for 6 minutes means monitoring is missing/stale, not
healthy. Correlate platform replica lifecycle before alerting on a stopped
replica. No alert resource or production configuration is changed here.
For release acceptance, check these dependency events plus a representative
protected request; a green readiness probe alone no longer proves DB health.

These periodic checks can miss shorter outages and do not attribute a particular
request failure. Pool wait counts are lifetime totals, not per-request latency.

Dependency probes still sample every 30 seconds. `dependency_health` logs the
initial result, each outcome transition, and a five-minute heartbeat per dependency;
unchanged samples do not emit another event. Missing/stale heartbeats are unknown,
not healthy. Allow six minutes for heartbeat detection on expected active replicas.

HTTP diagnostic correlation accepts one bounded request ID and one valid W3C
version-00 traceparent (flags 00/01); malformed values are replaced (ID) or omitted (trace).
Response IDs and named-client diagnostic context agree. Caller audit headers
remain independently validated; generated diagnostic IDs never establish audit
actor provenance. Background audit dispatch does not reconstruct a request trace.

## Background resource release recovery

The owner release updates the scan App and existing scan, signature-refresh,
derivative and optionally retention Job definitions as well as the API.
The existing `asset-scan-warmer` Job is captured separately for cutover recovery;
after the scan worker cron rules are verified the release deletes it once (see
[infra/README.md](infra/README.md#meeting-warm-windows)).
Before migrations or runtime deployment, `worker-release-rollback.py capture`
saves their prior immutable images and Job template/trigger configuration, plus
the scan App's ready revision. The subscription comes from the existing release
context; warmer bindings are checked against the existing identity, environment,
Operations audience and scan queue. It rejects missing resources and unreviewed literal
configuration rather than creating an incomplete recovery checkpoint. This path
supports the existing resource inventory, not first-time provisioning.
Failure or cancellation recovery first settles this run's exact named ARM runtime
deployment and the owned resources' update states. A bounded settlement failure
refuses rollback rather than racing pending writes; the full private checkpoint
and redacted recovery summary remain available. No recovery runs for an
unstarted deployment unless a captured recording schedule was already paused.
The media function restores its previous deployment only after a possible write.
GitHub runner loss or its five-minute cancellation termination limit can still
interrupt recovery; a cancelled run alone is never evidence of successful rollback.
See [GitHub cancellation](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-cancellation)
and [Azure deployment cancellation](https://learn.microsoft.com/en-us/rest/api/resources/deployments/cancel).

For a non-production cancellation proof, manually dispatch CI on the reviewed
branch with `cancellation_fixture=true`, wait for `CANCELLATION_FIXTURE_WAITING`,
and cancel only that owned run. Require `RUNTIME_DEPLOYMENT_SETTLED` followed by
`CANCELLATION_FIXTURE_RECOVERED` in its logs. This fixture uses synthetic local
state and a mock Azure executable with only contents-read permission; it has no
production credentials or provider access. Normal full PR CI remains a separate
required gate.

Capture stores the complete validated snapshot in the private Azure deployment
parameters/outputs `worker-recovery-<run>-<attempt>` with an empty resource list; checkpoint
failure stops before runtime mutation. The runner keeps its mode0600 snapshot
for immediate recovery. Public failure artifacts contain only resource names,
immutable images, trigger types and the private checkpoint name, never full
configuration values, identity bindings or secret references. Keep the private
deployment record available through the compatibility window.

On runtime failure, an independent recovery step attempts every captured Job and
the scan App even if the API/recording rollback failed. Job definitions are read
back; the scan App must reach the exact recovery revision and previous image.
Recovery never stops or replays Job executions: existing executions can retain
new code until they finish. The separate recording topology recovery remains
responsible for its five Jobs and safe drain. A failed resource recovery keeps
the release failed and retains its public recovery summary for seven days.

This is not an atomic infrastructure or data rollback. Migrations and completed
business writes are not reversed; App-scope identity, secret references, Dapr,
registry and RBAC changes still require a reviewed inverse configuration through
the owning writer. Only the explicitly captured retired warmer can be recreated;
other missing prior resources fail closed. Run `python3 scripts/test-worker-release-rollback.py` and
`bash scripts/test-release-workflow.sh` for the focused recovery checks; CI keeps
the full existing verification suite.

### Shared infrastructure release ownership

Normal Asset releases reference the central `azure-infra` Key Vaults and six
managed identities as existing resources: runtime/migration vaults, ACR pull,
runtime, migration, scan, signature-refresh and derivative identities. They do
not redeploy those shared resources. Existing identities, secret references,
role assignments and workload permissions are unchanged.

The retained (now unused) scan-warmer identity, six recording event/poison queues, and isolated
recording-source storage/lifecycle/Defender/RBAC are not currently managed by
central Terraform. Asset remains their owner; the separate recording-source
workflow retains its explicit preview/apply approval. They must not be changed
to assumed central resources before reviewed import and no-op ownership proof.
The ordinary release continues to disable shared-infrastructure and permission
provisioning flags. This source change does not detach state or delete resources.

## Application traces

The API exports OpenTelemetry server spans and fixed-endpoint internal Audit
client spans when the existing managed `OTEL_EXPORTER_OTLP_ENDPOINT` is present.
No new credentials are needed. Without an endpoint, existing HTTP correlation
continues and application span export stays disabled. `OTEL_TRACES_SAMPLER_ARG`
sets root sampling between 0 and 0.1, defaulting to 0.01. Remote sampled parents also pass through this
local ratio; remote unsampled parents remain unsampled and local sampled children
keep their decision. Incoming remote spans may therefore be dropped by sampling
while their trace IDs continue to propagate. This is not a hard export quota. Health/readiness
probes do not create spans.

Spans contain only fixed operation names, bounded HTTP methods/status codes and
fixed transport error categories. The existing normalized diagnostic request ID
is added as `hhc.request_id` only when it is exactly 32 lowercase hex characters,
allowing Gateway lookup even when the API creates a new root trace. Diagnostic
events prefer the active application trace/span and retain legacy context as a
fallback, without changing persisted audit provenance. URLs, headers, object IDs, payloads, peer
addresses and raw errors are excluded. Export buffering is bounded and failures
do not fail application requests. Streaming interfaces and HTTP cancellation are
preserved. Audit transport spans end once at response-body EOF or Close and classify body
read/close failures without raw error text; existing cancellation/deadlines remain
authoritative. Durable outbox attempts start independent traces when no live parent
exists. Audit provenance is unchanged.

Scan, derivative and recording workers/Jobs, storage SDK calls, queue continuity
are not instrumented by this API change.
No queue payload or schema is changed. A local collector test proves export;
production ingestion and cross-service parent/child acceptance require a released
revision and independently queried telemetry.

The Go SDK makes the same deterministic decision for the same trace ID and ratio
at each API, avoiding a separate 1% probability at every Go hop. An independently
sampled 1% Sentry frontend combined with this 1% Go ratio has a theoretical
complete-chain intersection around 0.01% under independent uniform sampling,
not a guarantee. Cache hits, unsampled parents and async boundaries still affect
which network spans exist. This change does not alter frontend sampling.

A caller that repeatedly chooses a selected trace ID can force 100% sampling for
that traffic. The ratio therefore cannot enforce a hard 1% resource quota.
The platform coordinator owns quota review in the next cost-assessment phase;
this slice deliberately retains standard deterministic SDK sampling.

Recording maintenance takes one bounded, invocation-local object listing per
owner staging/final prefix and intersects it with the reconciler's declared,
authorized keys. Purged attempt receipts therefore do not generate repeated
empty delete calls. The list cannot authorize undeclared or cross-owner deletion;
listing failure leaves the durable retry pending. Each new invocation refreshes
the listing to preserve late-write sweeps. `recording_cleanup_inventory` reports
only object/page counts and elapsed time. Source-attempt and cover cleanup retain
their existing paths. Listings stop after 100 pages per prefix and never extend
the existing cleanup deadline.

## Optional recording audio

Ready transitions enqueue a bounded `aac-hls-v1` derivative independently of video
publication. The recording preview lane uses existing fenced processing slots,
finite retries and validated immutable package fragments; it copies AAC-LC into
MPEG-TS HLS without re-encoding. Original package inventory/media is unchanged.

The private package status has optional `audio: {version, state, playlistPath?}`.
Only ready audio exposes the exact relative `audio/aac-hls-v1/index.m3u8` path.
Member-media accepts that playlist and exact `seg-NNNNNN.ts` children under the
existing package/session cookie. One-hour grant limits, broadcast ranges,
revocation and per-request authorization before cache reads remain unchanged.
Audio is VOD-only; consumers must omit activation until producer release/smoke.

Migration049 creates empty state/attempt tables. It does not enqueue old ready
packages. The released migration executable's `--recording-audio-plan` flag
performs counts and input-byte/duration/segment estimates only, without running
schema migrations or scheduling work. After explicit approval of that preview,
`--recording-audio-apply --recording-audio-limit=1` can enqueue an approved
one-package pilot. The apply-only limit accepts 1..100 (default 100) packages per
invocation without resetting any existing audio state. Neither flag implicitly
runs migrations. See [audio operations](docs/recording-audio.md).

After fixing a failed derivative's cause, `--recording-audio-retry-plan=<packageId>`
previews that one failed package's source digest, last claim and cost inputs.
Only after approval, use `--recording-audio-retry-apply=<packageId>` with
`--recording-audio-last-claim=<lastClaim>` from that preview. This allows exactly
one additional attempt through the existing worker and retains every attempt
record. Repeating the same apply is rejected, including after that attempt fails.
Changed, expired, deleted, revoked or non-failed sources are ineligible. These
operations do not run migrations or change the original video.

### Failure diagnostics and sampling

Private ingress honors the edge's sampled/unsampled trace decision; new roots retain
the existing bounded sampling rate. The public edge must own sampling admission.
Server and internal-client failures (HTTP 400+, transport/body errors, handler
panics) and operations taking at least two seconds emit fixed-field diagnostics
independently of span sampling. Trace/span IDs join the records when a valid span
context exists; URLs, headers, error text and business payloads are omitted.
SDK exporter errors are counted cumulatively with at most one safe log per minute.
These logs are best-effort operational evidence, not durable audit or tail sampling;
process crashes, sink failure and SDK queue loss can still lose evidence.


Runtime PostgreSQL diagnostics retain failed or >=250ms connection establishment,
session reset, and `db_query_lifecycle` outcomes without SQL, arguments or raw
errors. Query lifecycle includes result consumption/closure, not only PostgreSQL
execution time. Runtime-owned 15s global pool-pressure records report wait deltas
or >=90% in-use occupancy and flush at shutdown; Asset API retains its existing
pool summaries. Global counters cannot assign a wait to an individual request.
Migrations retain unwrapped driver connections.

Runtime sessions use `CONTAINER_APP_REVISION` as PostgreSQL `application_name`:
ASCII names <=63 bytes are exact; longer names use first46 bytes plus a hyphen and
the first16 hex digits of SHA-256. Nonprintable/non-ASCII names use `revision-`
plus that hash. Without the Azure variable, configured application names remain
unchanged. This identifies new revision sessions; it does not identify legacy
untagged sessions or prove a rollout has drained them.

## Runtime environment updates

Edit `infra/runtime-env.json` for runtime-only configuration. Values use
`{"value":"20"}`, existing secret bindings use `{"secretRef":"name"}`, and
`null` removes a variable. Never put secret values in this file. `RELEASE` is reserved for
immutable artifact identity and cannot be overridden or removed in this manifest. Keep owned keys
and use null for removal; a key deletion is rejected before deployment.

A manifest-only PR skips application verification. After merge, a lightweight routing job selects a serialized
configuration job that reconciles owned env using the complete serving template; it
runs no build, scan, migration, or smoke suite. Existing deployment enablement
and identity boundaries remain in force. Mixed source/config changes use the
ordinary release, which reads this same manifest. Configuration does not create
missing resources or start Jobs. Build-time variables still require a build.

Normal releases load the latest merged runtime manifest under the release lock
before preview and deployment. The workflow records its Git blob separately from
the immutable application image source, so an older queued release cannot restore
old settings. Mixed changes follow the existing owner release path filters;
when the other paths do not trigger an owner release, the env job owns deployment.

Runtime configuration recovery: revert the manifest values in a reviewed PR and
use the same environment-only release. For an authorized emergency, use this
repository's existing healthy-revision rollback, then reconcile the manifest
before the next release. Application images and database migrations keep their
existing recovery contracts; configuration rollback never down-migrates data.

Pure Markdown-only changes (`**/*.md`) do not trigger automatic release workflows.
Non-Markdown configuration and mixed source changes retain their existing gates.
PRs retain the required `verify` check; Markdown-only PRs use classification only.
Public grant revocation retains the grant update and audit outbox in one
transaction. User delegation keeps its supplied user provenance. The receiver
may derive the fixed Account maintenance principal only from the authenticated
Account caller and only for Account-owned `account.avatar` grants; incoming
actor-type headers are ignored. Missing/invalid source and enqueue failures stay
fail-closed with the existing HTTP/error contract. Deploy Audit first, then this
receiver, then the Account caller. No background work is replayed or repaired.

Failure and >=2s request summaries retain fixed route/phase counts and total/max
work independently of trace sampling. Per-query 250ms logging remains; shorter
queries also accumulate. Actual Azure and R2 download SDK attempts/retries,
metadata/response and body completion/interruption are measured without reading
ahead or taking ownership away from the caller. Work may overlap: connect/reset
are connection children, and storage body overlaps stream copying. Never add
these totals as request wall time or infer exact remote processing. Implicit
SQL checkout remains explicitly unmeasured. No pool, retry or timeout changes.

### Member passport photos

Account owns the member version, purpose, verification, authorization, key
envelope, audit and cleanup. No event registration is required. Only the exact
Account caller on private HTTPS can invoke `POST /priv/assets/passport-photo`.
The handler is registered only with the existing Azure assets container,
the pinned private Account origin, its dedicated callback credential and the
Account allowlist. Local storage, development headers, Dapr and ordinary
asset permissions cannot authorize this operation. The standard workload
verification policy remains in force.

Account sends `X-HHC-Caller-App-Id` and one `X-HHC-Passport-MAC` containing
the lowercase hex HMAC-SHA256 of `passport-photo/v1`, one line feed and the
exact JSON bytes, keyed by the ASCII bytes of the existing private service
token. The unescaped JSON fields are canonical UUIDs `subjectId`, `version`,
`grantId`, and an `action` of `upload`, `view` or `delete`. Only upload includes
`imageBase64`. Upload and view also carry the request-scoped 32-byte
`wrappingKey`. Both binary values use unpadded base64url. Never trace or log
bodies, MACs, credentials, keys, or image data.

Asset rechecks just the four grant fields over the private Account endpoint
`/priv/account/v1/member-profile/passport-photo/check` using the existing
Account service headers. A successful upload or preview requires three
decisions and deletion requires one. Each must return only a live Unix
seconds `expiresAt` no more than five minutes ahead. The complete operation
has a 15-second budget and one concurrent request per replica.

This dedicated channel does **not** run antivirus scanning. Ordinary uploads
keep their existing ClamAV requirements. Accept only baseline single-scan
JPEG or non-interlaced PNG with at most 8 bits per channel, 2400 pixels per
side and 2 MiB input. Require upright orientation, decode once, remove
metadata by re-encoding to JPEG and cap the result at 2 MiB. No original
is persisted. Each photo has a fresh AES-256-GCM data key. The per-version
key from Account wraps that key with AES-256-GCM and a random nonce. Both
layers authenticate the subject and version. Account retains the durable
wrapped version key. Asset has no key registry or separate database table.

Only ciphertext is stored under a hashed private key with conditional
creation. There is no grant, public URL, ordinary asset row or derivative.
Account reserves the version before upload and activates by compare-and-swap.
Reconcile ambiguous writes and retire access before retrying exact-version
deletion. A zero-byte replacement prevents any delayed upload from recreating
a retired version. The storage account's recovery window still applies.
Private responses disable caching. Preview returns only the normalized
`imageBase64`. Other successes return an empty JSON object.

Run `go test -race ./internal/privateimage ./cmd/passport-pilot ./internal/httpapi`
and `go test ./internal/privateimage -run '^$' -bench BenchmarkMemberMaxPNG`.
Verify private Account callbacks, version retirement and the storage recovery
policy separately before live acceptance.

### Synthetic Account photo trial (loopback only)

Run `GOMAXPROCS=1 go test -race -p=1 ./cmd/passport-pilot ./internal/privateimage`.
For a paired test, build `go build -o ./bin/passport-pilot ./cmd/passport-pilot`
and pass the absolute binary path as `TEST_PASSPORT_ASSET_BINARY` to Account's
`TestEncryptedPassportPhotoFlow` with its disposable test database. The harness
starts the binary with generated fixtures and a fresh shared secret. Standalone
`go run ./cmd/passport-pilot` requires these four process-only inputs:

- `PASSPORT_PILOT_LISTEN` must be `127.0.0.1:<port>`.
- `PASSPORT_PILOT_ACCOUNT_ORIGIN` must be `http://127.0.0.1:<different-port>`.
- `PASSPORT_PILOT_TOKEN` must be a dedicated random 32-byte secret in lowercase hex.
- `PASSPORT_PILOT_IMAGE_SHA256` lists 1–8 comma-separated lowercase SHA-256
  digests of generated test images. Never supply real images or credentials.

Only `POST /priv/assets/passport-photo` is available. Both directions use
JSON and the dedicated bearer. The request carries canonical UUIDs `subjectId`,
`version`, `grantId` and an `action` of `upload`, `view` or `delete`. Only upload
includes `imageBase64` (unpadded base64url). Original and normalized JPEG sizes
are each limited to 2 MiB. A successful view returns only `imageBase64` with a
normalized JPEG. Other successes return `{}`. Errors have empty bodies with
403 for denial, 422 for rejected input or 503 for unavailable/busy service.

The vault posts the same four grant fields without image data to
`/priv/account/v1/member-profile/passport-photo/check` three times on successful
upload/view and once for delete. Each 200 JSON response must contain only
`expiresAt` in Unix seconds, in the future and within five minutes.
Account reserves versions before upload, activates by compare-and-swap and
retries exact retired-version deletion, including interrupted transfers.

The trial uses a synthetic digest allowlist and an ephemeral process key.
It never accepts a member wrapping key. A single worker keeps at most 32 immutable
versions including deletion markers, in memory only. The process exits after
30 minutes. Discard paired test state when it exits. The command is absent
from release images and provides no durable storage or real malware verdict.
