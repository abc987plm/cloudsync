-- migrations/0001_init.sql
-- 迁移版本：PRAGMA user_version = 1（由 migrate.go 在事务内设置，本文件不写 PRAGMA）
-- 内容：SDD §7.2 全量 DDL，共 17 张表（16 张业务表 + idempotency_keys）。
-- 约束：只允许"向前兼容"——新表/新列（带默认值）/新索引，禁止 DROP COLUMN。

-- ============================================================
-- 1. drives：驱动注册表镜像（编译期注册的驱动 + 运行期能力快照）
-- ============================================================
CREATE TABLE drives (
    drive_id        TEXT PRIMARY KEY,
    name            TEXT NOT NULL,
    impl_version    TEXT NOT NULL,
    default_caps    TEXT NOT NULL,
    enabled         INTEGER NOT NULL DEFAULT 1,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL
);

-- ============================================================
-- 2. accounts：云盘账号（凭证不在此表）
-- ============================================================
CREATE TABLE accounts (
    id              TEXT PRIMARY KEY,
    drive_id        TEXT NOT NULL REFERENCES drives(drive_id),
    alias           TEXT NOT NULL,
    alias_lower     TEXT NOT NULL,
    nickname        TEXT NOT NULL DEFAULT '',
    avatar_url      TEXT NOT NULL DEFAULT '',
    status          TEXT NOT NULL DEFAULT 'normal',
    status_detail   TEXT NOT NULL DEFAULT '',
    secret_ref      TEXT NOT NULL,
    token_expires_at INTEGER NOT NULL DEFAULT 0,
    caps_override   TEXT,
    caps_probed_at  INTEGER NOT NULL DEFAULT 0,
    cert_fingerprint TEXT,
    proxy_mode      TEXT NOT NULL DEFAULT 'system',
    proxy_url       TEXT NOT NULL DEFAULT '',
    quota_total     INTEGER NOT NULL DEFAULT -1,
    quota_used      INTEGER NOT NULL DEFAULT -1,
    quota_fetched_at INTEGER NOT NULL DEFAULT 0,
    concurrency     INTEGER NOT NULL DEFAULT 0,
    readonly        INTEGER NOT NULL DEFAULT 0,
    sort_order      INTEGER NOT NULL DEFAULT 0,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL,
    UNIQUE (alias_lower)
);
CREATE INDEX idx_accounts_drive ON accounts (drive_id, sort_order);

-- ============================================================
-- 3. nodes：云端元数据树（唯一事实来源；200 万条目级）
-- ============================================================
CREATE TABLE nodes (
    id              INTEGER PRIMARY KEY,
    account_id      TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    parent_id       INTEGER REFERENCES nodes(id) ON DELETE CASCADE,
    rel_path        TEXT NOT NULL,
    rel_path_hash   INTEGER NOT NULL,
    name            TEXT NOT NULL,
    name_lower      TEXT NOT NULL,
    name_sort       TEXT NOT NULL,
    local_name      TEXT,
    is_dir          INTEGER NOT NULL,
    size            INTEGER NOT NULL DEFAULT -1,
    size_known      INTEGER NOT NULL DEFAULT 1,
    mtime_cloud     INTEGER NOT NULL DEFAULT 0,
    ctime_cloud     INTEGER NOT NULL DEFAULT 0,
    cloud_id        TEXT,
    cloud_parent_id TEXT,
    hash_cloud      TEXT,
    hash_algo       TEXT NOT NULL DEFAULT '',
    is_readonly     INTEGER NOT NULL DEFAULT 0,
    is_trashed      INTEGER NOT NULL DEFAULT 0,
    child_count     INTEGER NOT NULL DEFAULT -1,
    dir_loaded_at   INTEGER NOT NULL DEFAULT 0,
    dir_etag        TEXT,
    origin          TEXT NOT NULL,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL
);
-- 目录枚举主索引（覆盖索引，SP-2 性能关键）
CREATE INDEX idx_nodes_list ON nodes (account_id, parent_id, is_dir DESC, name_sort, id);
CREATE UNIQUE INDEX idx_nodes_path ON nodes (account_id, rel_path_hash);
CREATE UNIQUE INDEX idx_nodes_name ON nodes (parent_id, name_lower);
CREATE INDEX idx_nodes_cloud_id ON nodes (account_id, cloud_id) WHERE cloud_id IS NOT NULL;
CREATE INDEX idx_nodes_dir_loaded ON nodes (account_id, dir_loaded_at) WHERE is_dir = 1;

