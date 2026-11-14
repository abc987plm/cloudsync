# -*- coding: utf-8 -*-
"""账号状态 8 态三处统一（SRS / SDD DDL / openapi）+ MembershipProbeable 徽标口径（P2-04 / P1-05）"""

# ============ 1. openapi ============
p = 'docs/openapi.yaml'
s = open(p, encoding='utf-8').read()
OLD = 'enum: [ok, limited, needs_reauth, disabled, neterror, captcha, temp_blocked, protocol_changed]'
NEW = 'enum: [normal, restricted, need_reauth, disabled, network_error, captcha_required, temp_blocked, protocol_changed]'
assert s.count(OLD) == 2, s.count(OLD)
s = s.replace(OLD, NEW)

old_q = '''          description: v1.1.0 追加 captcha / temp_blocked / protocol_changed 三个状态值（枚举只扩不收）'''
new_q = '''          description: |
            【评审 P2-04 整改 2026-11-14】按状态过滤，取值为**八态全集**（与 SRS §3.1
            账号状态表、SDD §7.2 DDL 注释三处同源，只扩不收）：
            `normal` / `restricted` / `need_reauth` / `disabled` / `network_error` /
            `captcha_required` / `temp_blocked` / `protocol_changed`。
            `?status=protocol_changed` 即 FR-15 要求的「协议变更可筛选」。'''
assert s.count(old_q) == 1
s = s.replace(old_q, new_q)

old_a = '''        authState:
          type: string
          enum: [ok, probing, limited, captcha, temp_blocked, protocol_changed, needs_reauth, disabled]'''
new_a = '''        authState:
          type: string
          deprecated: true
          description: |
            **1.3.0 起废弃**（【评审 P2-04 整改 2026-11-14】）：与 `status` 合并为**单一八态字段**，
            本字段恒等于 `status`，仅为兼容 1.0.0/1.1.0 读取方保留。
            1.2.0 曾出现的 `probing`（探测进行中）**不再是一个状态**——它不改变账号可用性，
            改为 `statusDetail.phase = "probing"` 的瞬时标注，因此不出现在任何枚举里。'''
assert s.count(old_a) == 1
s = s.replace(old_a, new_a)
open(p, 'w', encoding='utf-8', newline='\n').write(s)
print('openapi ok')

# ============ 2. SDD ============
p = 'docs/开发规格文档.md'
s = open(p, encoding='utf-8').read()


def rep(old, new, cnt=1):
    global s
    assert s.count(old) == cnt, (s.count(old), old[:70])
    s = s.replace(old, new)


rep("    status          TEXT NOT NULL DEFAULT 'ok',", "    status          TEXT NOT NULL DEFAULT 'normal',")
rep('''                    -- ok | limited | needs_reauth | disabled | neterror
                    -- | captcha_required | temp_blocked | protocol_changed''',
    '''                    -- normal | restricted | need_reauth | disabled | network_error
                    -- | captcha_required | temp_blocked | protocol_changed
                    -- （8 态，与 SRS §3.1 账号状态表、openapi Account.status 三处同源）''')
rep('账号转 `needs_reauth` + 托盘黄标', '账号转 `need_reauth` + 托盘黄标')
rep('`invalid_grant` → `needs_reauth`', '`invalid_grant` → `need_reauth`')
rep('标 `auth_state=reauth_required`', '标 `status=need_reauth`')
rep('| 账号 `status != ok` |', '| 账号 `status != normal` |')
rep('| 401 / `invalid_grant` | `needs_reauth` |', '| 401 / `invalid_grant` | `need_reauth` |')
rep('| 429 且有 `Retry-After` 且剩余次数 > 0 | `limited` |', '| 429 且有 `Retry-After` 且剩余次数 > 0 | `restricted` |')
rep('账号全部转 `needs_reauth`', '账号全部转 `need_reauth`')
rep('④ `invalid_grant` → 账号 `needs_reauth` 且不再重试', '④ `invalid_grant` → 账号 `need_reauth` 且不再重试')
rep('| `ok` | `ok` | — | 一次成功的轻量探测即可回到 `ok`',
    '| 探测成功 | `normal` | 清空失败计数（`probe_fail_streak=0`） | 一次成功的轻量探测即可回到 `normal`')
rep('| 需要滑块 / 图形验证码 / 短信验证（天翼 `captcha`、阿里 `risk` 等） | **`captcha_required`**',
    '| 需要滑块 / 图形验证码 / 短信验证（天翼 `captcha`、阿里 `risk` 等） | **`captcha_required`**')
open(p, 'w', encoding='utf-8', newline='\n').write(s)
print('sdd ok')

# ============ 3. 增量设计 ============
p = 'docs/增量设计-驱动扩展.md'
s = open(p, encoding='utf-8').read()
rep('| `StaticSecret` | WebDAV、S3、SFTP、SMB、FTP | 401 → `needs_reauth` |',
    '| `StaticSecret` | WebDAV、S3、SFTP、SMB、FTP | 401 → `need_reauth` |')
rep('// 只累加 netFail，不改 auth_state；连续 3 次才转 neterror',
    '// 只累加 netFail，不改 status；连续 3 次才转 network_error')
rep('''ALTER TABLE accounts ADD COLUMN auth_state           TEXT    NOT NULL DEFAULT 'ok';           -- ok|probing|limited|captcha|temp_blocked|protocol_changed|needs_reauth|disabled''',
    '''-- 【评审 P2-04 整改 2026-11-14】原计划的 auth_state 列**取消**：8 态唯一落点是开发规格 §7.2 的
-- accounts.status（normal|restricted|need_reauth|disabled|network_error|captcha_required|temp_blocked|protocol_changed），
-- 与 SRS §3.1 状态表、openapi Account.status 三处同源。本节只需下方 probed 相关列做探测记账。
-- （原枚举里的 probing 不是状态，改为 status_detail.phase 瞬时标注，不进枚举）''')
rep('| `AUTH_EXPIRED` | `needs_reauth` | 橙「需重新登录」', '| `AUTH_EXPIRED` | `need_reauth` | 橙「需重新登录」')
rep('| `AUTH_INVALID_GRANT` | `needs_reauth` | 橙「需重新登录」', '| `AUTH_INVALID_GRANT` | `need_reauth` | 橙「需重新登录」')
rep('| `AUTH_CAPTCHA_REQUIRED` | `captcha` | 橙「需人工验证」', '| `AUTH_CAPTCHA_REQUIRED` | `captcha_required` | 橙「需人工验证」')
rep('| `DRIVER_PANIC` | `neterror`（子类，短暂） |', '| `DRIVER_PANIC` | `network_error`（子类，短暂） |')
rep('| `DRIVER_PANIC_DISABLED` | `neterror`（子类） |', '| `DRIVER_PANIC_DISABLED` | `network_error`（子类） |')
rep('| `PERM_READONLY`(`space_readonly`) | `ok`（账号正常，空间只读） |',
    '| `PERM_READONLY`(`space_readonly`) | `normal`（账号正常，空间只读） |')
open(p, 'w', encoding='utf-8', newline='\n').write(s)
print('delta ok')
