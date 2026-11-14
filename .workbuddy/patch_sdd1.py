# -*- coding: utf-8 -*-
"""SDD 对齐产品侧整改（P2-03 回显 / P2-04 八态 / P2-15 偏差 / P1-05 MembershipProbeable 等）"""
p = 'docs/开发规格文档.md'
s = open(p, encoding='utf-8').read()


def rep(old, new, cnt=1):
    global s
    assert s.count(old) == cnt, (s.count(old), old[:80])
    s = s.replace(old, new)


# ---------- 1. 行数 3498 -> 3550 ----------
rep('39 个 schema / 3,498 行**', '39 个 schema / 3,550 行**')
rep('lines        : 3498', 'lines        : 3550')

# ---------- 2. §7.3 搜索阈值回显 ----------
rep('''在 FR-28 验收（10 万索引 P95 < 300ms）内；`truncated=true` 仅当命中数 > 5000（用 `LIMIT 5001` 探测，取 5000 返回）。''',
    '''在 FR-28 验收（10 万索引 P95 < 300ms）内；`truncated=true` 仅当命中数 > 5000（用 `LIMIT 5001` 探测，取 5000 返回）。

**阈值必须由服务端回显（【评审 P2-03 整改补充 2026-11-14】）**：响应除 `truncated` 外还带
`maxResults: 5000`（= 同一个 `searchMaxResults` 常量），UI 的「已截断，请缩小范围」文案里的数字
**取自该字段**，禁止在前端硬编码 5000。原因：SRS UAT-34 的判据是「接口与 UI 均可查阈值」，
硬编码会让「阈值被改而 UI 未同步」这类缺陷无法通过测试暴露。阈值变更只改常量一处，
断言自动跟随（openapi `/files/search` 的 `maxResults` 字段即此落地）。''')

# ---------- 3. §7.2 accounts.status 八态 ----------
rep('''    status          TEXT NOT NULL DEFAULT 'ok',-- ok|limited|needs_reauth|disabled|neterror''',
    '''    -- 【评审 P2-04 整改 2026-11-14】状态由五态扩为**八态**，与 SRS §3.1 账号状态表、
    -- openapi SyncStateEnum/AccountStatus 三处同源。只扩不收：前五态为 V1.0 基线，后三态来自增量。
    status          TEXT NOT NULL DEFAULT 'ok',
                    -- ok | limited | needs_reauth | disabled | neterror
                    -- | captcha_required | temp_blocked | protocol_changed''')

# ---------- 4. 错误码 -> 账号状态的映射层（放在 accounts DDL 之后）----------
anchor = '''    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL,
    UNIQUE (alias_lower)
);'''
rep(anchor, anchor + '''

**错误码 → 账号状态的映射落在「驱动错误归一化层」`internal/driver/errmap.go`（【评审 P2-04 整改 2026-11-14】）**

八态里有三个状态**不是**驱动自己赋值，而是由归一化层把云盘返回的错误码翻译出来的；
这层是全库唯一落点，**上层（API / UI / 同步引擎）只读 `status`，禁止再解析云盘原始错误码**：

| 云盘返回 | 归一化后 `Account.status` | 同时动作 | 备注 |
| --- | --- | --- | --- |
| 需要滑块 / 图形验证码 / 短信验证（天翼 `captcha`、阿里 `risk` 等） | **`captcha_required`** | 发 `account.status` SSE；UI 弹出「需要人工验证」并给直达入口（`POST /accounts/{id}/auth-probe`） | 对应 `AUTH_CAPTCHA_REQUIRED`(401)；**不自动重试**，等用户完成验证 |
| 短时封禁 / 风控（天翼 `-1000`、百度 `errno=31034` 转 429 后的持续态） | **`temp_blocked`** | 记 `status_detail.retryAfterMs`，按 `Retry-After` 退避 ≤3 次；账号级熔断（粒度 `(drive_id, account_id)`，§4.4） | 对应 `LIMIT_TEMP_BLOCKED`(429) |
| 协议变更 / 接口结构不兼容（返回 HTML 登录页、字段缺失、`PROTOCOL_CHANGED` 哨兵） | **`protocol_changed`** | 停止该账号全部同步与传输（置 `pausedBy=driver`），托盘黄告警 + 「驱动需更新」 | 对应 `DRIVER_PROTOCOL_CHANGED`(503)；**这是 FR-15 要求 `/accounts?status=protocol_changed` 可筛选的来源** |
| 401 / `invalid_grant` | `needs_reauth` | 保留旧凭证供审计，转 `failed` 任务不删本地文件 | 基线态，不变 |
| 429 且有 `Retry-After` 且剩余次数 > 0 | `limited` | 退避后重试 | 基线态，不变；升级为 `temp_blocked` 连续 3 次 |
| `ok` | `ok` | — | 一次成功的轻量探测即可回到 `ok`（见 §5.3.4 探测预算） |

> **实现约束**：`errmap.go` 输出的是 `(code string, newStatus string)` 二元组，由 `AccountService.applyAccountStatus()`
> 统一写库并发事件。**禁止**在 handler 里直接改 `status`（会出现同一次失败被三个模块各写一次、状态震荡）。
> 单测：`errmap_test.go` 表驱动覆盖上表 6 行 + 「未知错误 → 不改状态、只记 `status_detail`」共 7 例。''')

open(p, 'w', encoding='utf-8', newline='\n').write(s)
print('ok')
