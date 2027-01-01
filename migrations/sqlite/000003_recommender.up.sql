-- Recommender, control-plane and sync-journal state.
-- Additive only: existing tokens, frame tags and sent inventory are untouched.

-- Durable control-plane jobs (API operations). One row per admitted mutation.
CREATE TABLE api_operation (
    id               TEXT PRIMARY KEY,
    kind             TEXT    NOT NULL,
    principal        TEXT    NOT NULL,
    route            TEXT    NOT NULL,
    idempotency_key  TEXT    NOT NULL,
    request_hash     TEXT    NOT NULL,
    request          TEXT    NOT NULL,            -- validated request JSON (bounded)
    effective        TEXT    NOT NULL DEFAULT '{}',-- effective policy at admission
    status           TEXT    NOT NULL,            -- accepted|running|succeeded|partial|failed|canceled|deferred
    progress         TEXT    NOT NULL DEFAULT '{}',
    checkpoint       TEXT    NOT NULL DEFAULT '{}',
    result           TEXT,
    error_code       TEXT,
    error_detail     TEXT,
    cancel_requested INTEGER NOT NULL DEFAULT 0,
    lease_owner      TEXT,
    lease_expires_at TEXT,
    lease_generation INTEGER NOT NULL DEFAULT 0,
    attempts         INTEGER NOT NULL DEFAULT 0,
    next_attempt_at  TEXT,
    created_at       TEXT    NOT NULL,
    updated_at       TEXT    NOT NULL,
    started_at       TEXT,
    finished_at      TEXT,
    UNIQUE (principal, route, idempotency_key)
) STRICT;
CREATE INDEX api_operation_status ON api_operation (status, created_at);
CREATE INDEX api_operation_created ON api_operation (created_at);

-- Redacted request audit: never secrets, image bytes or model prose.
CREATE TABLE api_audit (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    at           TEXT    NOT NULL,
    principal    TEXT    NOT NULL,
    method       TEXT    NOT NULL,
    route        TEXT    NOT NULL,
    status       INTEGER NOT NULL,
    operation_id TEXT,
    detail       TEXT
) STRICT;
CREATE INDEX api_audit_at ON api_audit (at);

-- Persisted scoped pauses.
CREATE TABLE recommend_control (
    scope      TEXT PRIMARY KEY, -- analysis|projection|automatic_publication|all_writes
    paused     INTEGER NOT NULL,
    reason     TEXT,
    principal  TEXT,
    updated_at TEXT NOT NULL
) STRICT;

-- Validated policies by hash.
CREATE TABLE recommend_policy (
    hash       TEXT PRIMARY KEY,
    body       TEXT NOT NULL,
    created_at TEXT NOT NULL
) STRICT;

-- Discovery scans. generation increases monotonically.
CREATE TABLE recommend_scan (
    generation   INTEGER PRIMARY KEY,
    kind         TEXT    NOT NULL, -- full|incremental
    policy_hash  TEXT    NOT NULL,
    operation_id TEXT,
    status       TEXT    NOT NULL, -- running|complete|failed|canceled
    cursor       TEXT    NOT NULL DEFAULT '{}',
    lower_bound  TEXT,
    upper_bound  TEXT,
    seen         INTEGER NOT NULL DEFAULT 0,
    qualified    INTEGER NOT NULL DEFAULT 0,
    started_at   TEXT    NOT NULL,
    finished_at  TEXT,
    error        TEXT
) STRICT;

-- One row per discovered asset.
CREATE TABLE recommend_asset (
    asset_id             TEXT PRIMARY KEY,
    metadata_revision    TEXT    NOT NULL,
    image_revision       TEXT    NOT NULL,           -- checksum/edit marker: pixels changed
    people               TEXT    NOT NULL DEFAULT '[]',
    matched_people       TEXT    NOT NULL DEFAULT '[]',
    visibility           TEXT    NOT NULL,
    mime_type            TEXT,
    captured_at          TEXT,
    capture_day          TEXT,
    width                INTEGER,
    height               INTEGER,
    stack_id             TEXT,
    immich_updated_at    TEXT,
    qualified            INTEGER NOT NULL,            -- metadata-qualified: candidate tag desired
    status               TEXT    NOT NULL,
    reason_codes         TEXT    NOT NULL DEFAULT '[]',
    score                REAL,
    quality              REAL,
    engagement           REAL,
    rendition_digest     TEXT,                        -- approved sanitized upload digest
    perceptual_hash      TEXT,
    analysis_key         TEXT,
    decision_policy      TEXT,
    last_seen_generation INTEGER NOT NULL,
    first_seen_at        TEXT    NOT NULL,
    updated_at           TEXT    NOT NULL,
    decided_at           TEXT
) STRICT;
CREATE INDEX recommend_asset_status ON recommend_asset (status);
CREATE INDEX recommend_asset_qualified ON recommend_asset (qualified);

