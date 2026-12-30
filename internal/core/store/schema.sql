CREATE TABLE grabs (
    id                 TEXT NOT NULL PRIMARY KEY CHECK (id != ''),
    lookup_key         TEXT NOT NULL CHECK (lookup_key != ''),
    protocol           TEXT NOT NULL CHECK (protocol IN ('torrent', 'nzb')),
    profile_name       TEXT NOT NULL CHECK (profile_name != ''),
    category           TEXT NOT NULL CHECK (category != ''),
    release_name       TEXT NOT NULL CHECK (release_name != ''),
    download_action    TEXT NOT NULL CHECK (download_action IN ('symlink', 'download', 'strm', 'none')),
    download_uncached  INTEGER NOT NULL CHECK (download_uncached IN (0, 1)),
    owning_arr         TEXT NOT NULL DEFAULT '',
    manual             INTEGER NOT NULL CHECK (manual IN (0, 1)),
    download_dir       TEXT NOT NULL CHECK (download_dir != ''),
    phase              TEXT NOT NULL CHECK (phase IN (
        'queued', 'throttled', 'submitting', 'provider', 'awaiting_links', 'acting', 'complete', 'failed', 'deleting'
    )),
    phase_since_ns     INTEGER NOT NULL,
    provider_phase     TEXT NOT NULL DEFAULT '',
    stalled_since_ns   INTEGER NOT NULL DEFAULT 0,
    throttle_count     INTEGER NOT NULL DEFAULT 0,
    failure_seq        INTEGER NOT NULL DEFAULT 0,
    failure_reason     TEXT NOT NULL DEFAULT '',
    failure_verdict    TEXT NOT NULL DEFAULT '' CHECK (
        failure_verdict IN ('', 'articles_missing', 'provider_rejected', 'content_rejected')
    ),
    failure_at_ns      INTEGER NOT NULL DEFAULT 0,
    active_attempt_id  INTEGER DEFAULT NULL CHECK (active_attempt_id IS NULL OR active_attempt_id > 0),
    nzb_meta_id        TEXT NOT NULL DEFAULT '',
    payload_json       TEXT NOT NULL DEFAULT '{}',
    created_at_ns      INTEGER NOT NULL,
    updated_at_ns      INTEGER NOT NULL,
    FOREIGN KEY (id, active_attempt_id) REFERENCES placements(grab_id, attempt_id) DEFERRABLE INITIALLY DEFERRED
) STRICT;
CREATE INDEX idx_grabs_lookup_key ON grabs(lookup_key);
CREATE INDEX idx_grabs_phase ON grabs(phase);

CREATE TABLE placements (
    attempt_id          INTEGER PRIMARY KEY AUTOINCREMENT CHECK (attempt_id > 0),
    grab_id             TEXT NOT NULL REFERENCES grabs(id) ON DELETE CASCADE,
    provider            TEXT NOT NULL CHECK (provider != ''),
    account_id          TEXT NOT NULL CHECK (account_id != ''),
    provider_torrent_id TEXT NOT NULL CHECK (provider_torrent_id != '' AND provider_torrent_id != '0'),
    status              TEXT NOT NULL CHECK (status IN ('queued', 'downloading', 'downloaded', 'failed', 'dropped')),
    progress            REAL NOT NULL DEFAULT 0 CHECK (progress >= 0.0 AND progress <= 1.0),
    added_at_ns         INTEGER NOT NULL,
    downloaded_at_ns    INTEGER NOT NULL DEFAULT 0,
    links_ready_at_ns   INTEGER NOT NULL DEFAULT 0,
    files_json          TEXT NOT NULL DEFAULT '[]',
    UNIQUE (grab_id, attempt_id)
) STRICT;
CREATE INDEX idx_placements_grab ON placements(grab_id);
CREATE UNIQUE INDEX idx_placements_active_ref ON placements(provider, account_id, provider_torrent_id, grab_id)
    WHERE status NOT IN ('failed', 'dropped');

