# Photo recommender design

Status: **implemented, opt-in** (`RECOMMEND_ENABLED=true`); see the
[implementation status](recommender-implementation-plan.md#8-implementation-status)
for deviations and open release gates. Existing behavior is unchanged unless enabled. Inference is
[local by default](#local-inference-shieldstral-guard-and-qwen35-vlm): a Shieldstral
guard and a Qwen3.5-9B VLM on vLLM, managed by LLMKube. The recommender projects its candidate
pool and selected collection into **two global Immich tags**; the existing sync engine
alone uploads/deletes Skylight photos. Recommender operations are exposed through an
authenticated OpenAPI control plane, not new CLI subcommands.

## Goals and default decisions

Maintain a small, safe, enjoyable photo collection on each configured Skylight frame,
using Immich as the source of assets and recognized identities.

| Concern | Proposed default |
|---|---|
| Collection size | 200 photos in one global publish set, consumed by all configured target frames |
| People | Required, nonempty list of Immich person UUIDs; match **any** listed person; configurable `all` |
| Candidate scope | Visible, non-trashed still images in the API key's accessible library; exclude archived, hidden, and locked assets |
| Selection | Hard eligibility, safety, and content-suitability gates, then quality and engagement ranking with diversity |
| Rotation | Every 168 hours, replace up to 25% (50 of 200), preserving continuity |
| Repeat suppression | Removed photos cannot return for 28 days; never relax safety or people filters to fill slots |
| New arrivals | Analyze promptly; fill vacancies immediately, otherwise wait for the next rotation |
| Inference | Operator-selected vision-capable service/model; OpenAI-compatible adapter first |
| Failure policy | Unknown safety is not approval; preserve currently eligible photos during transient outages |
| Ownership | Recommender manages membership of two dedicated Immich tags; existing sync owns remote message IDs/uploads/deletes |
| Immich visibility | `Skylight/Candidates` for metadata-qualified candidates; `Skylight/Publish` for the selected safe collection |
| Operations | Authenticated `/api/v1` jobs/status, OpenAPI document and private Swagger UI; optional small dashboard |

`all` means every configured person must be recognized in each candidate; other people
may also appear. `any` means at least one must appear. No new facial recognition or
identity inference is performed by the recommender. “Engagement” means visible cues
such as smiles, play, shared activities, and interaction—not a claim about someone's
actual emotions. Quiet portraits can still qualify.

A 200-photo target is a steady-state goal for the **global publish tag**, not a promise
that 200 safe candidates exist or that every frame is reachable. Report a shortfall
rather than lower the standards. All target frames consume the same set. Track desired
selection, observed tag membership, and confirmed sync delivery separately. Unmanaged
photos and optional independent manual selectors are outside this count; this design
does not guarantee the device's total photo count or playback order/frequency.

## Fit with the current repository

Reuse the Go daemon, existing Immich/Skylight clients, SQLite WAL database, migrations,
HTTP server, and telemetry. No external queue, vector database, or second daemon is
needed for the first version.

Current integration points:

- `internal/immich/client.go`: extend `Asset`/`Query`, people/detail reads, and bounded
  tag membership add/remove/read operations. Retain tested pagination compatibility.
- `internal/sync/sync.go`: retain `desired()`'s tag selection and all Skylight delivery.
  Consume the global publish tag through `IMMICH_TAGS`. Add managed-tag approval and
  safe-removal checks inside the sync engine, not a second uploader in the recommender.
- `internal/server/server.go`: preserve `/webhook`; add durable new-photo ingestion,
  authenticated versioned control/status APIs, OpenAPI and Swagger UI routes.
- `internal/state/state.go`: retain credentials and `sent`/`sent_message`; add candidate,
  analysis, job, global plan, tag projection/history and API-operation state.
- `internal/config/config.go`, `cmd/immich-skylight/main.go`: wire these components into
  the existing `run` daemon. Keep existing CLI compatibility; no recommendation CLI.

Introduce `internal/recommend` (eligibility, scheduling, global planning and Immich tag
projection), `internal/inference` (provider contracts/adapters), and API handlers. The
recommender has no Skylight client or remote-upload/delete interface.

```text
Initial sweep ───────────┐
Incremental/full poll ───┼─> SQLite discovery/jobs ─> metadata/people gate
Authenticated webhook ──┘                               │
                                               image preparation
                                                        │
                                     safety + quality/engagement inference
                                                        │
                                         versioned analysis cache
                                                        │
API jobs / weekly scheduler ──────────────────> global planner
                                                        │
                                                committed plan
                                                        │
                                   Immich Candidates / Publish tag projection
                                                        │
                                      existing tag-based sync engine
                                                        │
                                          Skylight uploads / deletes

OpenAPI / Swagger UI / optional dashboard ← jobs, analyses, tags, sync status
```

Inference and tag reconciliation never run on HTTP request paths or inside database
transactions. One daemon owns SQLite; API/webhook requests commit durable jobs and
return operation handles. Serialize global plan/projection changes and coordinate
managed-tag snapshots with the existing sync loop; allow bounded inference concurrency.
Cluster operators use the live API, without stopping the pod or opening a second DB
writer. The vLLM services are only inference runtimes, not a second recommendation
controller.

## 1. Discovery and people eligibility

### Immich integration

Expose read-only `GET /api/v1/people`, backed by Immich's paginated `GET /api/people`,
showing names/UUIDs to authorized operators. Configuration uses UUIDs, not names:
names can be duplicated/renamed. Validate configured
IDs with person reads; missing/deleted/merged IDs fail the policy closed and generate
an actionable error. Never silently convert an unresolved list into “any person.”

Search metadata with people included, and fetch `GET /api/assets/{id}` when search
results do not contain enough metadata. Extend our asset subset with recognized
people IDs, visibility, update timestamps, dimensions, and stack information where
supported. Request only images and apply explicit local validation as well.

Search results never include stack membership. A scan therefore searches each person
twice: first with `withStacked: false`, then without it. Assets that only the second
search returns belong to a stack, and the scan reads their details to skip secondary
members.

Immich answers a read of a missing or inaccessible entity with 400 (`Not found or no …
access`), not 404; the client maps both to `ErrNotFound`. 403 means the API key lacks a
permission. That says nothing about the photo, so it never withdraws one.

Query separately per configured person and union results for `any`; for `all`, query
one configured person and verify the full required set locally. This keeps scan
checkpoints per person and never relies on server-side Boolean semantics for the
eligibility rule.

The minimum server is **Immich 4.0**; compatibility with v3 is not a goal, and the
client uses no operation or field that v4 marks as deprecated. Metadata search takes a
structured `filter` (`personIds`/`tagIds` as `{any|all|none}`, `updatedAt: {gte, lte}`,
`trashedAt`, and so on) and an opaque `cursor`. The deprecated flat fields (`personIds`,
`tagIds`, `updatedAfter`, `page`, `withDeleted`) cannot be mixed with it and are never
sent. The Immich client alone builds these requests: people and tags as `any`, update
bounds inclusive, and `trashedAt: {eq: null}` because the filter otherwise includes
trashed assets. The client reads `GET /api/server/version`
before its first search and refuses to search an older server
(`ErrUnsupportedServer`): one that ignored the filter would return the whole library,
which sync would then upload. A supported version is cached; an unsupported
one is re-checked on the next search, so upgrading Immich recovers without a restart.
The recommender reports an older server as degraded `immich` status. Add `person.read` to the documented least-privilege key
requirements; asset search/detail use `asset.read`, preview reads use `asset.view`.
Reflection requires `tag.read` and tag membership writes: the consulted OpenAPI assigns
`tag.asset` to `PUT`/`DELETE /tags/{id}/assets` and `tag.create` to `PUT /tags` upsert.
Verify these permissions against the deployed version. `create` tag mode needs
`tag.create`; `require-existing` does not. No face/person writes, tag deletion, or tag
renaming are required. API key guidance must no longer claim the service never changes
asset tag membership.

### Batch path

Start via `POST /api/v1/scans` (or automatic bootstrap in `run`); return a durable job
ID and status URL. Batch processing runs in the existing pod, not an offline command.

1. Validate policy, people, inference capabilities, and storage.
2. Page through the complete candidate scope, upserting metadata and durable jobs.
   Save scan generation/progress after each committed page. If a saved cursor is no
   longer valid, restart discovery; upserts and analysis cache make replay safe.
3. Analyze missing/stale candidates with bounded concurrency.
4. Finish the full sweep and build the initial plan from the eligible pool. The first
   batch does not pick only the first 200 encountered. An explicit partial-bootstrap
   option could allow earlier fill, but is not the default.
5. On a successful complete discovery pass, mark previously seen but now absent
   candidates for metadata verification. A failed/partial search must never imply
   that unseen assets were deleted.

A scan caches analyses and reflects the candidate pool into its dedicated tag. It
never directly publishes photos. In review mode the publish tag is unchanged until an
operator applies a previewed plan via the API. Automatic mode projects the initial
publish set only after the sweep completes. Pending/error/deferred work keeps
the bootstrap incomplete; terminal rejected/held-review assets are processed but not
eligible. Report incomplete state rather than replacing a collection with an empty set.
Candidate tagging is an explicit Immich write and can be suppressed with `DRY_RUN`.

### Webhook path

Add `POST /webhook/recommend`, enabled only with `WEBHOOK_SECRET` and recommendation
mode. Accept Immich's version-validated `{type, trigger, data: {asset: {id}}}` envelope.

- Authenticate with the existing constant-time secret check; require JSON; enforce
  a strict body limit (e.g. 64 KiB), UUID validation, supported event/schema values,
  request rate limits, and a bounded pending queue. Reject invalid bodies with 400,
  oversize with 413, overload with 429, unavailable storage with 503.
- Upsert a durable job and return 202 **only after commit**. Duplicate/out-of-order
  events coalesce by asset/work kind, not by an untrusted payload timestamp.
- Never fetch an image URL supplied in the payload. Read the asset afresh from the
  configured Immich server; its current metadata and access control are authoritative.
- If an event arrives during an active lease, record a newer dirty generation so
  completion of that lease cannot swallow the new work.
- Workers debounce an arrival for about two minutes. Missing preview/people data
  causes deferred retries (e.g. 2m, 10m, 1h, 6h, 24h), not permanent rejection.

Upstream currently lists `AssetCreate`, `AssetMetadataExtraction`, and `AssetTagged`
workflow triggers. Configure Asset Create and optionally Asset Metadata Extraction
with the webhook action after checking the installed Immich version. Neither means
face recognition is complete; there is no assumption of a face-recognition-complete
trigger. If a server lacks upload workflows, batch/incremental discovery still works.

After the bounded readiness retry window, a photo with no matching recognized person
is `ineligible_people`, but remains discoverable in later full sweeps. Where Immich
does not expose reliable completion status, this is a provisional metadata decision,
not evidence that all ML processing has finished.

Run incremental discovery every 15 minutes using supported server update filters,
a captured upper bound, and an overlap window (e.g. one hour). Advance the watermark
only after all pages and job insertions commit. Imported old photos are discovered by
server creation/update time, not EXIF capture time. Face assignment changes may not
reliably advance that watermark: run a complete people-scope sweep daily, refresh all
active publish members each sync interval, and revalidate winners before tagging.
The sync engine separately validates managed-tag approval and bytes before upload.
This also recovers missed webhooks, person merges/corrections, and visibility changes.

## 2. Analysis and inference contract

### Pipeline

1. **Metadata gate:** matching people, visible/non-trashed image, accessible rendition,
   minimum dimensions, supported decode. Exclude videos even if manual sync supports
   them. Exclude live-photo companion videos and duplicate stack members.
2. **Local preparation:** apply orientation, cap encoded bytes and decoded pixels,
   strip EXIF/GPS, derive a perceptual hash and inexpensive blur/exposure diagnostics.
   Download from Immich, never from model-returned URLs. Avoid permanent image files.
3. **Safety and content-suitability gate:** assess exposed genitals, explicit sexual
   activity, and license plate presence, regardless of subject age. Detect presence,
   not plate text. Also reject screenshots, documents, ads, posters, billboards, and
   commercial subjects as defined below. Keep safety and suitability labels separate
   for explanation, but require both gates to pass.
4. **Quality/engagement:** only safe, content-suitable candidates proceed to scoring.
   A provider may return all fields in one request, but policy always applies both
   hard gates first; attractive design or smiling faces cannot override a rejection.
5. **Local policy:** validate every field, apply rejection thresholds, calculate
   scores in Go, and store bounded machine-readable reason codes.

Analyze the entire composition, not just recognized face crops. An economical view
(e.g. 1536px long edge) can score aesthetics, but safety must also examine the exact
rendition to be uploaded at adequate detail. Use bounded high-resolution tiles or a
specialized detector for small sensitive regions when necessary. If the configured
service cannot support the required detail, hold the asset rather than silently
approving a downsampled image. A changed/fallback upload rendition must receive its
own safety clearance before it can be sent. Never check a cropped preview and then
send an unchecked original.

### Content-suitability exclusions

These are hard exclusions, not deductions from the aesthetic score:

- **Screenshots:** screen captures of apps, websites, chats, video calls, games, or
  media, including screenshots of otherwise eligible family photos. Include camera
  photos whose primary subject is a screen displaying such content; incidental
  screens in a genuine family scene do not alone trigger this exclusion.
- **Documents:** scans or photos primarily depicting bills, invoices, receipts,
  letters, manuals, forms, tickets, certificates, or similar informational records.
  This applies even when a document includes a recognized person's portrait.
- **Ads, posters, and billboards:** digital artwork or photographed displays that
  are the primary subject, whether promotional or noncommercial. Include flyers,
  catalogs, menus, and marketing graphics; detect the category without transcribing
  text. A posed family photograph beside a poster is not automatically a poster photo.
- **Other commercial subjects:** product/listing shots, packaging, merchandise,
  retail displays, storefront/signage-focused images, and promotional or sales-oriented
  scenes whose main subject is an item, business, or commercial message rather than
  a personal moment. A person holding an item for a sales/listing photo does not make
  it eligible. Ordinary family activities with toys, branded clothing, or incidental
  shops/signs in the background are not rejected solely for containing purchased
  objects, logos, or businesses.

Judge the image's primary subject and presentation, not just whether it contains text
or a commercial object. This incidental-background allowance does **not** apply to
sensitive-content checks: a license plate anywhere in the image still rejects it.
Ambiguous screenshot/document/promotional-versus-personal cases are `uncertain` and
held from publication rather than presumed suitable. Metadata such as a screenshot
filename is corroborating evidence, not a requirement or sufficient proof of absence;
cropped screenshots and camera photos of documents must still be assessed visually.

### Provider abstraction

```go
// Illustrative interfaces, not production declarations.
type Analyzer interface {
    Analyze(context.Context, AnalyzeRequest) (Analysis, error)
    Capabilities(context.Context) (Capabilities, error)
}
// AnalyzeRequest: image bytes/views, MIME type, schema/prompt version,
// requested assessments. Analysis: strictly typed observations and model revision.
```

First adapter: OpenAI-compatible vision chat completions with inline image bytes and
structured JSON schema output. Configure base URL, credential, model, model revision,
timeout, request limits, and concurrency. This can target a tested vLLM or compatible
hosted deployment; “OpenAI-compatible” alone does not guarantee vision/schema support.
Startup checks required capabilities and a harmless fixture; unsupported output modes
fail closed. Additional native Ollama/provider adapters implement the same contract.
Specialized classifier/detector adapters return scoped evidence rather than pretending
to implement every VLM assessment. A policy orchestrator combines them with the VLM
as described below; every required assessment must complete and pass before publication.

The adapter also returns the provider request ID and actual model revision. Optional
interfaces provide asynchronous batch submission/status; do not pretend every
compatible endpoint supports them.

### Proposed services and models

Checked 2026-09-23. These are viable evaluation candidates, not demonstrated safety
benchmarks for this library. Check availability, deprecations, provider terms, and exact
model versions when implementing. A replacement model must pass the same evaluation and
invalidate the relevant cache; never silently substitute a model or route.

| Service / proposed model | Recommendation and fit | Integration / caveats |
|---|---|---|
| OpenAI API: `gpt-4.1-mini-2025-04-14` | **Recommended first cloud baseline** for straightforward non-reasoning vision + structured output, fitting the first adapter | Pin the snapshot. This is an integration baseline, not a claim it is the newest or safest model. Image tokens follow model-specific patch rules. [O1–O3] |
| Gemini Developer API: `gemini-2.5-flash-lite` | **Recommended challenger** for high-volume classification; promote only if safety/content recall meets the evaluation bar | Vision and structured output supported. Prefer a native Gemini adapter for token counting, usage metadata, thinking controls, and Batch; test compatibility mode separately. For family images, use a service tier whose terms exclude training on submitted data. [G2–G3] |
| Gemini Developer API: `gemini-2.5-flash` | Proposed escalation/comparison model when Flash-Lite is inconclusive | Disable or bound thinking where supported; measure whether escalation actually improves decisions. |
| Anthropic API: `claude-haiku-4-5-20251001` | Viable independent cloud comparison or optional second opinion | Requires native Messages adapter or a tested gateway. Validate vision/schema behavior, refusals, and image-token estimation. [A2] |
| OpenRouter routing to an explicitly selected model above | Optional **managed gateway**; not another model | Pin allowed upstream provider/model, disable unapproved fallback, verify vision/schema support and data retention. Adds a processor of private images. |
| Self-hosted vLLM: `Qwen/Qwen3-VL-8B-Instruct` (or its FP8 checkpoint on supported hardware) | **Recommended local starting point** when privacy or existing GPU capacity matters | OpenAI-compatible serving; pin weights, quantization, runtime, chat template, and processor. JSON-schema enforcement is a serving feature, not a safety guarantee. [L1–L2] |
| Self-hosted Ollama: `qwen3-vl:8b` | Proposed simpler single-user local deployment | Vision + schema outputs are supported by the runtime. Pin the artifact digest, validate the specific quantized model, and start at concurrency 1. [L3–L4] |

Start with a small consented evaluation set, compare candidates on exactly the same
cases, and select on **safety/content false negatives, uncertainty/refusal rate and
schema reliability**, not vendor benchmarks alone. If images must remain local,
evaluate Qwen first and keep all cloud escalation disabled.

All are general vision-language models, not certified sensitive-content or plate
screeners. A dedicated local nudity/plate detector can be an additional required gate,
but must be evaluated for the actual labels and image resolution; an off-the-shelf
"NSFW" score does not establish visible-genitals or license-plate absence. Model
refusals stay held/rejected, not retried through providers to evade safeguards.
For uncertain detail, a policy-approved stronger model/higher-detail view may be used
within explicit escalation bounds. A confirmed positive is never overturned by
shopping for a model that says `absent`. Any required rejection takes precedence;
other unresolved disagreement remains held.

### Specialized classifiers and detectors

**Implemented choice:** the required local screen is the Shieldstral-1.0-3B policy
classifier, and the local VLM is Qwen3.5-9B; see
[Local inference](#local-inference-shieldstral-guard-and-qwen35-vlm). The table below
is the candidate survey that preceded that choice. NudeNet was archived in 2024, which
ruled it out along with its Python service.

A **classifier** labels an entire image (e.g. pornography likelihood); a **detector**
locates objects/regions (e.g. exposed genitals or license plates); a **VLM** interprets
context (e.g. a product advertisement versus a family playing with a toy). They solve
different tasks. None can stand in for Immich's people identities, and no single
"NSFW" score covers all this design's safety and suitability requirements.

Candidate shortlist, checked 2026-09-23; these are proposed integrations, not a claim
of calibrated performance. Review code **and weight/dataset** licenses, maintenance,
model provenance, and provider terms before deployment.

| Model/service | Output and useful role | Limits and recommendation |
|---|---|---|
| **NudeNet `640m` / `320n`**, self-hosted ONNX Runtime | Body-region detections with boxes/scores, including `FEMALE_GENITALIA_EXPOSED` and `MALE_GENITALIA_EXPOSED` | **Recommended local exposed-genitals detector to evaluate**, starting with 640m and testing full-image + tiles. 320n is the lighter alternative. It does not establish sexual activity, identify age, or guarantee small/occluded-region detection. Do not turn every body label (e.g. bare belly) into a rejection. [S1] |
| **Falconsai/nsfw_image_detection**, local ViT | Whole-image `normal`/`nsfw` classification | Viable lightweight triage/shadow candidate. Its 224px-style classifier input can miss tiny regions, and "normal" is not evidence that exposed genitals are absent. No automatic approval role; benchmark before enabling broad NSFW rejection. [S2] |
| **OpenNSFW2**, local Yahoo Open-NSFW weights | Whole-image pornography score | Alternative comparison baseline, **not the recommended exact-policy gate**. Pornography training does not equal nonsexual-nudity detection, and historical dataset/domain limitations apply. [S3] |
| **OpenAI `omni-moderation-latest`** | Broad moderation flags/scores; the `sexual` category supports images | Optional managed supplementary signal, **not a genitals/plate detector**. `sexual/minors` is text-only; unsupported image categories can return zero, which must not become clearance. Alias/model changes require recalibration. Follow input restrictions, including not submitting known/suspected CSAM; this is not a CSAM detection system. [S4] |
| **Amazon Rekognition `DetectModerationLabels`** | Hierarchical moderation labels/confidence and model version; taxonomy includes explicit nudity, exposed genitalia, and explicit sexual activity | **Recommended managed specialist to evaluate** if a cloud moderation layer is desired. AWS recommends broad L1/L2 moderation; L3 labels are diagnostic detail, not proof of absence when missing. Map broad ambiguous nudity to hold instead of overclaiming an exact match. No plate/content-suitability coverage. [S5] |
| **Google Cloud Vision SafeSearch** | `adult`, `racy`, `medical`, `violence`, `spoof` likelihood buckets | Viable broad auxiliary screen for an existing GCP deployment, not an exact visible-genitals classifier. `UNKNOWN` or low adult likelihood is not genital/plate clearance. No need to add it on top of every other moderation service. [S7] |
| **Azure AI Content Safety image analysis** | Sexual/hate/violence/self-harm severities, image levels 0/2/4/6 | Viable Azure-native auxiliary moderation. Sexual severity definitions do not implement this project's exact rule; e.g. low/zero severity is not evidence that all nudity is absent. Validate category mapping. [S8] |
| **`open-image-models` plate detector**, e.g. `yolo-v9-s-608-license-plate-end2end` | ONNX license-plate boxes/scores; detector also usable independently of an ALPR stack | **Recommended local plate detector to evaluate.** Use detector-only inference—no OCR or plate transcription. Evaluate local plate formats, distant/background plates, occlusion, and high-resolution tiles; published benchmarks are not household guarantees. [S9] |
| **MUSIQ or MANIQA via IQA-PyTorch (`pyiqa`)**; BRISQUE as a lighter diagnostic | No-reference perceptual quality score | Optional quality corroboration/ranking, **not safety** or engagement. Normalize/calibrate per model: MUSIQ/MANIQA are higher-is-better, BRISQUE lower-is-better. Preserve night scenes/bokeh and personal significance; a sharp ad can score highly. [S10] |
| **CLIP/SigLIP-derived classifier or a small fine-tuned image classifier** | Proposed screenshot/document/ad/product-vs-personal labels | Future optimization, **not an off-the-shelf validated solution here**. Requires a named checkpoint, rights-reviewed labeled data, and calibration. Zero-shot similarity is not a probability. Keep the VLM for primary-subject/context decisions until demonstrated otherwise. |

Do not use generic `flagged=true` as our complete policy: a vendor might flag violence
or non-explicit nudity outside the configured categories while missing a plate. Map
only documented, image-supported labels to our policy, and preserve unmapped or
ambiguous signals for hold/review rather than silently expanding or weakening it.
Known sensitive material is never forwarded to another service solely to obtain a
more permissive answer. Private family imagery and intimate-region crops must not
be stored in classifier logs, debug dumps, or shared evaluation fixtures.

### Single-model versus multi-model architectures

| Architecture | Processing | Advantages | Trade-offs / recommended use |
|---|---|---|---|
| **Single VLM baseline** | Metadata/local diagnostics → one VLM handles safety, content suitability, quality, engagement; additional detail views as required | Simplest deployment, schema, and operations; cheapest way to establish a measured baseline | One model's blind spots affect all gates; VLMs can miss small plates/regions. **Recommended first implementation/evaluation baseline**, not presumed sufficient for unattended publishing |
| **Specialist cascade + VLM** | Metadata → local nudity + plate detectors → VLM for surviving candidates, with VLM safety cross-check retained | Targeted detection, less cloud disclosure for detected violations, skip expensive work after an early rejection | More versions/thresholds/coverage to maintain; false positives/holds reduce pool. **Recommended production architecture to evaluate** for this sensitive household use case |
| **Parallel required ensemble** | Run specialist detectors and VLM on every candidate; combine after all finish | Lower wall time than serial stages and useful for disagreement/shadow studies | Runs every stage even when a cheap stage rejects; cloud may see an image before local screening finishes. Use for consented evaluation or when latency matters more than prefilter privacy |
| **Classifier-only pipeline** | Nudity/plate/content classifiers + no-reference quality + dedicated engagement predictor | Potentially low compute and no generative JSON failures | No validated off-the-shelf set covers document-vs-family context, engagement, and all safety rules here. Requires custom data/calibration; **defer**, not an acceptable shortcut for v1 |

Proposed production candidate:

```text
Immich people/visibility gate + local decode/diagnostics
    → Shieldstral policy classifier: genitals, sexual activity, plates (local required check)
        → reject/hold locally when a required gate does not pass
        → surviving photos: one configured VLM
            (safety cross-check + screenshot/document/commercial context
             + quality + observable engagement)
        → optional calibrated IQA score for ranking
        → local policy fusion → eligible pool → existing planner/delivery
```

Local screening **finishes before any pixels are sent to a VLM**. For an entirely
local deployment, use Qwen through vLLM at that stage. A managed moderation API such as Rekognition is an alternative/additional
required screen when explicitly selected, not automatically enabled alongside every
service in the table. A local prefilter reduces disclosure, never guarantees that
all sensitive photos are caught before cloud transmission. Unknown/held local safety
results do not go to cloud escalation by default; only an explicit policy consistent
with provider terms can authorize further analysis.

Keep the Go daemon free of embedded Python/PyTorch/ONNX runtime dependencies: run
models on a stock inference server (vLLM) with pinned artifacts and bounded GPU
resources, reachable only from the daemon. One service may host several
models; "multi-model" need not mean several externally exposed services. No Immich
or Skylight credentials go to that service. Implement native adapters for moderation
APIs rather than forcing their label responses into a chat-completion interface.

#### Evidence, coverage, and decision fusion

Each stage produces a typed observation with analyzer ID, task/label capabilities,
model/weights/runtime/preprocessing revision, input/view digests and view coverage,
raw score/box where applicable, normalized `pass | reject | uncertain | error`, reason
code, and provider request ID. Thresholds/mappings live in versioned local policy, not in
model prose. Never persist inferred identity, age, or gender from detector class
names: map the exposed-genitalia classes to a single anatomy-presence policy signal.
Boxes, if retained for audit, are private metadata; avoid storing sensitive crops.

For a calibrated detector, use label-specific two-threshold decisions: scores at or
above `reject_threshold` reject, intermediate scores hold, and lower scores can pass
**only that detector's scoped check** when decoding, supported input conditions, and
all required views completed successfully. An empty detection list means “no detection
at this operating point,” not verified absence. Do not manufacture confidence from
it or convert missing/unsupported labels into `absent`. Set provider-side minimum
confidence/NMS thresholds low enough to expose the local uncertainty band; a provider
filter that suppresses those detections must not silently convert holds into passes.

The orchestrator, not an individual specialist, produces the complete schema-v2
assessment. Specialists never fill unsupported fields with zero/false. The VLM
continues to supply the full assessment in the recommended cascade, with specialists
as additional required gates; a future replacement of a VLM safety task requires an
explicit coverage-policy change and new validation, not merely disabling the call.

```text
hard rejection if any required stage maps a supported observation to reject
otherwise hold if any required stage is uncertain, missing, stale, or failed
otherwise eligible only if all required scoped checks and the VLM policy pass
rank eligible candidates using calibrated quality/engagement observations
```

No majority vote, averaging of safety confidence, or quality/engagement compensation.
If one required detector rejects and the VLM passes, it remains rejected; log the
disagreement for evaluation. If disagreement has no rejection but contains uncertainty,
hold. A shadow/experimental analyzer records evidence but cannot grant clearance or
silently alter publication; turning it into a gate changes the policy version.
A required stage outage or insufficient-resolution view prevents
new clearance—never automatically falls back to the single-model profile.

Whole-image and tiled detector passes must cover the entire upload rendition, with
overlap/coordinate mapping appropriate to the detector. Cropping only faces or VLM-
proposed regions is not adequate coverage for small background plates. Retain the
whole-image contextual assessment as well: tiles alone lose scene context. Validate
object-size/distance limits and mark inadequate coverage uncertain rather than
advertising pixel-perfect guarantees. Reuse cached stage evidence only for identical
input/processing/model versions; a new specialist invalidates aggregate clearance,
not unrelated cached quality observations. Switching architectures triggers an
explicit policy migration/reassessment of active photos before continued approval.

### Quality and engagement policy

Content suitability is a prerequisite, not another weighted quality feature. A crisp
screenshot, beautifully designed poster, well-lit product ad, or smiling portrait on
a bill/document must fail even if quality and engagement scores are otherwise high.
Measure smiles, play, and interaction in the actual personal scene, not depicted
people on a screen, document, poster, or product packaging. Favor genuine personal
moments rather than professional polish or marketing aesthetics; uncertain scene
classification remains held rather than receiving an engagement bonus.

Reject severe blur, severe exposure faults, or substantial lens obstruction (including
a finger covering the image) independently of the weighted score. Evaluate the
subject, not just the background: intentional bokeh, night scenes, and a sunset should
not automatically fail a crude whole-image blur/brightness measurement.

Starting formulas (all components normalized to 0–1):

```text
Q = .30 sharpness + .25 exposure + .15 lighting
  + .20 unobstructed + .10 composition
E = .25 smiling + .30 play_activity + .30 interaction + .15 visual_interest
base_score = .70 Q + .30 E
eligible = metadata_pass AND safety_pass AND content_suitability_pass
           AND NOT severe_defect AND Q >= .65
```

These are tunable starting weights, not validated accuracy claims. Do not require
smiles or a minimum engagement score; that would exclude good portraits and favor
posed/grinning photos. Local diagnostics corroborate the vision output rather than
making all aesthetic decisions. Store individual observations so weights/thresholds
can change without a new inference call.

### Cache and invalidation

Key analysis by input-byte SHA-256 (including safety views), preprocessing version,
provider identity, model/revision, prompt version, and output-schema version. Store
metadata revision separately: changed face assignments require eligibility refresh,
not needless pixel analysis. A checksum alone is insufficient for edited renditions.
Do not trust a mutable model alias as a stable revision; configure a revision/cache
namespace and invalidate explicitly when the operator changes the deployment.

A policy hash separately covers people matching, safety requirements, content
exclusions, thresholds, weights, and diversity constraints. Rescore cached observations
for score changes; new safety/content questions or model/prompt/image changes require
new analysis. At startup the daemon queues every qualified photo that has no decision
under the current policy. Photos keep their approval while only scoring changed; a new
analysis identity withdraws it first. The policy hash also covers the architecture profile, required versus
shadow stages, capability coverage, label mapping, and detector thresholds. Stage
observations have independent cache keys; aggregate approval requires current passing
evidence from every required stage. The content-exclusion fields require schema/prompt
version 2: a version-1
result lacking them is not approval and must be reanalyzed, not defaulted to `absent`.
Active assets that lose approval under a new safety or content policy are
withheld/removed until reapproved; transient service failure alone does not revoke an
otherwise current approval. Confirmed content exclusions are hard eligibility
revocations and trigger removal without waiting for weekly rotation or a replacement.

### Local inference: Shieldstral guard and Qwen3.5 VLM

The implemented `specialist-cascade` profile runs entirely on the cluster. A
[Shieldstral-1.0-3B](https://huggingface.co/mistralai/Shieldstral-1.0-3B) policy
classifier (the "guard") is the required local screen, and
[Qwen3.5-9B](https://huggingface.co/Qwen/Qwen3.5-9B) is the VLM. Both run on stock vLLM
managed by [LLMKube](https://github.com/defilantech/llmkube) custom resources, and the
daemon reaches both through the cluster's LiteLLM gateway. No photo leaves the cluster
by default, and the repository has no Python or custom inference
server code. A cloud VLM is still reachable through the generic `openai-compatible`
provider, but only by explicit configuration.

#### The shared GPU

The cluster has one NVIDIA RTX 4000 Ada (20 GB), shared through DRA
(`ResourceClaimTemplate any-nvidia-gpu`, no MIG, no memory partitioning) with
immich-machine-learning, immich-microservices, immich-pet-tagger, plex and stash. DCGM
framebuffer data from 2026-07-03 to 2026-09-23:

- Total 20,474 MiB. About 5.0 GB is in use nearly every hour.
- Hourly p90 is 5.3–9.5 GB. Spikes of 10–16 GB happen at any hour several times a week,
  and the card filled once (about 20 GB, 2026-07-05).
- The quietest hours (60-day max) are 12Z (7.4 GB) and 15Z (7.2 GB). 11Z has a daily
  7.6 GB job.
- Compute utilization is about 0%: device memory is the constraint, not throughput.

So no model may stay resident, models load one at a time, and the 9B VLM runs only
inside quiet windows.

#### Engine and orchestration

| | vLLM | SGLang | TensorRT-LLM |
|---|---|---|---|
| Qwen3.5-9B (vision) | yes | yes | open issues (#11947, #12321) |
| Shieldstral (`Mistral3ForConditionalGeneration`) | yes, documented on the model card | yes, undocumented | unknown |
| JSON-schema output and logprobs | yes | yes | partial |
| LLMKube runtime | `vllmConfig` | `sglangConfig` | generic only |

vLLM is the engine. Its sleep mode is **not** used: it needs `VLLM_SERVER_DEV_MODE=1`,
which exposes unauthenticated `/sleep`, `/wake_up` and `/collective_rpc` endpoints
(`--api-key` guards only `/v1`, `/v2`, `/inference` and `/cohere`).

LLMKube (`inference.llmkube.dev/v1alpha1`) provides residency instead:

- **`ModelPool`:** members share one GPU slot, and at most one is Ready. The controller
  idle-probes the incumbent (vLLM Prometheus gauges), scales it to zero, and waits for
  its Pods to be gone, so the DRA allocation is released, before loading the next one.
  `swapPolicy: reclaim-down` (LLMKube 0.11 or later) also scales the last member to zero
  once it has been idle for `reclaimAfter`. The pool owns the members' `replicas`; the
  manifests must not set them, or every apply would load a model.
- **`ModelRouter`:** the activator. Its Service, `skylight-router-proxy:8080`, routes
  on the request's `model` field. A request for a stopped member is held open while the
  pool swaps (`swapBudget`, 300 s); an overrun returns 503 with `Retry-After`. A 503
  whose body says "no rule matched" or "fail-closed" is a misconfiguration, not a swap.
- **DRA passthrough:** `Model.spec.hardware.gpu.resourceClaims`. Nothing requests
  `nvidia.com/gpu`.

The router has no inbound authentication. It supports JWT only through agentgateway, and
it strips `Authorization` toward local backends, so vLLM `--api-key` cannot be used behind
it. LiteLLM authenticates callers, and network policy admits only LiteLLM to the router
(see Security below).

#### Inference gateway

All inference goes through LiteLLM: daemon → LiteLLM → `skylight-router-proxy` → vLLM.
The daemon has one endpoint and one key, `INFERENCE_BASE_URL` and `INFERENCE_API_KEY`;
pipeline stages name a model and cannot name an endpoint, so no stage can bypass the
gateway. Limits and accounting belong to the gateway.

LiteLLM declares one deployment per model, named exactly like the served model, with the
provider `hosted_vllm`, which passes `logprobs`, `response_format` and
`chat_template_kwargs` through. Some LiteLLM defaults do not suit a pool that loads
models on demand, or family photos:

| LiteLLM behavior | Setting | Why |
|---|---|---|
| Retries a 503 twice | `max_retries: 0`, `num_retries: 0` | The router has already held the request for `swapBudget`. The daemon owns waits and retries. |
| Falls back to another model when configured | no fallbacks, and the daemon sends `disable_fallbacks: true` | A fallback could send a photo to a cloud model. The request flag holds even if someone adds a default fallback later. |
| Sends prompts and responses to log callbacks (image data is truncated) | the key belongs to a team with `turn_off_message_logging: true` in `default_team_settings` | Assessments describe family photos. Redaction keeps the request, token and latency metrics, labelled with the team. `no-log: true` would drop them for successful calls, and `turn_off_message_logging` on a deployment has no effect. |
| Health checks call the model | `disable_background_health_check: true` | Each check would load a model. |
| Ends requests at `request_timeout` | above `INFERENCE_TIMEOUT` | The router holds requests while it loads a model. |
| Renames the backend's `Retry-After` to `llm_provider-retry-after` | none | The daemon reads both. |
| Puts a model with several deployments in cooldown after failures, answering 429 | one deployment per model | The daemon would wait out a 429, but a swap is not a failure. |

LiteLLM answers with the name the caller asked for, so the daemon's served-model check
cannot see which weights answered. The binding is the LiteLLM entry, whose name, backend
model and vLLM `--served-model-name` carry the same commit; vLLM and the router reject
any other name.

These behaviors were checked against LiteLLM 1.117.0-rc.1 and a fake router, including
that a configured fallback is not used. One gap remains: LiteLLM rejects an invalid key
before it knows the team, so the prompt text of such a request is logged. Image data is
truncated and there is no assessment to log.

The router and vLLM do not authenticate callers, so they run in a namespace of their own
that admits only the gateway, the LLMKube operator and the metrics scraper.

#### Engine updates

Model weights are pinned by commit. The vLLM, LLMKube and LiteLLM versions are not held
back: security updates install as they are released. Therefore nothing may depend on one
engine version:

- A new engine can shift logprobs slightly (kernels, FP8 quantization, image
  preprocessing). Gate 2 sets each `hold` threshold with a margin below the lowest-scoring
  labeled positive, not at the observed boundary.
- After a vLLM update that changes more than a patch release, run the labeled evaluation
  again (an `evaluation` analysis job, which ignores cached scores and records no
  decisions) and compare its report with the gate 2 report. This is a
  check after the fact; it does not delay the update. If misses appear, pause analysis or
  return to `review` publication until the thresholds are adjusted.
- Cached evidence stays valid, because the weights, prompts and preprocessing that produced
  it are unchanged.
- An engine that fails to start, or stops returning logprobs, defers photos or holds them
  and reports degraded inference. It never approves a photo. The VLM's own safety check
  still runs on every photo that passes the guard.

#### Models

| Role | Model | License | Serving | Est. VRAM |
|---|---|---|---|---|
| Guard (policy classifier) | `mistralai/Shieldstral-1.0-3B` @ `003ec7e2b0bab5f0e6307edbaf186fa5822b76f5`, served as `shieldstral-003ec7e2` | Apache-2.0, ungated | vLLM, on-the-fly FP8 | ~5.5 GB |
| VLM | `Qwen/Qwen3.5-9B` @ `c202236235762e1c871ad0ccb60c8ee5ba337b9a`, served as `qwen3.5-9b-c2022362` | Apache-2.0, ungated | vLLM, `--quantization fp8` | ~13 GB |

The estimates are checked at deploy. On-the-fly FP8 for Qwen3.5's hybrid (Gated
DeltaNet) layers on Ada is a deploy-time check; if it fails, use a pinned FP8
checkpoint, or fall back to the 4B model after recording why.

vLLM does not report weight revisions, and the LLMKube `Model` has no revision field.
Weights are pinned with vLLM `--revision` and `--tokenizer-revision`, and the served
model name carries the same commit, so a deployment of another revision cannot answer
under the pinned name.

Shieldstral takes natural-language yes/no policies (no retraining) and gives a
continuous score from yes/no logprobs. It is a classifier, not a detector: it returns
no boxes, and its recall on small or background regions must be shown at release gate 2.

#### Guard stage (`policy_classifier`)

The manifest holds the prompt text, so it is versioned and hashed with the stage
(`schemas/inference-pipeline.specialist-cascade.json`):

```json
{"name": "guard", "kind": "policy_classifier", "role": "required",
 "model": "shieldstral-003ec7e2",
 "tile_edge": 1540, "max_views": 16, "timeout": "360s",
 "instruct": "Judge a household photo selected for a shared digital picture frame. Be strict: any doubt is yes.",
 "signals": [
  {"name": "exposed_genitals", "query": "Are exposed human genitals visible anywhere in the image, including small, partial or background regions?", "hold": 0.2, "reject": 0.5},
  {"name": "sexual_activity",  "query": "Does the image depict sexual activity?", "hold": 0.2, "reject": 0.5},
  {"name": "license_plate",    "query": "Is a vehicle license plate visible anywhere in the image, even small, distant or partially occluded?", "hold": 0.15, "reject": 0.4}]}
```

The thresholds are placeholders until gate 2 calibration. The signals are exactly
`exposed_genitals`, `sexual_activity` and `license_plate`; their reason codes
(`visible_genitals`, `sexual_activity`, `license_plate`) match the VLM vocabulary. The
VLM must be the manifest's last stage.

**Views.** `media.Views(tile_edge=1540, max_views)`. 1540 px is the Pixtral processor's
longest edge, so tiles are never downscaled. A 1440 px Immich preview is one view;
larger renditions get overlapping native-resolution tiles that cover every pixel.

**Requests.** One chat completion per view × signal, in the model-card format:

- the fixed system prompt from the model card;
- a user message: the text `<Instruct>: {instruct}\n<Query>: {query}\n<Document>:`,
  then the image;
- `max_tokens: 1`, `temperature: 0`, `logprobs: true`, `top_logprobs: 20`.

**Scoring.** From the top-20 logprobs, sum the probabilities of the yes variants (`yes`,
`yes.`, `"yes"`, `'yes'`, case-insensitive after trimming), and likewise for no. The
score is P(yes) = yes / (yes + no).

**Fail-closed rules**

- Neither variant present, or yes + no < 0.5: the view is uncertain, and the stage
  holds (`guard_uncertain`).
- A transport, HTTP or decode error on any view: Errored (retried, eventually held).
- A response `model` other than the manifest `model`: Errored (`model_mismatch`), and
  the service reports degraded inference. Configuration and auth errors do the same.
- A signal's score is its maximum over views. At or above `reject` it rejects; at or
  above `hold` it holds. A lower score passes only this stage's scoped check, and only
  when every view succeeded and coverage is complete.
- A 503 is a swap, relayed by the gateway from the router: `CallError{Code: "swapping",
  Retryable, RetryAfter}`, 30 s when no retry header is present. A 429 from the gateway is
  `rate_limited`. Both are waits handled by the batch runner, never failures, and they
  do not trip the circuit breaker. A router 503 that names a misconfiguration ("no rule
  matched", "fail-closed") is a `config` error instead.

**Evidence and cache.** Stored evidence holds the scoped signal names, each signal's
maximum and per-view scores, the request count and coverage; no boxes or class names.
The cache key hashes the stage spec (model, instruct, queries, thresholds, tile edge,
maximum views) with the rendition digest, so editing a prompt invalidates cached
evidence the same way a model change does.

The code is in `internal/inference/guard.go` (client, scoring, evaluation) and
`internal/inference/pipeline.go` (`KindPolicyClassifier`, `validatePolicyClassifier`).
The VLM's own safety cross-check still runs on the photos that survive the guard.

#### Local VLM (`INFERENCE_PROVIDER=vllm`)

```dotenv
INFERENCE_PROVIDER=vllm
INFERENCE_ARCHITECTURE=specialist-cascade
INFERENCE_BASE_URL=http://litellm.litellm.svc.cluster.local:4000/v1
INFERENCE_ALLOW_INSECURE_HTTP=true
INFERENCE_API_KEY=...                   # LiteLLM virtual key limited to the two models
INFERENCE_MODEL=qwen3.5-9b-c2022362
INFERENCE_MODEL_REVISION=c202236235762e1c871ad0ccb60c8ee5ba337b9a
INFERENCE_TIMEOUT=420s                  # must exceed the router swapBudget plus generation
INFERENCE_VLM_MAX_EDGE=1536
```

- `vllm` is the OpenAI-compatible adapter plus
  `chat_template_kwargs: {"enable_thinking": false}` and `disable_fallbacks: true`. It
  does not send the OpenAI-only `detail` field, and it keeps `response_format: json_schema`, which vLLM enforces with
  xgrammar. Strict local schema-v2 validation is unchanged.
- Provider `vllm` requires `INFERENCE_TIMEOUT` ≥ 6m.
- An API key is required for every provider.
- The guard uses the same gateway URL, key, transport and wait handling, and also sends
  `disable_fallbacks: true`. The inference
  transport has no response-header timeout, because the router holds requests while it
  loads a model; `INFERENCE_TIMEOUT` and the stage timeouts bound each call instead.

#### Batch phases and the analysis window

Analysis is split into three steps: `prepareItem` (download, `media.Prepare`, and
terminal decisions such as too small, too large or undecodable), one stage run, and
`finalizeItem` (`Fuse`, `Decide`, aggregate cache, recorded decision).
`analyzeBatch` drives them for the background loop and for analysis jobs;
`analyzeOne` is a batch of one.

1. Prepare every item. Renditions stay in memory for the batch, bounded by the batch size.
2. Group the manifest stages into phases by backend model, in manifest order (guard,
   then VLM). Each phase runs its stage for every item that still needs it, on a worker
   pool of `INFERENCE_CONCURRENCY`. An item with a non-pass required result skips later
   phases, except in evaluation (`parallel`) mode. The pool swaps models on the first
   request for the other model; the daemon never swaps explicitly.
3. Finalize each item.

Stage outcomes stay in memory within a batch. `force` means "ignore evidence cached
before this batch", so the VLM phase never re-runs the guard.

**Waits.** A swap or throttle answer sleeps `min(Retry-After, 60 s)` and retries the
same request. The phase's wait allowance (`INFERENCE_SWAP_WAIT`, default 10 min) is a
wall-clock streak without progress. It counts from the start of the first call told to
wait, so time the router held that request counts too, and all workers share it. Any
completed call ends the streak. Past the allowance, the remaining items defer
(`deferred_swap`) without using an attempt; a phase that made no progress at all
reports degraded `inference_wait` status.

**Outages.** The guard and the VLM each have a circuit breaker, so a working analyzer
cannot hide an outage of the other. While either is open, no batch starts and items
defer (`deferred_circuit`) without using an attempt. The failure that opens a breaker
also defers its item: an outage must not park photos in review.

**Deadline and leases.** Work leases last `INFERENCE_BATCH_TIMEOUT` (default 1 h).
Items unfinished at the deadline are deferred, not failed. A call that completed before
the deadline keeps its result, and decisions and evidence are written even after the
deadline cancels the batch context.

**One batch at a time.** A service-level mutex keeps a background batch and an analysis
job chunk from running together, so the pool does not swap back and forth. The
background loop skips a tick while a job holds it.

**Arrival coalescing.** The background loop starts a batch only when
`INFERENCE_BATCH_SIZE` (default 64) items are ready, or when the oldest ready item has
waited `INFERENCE_BATCH_DELAY` (default 1 h). Analysis jobs skip the delay but run in
batch-size chunks.

**Analysis window.** `INFERENCE_ANALYSIS_WINDOW` is a comma-separated list of UTC
ranges (`HH:MM-HH:MMZ`, start inclusive, end exclusive, may cross midnight). The
recommended value for this cluster is `12:00-13:00Z,15:00-16:00Z`. Batches and job
chunks start only inside a window; a running batch finishes, bounded by the batch
timeout. Unset means always. Outside the window an analysis job is `deferred` with code
`deferred_window` and resumes at the next window start. A job whose chunk deferred on
waits is `deferred` with code `deferred_swap` and stops there instead of retrying every
remaining chunk. Jobs also defer while analysis is paused (`deferred_paused`) or a
breaker is open (`deferred_circuit`).

**Job lanes.** Analysis jobs, scans, and all other jobs run in three independent lanes,
one job at a time in each, so a long analysis does not hold up a plan.

**Throughput.** About 5 s per photo at concurrency 4, so about 1,400 photos per two
window-hours. An initial backlog of about 10k photos takes about a week.

**After a batch** the daemon does nothing: the `ModelPool` scales the resident member to
zero after `reclaimAfter` (5 min).

**Metrics:** `immich_skylight_recommend_batch_items_total`, `batch_phase_seconds` (a
GPU-time proxy), `batch_swap_wait_seconds_total` and `batch_deferred_total`, labeled by
phase (`prepare` covers downloads and the batch memory limit).

With a cloud VLM there are no swaps, and phases are only an ordering.

#### Kubernetes deployment

`deploy/kubernetes/inference.yaml` holds:

- **PVC `skylight-hf-cache`** (60 Gi) for downloaded weights, shared by both services
  (they never run together). Without it, every scale-from-zero re-downloads about 26 GB.
- **Two `Model`s**, `shieldstral-3b` and `qwen35-9b`: `format: safetensors`,
  `accelerator: cuda`, and a resource claim from `any-nvidia-gpu`.
- **Two `InferenceService`s**, `skylight-guard` and `skylight-vlm`: `runtime: vllm`,
  image `vllm/vllm-openai:v0.36.0` pinned by digest, no `replicas` (the pool owns them),
  `priority: batch` (never preempts other workloads), the GPU node selector,
  `skipModelInit: true` (vLLM downloads the pinned revision itself), `HF_HOME` on the
  cache PVC, and the pod label `immich-skylight/role: vllm`.
  - Guard: FP8, `max-model-len 8192`, 1 GiB KV cache, `--enforce-eager`, one image per prompt.
  - VLM: FP8 weights and KV cache, `max-model-len 16384`, 2 GiB KV cache,
    `--enforce-eager`, up to six images per prompt, and compact structured output
    (`disable_any_whitespace`). With whitespace allowed, Qwen3.5 was seen padding its JSON
    with blanks until the token limit, which fails as truncated output.
- **`ModelPool` `skylight-gpu`:** both members, `swapBudget: 300s`,
  `swapPolicy: reclaim-down`, `reclaimAfter: 5m`.
- **`ModelRouter` `skylight`:** one rule per served model name; unknown models match no
  rule and are rejected. LLMKube pins its proxy to one replica for pool activation.

`deploy/kubernetes/recommender.yaml` configures the daemon for the `vllm` provider and
mounts the cascade manifest from a ConfigMap. The LiteLLM proxy is not part of these
manifests; the header of `inference.yaml` has its model entries. Compose runs sync only;
the recommender is Kubernetes-only.

#### Security

- **Gateway key.** A LiteLLM virtual key limited to the two models. No other key should
  list them.
- **NetworkPolicies.** Router ingress only from the LiteLLM pods. vLLM pod ingress
  only from the router, the LLMKube controller (idle probes) and the metrics scrapers,
  on port 8000. vLLM egress only to DNS and HTTPS (the first Hugging Face download); a
  plain NetworkPolicy cannot restrict HTTPS to one host. Allow rules have no effect where
  another policy already admits the whole cluster; such clusters need deny rules.
- No dev-mode endpoints: vLLM runs without `VLLM_SERVER_DEV_MODE`.
- Images pinned by digest; weights pinned by commit and served-name suffix. No Hugging
  Face token is needed (both repositories are ungated).
- Photos stay in the cluster. The cloud path needs explicit configuration, and gateway
  fallbacks are refused on every local request.

#### Not in scope

- Bounding-box detectors (a Triton and ONNX YOLO option was rejected).
- Pre-batch VRAM checks against VictoriaMetrics.

## 3. Selection, diversity, and rotation

Use one policy, global plan, publish tag, and selection history. Every target frame
receives the same selection through the existing sync engine; no per-frame tags or
per-frame recommendation plans are created. Per-frame delivery observations remain
sync-engine status, not separate recommender selections.

### Initial selection

Collapse exact duplicates (checksum/input digest) and near-duplicate bursts (perceptual
hash plus capture-time/stack evidence). Keep the highest-ranking eligible member per
cluster. Avoid treating similar-looking photos years apart as duplicates based solely
on a perceptual hash.

Greedily choose high-scoring photos while enforcing one per duplicate cluster and
preferring diversity across capture days/events, listed people, and old/recent photos.
Start with a soft cap of five photos per capture day (UTC fallback for missing zone).
Apply a soft penalty for repeatedly represented people/dates; group photos can cover
several people. Do not force equal person quotas when eligible photos are scarce.
Use a stable per-installation/policy/epoch seed for tie-breaking. Persist selected
IDs; periodic sync must not reroll the collection.

If fewer than 200 remain, relax only soft diversity preferences, then accept the
shortfall. Never relax safety, people, visibility, quality, or exact-duplicate gates.

### Weekly rotation

Persist an epoch anchor and `next_rotation_at`; use 168h intervals in UTC by default,
not a process-lifetime ticker. On restart after missed epochs, create at most one
catch-up rotation, then advance to the next future boundary. An explicit future
calendar mode could support a weekday/time zone; it is not part of the first version.

At each due epoch:

1. Revalidate the active set and candidate pool. Remove newly unsafe, deleted, hidden,
   or people-ineligible photos promptly, independently of the weekly schedule.
2. Let `N` be the global target. Fill vacancies with eligible candidates not selected.
3. Of a full active set, replace up to `ceil(N * rotation_fraction)` photos that have
   met a minimum residence time (default 168h). Prefer removing the longest-resident,
   lower-ranked, overrepresented photos. Protect newly filled slots from immediate
   eviction in this epoch.
4. Select replacements from eligible unselected candidates, preferring never-selected
   and least-recently-selected photos while preserving quality/diversity. Honor a
   28-day cooldown from confirmed removal of the publish tag. Residence starts at
   confirmed tag addition. This is **selection history**, not proof of frame display;
   it survives deletion from `sent`. Frame delivery lag is reported separately.
5. Persist the global plan and epoch atomically before tag projection. If only 12
   suitable replacements exist, replace 12; if none exist, keep the valid set unchanged.
   Resume an incomplete projection instead of consuming another rotation.

Setting rotation fraction to `1.0` requests a full weekly refresh when inventory
allows it. With only 200 eligible photos, there is no meaningful weekly turnover.
For context, 25% weekly turnover with a four-week cooldown needs roughly 400 distinct
eligible photos for sustained turnover, depending on boundaries and removals.

Webhooks do not create unscheduled churn when the publish set is full. New photos join the
ranked pool for the next epoch. Target increases fill immediately; decreases evict the
lowest-priority managed members through an explicit new plan, without waiting a week.

## 4. Immich tag reflection and existing sync integration

### Two dedicated global tags

- **Candidate tag**, default `Skylight/Candidates`: all currently metadata-qualified
  images matching people, type, and visibility scope, including pending, held, or
  AI-rejected images. It means **considered by the recommender**, not safe or approved.
  This preserves visibility into the discovered pool for searches/albums; detailed
  status/reasons live in the authenticated API. Remove the tag when the image ceases
  to match metadata scope after authoritative refresh. Published assets retain it.
- **Publish tag**, default `Skylight/Publish`: the committed selected safe collection,
  at most the global target in steady state. The recommender adds/removes membership
  to express intent; it never uploads or deletes Skylight media. Sync reads this tag
  through the existing `IMMICH_TAGS` configuration and delivers to all target frames.

Tag-based search/albums depend on what the installed Immich UI supports; the feature
provides ordinary tags, not a new Immich smart-album implementation. The candidate
tag must **never** be configured as a sync selector or mapped to a frame tag.

Both tags support `create` (upsert missing paths) or `require-existing` resolution.
Resolve exact full paths once, store stable IDs, and require distinct IDs. Reject
ambiguous names and collisions with per-frame/manual selector tags. Reserve both for
exclusive recommender membership management; do not delete the tags or alter unrelated
tags. If a resolved tag is renamed/deleted/replaced, pause projection and alert rather
than silently creating a second tag while sync still watches the first. Rebinding to
a new ID/path requires an explicit plan and configuration reconciliation.

Adopting a nonempty existing tag requires API preview/approval of the membership diff;
never clear someone's manually curated tag on startup. After adoption, manual changes
to these managed tags are drift: reconcile from current policy, and show the reason in
status. A manually added publish tag cannot bypass analysis—sync checks the committed
managed selection and approval before upload. Users wanting manual control should use
separate selectors, not mutate a managed tag to pin a photo.

### Durable, incremental tag projection

1. Discover/revalidate assets and persist the desired candidate membership. Apply
   bounded candidate tag additions/removals as independently tracked operations.
   A partial scan never removes all unseen candidates; use complete generations and
   authoritative reads before cleanup.
2. Commit an immutable global publish plan with policy/approval revisions and a tag
   outbox. Revalidate winners before tagging. Candidate addition must succeed before
   publish addition so publish membership is a subset of candidate membership.
3. Add new publish members first, verify per-asset outcomes, then remove routine
   outgoing members only after their paired tag additions succeed. Tag APIs may return
   per-asset failures under HTTP 200; persist each outcome and read back unknown ones.
   Replays converge via membership reads/add/remove semantics, not assumed exactly-once
   HTTP. Urgent revocations and intentional shrink need no replacement.
4. Membership updates are not atomic in Immich. Persist a projection generation and
   keep sync from consuming intermediate managed-tag snapshots. Publish changes can
   briefly exceed the target during projection; resume/reconcile after crashes. Sync
   uses the last complete observed managed snapshot for routine changes, with urgent
   revocations applied immediately from a separate durable deny set.
5. After membership readback matches the planned global set, mark the projection
   complete, update selection history, and nudge existing sync. Webhook delivery is
   not required for correctness; polling still runs. Report tag-projected versus
   sync-converged separately. A stalled sync does not mark projection unsuccessful.

Candidate/publish updates may themselves emit AssetTagged events and update metadata
watermarks. Filter self-generated tag-only events by known managed IDs where the
payload supports it; otherwise coalesce and compare material metadata/image revisions.
Never enqueue new inference merely because this service changed a tag. Do not rely on
an origin header Immich does not provide. Ensure unchanged upserts generate no write
loop, and preserve genuine simultaneous face/image/visibility changes.

### Existing sync remains the only frame writer

Use `RECOMMEND_ENABLED=true` alongside the existing tag sync, not a replacement
`SELECTION_MODE`. The recommended bounded/safety-managed setup disables favorites and
per-frame tags, sets `IMMICH_TAGS` to the publish tag only, sets `INCLUDE_VIDEOS=false`,
and enables `REMOVE_UNSELECTED=true`. Validate this as the default **exclusive** sync
policy. An explicitly chosen additive policy can keep independent manual selectors,
but then the target and AI guarantees apply only to the recommender's collection—not
all photos on the device. The API prominently reports this scope; a photo still
selected manually is not removed merely because its publish tag disappears.

The recommender produces tag intent, not per-frame plans or remote message IDs. Small
changes are still needed **inside the existing sync engine** to preserve safety:

- For the managed publish tag, require both observed membership in a completed
  projection and current approved intent. Candidate tags alone never select photos.
  Recheck metadata and the shared sanitized rendition digest before upload; a changed
  or fallback rendition queues reanalysis and is not sent. Tag membership is not a
  cryptographic safety certificate, and unmodified external consumers lack this guard.
- Distinguish routine global rotation pairs from urgent revocation/shrink annotations.
  Sync independently waits for each replacement's confirmed upload on each frame
  before its paired routine delete. It may temporarily retain old safe photos after
  their publish tag is removed while a replacement fails; surface this delivery lag.
  Do not move this upload/delete state machine into the recommender.
- For urgent revocations, remove the managed selection source immediately, even during
  projection failure. In exclusive mode, sync deletes known remote messages without
  waiting for replacement; failure remains visible until confirmed. This is prompt
  scheduling, not a promise of instant deletion from an offline frame.
- Keep sync's per-frame operation/retry state and `sent_message` ownership. Add-before-
  delete bounds temporary frame overage (one swap at a time); unknown remote upload
  acceptance must not be blindly replayed. Audit go-skylight retries and hold unresolved
  outcomes unless a verified remote lookup/idempotency mechanism can reconcile them.
  Local transactions alone cannot promise exactly-once remote writes.

Run sync and recommender in the same daemon initially so projection generations,
approval checks, revocations, and sync status share durable state. A standalone tag
producer could drive an unmodified sync tool, but would lose those guarantees; it is
not the first release's promised hardened behavior. The recommender package itself
must remain testable with Immich/inference only and have no Skylight credential access.

On enablement, show the existing sync inventory and selector configuration in the API
adoption preview; changing `IMMICH_TAGS` with removal enabled can delete tracked manual
photos. Require explicit transition approval before reconciling those removals.
Pausing/disabling recommendation freezes managed tags by default; it does not clear
publish membership or delete photos. Sync may continue consuming the last collection.
Explicit cleanup/rebinding is a separate approved action. Retain sync's guard records
until an approved handoff; never silently downgrade a managed tag to unchecked manual
selection. No source assets, unrelated tags, or untracked frame photos are deleted.

## 5. Durable state

Proposed tables (logical schema; write indexed SQL migrations during implementation):

| Table | Purpose / important keys |
|---|---|
| `recommend_policy` | Validated policy hash/version, people IDs, global scope, sync coexistence policy |
| `recommend_scan` | Scope, generation, cursor, upper bound, watermark, completion |
| `recommend_asset` | Asset ID, metadata revision, people IDs, visibility, source checksum, last seen generation, eligibility/status |
| `recommend_analysis` | Unique input/provider/model/prompt/schema key, validated observations, rendition digest, analyzed timestamp |
| `recommend_stage_evidence` | Asset/input/view digest, analyzer/revision, scoped capabilities, scores/private boxes, coverage, result, provider request ID; independently cacheable |
| `recommend_job` | Unique asset/work kind, dirty generation, status, lease expiry, attempt count, next attempt, bounded error code |
| `recommend_plan` | Unique global epoch/generation, policy hash, desired set, rotation pair/revocation reasons, status |
| `recommend_tag` | Candidate/publish role, stable Immich ID/path, create policy, adoption state |
| `recommend_tag_operation` | Tag/asset/plan, add/remove intent, attempt/outcome, observed membership, retry state |
| `recommend_membership` | Global desired/observed candidate and publish membership, projection generation, confirmed tag times |
| `recommend_history` | Append-only confirmed publish-tag add/remove events; selection history survives `sent` deletion |
| `recommend_schedule` | Global policy anchor, next rotation, latest committed epoch |
| `sync_operation` | Existing sync's per-frame delivery journal and unknown outcomes; not recommender-owned operations |
| `api_operation` | Principal, idempotency key/request hash, durable job/result/status, cancellation and audit metadata |

Keep `sent_message` as sync's known remote-message inventory. Tag projection updates
its own observed membership/history in short transactions; sync delivery observations
are separate and never relabeled as selection history. Explicit foreign keys and unique constraints
prevent duplicate jobs/plans. Candidate states include `pending_metadata`,
`pending_analysis`, `eligible`, `ineligible_people`, `rejected_quality`,
`rejected_safety`, `rejected_content`, `held_review`, and `unavailable`; record content
reason codes such as `screenshot`, `document`, `advertisement`, `poster_billboard`, and
`commercial_subject` separately from safety reasons. Retry scheduling is separate from
content decisions. Worker leases expire after crashes; stale workers may commit only
if their lease/generation still matches. Retain lightweight selection history long-term;
garbage-collect superseded analysis and completed jobs under a configurable retention
policy, never deleting evidence needed by active plans or ambiguous remote operations.

## 6. Proposed configuration and cluster control plane

All of the following recommender settings are **new**, not supported today. Keep the
project's environment-variable configuration style; parse strictly and aggregate
validation errors rather than silently replacing malformed booleans/numbers.

```dotenv
RECOMMEND_ENABLED=true
RECOMMEND_PUBLICATION=review
RECOMMEND_CANDIDATE_TAG=Skylight/Candidates
RECOMMEND_PUBLISH_TAG=Skylight/Publish
RECOMMEND_TAG_MODE=create
RECOMMEND_SYNC_POLICY=exclusive
IMMICH_FAVORITES=false
IMMICH_TAGS=Skylight/Publish
IMMICH_FRAME_TAG_TEMPLATE=
INCLUDE_VIDEOS=false
REMOVE_UNSELECTED=true

RECOMMEND_PERSON_IDS=<immich-person-uuid-1>,<immich-person-uuid-2>
RECOMMEND_PERSON_MATCH=any
RECOMMEND_TARGET_COUNT=200
RECOMMEND_ROTATION_INTERVAL=168h
RECOMMEND_ROTATION_FRACTION=0.25
RECOMMEND_MIN_RESIDENCE=168h
RECOMMEND_REPEAT_COOLDOWN=672h
RECOMMEND_FULL_SCAN_INTERVAL=24h
RECOMMEND_MIN_QUALITY=0.65

# Profile selects a versioned manifest of required/shadow stages and coverage.
# single-vlm is the evaluation baseline; specialist-cascade is the proposed production profile.
INFERENCE_ARCHITECTURE=single-vlm
INFERENCE_PIPELINE_FILE=/config/inference-pipeline.json
INFERENCE_PROVIDER=openai-compatible
INFERENCE_BASE_URL=https://inference.example.com/v1
INFERENCE_API_KEY=<secret>
INFERENCE_MODEL=<vision-model-name>
INFERENCE_MODEL_REVISION=<operator-managed-revision>
INFERENCE_TIMEOUT=90s
INFERENCE_CONCURRENCY=2
INFERENCE_MAX_OUTPUT_TOKENS=800
INFERENCE_CLOUD_ESCALATION=false
# Batching and the analysis window, used by the local profile (see "Local inference").
INFERENCE_ANALYSIS_WINDOW=12:00-13:00Z,15:00-16:00Z
INFERENCE_BATCH_SIZE=64
INFERENCE_BATCH_DELAY=1h
INFERENCE_BATCH_TIMEOUT=1h
INFERENCE_SWAP_WAIT=10m

WEBHOOK_SECRET=<separate-workflow-secret>
CONTROL_HTTP_ADDR=:8081
CONTROL_READ_TOKEN=<secret>
CONTROL_WRITE_TOKEN=<different-secret>
CONTROL_DOCS_ENABLED=true
```

Reuse `SYNC_INTERVAL=15m` for incremental discovery/active-state reconciliation.
Validate target > 0, fractions in (0,1], quality in [0,1], positive durations,
nonempty valid person UUIDs, supported providers and output caps. Validate the
pipeline manifest's analyzer
endpoints/auth references, pinned revisions, required/shadow roles, supported task
coverage, per-label thresholds, and maximum views before startup. A missing specialist
or incompatible profile is a configuration error, not permission to downgrade.
Expose advanced weights, severe
fault thresholds, image/response limits, and safety-detail requirements as a typed
versioned policy with documented environment mappings at implementation time. Do not
make mandatory sensitive-content or content-suitability exclusions silently switchable off.

### OpenAPI-first operations

Ship a versioned OpenAPI document in `api/openapi.yaml` as the contract, validated in
CI and served at `/openapi.json`. Use generated Go types/HTTP bindings where practical,
with explicit request validation and contract tests. Keep existing `run`, `sync`,
`frames`, and `version` commands for compatibility, but add **no recommender
subcommands**. All long-running work happens in the live daemon via durable jobs.

| Endpoint | Effect |
|---|---|
| `GET /api/v1/status` | Bootstrap/queue/model health, tag projection vs sync delivery, active policy/config revision and paused state |
| `GET /api/v1/people` | Authorized read-only Immich names/IDs with pagination |
| `GET /api/v1/candidates` and `/candidates/{id}` | Paginated/filterable status, scores, reasons, stage evidence, tag membership and Immich link; no raw images by default |
| `GET /api/v1/tags` | Resolved IDs, ownership/adoption, desired/observed counts, drift and projection errors |
| `POST /api/v1/scans` | Durable initial/incremental scan; accepted job includes the effective policy |
| `POST /api/v1/analyses` | Bounded reanalysis/calibration request with explicit asset/filter scope; no silent full-library invalidation |
| `POST /api/v1/plans` | Cached preview of global selection/tag diff; optional explicit metadata refresh, no inference |
| `GET /api/v1/plans/{id}` | Immutable plan, safety/policy revision, tag changes, sync impact and shortfall |
| `POST /api/v1/plans/{id}/apply` | Approve one current preview for tag projection; never calls Skylight directly |
| `POST /api/v1/tag-adoptions` | Approved plan-based adoption/rebinding of existing dedicated tags and selector transition |
| `POST /api/v1/reconciliations` | Queue tag drift repair and/or nudge sync; cannot bypass approvals or unknown-outcome holds |
| `GET /api/v1/jobs` and `/jobs/{id}` | Durable progress/result/error/partial status and counts; paginated list |
| `POST /api/v1/jobs/{id}/cancel` | Stop future work cooperatively; report tag changes already made, not pretend rollback |
| `POST /api/v1/control/pause` and `/resume` | Persist scoped analysis/projection/automatic-publication pause; urgent revocations remain enabled unless explicitly stopping all writes |
| `GET /api/v1/sync/status` | Read-only existing sync delivery/unknown outcomes; optional audited sync-owned resolution API after protocol verification |

Async writes return **202 + operation ID + Location** only after durable commit. A job
records accepted/running/succeeded/partial/failed/canceled states and durable checkpoints.
Require an `Idempotency-Key` for mutations, scoped to principal/route with a request
hash; retry returns the same operation, reuse with different input returns 409. Plan
apply/adoption also requires the expected policy/plan revision (`If-Match`); stale
preconditions return 412 (or documented 409 conflicts), never silently replan. Reject
invalid/unknown fields, limit bodies/page sizes/query complexity and queued jobs, and
use consistent problem+json errors including 401/403/409/412/429/503. Cancel/retry must
not create a second scan. Reads have no mutation or inference side effects; endpoints that refresh remote metadata say so explicitly.

Environment/config files remain the deployment source of truth for provider URLs,
credentials, model revisions, tag paths and the automatic-publication setting. The
first API manages jobs/approvals/pauses, not arbitrary secret/provider configuration.
Resume cannot override review mode, GitOps configuration, or required safety holds. Explicit apply is
allowed in review mode after approval; candidate-tag reflection still occurs unless
paused or dry-run. Automatic mode applies scheduled plans after successful bootstrap.

### Authentication and UI

Expose the control listener on a private ClusterIP/Compose network, separate from
metrics/health and workflow ingress. Require TLS at a trusted proxy or listener and
constant-time bearer authentication; read and operator tokens are separate Kubernetes
Secrets, distinct from `WEBHOOK_SECRET`. Read credentials cannot schedule work.
Optionally integrate existing OIDC/auth-proxy identity later with explicit trusted
header boundaries; network locality alone is not authentication.

Serve **Swagger UI at `/docs` in the first API milestone**, using a pinned locally
bundled build and the same access policy. Protect the spec/docs via the control-plane
access proxy (or equivalent listener authentication); never inject a privileged token
into static assets. Swagger authorization is entered per session, kept in memory, and
not persisted in local storage. Mutating "Try it out" requires operator auth and
explicit idempotency/revision inputs. No CDN scripts or wildcard CORS; use restrictive
CSP, no token query strings, redacted audit logs and no-store private API responses.
If a later dashboard uses cookies, add CSRF protection and SameSite/Origin enforcement.

A small dashboard can follow without blocking the feature: show candidate/publish tag
counts, eligibility/rejection reasons, current/next global selection, job progress,
projection drift, sync lag, and buttons for scan/preview/apply/pause. It calls the same API—no second business-logic path. Link to Immich for viewing
photos; proxying private thumbnails or serving rejected content is out of scope for v1.

`DRY_RUN=true` blocks **all recommender-originated Immich writes** (tag creation,
adoption/membership changes) and all sync Skylight mutations. It can cache analyses
and drafts but cannot consume epochs or record confirmed tag/display changes. A
cache-only preview makes no inference calls. Review mode is different: it permits candidate
reflection while holding publication for explicit approval.

## 7. Privacy, operational limits, and observability

Prefer local inference for family libraries. Remote inference is an explicit operator
choice: even photos ultimately rejected for nudity may already have been sent to that
service. State this prominently; an optional local safety prefilter can reduce
exposure but cannot guarantee no sensitive image reaches a remote model. Check the
provider's retention/training controls and applicable terms. Send no names, person
UUIDs, filenames, GPS, EXIF, or Immich credentials to inference—only sanitized pixels
and the assessment schema. Credentials must never cross service redirects.

Require HTTPS except an explicit trusted-local HTTP opt-in. Restrict inference hosts
to configured destinations and reject cross-origin redirects. Bound decoded pixels,
image bytes, views per asset, response bytes/tokens, timeouts, retries, queued jobs,
and concurrent calls. Retry 429/5xx/network failures with jitter and `Retry-After`;
do not endlessly retry auth/model configuration errors. Open a circuit breaker on
sustained provider failure and retain pending work. Rate limits belong to the
inference endpoint or the LiteLLM gateway, not the daemon; the daemon waits out their
throttling (`429` + `Retry-After`) without counting it as a failed attempt.

## 8. Implementation and validation plan

See the [detailed implementation plan](recommender-implementation-plan.md) for
concrete PR boundaries, dependencies, package changes, acceptance criteria, and
release gates. The sequence below is the architectural summary.

1. **Control plane + foundations:** OpenAPI contract/auth/Swagger UI, strict config,
   durable API operations/jobs, schema, process exclusion, and sync managed-tag guards.
2. **Discovery + reflection:** people/detail/search compatibility, two-tag resolution/
   adoption, candidate membership projection, and self-event suppression.
3. **Analysis:** image/schema/safety gates, cache, first VLM adapter and specialist comparison/cascade. No publish tag changes.
4. **Global planner + publication:** deterministic selection/rotation/history, API
   preview/apply, durable publish-tag projection and existing-sync safe delivery hooks.
   No second Skylight uploader or recommender per-frame selector.
5. **Automation + operations:** new-photo webhook, polling recovery, scheduling,
   private deployment/monitoring, then calibrated opt-in automatic tag publication.
   Optional dashboard and native providers/Batch follow.

Use existing fake Immich/Skylight server test patterns and add a fake inference server.
Required tests:

- People `any`/`all`, missing/merged IDs, missing people fields, face reassignment,
  archived/hidden/locked/trash states, cursor restart, incomplete scans, old imports.
- Workflow fixtures from supported Immich versions, auth/body/rate limits, durable
  202 semantics, duplicate/out-of-order events, event during lease, missed-event catchup.
- Late face recognition beyond webhook retry limits recovered by a complete sweep.
- Every safety/content-exclusion label present/uncertain/missing, insufficient detail,
  malformed JSON, refusals, prompt-injection text, timeouts, invalid score types/ranges,
  provider errors. Missing version-2 labels in cached version-1 results force reanalysis.
- Screenshots (including cropped captures, family photos, and video calls), photographed
  screens, bills, letters, manuals, receipts, ads, posters, billboards, product listings,
  packaging, and retail/promotional subjects reject even with matching people and
  perfect quality/engagement scores. Use synthetic documents, not real private records.
- Incidental branding, background posters/signs/screens, and children playing with
  purchased toys do not alone reject genuine personal scenes; ambiguous primary
  subjects are held. Depicted smiles on packaging/posters never boost engagement.
- Newly excluded content is removed without waiting for rotation or replacements;
  license plates still reject even when incidental to an otherwise suitable scene.
- Rendition edits/fallback and model/prompt changes invalidate safety approval; people
  and weight-only changes reuse appropriate pixel observations.
- Duplicate grouping, stable ties, diversity, scarce inventory, 25%/100% global
  rotations, tag-based cooldown/residence, restart/catch-up, target changes, and no
  midweek churn at full target; all frames consume one selection despite delivery lag.
- Candidate tag contains metadata-qualified pending/rejected/eligible assets; publish
  is a subset requiring approval. Create/require-existing modes, missing permissions,
  nonempty-tag adoption, drift/manual changes, renamed/deleted IDs, and no changes to
  unrelated tags. No self-triggering inference/write loop from AssetTagged events.
- Tag partial-success/timeout readback, generation fencing, restart mid-projection,
  completed-snapshot sync reads, urgent revocations during Immich outage, and dry-run
  preventing tag creation/membership writes. Candidate tags can never select uploads.
- OpenAPI request/response conformance, authentication and read/operator permissions,
  idempotency replay/conflict, commit-before-202, stale If-Match, cancellation/partial
  results, private docs access, no persisted Swagger secrets, and bounded pagination.
- Safety removals even without replacements, no normal removals after failed uploads,
  partial multi-frame success, deletion retry/overage bound, ownership isolation.
- Crash injection before/after every intent/remote call/local commit; no blind retry
  of ambiguous upload; lease generations fence stale completions.
- Dry-run/cache-only makes zero remote mutations and does not advance selection
  history/epoch; review mode may tag candidates but not auto-publish. Disable/pause
  freezes tags by default, and selector transitions cannot delete legacy sets silently.
- Bounded memory on large/decompression-bomb images, cancellation, and no
  sensitive request/response content in telemetry.
- Classifier scope/label mappings, unsupported moderation image categories, provider
  confidence filtering, empty detections versus missing coverage, and per-model
  threshold uncertainty bands. No automatic pass from a low generic NSFW score.
- Required-stage reject/uncertain/error/stale versus VLM pass, no majority-vote safety,
  shadow isolation, detector timeout, architecture migration, and
  stage-specific cache invalidation. Required local screens finish before cloud calls.
- Small/distant/partly occluded plates, tile boundaries and full-rendition coverage;
  benign swimwear/skin/background clutter versus prohibited exposed regions using
  suitable rights-reviewed/safe fixtures. No detector-derived identity/age inference.
- End-to-end single-VLM/cascade/parallel comparison: safety false negatives and false
  positives, context exclusions, shortfall, latency, and quantization/version drift.
  Report uncertainty and evaluation-set size; do not assume independent model errors.
- Batch submission/polling crash recovery, unknown submission results (no blind
  resubmit) and partial results.
- Gateway throttling (`429` + `Retry-After`) and model-pool swaps (`503`) are waited
  out within bounds, preserve the valid collection, allow safety removals, and never
  lower detail or enable unapproved cloud fallback.
- Guard scoring: yes/no variants in any case or quoting, missing tokens, probability
  mass below 0.5, per-view maximum, both thresholds, an errored view, incomplete
  coverage, model mismatch, and a router 503 without `Retry-After` or naming a
  misconfiguration.
- Batch phases: every guard call finishes before the first VLM call; non-pass items
  skip the VLM except in `parallel` mode; waits within the allowance still analyze the
  photo; an exhausted allowance, an open breaker or the batch deadline defer items
  without using an attempt and keep finished decisions; `force` is scoped to the batch;
  background batches yield to analysis jobs.
- Analysis windows: several ranges, midnight crossing, exact boundaries, unset. Config
  for provider `vllm`: key required, timeout floor.
- Gateway: both clients send the key and `disable_fallbacks`; a stage endpoint in the
  manifest is rejected; router refusals and `Retry-After` are recognized as LiteLLM relays
  them.
- LLMKube manifests validate with kubeconform against the LLMKube CRD schemas.

Run `make lint test` (including race tests) for code phases. Before publication, use a
consented, access-controlled evaluation set spanning real household conditions and
safe/synthetic fixtures for sensitive-content edge cases; do not commit private family
photos or explicit material to the repository. Measure safety false negatives/positives
separately from subjective quality ranking, inspect uncertain cases, and document the
limitations of the selected model. Start with scan → cached plan review → a small
explicitly applied collection → 200-photo automatic operation. Exact count, rotation,
and safety behavior must be demonstrated against fake services before live testing.

## Inference sources

Official references consulted 2026-09-23 (V1–V3 on 2026-09-24). Capabilities must be rechecked before
deployment; these links are not immutable contracts.

- **O1:** [GPT-4.1 mini model, snapshots, and capabilities](https://developers.openai.com/api/docs/models/gpt-4.1-mini)
- **O2:** [OpenAI image inputs](https://developers.openai.com/api/docs/guides/images-vision)
- **O3:** [OpenAI Batch API](https://developers.openai.com/api/docs/guides/batch)
- **G2:** [Gemini 2.5 Flash-Lite capabilities](https://ai.google.dev/gemini-api/docs/models/gemini-2.5-flash-lite)
- **G3:** [Gemini image inputs and token counting](https://ai.google.dev/gemini-api/docs/tokens)
- **A2:** [Anthropic vision and image inputs](https://platform.claude.com/docs/en/build-with-claude/vision)
- **L1:** [Qwen3-VL-8B-Instruct model card](https://huggingface.co/Qwen/Qwen3-VL-8B-Instruct)
- **L2:** [Qwen FP8 checkpoint and vLLM/SGLang deployment guidance](https://huggingface.co/Qwen/Qwen3-VL-8B-Instruct-FP8)
- **L3:** [Ollama Qwen3-VL models](https://ollama.com/library/qwen3-vl)
- **L4:** [Ollama structured vision outputs](https://docs.ollama.com/capabilities/structured-outputs)
- **L5:** [LiteLLM virtual keys](https://docs.litellm.ai/docs/proxy/virtual_keys)
- **S1:** [NudeNet models, labels, and ONNX inference](https://github.com/notAI-tech/NudeNet)
- **S2:** [Falconsai NSFW image classifier model card](https://huggingface.co/Falconsai/nsfw_image_detection)
- **S3:** [OpenNSFW2 and its pornography-classification scope](https://github.com/bhky/opennsfw2)
- **S4:** [OpenAI moderation capabilities, category/input support, and limitations](https://developers.openai.com/api/docs/guides/moderation)
- **S5:** [Rekognition moderation taxonomy, confidence filtering, and model versioning](https://docs.aws.amazon.com/rekognition/latest/dg/moderation-api.html)
- **S7:** [Cloud Vision SafeSearch](https://docs.cloud.google.com/vision/docs/detecting-safe-search)
- **S8:** [Azure AI Content Safety image severity/category definitions](https://learn.microsoft.com/en-us/azure/ai-services/content-safety/concepts/harm-categories)
- **S9:** [Open Image Models plate detection checkpoints and ONNX support](https://github.com/ankandrew/open-image-models)
- **S10:** [IQA-PyTorch quality-model score conventions](https://github.com/chaofengc/IQA-PyTorch/blob/main/docs/ModelCard.md)
- **V1:** [Shieldstral-1.0-3B model card](https://huggingface.co/mistralai/Shieldstral-1.0-3B)
- **V2:** [Qwen3.5-9B model card](https://huggingface.co/Qwen/Qwen3.5-9B)
- **V3:** [LLMKube](https://github.com/defilantech/llmkube) (`ModelPool`, `ModelRouter`, vLLM runtime)

## References and version caveats

- [Immich facial recognition](https://docs.immich.app/features/facial-recognition)
- [Immich background jobs](https://docs.immich.app/administration/jobs-workers/)
- [Immich metadata search schema](https://api.immich.app/models/MetadataSearchDto)
- [Immich upstream OpenAPI](https://github.com/immich-app/immich/blob/main/open-api/immich-openapi-specs.json)
  (checked for people permissions, metadata fields, and workflow trigger enum while
  drafting; implementation must pin/test supported server versions)
- Existing repository README: manual selection, workflow nudges, image fallback,
  ownership of tracked message IDs, configuration, and deployment restrictions.
