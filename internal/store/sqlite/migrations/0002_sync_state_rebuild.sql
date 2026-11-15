-- 0002_sync_state_rebuild.sql —— sync_state 业务键修正（T-13 发现，SRS §7.2）
--
-- 问题（旧 0001 定义）：
--   1. node_id INTEGER NOT NULL REFERENCES nodes(id) —— 条目在上传/对账建立关联之前
--      云端节点不存在，NOT NULL + 外键使"仅本地"条目无法落状态行；
--   2. UNIQUE (sync_root_id, node_id) —— 业务键错误。SRS §7.2 / store.SyncStateStore
--      契约的业务键是 (sync_root_id, rel_path)；node_id 只是关联展示字段（允许 0）。
--
-- 处置：整表重建。sync_state 在 T-13 之前没有任何写入方（表必为空），
-- 无数据迁移负担；仍保留 INSERT...SELECT 以防开发机残留脏行时迁移不炸。
-- 重命名后重建原 4 个索引（idx_ss_* 同名）。

CREATE TABLE sync_state_rebuilt (
    id              INTEGER PRIMARY KEY,
    sync_root_id    TEXT NOT NULL REFERENCES sync_roots(id) ON DELETE CASCADE,
    node_id         INTEGER NOT NULL DEFAULT 0,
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
    UNIQUE (sync_root_id, rel_path)
);

INSERT INTO sync_state_rebuilt SELECT * FROM sync_state;

DROP TABLE sync_state;
ALTER TABLE sync_state_rebuilt RENAME TO sync_state;

CREATE INDEX idx_ss_root_state ON sync_state (sync_root_id, sync_state, rel_path);
CREATE INDEX idx_ss_retry ON sync_state (sync_state, next_retry_at) WHERE next_retry_at IS NOT NULL;
CREATE INDEX idx_ss_conflict ON sync_state (conflict_group) WHERE conflict_group IS NOT NULL;
CREATE INDEX idx_ss_access ON sync_state (last_access_at) WHERE cache_state = 'cached';