CREATE TABLE library_items (
    id                 TEXT NOT NULL PRIMARY KEY CHECK (id != ''),
    protocol           TEXT NOT NULL CHECK (protocol IN ('torrent', 'nzb')),
    name               TEXT NOT NULL CHECK (name != ''),
    category           TEXT NOT NULL CHECK (category != ''),
    mount_path         TEXT NOT NULL CHECK (mount_path != ''),
    active_provider    TEXT DEFAULT NULL,
    active_account_id  TEXT DEFAULT NULL,
    active_torrent_id  TEXT DEFAULT NULL,
    nzb_meta_id        TEXT NOT NULL DEFAULT '',
    bad                INTEGER NOT NULL DEFAULT 0,
    created_at_ns      INTEGER NOT NULL,
    updated_at_ns      INTEGER NOT NULL,
    CHECK (
        (
            protocol = 'torrent'
            AND active_provider IS NOT NULL AND active_provider != ''
            AND active_account_id IS NOT NULL AND active_account_id != ''
            AND active_torrent_id IS NOT NULL AND active_torrent_id != '' AND active_torrent_id != '0'
            AND nzb_meta_id = ''
        ) OR (
            protocol = 'nzb'
            AND active_provider IS NULL AND active_account_id IS NULL AND active_torrent_id IS NULL
            AND nzb_meta_id != ''
        )
    ),
    FOREIGN KEY (id, active_provider, active_account_id, active_torrent_id)
        REFERENCES library_placements(item_id, provider, account_id, provider_torrent_id)
        DEFERRABLE INITIALLY DEFERRED
) STRICT;

CREATE TABLE library_files (
    file_id                    TEXT NOT NULL PRIMARY KEY CHECK (file_id != ''),
    item_id                    TEXT NOT NULL REFERENCES library_items(id) ON DELETE CASCADE,
    name                       TEXT NOT NULL CHECK (name != ''),
    rel_path                   TEXT NOT NULL CHECK (rel_path != ''),
    size_bytes                 INTEGER NOT NULL,
    deleted                    INTEGER NOT NULL DEFAULT 0,
    broken                     INTEGER NOT NULL DEFAULT 0 CHECK (broken IN (0, 1)),
    broken_reason              TEXT NOT NULL DEFAULT '',
    reacquire_requested_at_ns  INTEGER NOT NULL DEFAULT 0 CHECK (reacquire_requested_at_ns >= 0),
    UNIQUE (item_id, name)
) STRICT;

CREATE TABLE library_placements (
    item_id             TEXT NOT NULL REFERENCES library_items(id) ON DELETE CASCADE,
    provider            TEXT NOT NULL CHECK (provider != ''),
    account_id          TEXT NOT NULL CHECK (account_id != ''),
    provider_torrent_id TEXT NOT NULL CHECK (provider_torrent_id != '' AND provider_torrent_id != '0'),
    files_json          TEXT NOT NULL,
    downloaded_at_ns    INTEGER NOT NULL,
    PRIMARY KEY (item_id, provider, account_id),
    UNIQUE (item_id, provider, account_id, provider_torrent_id)
) STRICT;

CREATE TABLE outbox_intents (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT CHECK (id > 0),
    kind               TEXT NOT NULL CHECK (kind IN ('arr_fail', 'provider_delete', 'dir_cleanup', 'arr_reacquire')),
    dedupe_key         TEXT NOT NULL UNIQUE CHECK (dedupe_key != ''),
    target_bucket      TEXT NOT NULL CHECK (target_bucket != ''),
    grab_id            TEXT NOT NULL DEFAULT '',
    item_id            TEXT NOT NULL DEFAULT '',
    attempt_id         INTEGER NOT NULL DEFAULT 0,
    payload_json       TEXT NOT NULL,
    state              TEXT NOT NULL CHECK (state IN ('pending', 'running', 'done', 'cancelled', 'dead')),
    attempts           INTEGER NOT NULL DEFAULT 0,
    next_attempt_ns    INTEGER NOT NULL,
    last_error         TEXT NOT NULL DEFAULT '',
    created_at_ns      INTEGER NOT NULL,
    updated_at_ns      INTEGER NOT NULL,
    checkpoint_json    TEXT NOT NULL DEFAULT ''
) STRICT;
CREATE INDEX idx_outbox_due ON outbox_intents(state, next_attempt_ns, created_at_ns, id);

CREATE TABLE breaker_sightings (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT CHECK (id > 0),
    bucket             TEXT NOT NULL CHECK (bucket != ''),
    source             TEXT NOT NULL CHECK (source IN ('admit', 'sweep', 'stream', 'manual')),
    run_id             TEXT NOT NULL DEFAULT '',
    item_id            TEXT NOT NULL DEFAULT '',
    provider           TEXT NOT NULL DEFAULT '',
    placement_id       TEXT NOT NULL DEFAULT '',
    reason             TEXT NOT NULL CHECK (reason != ''),
    seen_at_ns         INTEGER NOT NULL
) STRICT;
CREATE INDEX idx_breaker_bucket_time ON breaker_sightings(bucket, seen_at_ns);

CREATE TABLE prune_ledger (
    item_id               TEXT NOT NULL PRIMARY KEY CHECK (item_id != '')
        REFERENCES library_items(id) ON DELETE CASCADE,
    unreferenced_since_ns INTEGER NOT NULL,
    last_seen_scan_ns     INTEGER NOT NULL
) STRICT;
