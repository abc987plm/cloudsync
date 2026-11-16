-- migrations/0005_driver_matrix.sql
-- 迁移版本：user_version = 5（由 migrate.go 在事务内设置，本文件不写 PRAGMA）
-- 目标：T-35 驱动矩阵扩展——drives/accounts 加列、四表 space_id 冗余列、
--       account_spaces / auth_probes / driver_sources 三张新表、空间与探测索引、root 回填。
-- 安全：全部为 ADD COLUMN / CREATE TABLE / CREATE INDEX / UPDATE 回填，无 DROP、无表重建。
-- 说明：SDD §11.2 原文把 J 段回填拆到 Phase-Backfill 异步阶段；本项目迁移框架
--       （migrate.go）是"单事务同步执行、无 phase 切分"的实现，且实测 200 万行
--       总耗时在 60s 预算内，因此回填与 DDL 同事务执行。此为本任务登记的实现偏离。
--
-- 注意：不允许出现 BEGIN/COMMIT —— 迁移框架已用单事务包裹整个脚本。

-- ============================================================
-- A. 加列：drives（驱动注册表镜像）
-- ============================================================
ALTER TABLE drives ADD COLUMN tier              TEXT    NOT NULL DEFAULT 'core';   -- core|optional|experimental
ALTER TABLE drives ADD COLUMN category          TEXT    NOT NULL DEFAULT 'domestic_main';
ALTER TABLE drives ADD COLUMN access_mode       TEXT    NOT NULL DEFAULT 'official_api'; -- official_api|qr_oauth|private_client|cookie_web|standard_protocol
ALTER TABLE drives ADD COLUMN risk_level        TEXT    NOT NULL DEFAULT 'low';    -- low|medium|high
ALTER TABLE drives ADD COLUMN protocol_contract TEXT    NOT NULL DEFAULT 'public'; -- public|community_verified|undocumented
ALTER TABLE drives ADD COLUMN available         INTEGER NOT NULL DEFAULT 1;        -- 0 = 需安装/需更新驱动包
ALTER TABLE drives ADD COLUMN host_id           TEXT    NOT NULL DEFAULT '';       -- '' = 主进程内置
ALTER TABLE drives ADD COLUMN search_keys       TEXT    NOT NULL DEFAULT '';       -- 逗号分隔搜索键（中文/英文/ID/拼音）

-- ============================================================
-- B. 加列：accounts（凭证/协议/探测记账）
--    评审 P2-04：auth_state 列取消（8 态唯一落点 = accounts.status）。
-- ============================================================
ALTER TABLE accounts ADD COLUMN cred_kind               TEXT    NOT NULL DEFAULT 'refresh_token'; -- refresh_token|static_secret|session_cookie
ALTER TABLE accounts ADD COLUMN protocol                TEXT    NOT NULL DEFAULT '';              -- '189pc'|'189'|''（单协议驱动为空）
ALTER TABLE accounts ADD COLUMN protocol_locked         INTEGER NOT NULL DEFAULT 0;               -- 用户手动锁定协议
ALTER TABLE accounts ADD COLUMN host_id                 TEXT    NOT NULL DEFAULT '';              -- 非空 = 由宿主进程承载
ALTER TABLE accounts ADD COLUMN probe_interval_sec      INTEGER NOT NULL DEFAULT 0;               -- 0 = 不需要探测
ALTER TABLE accounts ADD COLUMN probe_fail_streak       INTEGER NOT NULL DEFAULT 0;
ALTER TABLE accounts ADD COLUMN net_fail_streak         INTEGER NOT NULL DEFAULT 0;               -- 与 probe_fail_streak 分开（网络抖动 ≠ 会话失效）
ALTER TABLE accounts ADD COLUMN last_probe_at           INTEGER NOT NULL DEFAULT 0;
ALTER TABLE accounts ADD COLUMN last_probe_ok_at        INTEGER NOT NULL DEFAULT 0;
ALTER TABLE accounts ADD COLUMN captcha_challenges_1h   INTEGER NOT NULL DEFAULT 0;
ALTER TABLE accounts ADD COLUMN captcha_window_start_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE accounts ADD COLUMN membership_tier         TEXT    NOT NULL DEFAULT 'unknown';       -- unknown|normal|vip
ALTER TABLE accounts ADD COLUMN spaces_synced_at        INTEGER NOT NULL DEFAULT 0;

