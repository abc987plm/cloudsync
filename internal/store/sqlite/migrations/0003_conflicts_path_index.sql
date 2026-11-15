-- 0003_conflicts_t15.sql —— conflicts 表修正 + 路径索引（T-15）
--
-- 问题（旧 0001 定义，与 0002 修 sync_state 同构）：
--   node_id INTEGER NOT NULL REFERENCES nodes(id) —— 冲突判定发生在
--   nodes 行与云端的关联建立之前（首同步无基线冲突、引擎事件路径先于
--   节点落库）时无法落冲突行。冲突的业务键是 (sync_root_id, rel_path)，
--   node_id 只是关联展示字段（允许 0，与 sync_state 口径一致）。
--
-- 处置：整表重建（T-15 之前 conflicts 无任何写入方，表必为空，无数据
-- 迁移负担；仍保留 INSERT...SELECT 以防开发机残留脏行时迁移不炸）。
-- 同时补 idx_conflicts_path：ConflictOpen 判定（engine 每次事件都查）
-- 按 (sync_root_id, rel_path, state) 精确查找，0001 的
-- idx_conflicts_open (sync_root_id, state, created_at) 按路径查会退化为过滤扫描。

CREATE TABLE conflicts_rebuilt (
    id              TEXT PRIMARY KEY,
    sync_root_id    TEXT NOT NULL REFERENCES sync_roots(id) ON DELETE CASCADE,
    node_id         INTEGER NOT NULL DEFAULT 0,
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

INSERT INTO conflicts_rebuilt SELECT * FROM conflicts;

DROP TABLE conflicts;
ALTER TABLE conflicts_rebuilt RENAME TO conflicts;

CREATE INDEX idx_conflicts_open ON conflicts (sync_root_id, state, created_at);
CREATE INDEX idx_conflicts_path ON conflicts (sync_root_id, rel_path, state);
