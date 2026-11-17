-- 0006: protocol_events —— 双协议切换审计（T-37，FR-1B）。
-- 每次协议迁移一行：账号 ID 不变是降级的验收核心（验收④），
-- 本表即「降级前后 AccountID 不变」的可观测证据（时间线可回放）。
-- 追加型表：不 Update、不 Delete（审计语义）；保留策略随账号删除级联。

CREATE TABLE protocol_events (
    id            INTEGER PRIMARY KEY,
    account_id    TEXT    NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    at            INTEGER NOT NULL,                 -- 迁移时刻（Unix ms）
    from_protocol TEXT    NOT NULL DEFAULT '',      -- 首次落定为空串
    to_protocol   TEXT    NOT NULL,                 -- 189pc|189
    reason_code   TEXT    NOT NULL,                 -- init|parse_fail_limit|failure_rate_hour|user_locked|upgrade_retry_ok|manual_upgrade
    auto          INTEGER NOT NULL DEFAULT 1        -- 自动切换=1；用户动作=0
);

CREATE INDEX idx_protocol_events_account ON protocol_events (account_id, at DESC);
