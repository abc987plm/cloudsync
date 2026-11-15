-- 0004: sync_state 路径索引（T-16 验收⑤，openapi GET /sync-roots/{id}/states）。
--
-- 既有 idx_ss_root_state (sync_root_id, sync_state, rel_path) 覆盖"按状态筛选"
-- 的分页查询；但 status 为空的全量分页（WHERE sync_root_id=? ORDER BY rel_path）
-- 在该索引下无法利用 rel_path 有序性，10 万行时每次翻页都要整树排序。
-- 本索引让游标分页（rel_path > ? ORDER BY rel_path LIMIT n）在无状态筛选时
-- 也走索引区间扫描。

CREATE INDEX IF NOT EXISTS idx_ss_root_path ON sync_state (sync_root_id, rel_path);