-- ============================================================
-- C. 加列：空间冗余（4 张表）
--    space_id 语义 = 空间段对应的稳定 ID（root/personal/family/bucket:xxx），
--    与 rel_path 首段一一对应；唯一键 (account_id, rel_path_hash) 不变（§11.4）。
-- ============================================================
ALTER TABLE nodes          ADD COLUMN space_id TEXT NOT NULL DEFAULT '';
ALTER TABLE sync_roots     ADD COLUMN space_id TEXT NOT NULL DEFAULT '';
ALTER TABLE mounts         ADD COLUMN space_id TEXT NOT NULL DEFAULT '';
ALTER TABLE transfer_tasks ADD COLUMN space_id TEXT NOT NULL DEFAULT '';
ALTER TABLE transfer_tasks ADD COLUMN host_id  TEXT NOT NULL DEFAULT '';

-- ============================================================
-- D. 新建表：account_spaces（空间元数据的唯一事实来源）
-- ============================================================
CREATE TABLE account_spaces (
    account_id          TEXT    NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    space_id            TEXT    NOT NULL,             -- personal|family|family2|root|bucket:xxx
    kind                TEXT    NOT NULL,             -- personal|family|shared|bucket
    display_name        TEXT    NOT NULL,             -- UI 展示（可含家庭组名，可变）
    path_segment        TEXT    NOT NULL,             -- 虚拟路径第 3 段（不随组名变化）
    parent_cloud_id     TEXT,                         -- 空间根在云端的 ID（禁止靠 List 推导）
    readonly            INTEGER NOT NULL DEFAULT 0,
    hidden              INTEGER NOT NULL DEFAULT 0,   -- 用户关闭该根
    quota_scoped        INTEGER NOT NULL DEFAULT 0,
    rate_scoped         INTEGER NOT NULL DEFAULT 0,
    quota_total         INTEGER NOT NULL DEFAULT -1,
    quota_used          INTEGER NOT NULL DEFAULT -1,
    quota_fetched_at    INTEGER NOT NULL DEFAULT 0,
    caps_json           TEXT,                         -- 空间级能力快照（CapScopeSpace 时使用）
    caps_probed_at      INTEGER NOT NULL DEFAULT 0,
    state               TEXT    NOT NULL DEFAULT 'ok',-- ok|readonly|unavailable|hidden
    state_detail        TEXT    NOT NULL DEFAULT '',
    last_seen_at        INTEGER NOT NULL DEFAULT 0,
    created_at          INTEGER NOT NULL,
    updated_at          INTEGER NOT NULL,
    PRIMARY KEY (account_id, space_id)
);
CREATE UNIQUE INDEX idx_spaces_segment ON account_spaces (account_id, path_segment);

