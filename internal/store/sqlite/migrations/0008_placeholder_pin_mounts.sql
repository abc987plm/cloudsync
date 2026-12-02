-- 0008: placeholder_pin 映射表（M3 T-21 pin 状态双路径核对）。
--
-- 为什么需要新建表：CfAPI 的 pin 状态挂在**本地文件路径**上，而
-- cache_entries.pin_expire_at 挂在 **key_hash** 上；切换引擎（cfapi↔l1）时
-- 必须按路径找到同一个缓存条目才能做「DB pinned ∪ CfAPI pinned」并集核对。
-- 没有这张表，切换后 Explorer 里手工 pin 过的文件会丢失用户固定意图。
--
-- mounts 表已由 0001_init.sql:277 建好（含 idx_mounts_letter / idx_mounts_path），
-- 本迁移不重复创建；T-22 只需填 MountStore 实现。
--
-- 迁移版本：PRAGMA user_version = 8（由 migrate.go:156 在事务内设置，本文件不写 PRAGMA）。
CREATE TABLE placeholder_pin (
    file_path       TEXT PRIMARY KEY,
    key_hash        TEXT NOT NULL,
    pin_expire_at   INTEGER NOT NULL DEFAULT 0,
    updated_at      INTEGER NOT NULL
);
CREATE INDEX idx_placeholder_pin_key ON placeholder_pin (key_hash);
CREATE INDEX idx_placeholder_pin_expire ON placeholder_pin (pin_expire_at);
