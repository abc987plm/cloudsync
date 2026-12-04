-- 0009: verify_jobs 校验作业进度表（FR-47「落表 + 断点续传」）。
--
-- 为什么需要新建表：此前校验作业是进程内单例，作业状态只存在内存里
-- （internal/cache/verify.go 的 mu + jobs map）。进程一重启，作业就消失、
-- GET 返回 404、进度清零，只能整库重扫。落表后进程重启仍能查到作业，
-- 且能从 cursor（键集分页游标：已处理页的最大 cache_entries.id）继续，
-- 而不是从头重扫——重扫会把已扫过的条目再判一次，浪费时间也放大 I/O。
--
-- 时间列口径：started_at / finished_at 一律 Unix 毫秒，0 = 未知/未结束（禁止秒）。
-- finished_at = 0 表示作业尚未收尾；interrupted 是「库里 running 但没有进程在跑」
-- 的判定态（依据 internal/app/singleinstance_windows.go 的单实例锁）。
--
-- 迁移版本：PRAGMA user_version = 9（由 migrate.go:156 在事务内设置，本文件不写 PRAGMA）。
CREATE TABLE verify_jobs (
    job_id       TEXT PRIMARY KEY,
    mode         TEXT NOT NULL,
    phase        TEXT NOT NULL,
    cursor       INTEGER NOT NULL DEFAULT 0,
    checked      INTEGER NOT NULL DEFAULT 0,
    inconsistent INTEGER NOT NULL DEFAULT 0,
    total        INTEGER NOT NULL DEFAULT 0,
    started_at   INTEGER NOT NULL,
    finished_at  INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_verify_jobs_phase ON verify_jobs (phase);