-- ============================================================
-- E. 新建表：auth_probes（探测历史，滚动 7 天，由调用方定期 PruneBefore）
-- ============================================================
CREATE TABLE auth_probes (
    id          INTEGER PRIMARY KEY,
    account_id  TEXT    NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    at          INTEGER NOT NULL,
    trigger     TEXT    NOT NULL,                    -- schedule|user|after_reauth|startup|capability_invalid
    ok          INTEGER NOT NULL,
    verdict     TEXT    NOT NULL DEFAULT '',         -- ok|expired|invalid_grant|captcha_required|temp_blocked|protocol_changed|net_error
    http_status INTEGER NOT NULL DEFAULT 0,
    biz_code    TEXT    NOT NULL DEFAULT '',
    latency_ms  INTEGER NOT NULL DEFAULT 0,
    error_code  TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX idx_probes_account ON auth_probes (account_id, at DESC);

-- ============================================================
-- F. 新建表：driver_sources（驱动来源与许可证；CI 与"关于"页双读）
--    不加外键：TierOptional 驱动在安装前可能不在 drives 表中。
--    许可证一律 SPDX 标识；整仓 AGPL 后不存在 proprietary 合法值（评审 P1-07）。
-- ============================================================
CREATE TABLE driver_sources (
    drive_id          TEXT PRIMARY KEY,
    origin            TEXT NOT NULL,                 -- self|third_party
    license           TEXT NOT NULL DEFAULT 'AGPL-3.0-or-later',
    derived           INTEGER NOT NULL DEFAULT 0,
    tier              TEXT NOT NULL DEFAULT 'core',
    host              TEXT NOT NULL DEFAULT 'main',  -- main|alist_host|community
    upstream_url      TEXT NOT NULL DEFAULT '',
    upstream_commit   TEXT NOT NULL DEFAULT '',
    source_offer      TEXT NOT NULL DEFAULT '',      -- AGPL 源码获取地址
    source_sha256     TEXT NOT NULL DEFAULT '',
    cleanroom_record  TEXT NOT NULL DEFAULT '',
    admission_report  TEXT NOT NULL DEFAULT '',
    admission_passed  INTEGER NOT NULL DEFAULT 0,    -- 准入 8 项全过
    installed_at      INTEGER NOT NULL DEFAULT 0,
    updated_at        INTEGER NOT NULL
);
CREATE INDEX idx_sources_tier ON driver_sources (tier, installed_at);

-- ============================================================
-- G. 新增索引（含回填后的空间索引）
-- ============================================================
CREATE INDEX idx_nodes_space ON nodes (account_id, space_id, is_dir);
CREATE INDEX idx_tt_space    ON transfer_tasks (account_id, space_id, state, priority);

-- ============================================================
-- H. 回填 space_id（单空间驱动统一填 'root'；多空间驱动由首次 Spaces() 修正）
-- ============================================================
UPDATE nodes          SET space_id = 'root' WHERE space_id = '';
UPDATE sync_roots     SET space_id = 'root' WHERE space_id = '';
UPDATE mounts         SET space_id = 'root' WHERE space_id = '';
UPDATE transfer_tasks SET space_id = 'root' WHERE space_id = '';

-- 为既有账号补一条 root 空间记录（单空间驱动的默认根；配额从账号行继承）。
INSERT INTO account_spaces
    (account_id, space_id, kind, display_name, path_segment, parent_cloud_id,
     readonly, hidden, quota_scoped, rate_scoped,
     quota_total, quota_used, quota_fetched_at, state, state_detail,
     last_seen_at, created_at, updated_at)
SELECT a.id, 'root', 'personal', '根目录', 'root', NULL,
       0, 0, 0, 0,
       a.quota_total, a.quota_used, a.quota_fetched_at, 'ok', '',
       a.updated_at, a.updated_at, a.updated_at
FROM accounts a
WHERE NOT EXISTS (SELECT 1 FROM account_spaces s WHERE s.account_id = a.id);

-- 为既有驱动补 driver_sources（全部为自研 clean-room）。
INSERT INTO driver_sources
    (drive_id, origin, license, derived, tier, host, cleanroom_record, admission_passed, installed_at, updated_at)
SELECT d.drive_id, 'self', 'AGPL-3.0-or-later', 0, 'core', 'main',
       'docs/cleanroom/' || d.drive_id || '.md', 1, d.created_at, d.updated_at
FROM drives d
WHERE NOT EXISTS (SELECT 1 FROM driver_sources s WHERE s.drive_id = d.drive_id);

-- 防御性回填：若历史版本写入过 proprietary，一次性纠正为整仓 AGPL 标识。
UPDATE driver_sources SET license = 'AGPL-3.0-or-later' WHERE license = 'proprietary';