-- Aggregate decisions per asset/input/policy (fusion of stage evidence).
CREATE TABLE recommend_analysis (
    key          TEXT PRIMARY KEY,
    asset_id     TEXT NOT NULL,
    input_digest TEXT NOT NULL,
    policy_hash  TEXT NOT NULL,
    decision     TEXT NOT NULL, -- eligible|rejected_*|held_review
    reason_codes TEXT NOT NULL,
    observation  TEXT NOT NULL, -- validated aggregate assessment (schema v2)
    stage_keys   TEXT NOT NULL,
    created_at   TEXT NOT NULL
) STRICT;
CREATE INDEX recommend_analysis_asset ON recommend_analysis (asset_id);

-- Per-stage observations; independently cacheable by input/analyzer revision.
CREATE TABLE recommend_stage_evidence (
    key          TEXT PRIMARY KEY,
    asset_id     TEXT NOT NULL,
    input_digest TEXT NOT NULL,
    stage        TEXT NOT NULL,
    role         TEXT NOT NULL, -- required|shadow
    analyzer_id  TEXT NOT NULL,
    revision     TEXT NOT NULL,
    result       TEXT NOT NULL, -- pass|reject|uncertain|error
    reason_codes TEXT NOT NULL,
    evidence     TEXT NOT NULL, -- scoped signal scores/coverage; no crops
    created_at   TEXT NOT NULL
) STRICT;
CREATE INDEX recommend_stage_evidence_asset ON recommend_stage_evidence (asset_id);

-- Per-asset work queue with dirty generations and fenced leases.
CREATE TABLE recommend_job (
    asset_id         TEXT    NOT NULL,
    kind             TEXT    NOT NULL, -- ingest|analyze
    generation       INTEGER NOT NULL DEFAULT 1,
    status           TEXT    NOT NULL, -- pending|leased|done|failed
    lease_owner      TEXT,
    lease_generation INTEGER NOT NULL DEFAULT 0,
    leased_at_gen    INTEGER NOT NULL DEFAULT 0,
    lease_expires_at TEXT,
    attempts         INTEGER NOT NULL DEFAULT 0,
    next_attempt_at  TEXT    NOT NULL,
    error_code       TEXT,
    created_at       TEXT    NOT NULL,
    updated_at       TEXT    NOT NULL,
    PRIMARY KEY (asset_id, kind)
) STRICT;
CREATE INDEX recommend_job_ready ON recommend_job (kind, status, next_attempt_at);

-- Managed tag bindings.
CREATE TABLE recommend_tag (
    role       TEXT PRIMARY KEY, -- candidate|publish
    tag_id     TEXT NOT NULL UNIQUE,
    path       TEXT NOT NULL,
    mode       TEXT NOT NULL,
    adoption   TEXT NOT NULL,    -- created|adopted|pending_adoption
    state      TEXT NOT NULL,    -- ok|missing|renamed|collision|permission_denied|pending_adoption
    detail     TEXT,
    bound_at   TEXT NOT NULL,
    checked_at TEXT
) STRICT;

-- Observed managed-tag membership (last authoritative readback).
CREATE TABLE recommend_membership (
    role               TEXT NOT NULL,
    asset_id           TEXT NOT NULL,
    observed_at        TEXT NOT NULL,
    confirmed_added_at TEXT,
    PRIMARY KEY (role, asset_id)
) STRICT;

-- Tag outbox: bounded membership changes with per-asset outcomes.
CREATE TABLE recommend_tag_operation (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    role            TEXT    NOT NULL,
    asset_id        TEXT    NOT NULL,
    action          TEXT    NOT NULL, -- add|remove
    plan_id         TEXT,
    pair_asset_id   TEXT,
    urgent          INTEGER NOT NULL DEFAULT 0,
    reason          TEXT,
    status          TEXT    NOT NULL, -- pending|done|unknown|failed|superseded
    attempts        INTEGER NOT NULL DEFAULT 0,
    last_error      TEXT,
    next_attempt_at TEXT    NOT NULL,
    created_at      TEXT    NOT NULL,
    updated_at      TEXT    NOT NULL
) STRICT;
CREATE INDEX recommend_tag_operation_status ON recommend_tag_operation (status, role);