-- ============================================================
-- 4. sync_roots：同步盘绑定
-- ============================================================
CREATE TABLE sync_roots (
    id              TEXT PRIMARY KEY,
    account_id      TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    cloud_rel_path  TEXT NOT NULL,
    local_path      TEXT NOT NULL,
    local_path_lower TEXT NOT NULL,
    volume_id       INTEGER NOT NULL,
    root_frn        INTEGER NOT NULL,
    direction       TEXT NOT NULL DEFAULT 'bidir',
    conflict_policy TEXT NOT NULL DEFAULT 'keep_both',
    delete_policy   TEXT NOT NULL DEFAULT 'mirror',
    exclude_rules   TEXT NOT NULL DEFAULT '',
    state           TEXT NOT NULL DEFAULT 'active',
    engine          TEXT NOT NULL DEFAULT 'cfapi',
    cache_limit     INTEGER NOT NULL DEFAULT -1,
    poll_interval   INTEGER NOT NULL DEFAULT 300,
    debounce_ms     INTEGER NOT NULL DEFAULT 800,
    auto_start      INTEGER NOT NULL DEFAULT 1,
    usn_journal_id  INTEGER NOT NULL DEFAULT 0,
    usn_cursor      INTEGER NOT NULL DEFAULT 0,
    usn_cursor_at   INTEGER NOT NULL DEFAULT 0,
    last_reconcile_at INTEGER NOT NULL DEFAULT 0,
    last_sync_at    INTEGER NOT NULL DEFAULT 0,
    error_code      TEXT,
    error_detail    TEXT,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL
);
CREATE UNIQUE INDEX idx_sync_roots_local ON sync_roots (local_path_lower);
CREATE UNIQUE INDEX idx_sync_roots_cloud ON sync_roots (account_id, cloud_rel_path);
CREATE INDEX idx_sync_roots_state ON sync_roots (state);

-- ============================================================
-- 5. sync_state：条目级同步状态（SRS §7.2 全字段落地）
-- ============================================================
CREATE TABLE sync_state (
    id              INTEGER PRIMARY KEY,
    sync_root_id    TEXT NOT NULL REFERENCES sync_roots(id) ON DELETE CASCADE,
    node_id         INTEGER NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
    rel_path        TEXT NOT NULL,
    is_dir          INTEGER NOT NULL,
    sync_state      TEXT NOT NULL,
    transfer_state  TEXT NOT NULL DEFAULT 'idle',
    progress        INTEGER NOT NULL DEFAULT 0,
    cache_state     TEXT NOT NULL DEFAULT 'uncached',
    cached_bytes    INTEGER NOT NULL DEFAULT 0,
    mtime_local     INTEGER NOT NULL DEFAULT 0,
    hash_local      TEXT,
    base_mtime_local INTEGER,
    base_mtime_cloud INTEGER,
    base_hash       TEXT,
    base_cloud_version TEXT,
    version_seq     INTEGER NOT NULL DEFAULT 0,
    conflict_group  TEXT,
    conflict_count_24h INTEGER NOT NULL DEFAULT 0,
    error_code      TEXT,
    error_detail    TEXT,
    retry_count     INTEGER NOT NULL DEFAULT 0,
    next_retry_at   INTEGER,
    excluded_by     TEXT,
    last_access_at  INTEGER NOT NULL DEFAULT 0,
    hit_count       INTEGER NOT NULL DEFAULT 0,
    hit_decay_at    INTEGER NOT NULL DEFAULT 0,
    pin_expire_at   INTEGER,
    size_bytes      INTEGER NOT NULL DEFAULT -1,
    updated_at      INTEGER NOT NULL,
    UNIQUE (sync_root_id, node_id)
);
CREATE INDEX idx_ss_root_state ON sync_state (sync_root_id, sync_state, rel_path);
CREATE INDEX idx_ss_retry ON sync_state (sync_state, next_retry_at) WHERE next_retry_at IS NOT NULL;
CREATE INDEX idx_ss_conflict ON sync_state (conflict_group) WHERE conflict_group IS NOT NULL;
CREATE INDEX idx_ss_access ON sync_state (last_access_at) WHERE cache_state = 'cached';

-- ============================================================
-- 6. cache_entries：内容缓存索引（跨同步盘/挂载盘共享，FR-48）
-- ============================================================
CREATE TABLE cache_entries (
    id              INTEGER PRIMARY KEY,
    key_hash        TEXT NOT NULL,
    account_id      TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    cloud_id        TEXT,
    node_id         INTEGER REFERENCES nodes(id) ON DELETE SET NULL,
    version         TEXT NOT NULL DEFAULT '',
    size            INTEGER NOT NULL,
    state           TEXT NOT NULL DEFAULT 'uncached',
    store_path      TEXT NOT NULL,
    block_size      INTEGER NOT NULL DEFAULT 4194304,
    block_count     INTEGER NOT NULL DEFAULT 0,
    block_bitmap    BLOB,
    bytes_on_disk   INTEGER NOT NULL DEFAULT 0,
    ref_count       INTEGER NOT NULL DEFAULT 0,
    last_access_at  INTEGER NOT NULL DEFAULT 0,
    hit_count       INTEGER NOT NULL DEFAULT 0,
    hit_decay_at    INTEGER NOT NULL DEFAULT 0,
    pin_expire_at   INTEGER,
    open_handles    INTEGER NOT NULL DEFAULT 0,
    hash_verified_at INTEGER NOT NULL DEFAULT 0,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL
);
CREATE UNIQUE INDEX idx_cache_key ON cache_entries (key_hash);
CREATE INDEX idx_cache_evict ON cache_entries (pin_expire_at, last_access_at, state);
CREATE INDEX idx_cache_node ON cache_entries (node_id);

