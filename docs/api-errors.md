# Control API errors

Errors are `application/problem+json` (RFC 9457) with a stable `code`. The `type`
links here.

| Code | HTTP | Meaning / what to do |
|---|---|---|
| <a id="invalid_request"></a>`invalid_request` | 400 | Body or parameters failed OpenAPI validation (unknown field, bad enum, missing `Idempotency-Key`/`If-Match`, bad UUID, limit > 200). |
| <a id="invalid_cursor"></a>`invalid_cursor` | 400 | Pagination cursor is not one returned by the API. |
| <a id="token_in_query"></a>`token_in_query` | 400 | Credentials are never accepted in query strings; use `Authorization: Bearer`. |
| <a id="scope_required"></a>`scope_required` | 400 | Analyses need `asset_ids` or `statuses`: there is no silent full-library reanalysis. |
| <a id="message_ids_required"></a>`message_ids_required` | 400 | `verified_present` needs the message IDs you observed on the frame. |
| <a id="unauthorized"></a>`unauthorized` | 401 | Missing or invalid control token. |
| <a id="forbidden"></a>`forbidden` | 403 | The reader token cannot mutate; use the operator token. |
| <a id="not_found"></a>`not_found` | 404 | No such job, plan, candidate, outcome or route. |
| <a id="idempotency_conflict"></a>`idempotency_conflict` | 409 | The `Idempotency-Key` was already used (by you, on this route) with a different body. Use a new key. |
| <a id="busy"></a>`busy` | 409 | A job of this kind is already active (scans, analyses, apply and adoption are one at a time). |
| <a id="projection_active"></a>`projection_active` | 409 | A previous plan is still projecting; wait for it (see `GET /api/v1/status`). |
| <a id="dry_run"></a>`dry_run` | 409 | `DRY_RUN=true`: plans are previews only and nothing is written to Immich. |
| <a id="inference_not_configured"></a>`inference_not_configured` | 409 | No analyzer is configured (`INFERENCE_PROVIDER=none`). |
| <a id="labels_not_configured"></a>`labels_not_configured` | 409 | Evaluation needs `RECOMMEND_EVALUATION_LABELS_FILE` (private, outside git). |
| <a id="full_scan_required"></a>`full_scan_required` | 409 | Run a full scan before incremental scans. |
| <a id="no_adoption_pending"></a>`no_adoption_pending` | 409 | Nothing to adopt for that role (see `adoptions` in `GET /api/v1/tags`). |
| <a id="transition_ack_required"></a>`transition_ack_required` | 409 | The selector change would remove tracked frame photos; confirm with `selector_transition_ack: true`. |
| <a id="not_unknown"></a>`not_unknown` | 409 | The sync outcome is not (or no longer) unknown. |
| <a id="stale"></a>`stale` | 412 | `If-Match` does not match the current preview; create a new preview (plans are never silently re-planned). |
| <a id="too_large"></a>`too_large` | 413 | Request body over 64 KiB. |
| <a id="overloaded"></a>`overloaded` | 429 | Too many queued jobs (`CONTROL_MAX_QUEUED_JOBS`); retry later. |
| <a id="storage_unavailable"></a>`storage_unavailable` | 503 | The job could not be committed; nothing was accepted. |
| <a id="immich_unavailable"></a>`immich_unavailable` | 503 | Immich could not be read (people listing). |
| <a id="internal"></a>`internal` | 500 | Unexpected error; details are in the daemon log (never in the response). |

Job failures use the same codes in `error.code` of the job resource, plus
`canceled` and `error`. A job in status `deferred` resumes automatically and reports
why: `deferred_window` (outside `INFERENCE_ANALYSIS_WINDOW`; resumes at the next
window), `deferred_swap` (the local model pool did not load, or gateway throttling
did not clear, within `INFERENCE_SWAP_WAIT`), `deferred_capacity` (the batch memory
limit was reached), `deferred_circuit` (an analyzer is failing and its circuit breaker
is open) or `deferred_paused` (analysis is paused).
