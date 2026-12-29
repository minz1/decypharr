CREATE TABLE grabs (
    id                 TEXT PRIMARY KEY,
    lookup_key         TEXT NOT NULL,
    protocol           TEXT NOT NULL CHECK (protocol IN ('torrent', 'nzb')),
    profile_name       TEXT NOT NULL,
    category           TEXT NOT NULL,
    release_name       TEXT NOT NULL,
    download_action    TEXT NOT NULL CHECK (download_action IN ('symlink', 'download', 'strm', 'none')),
    download_uncached  INTEGER NOT NULL CHECK (download_uncached IN (0, 1)),
    owning_arr         TEXT NOT NULL DEFAULT '',
    manual             INTEGER NOT NULL CHECK (manual IN (0, 1)),
    download_dir       TEXT NOT NULL,
    phase              TEXT NOT NULL,
    phase_since_ns     INTEGER NOT NULL,
    provider_phase     TEXT NOT NULL DEFAULT '',
    stalled_since_ns   INTEGER NOT NULL DEFAULT 0,
    throttle_count     INTEGER NOT NULL DEFAULT 0,
    failure_seq        INTEGER NOT NULL DEFAULT 0,
    failure_reason     TEXT NOT NULL DEFAULT '',
    failure_verdict    TEXT NOT NULL DEFAULT '',
    failure_at_ns      INTEGER NOT NULL DEFAULT 0,
    active_attempt_id  INTEGER NOT NULL DEFAULT 0,
    nzb_meta_id        TEXT NOT NULL DEFAULT '',
    payload_json       TEXT NOT NULL DEFAULT '{}',
    created_at_ns      INTEGER NOT NULL,
    updated_at_ns      INTEGER NOT NULL
);
CREATE INDEX idx_grabs_lookup_key ON grabs(lookup_key);
CREATE INDEX idx_grabs_phase ON grabs(phase);

CREATE TABLE placements (
    attempt_id          INTEGER PRIMARY KEY AUTOINCREMENT,
    grab_id             TEXT NOT NULL REFERENCES grabs(id) ON DELETE CASCADE,
    provider            TEXT NOT NULL CHECK (provider != ''),
    account_id          TEXT NOT NULL DEFAULT '',
    provider_torrent_id TEXT NOT NULL CHECK (provider_torrent_id != '' AND provider_torrent_id != '0'),
    status              TEXT NOT NULL,
    progress            REAL NOT NULL DEFAULT 0 CHECK (progress >= 0.0 AND progress <= 1.0),
    added_at_ns         INTEGER NOT NULL,
    downloaded_at_ns    INTEGER NOT NULL DEFAULT 0,
    links_ready_at_ns   INTEGER NOT NULL DEFAULT 0,
    files_json          TEXT NOT NULL DEFAULT '[]'
);
CREATE INDEX idx_placements_grab ON placements(grab_id);
CREATE UNIQUE INDEX idx_placements_provider_ref ON placements(provider, provider_torrent_id, grab_id);

CREATE TABLE library_items (
    id                 TEXT PRIMARY KEY,
    protocol           TEXT NOT NULL CHECK (protocol IN ('torrent', 'nzb')),
    name               TEXT NOT NULL,
    category           TEXT NOT NULL,
    mount_path         TEXT NOT NULL,
    active_provider    TEXT NOT NULL,
    active_torrent_id  TEXT NOT NULL,
    nzb_meta_id        TEXT NOT NULL DEFAULT '',
    bad                INTEGER NOT NULL DEFAULT 0,
    created_at_ns      INTEGER NOT NULL,
    updated_at_ns      INTEGER NOT NULL
);

CREATE TABLE library_files (
    file_id            TEXT PRIMARY KEY,
    item_id            TEXT NOT NULL REFERENCES library_items(id) ON DELETE CASCADE,
    name               TEXT NOT NULL,
    rel_path           TEXT NOT NULL,
    size_bytes         INTEGER NOT NULL,
    deleted            INTEGER NOT NULL DEFAULT 0,
    UNIQUE(item_id, name)
);

CREATE TABLE library_placements (
    item_id            TEXT NOT NULL REFERENCES library_items(id) ON DELETE CASCADE,
    provider           TEXT NOT NULL CHECK (provider != ''),
    provider_torrent_id TEXT NOT NULL CHECK (provider_torrent_id != '' AND provider_torrent_id != '0'),
    files_json         TEXT NOT NULL,
    downloaded_at_ns   INTEGER NOT NULL,
    PRIMARY KEY (item_id, provider)
);

CREATE TABLE outbox_intents (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    kind               TEXT NOT NULL CHECK (kind IN ('arr_fail', 'provider_delete', 'dir_cleanup', 'arr_reacquire')),
    dedupe_key         TEXT NOT NULL UNIQUE,
    target_bucket      TEXT NOT NULL,
    grab_id            TEXT NOT NULL DEFAULT '',
    item_id            TEXT NOT NULL DEFAULT '',
    attempt_id         INTEGER NOT NULL DEFAULT 0,
    payload_json       TEXT NOT NULL,
    state              TEXT NOT NULL CHECK (state IN ('pending', 'running', 'done', 'cancelled', 'dead')),
    attempts           INTEGER NOT NULL DEFAULT 0,
    next_attempt_ns    INTEGER NOT NULL,
    last_error         TEXT NOT NULL DEFAULT '',
    created_at_ns      INTEGER NOT NULL,
    updated_at_ns      INTEGER NOT NULL
);
CREATE INDEX idx_outbox_due ON outbox_intents(state, next_attempt_ns, created_at_ns, id);

CREATE TABLE breaker_sightings (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    bucket             TEXT NOT NULL,
    source             TEXT NOT NULL,
    run_id             TEXT NOT NULL DEFAULT '',
    item_id            TEXT NOT NULL DEFAULT '',
    provider           TEXT NOT NULL DEFAULT '',
    placement_id       TEXT NOT NULL DEFAULT '',
    reason             TEXT NOT NULL,
    seen_at_ns         INTEGER NOT NULL
);
CREATE INDEX idx_breaker_bucket_time ON breaker_sightings(bucket, seen_at_ns);

CREATE TABLE prune_ledger (
    item_id            TEXT PRIMARY KEY REFERENCES library_items(id) ON DELETE CASCADE,
    unreferenced_since_ns INTEGER NOT NULL,
    last_seen_scan_ns  INTEGER NOT NULL
);