-- ============================================================
-- 7. transfer_tasks：传输任务（断点续传 + 队列持久化）
-- ============================================================
CREATE TABLE transfer_tasks (
    id              TEXT PRIMARY KEY,
    kind            TEXT NOT NULL,
    priority        INTEGER NOT NULL,
    account_id      TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    drive_id        TEXT NOT NULL,
    node_id         INTEGER REFERENCES nodes(id) ON DELETE SET NULL,
    sync_root_id    TEXT REFERENCES sync_roots(id) ON DELETE SET NULL,
    src_path        TEXT NOT NULL,
    dst_path        TEXT NOT NULL,
    file_key        TEXT NOT NULL,
    size            INTEGER NOT NULL,
    plan_json       TEXT NOT NULL,
    chunk_bitmap    BLOB,
    chunk_count     INTEGER NOT NULL DEFAULT 0,
    chunk_size      INTEGER NOT NULL DEFAULT 0,
    uploaded_bytes  INTEGER NOT NULL DEFAULT 0,
    remote_session  TEXT,
    state           TEXT NOT NULL DEFAULT 'queued',
    attempt         INTEGER NOT NULL DEFAULT 0,
    max_attempt    INTEGER NOT NULL DEFAULT 5,
    next_retry_at   INTEGER,
    error_code      TEXT,
    error_detail    TEXT,
    src_fingerprint TEXT,
    batch_id        TEXT,
    created_at      INTEGER NOT NULL,
    started_at      INTEGER NOT NULL DEFAULT 0,
    finished_at     INTEGER NOT NULL DEFAULT 0,
    updated_at      INTEGER NOT NULL
);
CREATE INDEX idx_tt_state ON transfer_tasks (state, priority, next_retry_at, created_at);
CREATE INDEX idx_tt_account ON transfer_tasks (account_id, state);
CREATE INDEX idx_tt_filekey ON transfer_tasks (file_key) WHERE state IN ('queued','running','paused');
CREATE INDEX idx_tt_batch ON transfer_tasks (batch_id);

-- ============================================================
-- 8. transfer_chunks：分片明细
-- ============================================================
CREATE TABLE transfer_chunks (
    task_id         TEXT NOT NULL REFERENCES transfer_tasks(id) ON DELETE CASCADE,
    part_no         INTEGER NOT NULL,
    offset          INTEGER NOT NULL,
    length          INTEGER NOT NULL,
    etag            TEXT,
    state           TEXT NOT NULL DEFAULT 'pending',
    attempts        INTEGER NOT NULL DEFAULT 0,
    updated_at      INTEGER NOT NULL,
    PRIMARY KEY (task_id, part_no)
);

-- ============================================================
-- 9. conflicts：冲突记录
-- ============================================================
CREATE TABLE conflicts (
    id              TEXT PRIMARY KEY,
    sync_root_id    TEXT NOT NULL REFERENCES sync_roots(id) ON DELETE CASCADE,
    node_id         INTEGER NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
    rel_path        TEXT NOT NULL,
    group_id        TEXT NOT NULL,
    local_mtime     INTEGER NOT NULL,
    local_size      INTEGER NOT NULL,
    local_hash      TEXT,
    cloud_mtime     INTEGER NOT NULL,
    cloud_size      INTEGER NOT NULL,
    cloud_hash      TEXT,
    base_hash       TEXT,
    keep_copy_path  TEXT,
    strategy        TEXT NOT NULL DEFAULT 'keep_both',
    state           TEXT NOT NULL DEFAULT 'open',
    resolution      TEXT,
    resolved_at     INTEGER,
    created_at      INTEGER NOT NULL
);
CREATE INDEX idx_conflicts_open ON conflicts (sync_root_id, state, created_at);