-- Immutable global plans.
CREATE TABLE recommend_plan (
    id             TEXT PRIMARY KEY,
    kind           TEXT    NOT NULL,
    status         TEXT    NOT NULL, -- preview|approved|projecting|complete|superseded|failed
    epoch          INTEGER NOT NULL,
    consumes_epoch INTEGER NOT NULL,
    policy_hash    TEXT    NOT NULL,
    base_revision  INTEGER NOT NULL,
    target         INTEGER NOT NULL,
    desired        TEXT    NOT NULL, -- JSON [{asset_id, digest, score}]
    adds           TEXT    NOT NULL,
    removes        TEXT    NOT NULL,
    warnings       TEXT    NOT NULL,
    shortfall      INTEGER NOT NULL,
    sync_impact    TEXT    NOT NULL,
    operation_id   TEXT,
    created_at     TEXT    NOT NULL,
    approved_at    TEXT,
    approved_by    TEXT,
    completed_at   TEXT
) STRICT;
CREATE INDEX recommend_plan_created ON recommend_plan (created_at);

-- Current committed global selection (desired publish membership).
CREATE TABLE recommend_selection (
    asset_id     TEXT PRIMARY KEY,
    plan_id      TEXT NOT NULL,
    digest       TEXT NOT NULL,
    score        REAL,
    selected_at  TEXT NOT NULL
) STRICT;

-- Completed observed projections consumed by sync.
CREATE TABLE recommend_snapshot (
    generation   INTEGER PRIMARY KEY,
    plan_id      TEXT,
    completed_at TEXT NOT NULL
) STRICT;
CREATE TABLE recommend_snapshot_member (
    generation INTEGER NOT NULL REFERENCES recommend_snapshot (generation) ON DELETE CASCADE,
    asset_id   TEXT    NOT NULL,
    digest     TEXT    NOT NULL,
    PRIMARY KEY (generation, asset_id)
) STRICT;
CREATE TABLE recommend_snapshot_pair (
    generation INTEGER NOT NULL REFERENCES recommend_snapshot (generation) ON DELETE CASCADE,
    outgoing   TEXT    NOT NULL,
    incoming   TEXT    NOT NULL,
    PRIMARY KEY (generation, outgoing)
) STRICT;

-- Durable urgent deny set applied by sync immediately.
CREATE TABLE recommend_revocation (
    asset_id   TEXT PRIMARY KEY,
    reason     TEXT NOT NULL,
    created_at TEXT NOT NULL
) STRICT;

-- Append-only confirmed publish-tag events (selection history).
CREATE TABLE recommend_history (
    id       INTEGER PRIMARY KEY AUTOINCREMENT,
    asset_id TEXT NOT NULL,
    event    TEXT NOT NULL, -- added|removed
    plan_id  TEXT,
    reason   TEXT,
    at       TEXT NOT NULL
) STRICT;
CREATE INDEX recommend_history_asset ON recommend_history (asset_id, at);

-- Global rotation schedule and selection revision.
CREATE TABLE recommend_schedule (
    id                    INTEGER PRIMARY KEY CHECK (id = 1),
    anchor                TEXT    NOT NULL,
    next_rotation_at      TEXT    NOT NULL,
    last_epoch            INTEGER NOT NULL DEFAULT 0,
    selection_revision    INTEGER NOT NULL DEFAULT 0,
    projection_generation INTEGER NOT NULL DEFAULT 0,
    active_plan_id        TEXT,
    updated_at            TEXT    NOT NULL
) STRICT;

-- Existing sync's per-frame remote-write journal (sync-owned).
CREATE TABLE sync_operation (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    asset_id    TEXT NOT NULL,
    frame_id    TEXT NOT NULL,
    action      TEXT NOT NULL, -- upload|delete
    status      TEXT NOT NULL, -- in_flight|unknown|resolved
    digest      TEXT,
    detail      TEXT,
    started_at  TEXT NOT NULL,
    updated_at  TEXT NOT NULL
) STRICT;
CREATE INDEX sync_operation_status ON sync_operation (status, asset_id);
