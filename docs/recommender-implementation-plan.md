# Recommender implementation plan

Status: **P01–P10 implemented on `feat/recommender`**, including the local inference
rework (Shieldstral guard and Qwen3.5-9B on vLLM under LLMKube,
[section 9](#9-local-inference-rework)). Release gates 2–3 (model evaluation on private
data, cluster rollout) remain operator work. See [section 8](#8-implementation-status).

The [design](recommender-design.md) defines policy and provider choices.
This plan incorporates the revised boundaries: **the recommender manages two global
Immich tags; the existing sync engine owns Skylight delivery; operations use an
OpenAPI control plane in the running cluster deployment, not new CLI subcommands.**

## 1. Delivery strategy and scope

Deliver reviewable PRs and four usable milestones:

1. **API and candidate reflection:** live job/status endpoints and private Swagger UI,
   resumable discovery, candidate tag management, no publish-tag changes.
2. **Analysis and preview:** single-VLM/cascade evaluation, explanations and
   deterministic global plans through the API.
3. **Controlled tag publication:** approved adoption/apply, durable publish-tag projection,
   and existing-sync safeguards; no second delivery engine.
4. **Automated operation:** new-photo webhooks, polling recovery, weekly selection changes,
   calibrated models, cluster runbooks and observability.

Use `feat/recommender-<slice>` PR branches and the existing required `test` CI check.
Preserve existing design/README changes. Planning does not authorize inference calls,
remote tag adoption, photo deletion, deployments, commits, or PR creation.

### First-release scope

- `Skylight/Candidates`: metadata-qualified pool, including pending/held/AI-rejected
  photos; never a sync selector. Detailed decision state stays in the API.
- `Skylight/Publish`: one global safe selected set, default target 200, read by existing
  `IMMICH_TAGS` selection for every configured frame. No recommender per-frame tags.
- Both tags support `create` or `require-existing`; nonempty adoption is previewed
  and approved. Never delete tags/assets or alter unrelated memberships.
- Authenticated `/api/v1`, durable asynchronous jobs, served OpenAPI and bundled
  Swagger UI in the first milestone. A small dashboard is optional follow-on work.
- Initial/resumable sweep, any/all recognized people, mandatory content/safety gates,
  quality/engagement, diversity, weekly rotation, residence and repeat cooldown.
- OpenAI-compatible VLM adapter; test an explicit OpenAI snapshot and local pinned
  Qwen/vLLM profile. Ollama is another separately verified profile, not universal
  compatibility. No implicit cloud endpoint or cloud escalation.
- Local Shieldstral policy classifier (genitals, sexual activity, plates) on stock vLLM
  under LLMKube, scoped evidence and fusion; shadow evaluation before required-stage
  promotion.
- One Go daemon/SQLite writer; no broker/vector DB or GPU runtime inside the Go image.

Native Gemini/Anthropic, managed moderation services, provider asynchronous Batch and
extra classifiers are explicit follow-on slices. **Local batch scanning does not require
provider Batch API support.**

## 2. Boundaries and core decisions

### Who owns what

| Component | Owns | Must not own |
|---|---|---|
| Recommender | Discovery, analyses, global selection/history, candidate/publish desired membership, tag outbox | Skylight credentials/client, message IDs, upload/delete calls, per-frame selection |
| Tag projector | Dedicated tag IDs/adoption, bounded membership diffs, outcome/readback, completed generations | Whole-library tag rewrites, unrelated tag deletion, inference on HTTP request path |
| Existing sync engine | `IMMICH_TAGS` selection, frames/auth/renditions, remote messages, per-frame delivery/recovery | Its own competing recommender policy or inference prompts |
| Control API | Auth/validation, job admission, idempotency, approvals, status and audit | Direct HTTP-handler inference/tag loops, hidden uploads, raising provider limits |
| Guard/VLM inference services | Scoped image observations and provider request IDs | Immich/Skylight credentials or selection/tag mutation |

Run recommender and sync in one process initially: shared state enables completed
projection snapshots, approval/rendition checks, urgent revocations and delivery-lag
status. The recommender remains independently testable with only Immich/inference
fakes. A standalone tag producer driving an unmodified external sync is not the
hardened first-release contract.

### Current repository implications

- Retain Go 1.27, stdlib HTTP/JSON, modernc SQLite migrations, Prometheus/OTel, cgo-free
  daemon builds, and existing `run`/`sync`/`frames`/`version` CLI compatibility.
- Extend `internal/immich/client.go` with tag membership and people/detail operations;
  use exact full tag paths and persisted IDs, not ambiguous name-only resolution.
- Keep `internal/sync/sync.go` as the delivery engine. It currently deletes unselected
  photos after uploads even if replacements fail, so managed-tag safe-removal changes
  are required there. Do not create `internal/delivery` or a second Skylight executor.
- Audit go-skylight library retries/auth replay before relying on remote-write safety.
  Unknown acceptance is not a definite failure; a local transaction is not exactly-once.
- `state.Open()` migrates/writes; one SQL connection does not exclude a second process.
  Acquire an OS-held writer lock before migrations. Normal operations use the live API,
  so operators do not stop pods and execute competing recommendation commands.
- Keep environment/mounted files as config/credential source of truth. The API
  manages jobs/approvals/scoped pauses, not arbitrary config or secret editing.

### Proposed package/artifact layout

```text
api/openapi.yaml                versioned contract and security/error definitions
internal/server/                listeners, auth, request validation, docs and handlers
internal/api/                   generated types/bindings and operation DTOs, if useful
internal/recommend/             policy, discovery, workers, planner, scheduler, tag projector
internal/inference/             VLM adapter, scoped specialist adapters, schema
internal/media/                 shared sanitized rendition/digests/views
internal/immich/                people/detail/search/tag membership client
internal/state/                 SQL repositories, locks, migrations and transactions
internal/sync/                  existing delivery + managed-tag gate/journal/status
internal/metrics/               aggregate inference/tag/sync/API telemetry
deploy/kubernetes/inference.yaml LLMKube models, vLLM services, model pool and router
web/docs/                      vendored/bundled Swagger UI assets (no CDN)
schemas/                       pipeline, observations, specialist contracts
```

Inject clocks, clients and deterministic seeds; keep planner/policy pure and SQL in
state repositories. Generated bindings do not replace runtime semantic validation.
Pin the OpenAPI generator/validator and Swagger assets; record licenses and make
regeneration deterministic in CI. Choose an OpenAPI version supported by that toolchain
(prefer 3.1 if validated, otherwise explicitly document supported 3.0 constraints).

Consumer-owned interfaces should express `AssetSource`, `TagMembershipStore`,
`StageAnalyzer`, `GlobalPlanner`, and read-only `SyncStatus`/sync nudge.
There is **no recommender FrameDelivery interface**. Global plan metadata may annotate
rotation pairs or revocation reasons; only sync turns them into per-frame operations.

## 3. API-first contract

Implement the route inventory in design section 6, not a new shell command for every
operation. HTTP handlers authenticate/validate/admit work, commit a durable operation,
and return promptly. Workers perform the actual work.

### First API surface

- Reads: status, people, candidates/explanations, tags/drift, plans, jobs and
  existing-sync delivery status. Page/filter collections with bounded queries.
- Jobs: scans, bounded analyses/calibration, plan previews, approved plan
  apply/tag adoption, reconciliation, cancellation, scoped pause/resume.
- `/openapi.json` and `/docs`: private OpenAPI + bundled Swagger UI. No image previews
  in v1; links to Immich avoid a new private-media serving/auth problem.

### Acceptance semantics

- Separate control listener/private service routing from workflow and health/metrics.
  Require authenticated reads and operators for any mutation. Workflow secret
  cannot authorize the control plane. TLS at listener or trusted ingress.
- Use durable `Idempotency-Key` + principal/route/request hash; conflicting reuse is
  409. Return 202 + operation ID + `Location` only after commit; replay returns the
  same job. Persist cancellation and partial results across restarts.
- Plan apply/adoption requires expected revision/`If-Match`; stale requests fail
  without implicit replan. Reads do not trigger inference, migrations, or tag writes.
- Document problem+json errors, enums, bounds, examples and authorization per route.
  Reject unknown JSON fields, invalid filters, excessive bodies/pages and overload.
- API operators cannot change cloud processors, override
  safety holds, or resume automatic publication in configured review mode.
- Protect docs/spec with control access authentication (e.g. existing auth proxy).
  Swagger API authorization stays in session memory, not assets/local storage/query
  strings. Pin local scripts, CSP, no wildcard CORS. Add CSRF safeguards if later
  cookie-based dashboard sessions are introduced.

The optional dashboard calls these same endpoints for counts/reasons, job progress,
plan diffs and apply/pause. It introduces no separate business-logic backend.

## 4. Dependency-ordered implementation slices

Each slice includes its tests, relevant metrics, schema/help documentation, and does
not expose incomplete mutation routes as successful no-ops. Numbers identify work,
not preassigned remote PR IDs; split large slices without losing safety dependencies.

### P01 — OpenAPI contract, configuration, and capability boundaries

**Depends on:** nothing. **Touches:** API/spec, config, server scaffolding, run wiring.

- Specify schemas/security/routes/errors and generate/check types; add contract tests.
- Add `RECOMMEND_ENABLED`, review/automatic publication, candidate/publish paths,
  create/require-existing mode, exclusive/additive sync policy, inference manifests
  and separate control auth/listener options.
- Keep old manual defaults when disabled; enabled exclusive mode requires only publish
  in `IMMICH_TAGS`, no favorites/frame tags/videos, and removal enabled. Candidate tag
  cannot be selected even in additive mode. Require distinct tag identities.
- Define generation/revision/approval contracts. Never default absent safety fields
  to approved.
- Decouple recommender construction from `sync.New()` side effects and Skylight auth;
  keep cluster daemon startup capable of serving health/control while dependencies fail.

**Acceptance:** spec validates, generated code is reproducible, invalid config fails
without network writes, legacy config/tests remain valid, no new recommender CLI.

### P02 — Durable state and live control plane

**Depends on:** P01. **Touches:** migrations/state, server/API workers, docs assets.

- Writer lock before migrations; test with two processes. Add API operations, job
  leases/dirty generations, policy, scan, candidate/evidence and tag binding tables.
- Add additive migrations preserving tokens/frame tags/sent inventory; do not touch
  remote tag membership or adopt a nonempty tag during migration/startup.
- Implement authenticated status/job reads, async admission, idempotency, revision
  preconditions, cancellation and scoped pause controls. Only enable implemented jobs.
- Serve bundled Swagger UI/spec with documented auth; audit requests without storing
  secrets, raw images, full model prose or unbounded request payloads.
- Ensure worker leases fence stale completions and newer events are not swallowed;
  HTTP/ML never runs while holding a SQL write transaction.

**Acceptance:** commit-before-202, restart/replay returns same job, operator/read token
separation, queue overload, docs protection, expired lease recovery and disk rollback.
No command execution or database access is needed for ordinary cluster operations.

### P03 — Immich discovery and candidate tag reflection

**Depends on:** P01–P02. **Touches:** Immich client, discovery/projector, API, tests.

- Pin deployed OpenAPI/version fixtures for people/detail/search/workflow/tag APIs.
  Verify `person.read`, `tag.read`, `tag.asset`, optional `tag.create` scopes rather
  than assuming historical permission names. No tag.delete/tag.update required.
- Implement any/all people selection, nonempty/merged-ID validation, explicit visibility
  exclusion, metadata fallback when fields are absent, and bounded discovery pages.
- Resolve/upsert two exact tag paths in create mode; require existing IDs otherwise.
  Store IDs, detect rename/deletion/collisions, and expose adoption diffs for existing
  memberships. Never clear/rebind a nonempty tag without approval.
- Add bounded `PUT`/`DELETE /tags/{id}/assets` support with per-asset outcome parsing,
  readback of unknown outcomes, idempotent retry/convergence and unrelated-tag tests.
- Build full scan generations/checkpoints and incremental overlap/watermarks. Reflect
  metadata-qualified candidates, including pending/held/AI-rejected ones, independently
  of whether they will be selected. Clean up only after authoritative scope checks.
- Suppress tag-only inference/event loops using material revisions and coalescing,
  not nonexistent webhook origin metadata. Preserve simultaneous real image/face edits.

**Acceptance:** candidate reflection visible in fake Immich; publish tag unchanged;
partial scans never mass-untag candidates; existing/manual tags untouched; missing
permission/tag ID pauses rather than loops; read-only people/status APIs work.

**Milestone A:** operators can start/observe scans via Swagger and inspect candidate
tags in Immich without pod exec. `DRY_RUN` performs zero tag creation/membership writes.

### P05 — Shared rendition preparation and strict first VLM analysis

**Depends on:** P03. **Touches:** media/inference/recommend, candidate APIs/state.

- Prepare deterministic sanitized upload renditions with bounded decode/pixels/bytes,
  orientation, metadata stripping, digest and whole-image/detail coverage manifests.
  Both recommender and sync use this helper; tag membership alone is not byte approval.
- Implement OpenAI-compatible structured output + strict local schema-v2 validation,
  bounded responses/tools disabled/redirect policy and explicit model revisions.
  Retries are separate attempts outside the one-attempt adapter.
- Apply all safety/nonpersonal-content gates before quality/engagement ranking. No
  names/UUIDs/EXIF to providers; no intimate/plate/document transcription in output.
- Cache stage evidence separately from metadata and aggregate policy. Fence stale
  jobs/results; explain decisions and reanalysis through existing API job contracts.
- Keep publish membership unchanged; analysis is useful before publication is enabled.

**Acceptance:** scan→analysis→candidate explanation with fake services and no
Skylight access; stale/malformed/uncertain output cannot approve; an exact cache hit
makes zero extra calls; content gates beat high scores. Fuzz parsers/decoders/size bounds.

### P06 — Local policy classifier, decision fusion, and evaluation

**Depends on:** P05. **Touches:** inference manifest/guard/adapter, recommend batch
runner, config, state, Kubernetes manifests. Designed in
[Local inference](recommender-design.md#local-inference-shieldstral-guard-and-qwen35-vlm);
executed as the tasks in [section 9](#9-local-inference-rework).

- Shieldstral policy-classifier stage on a stock vLLM server (pinned weights, served
  name carrying the revision), no custom inference code; one shared GPU slot with the
  VLM through an LLMKube ModelPool, analyzed in batch phases grouped by backend model.
- Implement per-signal two-threshold bands, full coverage with tiles, reject>hold>pass
  fusion, and shadow isolation. Required local screening completes before any VLM call.
- Send all inference through the LiteLLM gateway with one URL and key; stages name models,
  never endpoints, and requests forbid gateway fallbacks.
- Treat model-pool swaps (503) and gateway throttling (429) as bounded waits that defer
  work without using attempts; gate batch starts on size, delay and a UTC analysis window.
- No plate OCR or age/identity inference; an unanswered or low-confidence yes/no is
  uncertain, never verified absence. A missing required stage cannot downgrade to VLM-only.
- Add evaluation reporting for single-VLM vs cascade/parallel: per-category miss/false
  exclusion/hold counts, remaining pool, latency and domain limits. Private,
  consented/rights-reviewed evaluation material stays outside git.

**Acceptance:** screening hold/failure/rejection blocks downstream VLM calls;
revision changes invalidate aggregate clearance; at most one model is resident and
every guard call of a batch precedes its first VLM call; waits never fail or penalize
a photo; threshold/quantization/licenses and calibration are approved before
production promotion, not hardcoded from marketing.

### P07 — Global planner, tag-based history, and preview API

**Depends on:** P05; consumes P06 evidence where required.

- Pure deterministic top-N planner with dedupe, scores, soft diversity and stable
  installation/policy/epoch tie breaking. One global desired set for every frame.
- Add global plans/schedule/selection history and membership snapshots. Residence
  begins at confirmed publish tag addition; cooldown at confirmed tag removal, not
  per-frame display. Clearly expose sync lag separately.
- Implement initial fill, target changes, 25%/100% weekly rotations, shortages and
  one catch-up epoch. No midweek churn for arrivals when the selected set is full.
- API previews are immutable policy/snapshot revisions with candidate/publish diffs,
  routine replacement pairs, urgent revoke reasons and selector transition warnings.
- Preview/dry-run never consumes epochs; resume an unfinished plan instead of rotating
  repeatedly. Review mode requires explicit apply; automatic is deployment-configured.

**Acceptance:** fake-clock 200/212/400+ candidate scenarios, deterministic property
checks, no safety/diversity gate relaxation, all frames share the same desired plan.

**Milestone B:** API-driven analysis/explanations/previews, no publish writes.

### P08 — Publish tag projection and existing-sync integration

**Depends on:** P02–P03, P05, P07. **Touches:** tag projector/state and existing sync.

- Add approved plan/apply/adoption jobs with idempotency/revision checks. Adopt only
  dedicated tag membership management; sync retains all existing remote ownership.
  Preview selector changes that would remove tracked manual photos before allowing them.
- Persist tag outbox/generations; candidate-add before publish-add; routine publish
  removal waits for paired addition confirmation. Parse partial outcomes/read back
  timeouts; urgent revoke/shrink needs no replacement. All writes obey dry-run.
- Integrate managed-tag snapshots into existing `desired()` without replacing general
  tag sync. Routine sync consumes only completed observed projections intersected with
  current approved intent; urgent durable revocations override older snapshots.
- Add pre-upload metadata/artifact-digest checks to existing sync. A changed/fallback
  rendition queues reanalysis and never uploads unchecked bytes. Manual insertion of
  a managed publish tag is drift, not authorization to send a new photo.
- Inside existing sync, pair routine remote deletions with confirmed per-frame uploads,
  bound overage, retain safe outgoing photos on failed replacement, and prioritize
  mandatory removals. Recommender sees status but never invokes Skylight methods.
- Add sync-owned operation intent/unknown-outcome recovery as needed; audit go-skylight
  automatic retry/auth replay. Unknown acceptance holds unless verified reconciliation
  exists; any resolution API is audited and sync-owned, never a "retry anyway" button.
- Pausing/disabling freezes tags by default and retains approval guards. No automatic
  cleanup/delete/rebind; explicit handoff is needed before treating a managed tag as
  unchecked manual input. Exclusive default; additive mode exposes guarantee limits.

**Acceptance:** crash/partial tag mutation cannot expose half-applied selections to
sync; nonempty tag adoption is explicit; one frame failure doesn't block successful
frames' independent delivery or authorize their wrong deletes. No direct Skylight
reference from recommender packages. Existing manual tests remain green.

**Milestone C:** approved small publish set projected into Immich and delivered by
the same sync engine; status separates plan-applied/tag-observed/sync-converged.

### P09 — Webhook, scheduling, and convergence

**Depends on:** P03–P08.

- Preserve `/webhook`; add strict authenticated `/webhook/recommend`, durable 202,
  UUID/envelope/body/rate limits, bounded queue, debounce/readiness retries.
- Coalesce duplicate/tag-only events and avoid self-generated tag/inference loops.
  Daily full sweeps recover late face recognition and missed workflow notifications.
- Wire bootstrap, incremental/full discovery, analysis, candidate projection, global
  rotation, publish projection and sync nudge into cancellable workers. No startup
  blocking on an inference probe before health/control become available.
- Keep urgent revocations alive when inference is paused or projection fails;
  safely supersede conflicting queued additions. Pause scopes are explicit; cancellation
  stops future actions but reports past memberships, not imaginary rollback.
- Separate liveness/initialization from degraded state, tag drift and delivery lag.
  Persist shutdown/unknown work so restart continues rather than reissues blindly.

**Acceptance:** API-triggered sweep→global 200 tag→existing sync→weekly rotation→new
asset with delayed faces; restarts, lost/own events, auth errors and
frame outages remain visible without clearing valid collections or weakening gates.

### P10 — Cluster release, documentation, and operational gates

**Depends on:** P01–P09.

- Private control Service/ingress docs, separate reader/operator/webhook Secrets,
  auth-proxy/Swagger flow, no-store/CSP/CORS guidance and no browser-persisted tokens.
- Kubernetes opt-in manifests for the recommender and the LLMKube inference stack
  (Compose stays sync-only); retain one writer/Recreate/PVC and cgo-free daemon. Pin
  model/config/image artifacts.
- Metrics for jobs, candidate/publish desired/observed drift, selection shortfall,
  inference state and sync delivery/unknown outcomes. No asset/person labels.
- Capacity-test candidate/evidence/tag outbox/API operation/history growth and
  image concurrency; provision model storage separately. Do not assume old small
  sent-only PVC sizing suffices. Define retention for audit/idempotency records and
  avoid deleting records needed for replay/unknown-outcome resolution.
- Consistent backup/restore rehearsal: restored local state can lag Immich tags,
  Skylight writes. Block new analysis/publication work until reconciliation;
  never clear observed remote tags just because an old database forgot them.
- Update README permissions (tag.asset/tag.create), workflows, API operations, model
  calibration, review/automatic/dry-run differences, selector adoption and pause/disable
  behavior. Remove claims of exactly-once remote writes from current sync documentation.

**Acceptance:** static/race/build tests, private API smoke test, model evaluation and
restore exercise reviewed; operator explicitly authorizes automatic publication.

## 5. Follow-on slices

| Slice | Deliverable |
|---|---|
| E01 — Small dashboard | Same OpenAPI reads/actions, counts/reasons/jobs/preview/apply; no second backend or private image serving required |
| E02 — Native Gemini/Anthropic | Provider-native schemas/thinking; same evaluation gates |
| E03 — Provider Batch | Durable submission/item outcomes, polling/cancellation cleanup; no blind resubmit on unknown acceptance |
| E05 — Managed moderation | Rekognition first if chosen, optional OpenAI/SafeSearch/Azure; image-label scope tests and calibrated promotion |
| E06 — Additional local classifiers | IQA, generic NSFW shadow comparison, later custom content classifier with named weights/data/license/evaluation |

Only implemented/tested providers are selectable. Do not ship all SDKs or classifier
runtimes just to populate the design's comparison table.

## 6. Test and release gates

### Gate 1 — Engineering and contract correctness

Every Go PR: `make lint test` and `make build`; retain existing required CI check.
Add pinned OpenAPI validation, generated-code drift check, API request/response/auth
contract tests and reproducible docs assets. LLMKube manifests validate with
kubeconform against the LLMKube CRD schemas. GPU/cloud tests are opt-in, never needed
for ordinary unit tests.

Critical invariants:

1. Candidate tag is consideration, never publication approval. Publish is a subset;
   no tagged-only bypass of current people/safety/content/rendition approval.
2. Recommender has no Skylight calls or per-frame selection tags; sync alone writes
   remote media and maintains message IDs.
3. Partial scan/projection cannot appear as an authoritative empty selected set.
   Routine selection uses completed projection state; urgent revocations still apply.
4. Required reject dominates; unknown/missing/failed stage never passes. Near-duplicates
   cannot inherit different pixels' safety clearance.
5. Normal per-frame outgoing deletion waits for successful replacement in existing
   sync; revoke/shrink/approved transitions are explicit exceptions.
6. API retries/restarts cannot duplicate jobs. Unknown remote acceptance is not
   blindly retried.
7. Dry-run blocks both Immich tag and Skylight writes and does not consume history/
   epochs; review mode allows candidate reflection but requires explicit publication.
8. Read tokens cannot schedule/mutate; workflow secret cannot control API; docs
   expose no embedded credentials; API cannot raise its own provider privileges.
9. Owned-tag drift/adoption is explicit; unrelated tags and untracked frame photos are
   untouched. A service-generated tag webhook cannot cause an endless write/ML loop.

Test restart after every outbox/API/job/remote boundary, permission failures and per-
item tag errors, renamed/deleted tags, explicit additive selector behavior, image edits,
fake-clock rotation, stale revision apply and cancellation after partial completion.

### Gate 2 — Model evaluation

Use consented, rights-reviewed private evaluation material outside git; synthetic
fixtures test software routing but do not establish classifier accuracy. Define rubric
and acceptance thresholds before calibration. Evaluate sensitive regions, distant
plates, screenshots/documents/commercial primary subjects, benign incidental branding/
skin, exposure/blur/obstruction and genuine engagement. No illicit/private intimate
material in repository fixtures or forwarded to prohibited provider endpoints.

Compare baseline/cascade on a held-out split; report per-category misses/false
exclusions/holds, sample sizes, uncertainty and approved pool. Calibrate the guard's
per-signal hold/reject thresholds (placeholders today) and show Shieldstral's recall on
small, partial and background regions, which a whole-image classifier may miss. Leave a
margin between each hold threshold and the lowest-scoring labeled positive, because vLLM
updates are not held back and can shift scores slightly. Freeze weight revision/threshold
artifacts on promotion, keep the report, and repeat the evaluation job after a minor or
major vLLM update ([engine updates](recommender-design.md#engine-updates)). A failed evaluation leaves previews operational
but automatic publish-tag mutation disabled, rather than lowering requirements.

### Gate 3 — Operational rollout through the API

1. Verify deployed Immich compatibility/permissions, tag identities and existing sync
   selector inventory; back up state and set scoped provider credentials.
   Deploy `deploy/kubernetes/inference.yaml` and check that on-the-fly FP8 works for
   both models on the Ada card and that each fits in VRAM beside the GPU's other
   tenants. Declare the two models and the daemon's virtual key in LiteLLM; smoke-test one
   guard and one VLM request through LiteLLM with that key (confirm the guard's top
   logprobs contain plain `yes`/`no` tokens), and confirm that the gateway's log storage
   holds nothing from either call.
2. Deploy private control API/docs in review mode, publish projection paused; confirm
   auth/read-only behavior and exact tag adoption preview. Use `require-existing` if
   operators provision tags beforehand; `create` otherwise.
3. Start metadata scan jobs via Swagger/API, run a bounded calibration, inspect candidate tag and explanations. No pod exec required.
4. Approve one current global plan and any explicit selector/tag adoption. Inspect
   tag membership and per-frame existing-sync convergence on a small collection.
5. Increase target to 200 after pool/resource checks; enable automatic mode via
   deployment config and new-photo workflows. Monitor first rotation/projection and
   sync lag separately, not just successful API job admission.

Pause freezes routine tag projection by default; known urgent revocations remain
processed unless all writes are explicitly stopped. Disabling doesn't clear tags.
Never roll back to an unchecked tag-sync binary or restore an old DB and assume its
remote view is current. Recovery uses live APIs where implemented and documented
operator actions for exceptional state repair, not a routine subcommand workflow.

## 7. Traceability and bounded decisions

| Requirement | Slices / evidence |
|---|---|
| Cluster operations and visibility | P01–P02, P10; OpenAPI/auth/Swagger/job tests; E01 dashboard optional |
| Candidate and one global publish tag | P03, P07–P08; ownership/diff/readback/partial/adoption tests |
| Existing sync as sole frame writer | P08; package boundary + existing sync regression/crash tests |
| Initial sweep, people, new photos | P03, P09; version fixtures/checkpoints/late faces/webhooks |
| Quality, engagement, all exclusions | P05–P06; strict schema/fusion + held-out evaluation |
| Weekly target/diversity/cooldown | P07–P09; global fake-clock/property tests, tag history |
| Privacy, stable cache, health, recovery | All slices; no sensitive logging, artifact tests, restore rehearsal |

Resolve during implementation without blocking foundations:

- Pin actual Immich tag membership/listing/event semantics, permissions, and full
  query coverage; explicitly reject unsupported versions rather than ignore fields.
- Verify shared artifact reproduction/edit detection before sync upload; a source
  checksum alone does not detect every rendition edit.
- Audit sync/go-skylight retry and unknown-outcome resolution; hold when unproven.
- Select/license/calibrate classifier weights and deployment resource limits.
- Pin OpenAPI/Swagger toolchain and private browser-auth integration available in the
  cluster. Do not expose a write API merely because the Service is internal.
- Measure DB/tag audit growth and define idempotency retention before release.

**Next work:** P01 and P02. The first useful milestone is the live API plus candidate
reflection. The first automatic release requires P01–P10 and all release gates, not
just adding a publish tag or receiving valid JSON from a model.

## 8. Implementation status

Implemented in one branch (`feat/recommender`) rather than ten PRs; the slices map to
packages as follows. Everything below is covered by `make lint test` (race) and
`make check-generated`; nothing here has run against a live Immich, Skylight, vLLM
endpoint, or GPU.

| Slice | Where | Notes |
|---|---|---|
| P01 contract/config | `api/openapi.yaml` (OpenAPI 3.1), `internal/api/oas` (**ogen**-generated server + client, pinned via `go.mod` `tool`), `internal/config/recommend.go` | Strict, aggregated env validation; exclusive/additive selector rules including ancestor/leaf-name reach of the candidate tag. |
| P02 state/control plane | `migrations/sqlite/000003_recommender.*`, `internal/state/{ops,recommend,tags,plans,syncjournal}.go`, `internal/api` | OS writer lock (`state.db.lock`) before migrations; read-only open for `frames`. Idempotency (principal+route+key+hash), commit-before-202, fenced leases, cooperative cancel, scoped pauses, redacted audit. Swagger UI v5.32.8 vendored in `web/docs` (no CDN, strict CSP, in-memory authorization); docs/spec use Basic or Bearer, the API Bearer only. |
| P03 discovery/reflection | `internal/immich/people.go`, `internal/recommend/{discovery,tags}.go` | Per-person search (union for `any`, local verification for `all`), checkpointed resumable scans, unseen-asset verification only after a complete full sweep, bounded `PUT/DELETE /tags/{id}/assets` with per-asset outcomes and readback of ambiguous calls, tag binding with rename/delete/collision/child-tag detection and adoption of nonempty tags. Tag-only changes never trigger analysis (material/image revisions exclude tags). |
| P05 media + VLM | `internal/media`, `internal/inference/{assessment,openai}.go`, `recommend/analysis.go` | Deterministic sanitized rendition + digest shared with sync; whole view + native-resolution tiles or hold; strict schema-v2 parser (quoted numbers, extra/missing fields, v1 rejected); refusals held. Fuzzed decoder. |
| P06 specialists | `internal/inference/{pipeline,guard}.go`, `recommend/batch.go`, `deploy/kubernetes/inference.yaml` | Manifest-driven cascade: a Shieldstral `policy_classifier` stage (yes/no policies scored from logprobs over every view/tile, two thresholds per signal, uncertain views hold) finishes before the VLM; any non-pass skips it; reject>hold>pass fusion, shadow isolation. Guard and local Qwen3.5-9B VLM run on stock vLLM under an LLMKube ModelPool; the daemon runs batch phases per backend model and waits out model swaps and gateway throttling ([section 9](#9-local-inference-rework)). **Not run against a live vLLM.** |
| P07 planner | `recommend/{planner,plans}.go` | Pure deterministic planner (duplicate groups, near-duplicate bursts, soft day cap, person balance, cooldown, residence, paired rotation, shrink/grow), immutable previews with ETag revisions, one catch-up epoch. |
| P08 projection + sync | `recommend/tags.go`, `internal/managed`, `internal/sync/{sync,managed}.go`, `internal/skylight/outcome.go` | Outbox with candidate-before-publish, paired routine removals, urgent deny set, drift repair, completed snapshots. Sync delivers only snapshot ∩ current approvals, uploads digest-checked sanitized bytes, retains outgoing photos until replacements land, retains legacy inventory until an approved transition, journals uploads and holds unknown outcomes (go-skylight audit: `POST /upload_url` is retried/auth-replayed, so non-4xx failures are ambiguous). The recommender package has no Skylight dependency (test-enforced). |
| P09 automation | `recommend/service.go`, `internal/server/recommend.go` | `/webhook/recommend` (strict, 202 after commit, 413/429/503, tag events ignored), debounce + readiness retries, daily full sweeps, background analysis workers with bounded concurrency and a circuit breaker, automatic publication only after bootstrap, revocations every 30 s. |
| P10 release | `deploy/kubernetes/{recommender,inference}.yaml` (LLMKube models, vLLM services, model pool, router, weights cache, NetworkPolicies), README, `.env.example`, `docs/api-errors.md`, low-cardinality `immich_skylight_recommend_*` metrics | Retention prunes audit/terminal jobs/finished work after 90 days. Compose runs sync only. |

### Deviations and decisions

- **Codegen:** ogen was chosen (per maintainer request) over hand-written DTOs; ogen
  enforces `additionalProperties: false`, enums, bounds and header parameters, and the
  contract tests drive the generated client.
- **Immich compatibility:** Immich ≥ 4.0 is required. Metadata search sends only the
  structured `filter` (people and tags as `any`, `updatedAt` bounds, `trashedAt: {eq:
  null}`) with Immich's opaque cursor. The client checks `GET /api/server/version`
  before searching and refuses older servers; sync then
  makes no Skylight changes and the recommender reports degraded `immich` status. This
  also fixed a sync bug: the deprecated flat `tagIds` matched photos carrying *all*
  listed tags, so several `IMMICH_TAGS` selected their intersection instead of any of
  them. Pinned per-version OpenAPI fixtures are still to do.
- **Rendition:** analysis and delivery use one sanitized JPEG (default 2048 px long edge
  from Immich's `preview`); sync never falls back to another rendition for managed
  photos. A Go/x-image upgrade that changes encoder output changes digests and triggers
  reanalysis (safe, but it re-runs every analysis): bump `media.PreprocessVersion` deliberately.
- **Policy changes** that alter analysis identity (model/revision, prompt, pipeline,
  rendition) withdraw approvals immediately; weight-only changes rescore from cache.
- **Not implemented (follow-on):** E01 dashboard, E02 native Gemini/Anthropic, E03
  provider Batch, E05 managed moderation, E06 extra classifiers; capacity tests and
  a backup/restore rehearsal (gate 3); a sync-owned remote lookup to resolve unknown
  outcomes automatically (operators resolve them via the audited API).

## 9. Local inference rework

The first P06 cut used NudeNet and an ONNX plate detector behind a bespoke Python
service. It was replaced (NudeNet was archived in 2024) by the design in
[Local inference](recommender-design.md#local-inference-shieldstral-guard-and-qwen35-vlm):
a Shieldstral policy classifier and a Qwen3.5-9B VLM, both on stock vLLM under LLMKube,
analyzed in batch phases so only one model is loaded at a time. Owner decisions:
all-local inference; vLLM deployed with LLMKube; the 9B VLM with an analysis window
rather than a 4B fallback; LLMKube's `reclaim-down` for reclaim-to-zero; all inference
through LiteLLM; engine updates are never held back; Compose stays sync-only.

### Work breakdown

Each step was test-first (the test watched failing, then passing) and ended with the
package tests green.

| Step | Deliverable | Where | Tests |
|---|---|---|---|
| 1. Manifest | `policy_classifier` stage kind with `SignalSpec`s, backend grouping (`BackendKey`, `Phases()`), VLM must be the last stage; `detector` kind and its HTTP client removed | `internal/inference/pipeline.go`, `schemas/inference-pipeline.specialist-cascade.json` | `TestManifest` |
| 2. Guard client | Per view × signal requests, `ScoreYesNo`, `EvaluateGuard`; 503 from the local router → `swapping`, 429 → `rate_limited`, `WaitFor` | `internal/inference/{guard,openai}.go` | `TestScoreYesNo`, `TestEvaluateGuard`, `TestPolicyClassifierClassify`, `TestPolicyClassifierErrors`, `TestWaitFor` |
| 3. VLM local mode | `OpenAIOptions.Local`: `chat_template_kwargs`, no `detail`, analyzer ID `vllm` | `internal/inference/openai.go` | `TestOpenAILocalMode` |
| 4. Config | `INFERENCE_PROVIDER=vllm` (key required, timeout ≥ 6m), batch size/delay/timeout, swap wait, UTC analysis windows | `internal/config/{recommend,window}.go` | `TestInferenceLocal`, `TestWindows` |
| 5. State | `DeferWork` (fenced, attempt not used), `ReadyWorkStats` | `internal/state/recommend.go` | `TestDeferWorkAndReadyStats` |
| 6. Guard stage | `GuardClient` replaces the detector client; `runGuard` with its own evidence cache key | `internal/recommend/{service,analysis}.go`, `cmd/immich-skylight/recommend.go` | `TestCascadeGuard` |
| 7. Batch phases | `prepareItem` / stage / `finalizeItem`, `analyzeBatch`, phase worker pool, wait allowance | `internal/recommend/{batch,analysis}.go` | `TestBatchPhasesOrder`, `TestBatchParallelEvaluationRunsAllStages`, `TestBatchSwapWait`, `TestBatchGatewayThrottleWaits`, `TestBatchDeadlineDefers` |
| 8. Batch gating | Size/delay/window gating of the background loop; chunked, window-aware analysis jobs with status `deferred`; batch metrics | `internal/recommend/{analysis,jobs}.go`, `internal/metrics/recommend.go`, `docs/api-errors.md` | `TestAnalysisTickGating`, `TestAnalysisJobWindowDefers`, `TestJobRunnerFlow` |
| 9. Deploy and removal | `deploy/kubernetes/inference.yaml`, recommender env and manifest ConfigMap, README and `.env.example`; removed `services/classifiers`, `schemas/classifier-contract.md`, `deploy/kubernetes/classifiers.yaml`, `deploy/compose/compose.recommender.yaml`, the CI `classifiers` job and the `classifiers-test` Makefile target | `deploy/`, docs | kubeconform against the LLMKube CRD schemas |
| 10. Idle scale-to-zero | Landed upstream as `swapPolicy: reclaim-down` with `reclaimAfter` (LLMKube 0.11); the manifests use it and leave `replicas` to the pool | `deploy/kubernetes/inference.yaml` | Real 0.11.5 operator on a local cluster with a fake vLLM: cold load, swap, idle to zero, unchanged by re-apply |
| 11. Verification | All gates: `make lint`, `go test -race ./...`, `make build`, regenerated ogen code identical, cross-compiles (`linux/arm64`, `darwin/arm64`, `windows/amd64`, `freebsd/amd64`, `CGO_ENABLED=0`), a daemon smoke run with provider `vllm` | — | — |
| 12. LiteLLM gateway | Guard and VLM share `INFERENCE_BASE_URL`/`INFERENCE_API_KEY`; the stage `endpoint` field is removed; `disable_fallbacks` on every local request; the relayed `Retry-After` is read; the router admits only the gateway | `internal/inference/{guard,openai,pipeline}.go`, `internal/config/recommend.go`, `deploy/kubernetes/` | `TestPolicyClassifierUsesGatewayKeyWithoutFallbacks`, `TestSwapWaitReadsGatewayRelayedRetryAfter`, `TestLocalRouterMisconfigurationIsNotASwap`, `TestOpenAILocalMode`, `TestManifest`, `TestInferenceLocal` |

### Failure modes pinned by tests

These are the inputs the design implies but ordinary cases do not exercise:

1. **Router 503 without `Retry-After`:** a swap with a 30 s default wait, never an
   `http_5xx` that trips the breaker (`TestWaitFor`).
2. **Top-20 logprobs with only mixed-case or quoted variants** (`"Yes"`, `YES.`): counted
   as yes; only unrelated tokens → uncertain → hold, never pass (`TestScoreYesNo`).
3. **Batch deadline mid-phase:** unfinished items return to the queue without an
   attempt and are never marked `held_review` or `analysis_failed`
   (`TestBatchDeadlineDefers`).
4. **Window crossing midnight** (`22:00-02:00Z`) and exact boundaries: start inclusive,
   end exclusive, next start computed across the day boundary (`TestWindows`).
5. **Gateway 429 with `Retry-After` mid-phase:** the daemon waits within the allowance
   and still analyzes the photo; no attempt used, no breaker trip
   (`TestBatchGatewayThrottleWaits`).

### Whole-branch review fixes

A fresh reviewer read the finished branch. Each finding below was reproduced by a test
that failed first:

| Finding | Fix | Test |
|---|---|---|
| The inference HTTP client gave up after 2 min of waiting for headers while the router holds requests up to 5 min during a swap | Inference transport without a response-header timeout (`httpx.DefaultBase(0)`) | `TestInferenceTransportWaitsForHeldRequests` |
| At the batch deadline, finished photos lost their decisions and counted as failed | Calls completed before the deadline keep results; finalization uses a non-cancelled context; cut calls defer | `TestBatchDeadlineMidPhaseKeepsFinishedDecisions` |
| The wait allowance ignored time the router held a request, so a model that never loaded could stall a batch for an hour | Allowance is a wall-clock no-progress streak from the first waiting call's start | `TestBatchSwapWaitCountsRouterHolds` |
| Background batches and analysis jobs could run together, swapping the pool back and forth | Service batch mutex; jobs take it before leasing a chunk | `TestBackgroundBatchYieldsToAnalysisJob` |
| A router refusal ("no rule matched") looked like a swap; photos waited with no warning | Misconfiguration 503 is a `config` error; stalled or misrouted phases report degraded status | `TestLocalRouterMisconfigurationIsNotASwap`, `TestStalledOrMisroutedPhaseDegrades` |
| No weights cache: about 26 GB downloaded on every scale-from-zero | `skylight-hf-cache` PVC mounted as `HF_HOME` in both services | manifest check |
| An open circuit breaker counted remaining photos as failed attempts | Items defer on `ErrCircuitOpen` | `TestBatchOpenCircuitDefers` |
| An analysis job retried every remaining chunk after the first swap timeout | The job stops at the first swap deferral | `TestAnalysisJobStopsAtFirstSwapDeferral` |

### Review against Immich 4.0.1 and go-skylight 0.2.14 (2026-12-31)

| Finding | Fix | Test |
|---|---|---|
| Immich reports missing assets as 400, so a deleted selected photo was never revoked | `ErrNotFound` covers those 400 responses | `TestMissingEntityIsNotFound`, `TestDeletedSelectedPhotoIsRevoked` |
| One refused asset marked the whole managed tag `permission_denied` | Only that asset is read again | `TestDeletedCandidateDoesNotFreezeTag` |
| A key without `asset.read` (403) revoked every photo | 403 leaves records untouched | `TestForbiddenReadKeepsSelection` |
| Secondary stack members were not recognized: search omits stacks | Second search with `withStacked: false` | `TestScanExcludesSecondaryStackMembers` |
| Policy changes did not queue any work | `EnqueueUndecided` at startup | `TestScoringPolicyChangeRescoresEligible`, `TestAnalyzerChangeRequeuesDecisions` |
| The perceptual hash was never stored, so near-duplicates were not grouped | Decisions carry it | `TestDecisionRecordsPerceptualHash` |
| An analyzer outage parked photos in review; the guard had no breaker | One breaker per analyzer; failures that open it defer | `TestAnalyzerOutageDoesNotParkPhotos` |
| Analysis jobs ignored the pause and blocked all other jobs | `deferred_paused`; job lanes | `TestAnalysisJobHonorsPause`, `TestAnalysisJobDoesNotBlockOtherJobs` |
| VLM calls were counted twice and deferrals were counted again in each phase | One observation per call, deferrals by phase | `TestInferenceMetricsCountEachStageOnce`, `TestBatchMetricsAttributeDeferralToItsPhase` |
| With `REMOVE_UNSELECTED`, deleting a selected tag emptied the frames | The pass verifies its tags before acting | `TestDeletedTagRemovesNothing`, `TestEmptyFrameTagIsRecreated` |
| Videos over the upload limit failed every pass | Skipped, one warning | `TestOversizedAssetIsSkippedNotFailed` |
| Refresh tokens renewed inside go-skylight were lost | Every exchange is stored | `TestRotatedRefreshTokenIsStored` |
| A failed login marked the upload outcome unknown | Definite failure | `TestUploadAmbiguity` |
| v3 compatibility remained: a 3.2 minimum, and a fallback that treated an asset without `visibility` as in the timeline | 4.0 minimum; `visibility` must be `timeline` | `TestSearchRejectsOldServer`, `TestUnsupportedImmichDegrades`, `TestManagedPhotoOutsideTimelineNotUploaded` |

### Decisions made during implementation

- The router Service is `skylight-router-proxy:8080`: LLMKube names it that way.
- Weights are pinned with vLLM `--revision`/`--tokenizer-revision`, because the LLMKube
  `Model` has no revision field.
- The GPU is claimed only through the `any-nvidia-gpu` DRA template; nothing requests
  `nvidia.com/gpu`.
- All inference goes through LiteLLM, so the manifest has no per-stage endpoint. LiteLLM's
  retries and health checks are off for the two models, and its request log is redacted
  ([design](recommender-design.md#inference-gateway)).
- The engine version is not pinned for calibration. Thresholds need a margin, and the
  evaluation is repeated after engine updates
  ([design](recommender-design.md#engine-updates)).

### Known limitations

- The guard's stage timeout covers a whole photo (up to 48 requests), not each
  request. Validation does not check it against the router's hold time, and it defaults
  to 60 s when the manifest omits it.
- After a wait, the guard re-asks every signal × view for that photo from the start.
- A deferral for a swap, throttling or an outage sets the item's next attempt to one
  minute later, which restarts the batch-delay clock, so the photo waits another full
  batch delay. A deferral for lack of batch memory is due at once.
- Answers that keep a raw SentencePiece marker (`▁yes`) are not recognized. That fails
  safe but would hold every photo; check it on the first live run (gate 3).
- The vLLM pods can reach any HTTPS host; a plain NetworkPolicy cannot limit egress to
  one domain.
- Tests run the phase worker pool at concurrency 1 only; the shared wait allowance has
  no multi-worker test.

Still open: the deploy-time FP8/VRAM checks and live smoke test (gate 3), and guard
threshold calibration (gate 2).