-- ============================================================
-- 10. mounts：盘符映射
-- ============================================================
CREATE TABLE mounts (
    id              TEXT PRIMARY KEY,
    account_id      TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    cloud_rel_path  TEXT NOT NULL,
    drive_letter    TEXT NOT NULL,
    volume_label    TEXT NOT NULL DEFAULT '',
    mode            TEXT NOT NULL DEFAULT 'rw',
    auto_mount      INTEGER NOT NULL DEFAULT 1,
    fallback_letters TEXT NOT NULL DEFAULT '',
    cache_limit     INTEGER NOT NULL DEFAULT -1,
    state           TEXT NOT NULL DEFAULT 'unmounted',
    error_code      TEXT,
    last_online_at  INTEGER NOT NULL DEFAULT 0,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL
);
CREATE UNIQUE INDEX idx_mounts_letter ON mounts (drive_letter);
CREATE UNIQUE INDEX idx_mounts_path ON mounts (account_id, cloud_rel_path);

-- ============================================================
-- 11. self_writes：回环抑制票据（ADR-02）
-- ============================================================
CREATE TABLE self_writes (
    id              INTEGER PRIMARY KEY,
    volume_id       INTEGER NOT NULL,
    frn             INTEGER NOT NULL,
    rel_path        TEXT NOT NULL,
    kind            TEXT NOT NULL,
    expect_size     INTEGER NOT NULL DEFAULT -1,
    expect_mtime    INTEGER NOT NULL DEFAULT -1,
    floor_usn       INTEGER NOT NULL,
    seal_usn        INTEGER NOT NULL DEFAULT 0,
    deadline        INTEGER NOT NULL,
    created_at      INTEGER NOT NULL
);
CREATE INDEX idx_self_writes_deadline ON self_writes (deadline);
CREATE INDEX idx_self_writes_frn ON self_writes (volume_id, frn);

-- ============================================================
-- 12. usn_frn_index：FRN → (parent, name) 上溯索引（ADR-02）
-- ============================================================
CREATE TABLE usn_frn_index (
    frn             INTEGER NOT NULL,
    volume_id       INTEGER NOT NULL,
    parent_frn      INTEGER NOT NULL,
    name            TEXT NOT NULL,
    is_dir          INTEGER NOT NULL,
    updated_usn     INTEGER NOT NULL,
    PRIMARY KEY (volume_id, frn)
);
CREATE INDEX idx_frn_parent ON usn_frn_index (volume_id, parent_frn);

-- ============================================================
-- 13. sync_actions：同步动作审计（FR-39）
-- ============================================================
CREATE TABLE sync_actions (
    id              INTEGER PRIMARY KEY,
    trace_id        TEXT NOT NULL,
    sync_root_id    TEXT,
    account_id      TEXT,
    rel_path        TEXT NOT NULL,
    action          TEXT NOT NULL,
    direction       TEXT NOT NULL DEFAULT '',
    trigger         TEXT NOT NULL DEFAULT '',
    result          TEXT NOT NULL DEFAULT '',
    error_code      TEXT,
    bytes           INTEGER NOT NULL DEFAULT 0,
    duration_ms     INTEGER NOT NULL DEFAULT 0,
    at              INTEGER NOT NULL
);
CREATE INDEX idx_actions_path ON sync_actions (rel_path, at DESC);
CREATE INDEX idx_actions_time ON sync_actions (at);

-- ============================================================
-- 14. audit_log：用户操作审计
-- ============================================================
CREATE TABLE audit_log (
    id              INTEGER PRIMARY KEY,
    actor           TEXT NOT NULL DEFAULT 'local_user',
    action          TEXT NOT NULL,
    target          TEXT NOT NULL DEFAULT '',
    detail          TEXT NOT NULL DEFAULT '',
    ip              TEXT NOT NULL DEFAULT '127.0.0.1',
    at              INTEGER NOT NULL
);
CREATE INDEX idx_audit_time ON audit_log (at);
CREATE INDEX idx_audit_action ON audit_log (action, at);

-- ============================================================
-- 15. settings：运行期设置（KV）
-- ============================================================
CREATE TABLE settings (
    key             TEXT PRIMARY KEY,
    value           TEXT NOT NULL,
    scope           TEXT NOT NULL DEFAULT 'global',
    updated_at      INTEGER NOT NULL
);

-- ============================================================
-- 16. metrics_daily：轻量统计（NFR-62）
-- ============================================================
CREATE TABLE metrics_daily (
    day             TEXT NOT NULL,
    metric          TEXT NOT NULL,
    dim             TEXT NOT NULL DEFAULT '',
    value           INTEGER NOT NULL,
    PRIMARY KEY (day, metric, dim)
);

-- ============================================================
-- 17. idempotency_keys：幂等键（评审 P1-14）
-- ============================================================
CREATE TABLE idempotency_keys (
    key             TEXT PRIMARY KEY,
    action          TEXT NOT NULL,
    payload_hash    TEXT NOT NULL,
    response_json   TEXT,
    status_code     INTEGER,
    created_at      INTEGER NOT NULL,
    expires_at      INTEGER NOT NULL
);
CREATE INDEX idx_idem_expires ON idempotency_keys (expires_at);
