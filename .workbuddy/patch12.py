# -*- coding: utf-8 -*-
"""一次性补丁：给 SDD §12 补 SSE 鉴权 / 确认流 / 契约自检三节。"""
p = 'docs/开发规格文档.md'
s = open(p, encoding='utf-8').read()

# A) SSE 示例 URL 补 streamToken
old_a = 'GET /api/v1/events?topics=transfer,sync,cache,account,notify'
new_a = 'GET /api/v1/events?topics=transfer,sync,cache,account,notify&streamToken=<一次性令牌>'
assert s.count(old_a) == 1, 'A'
s = s.replace(old_a, new_a)

# B) §12.1 例外指向改为 12.3.1
old_b = '**唯一例外：`GET /events`**（见 §12.3）'
new_b = '**唯一例外：`GET /events`**（改为 `?streamToken=` 一次性令牌，见 §12.3.1）'
assert s.count(old_b) == 1, 'B'
s = s.replace(old_b, new_b)

# C) 在「并发与资源」段后插入 §12.3.1
anchor_c = '**并发与资源**：最多 4 个 SSE 连接（超出的旧连接被关闭）；每连接发送缓冲 256 条，溢出则丢弃 `*.progress`（保 `*.state`），并下发 `event: resync` 让前端全量拉取一次。'
assert s.count(anchor_c) == 1, 'C'
sec1231 = anchor_c + '''

#### 12.3.1 SSE 鉴权：一次性 `streamToken`（【评审 P1-01 整改 2026-11-14】）

**问题**：浏览器 `EventSource` **不支持自定义请求头**，无法携带 `X-CSD-Token`；而 `GET /events` 又必须鉴权——否则本机任意进程（含恶意脚本）都能订阅到全部同步状态、文件路径与账号健康信息，等于绕过了 FR-83 的访问令牌。
**结论**：SSE 走 **query 参数 + 一次性短时令牌**，其余接口继续走请求头。openapi 里 `/events` 显式写 `security: []`，令牌作为 `required` query 参数，缺失/无效返回 `401 AUTH_SSE_TOKEN_INVALID`。

签发–建连–重连三步：

1. UI 先 `POST /api/v1/events/token`（该请求**带** `X-CSD-Token`、`X-CSD-Request`、`Origin`），拿到 `{streamToken, expiresAt, topics}`；
2. `new EventSource('/api/v1/events?topics=...&streamToken=' + streamToken)`；
3. 服务端校验「存在、未使用、未过期、`sha256(clientIP + "\\|" + UserAgent)` 与签发时一致、请求的 `topics` ⊆ 签发时的 `topics`」，任一不符 → 401，连接不建立；校验通过**立即作废**该令牌，连接存续期间不再校验。

| 项 | 取值 | 理由 |
| --- | --- | --- |
| TTL | **30 秒** | 只需覆盖「签发 → 建连」的窗口。更长没有收益，只会放大本机抓包可取的时间窗 |
| 复用 | **禁止（一次性）** | `EventSource` 自动重连会复用旧 URL，服务端必返 401；**前端必须实现「收到 401 → 重新 `POST /events/token` → 新建 EventSource」的重连逻辑**，否则断线后永不恢复。这是 T-17 的验收项 |
| 绑定 | IP + UserAgent 的哈希 | 127.0.0.1 下 IP 恒定，仅用于区分同机不同浏览器进程，属「防误用」而非「防攻击」 |
| 令牌内容 | 32 字节 crypto/rand，base64url | 不可猜；不含账号或用户信息 |
| 日志 | **只允许打印前 6 字符** + `…` | 令牌等价于一次会话凭证，全量落日志即泄漏（NFR-61 脱敏清单点名） |
| 存储 | 进程内存 map（上限 64 条，LRU） | 不落库：进程重启即全失效，前端重连时重新签发即可 |
| 与访问令牌的关系 | 访问令牌**启用时**才签发；未启用时 `/events/token` 仍可调用并直接返回空令牌，`/events` 也不校验（保留开发期便利） | 两种模式由 `config.accessToken.enabled` 单点决定 |'''
s = s.replace(anchor_c, sec1231)

# D) 原 §12.4 错误示例 → §12.5，并在其前插入新 §12.4 确认流
old_d = '### 12.4 错误响应示例与统一处理'
assert s.count(old_d) == 1, 'D'
sec124 = '''### 12.4 危险操作二次确认：统一 `ConfirmChallenge`（【评审 P0-04 整改 2026-11-14】）

**问题**：1.2.0 里三个危险操作各有一套互不兼容的确认方式——一个用 HTTP **428** + 裸 body，一个用 `?confirmToken=`，一个用 `confirmAlias=`；错误码还散落在 `DELETE_`、`PARAM_` 两个前缀里，且 HTTP 状态违反 §12.1 的「前缀 ↔ 状态」映射（`PARAM_*` 必须 400，实际返回 403）。后果：前端要写三套逻辑、OpenAPI 生成不出统一类型、UAT 无法用同一套脚本验证。

**结论（方案 A，已裁定，不再讨论）**：统一为「**403 + 响应体内联 `ConfirmChallenge`**」的单一机制。`confirmToken` 内联在 `data` 里下发；**不放响应头**（需与影响面摘要原子返回，避免两处读到不一致的值）；**也不单独起 `POST /confirm` 端点**（多一次往返，且服务端要多留存一份"待确认操作"状态）。

#### 12.4.1 交互时序（两步）

```
UI                                 Daemon
 |  POST /files/delete              |
 |  {paths, mode}            （无 token）
 |--------------------------------->|  ① 计算影响面 digest
 |                                  |     sha256(sorted(lower(paths)) + count + bytes)
 |  403 SYS_CONFIRM_REQUIRED        |  ② digest 与 token 绑定，存内存（TTL 10min）
 |  data = ConfirmChallenge         |
 |<---------------------------------|
 |  [弹确认框，直接渲染 impact]      |
 |  POST /files/delete              |
 |  {paths, mode, confirmToken}
 |--------------------------------->|  ③ token 校验：存在 / 未用 / 未过期 / 范围匹配
 |                                  |  ④ 用**本次请求的真实参数**重算 digest 并与绑定值比对
 |                                  |     ├ 一致   → 执行 → 作废 token → 200
 |                                  |     └ 不一致 → 409 SYS_CONFIRM_STALE（附新 token）
 |<---------------------------------|
```

**为什么两次都重算 digest，而不是信任客户端回传的影响面**：用户确认的是「100 个文件 / 1.2 GB」，实际就必须删这 100 个文件。若信任回传值，被改写过的请求可以把影响面报小、把 `paths` 报大。digest 由服务端用**执行时的真实参数**再算一遍，客户端只负责搬运 token。

#### 12.4.2 `ConfirmChallenge` 结构（= openapi `components/schemas/ConfirmChallenge`）

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `confirmToken` | string | 一次性令牌（32 字节随机 base64url），**只在 403 响应中出现一次** |
| `expiresAt` | int64 | Unix 毫秒 = 签发时刻 + **10 分钟** |
| `impact` | `ConfirmImpact` | `{pathCount, totalBytes, samplePaths[≤5], destructivePoints[]}`——UI 直接渲染，不自造统计 |
| `confirmWord` | string? | 需用户**手输**的确认词；仅 `mode=permanent` 删除与 `mode=purgeCache` 解绑时下发（对齐 SRS FR-24）。为空则不要求手输 |
| `reason` | string | 一句话人类可读说明，直接作确认框副标题 |

#### 12.4.3 令牌规则（逐条实现 + 单测，T-02 ④ 覆盖）

| 规则 | 取值 / 行为 | 违反时 |
| --- | --- | --- |
| 有效期 | **10 分钟**。用户在确认框停留超过 10 分钟属异常，应重新取影响面 | 403 `SYS_CONFIRM_REQUIRED`（重新签发） |
| 单次使用 | 成功执行后**立即作废**；并发重复提交同一 token 只有第一个能通过 | 第二个 → 409 `SYS_CONFIRM_STALE` |
| 绑定范围 | 绑定到「端点 + 对象 id（账号 / 同步盘）+ 影响面 digest」，换端点或换对象即失效 | 403 `SYS_CONFIRM_REQUIRED` |
| 影响面变化 | 重算 digest ≠ 绑定时：**拒绝执行，并在 409 响应里直接带上新 `ConfirmChallenge`**（省一次往返） | 409 `SYS_CONFIRM_STALE` |
| 执行失败 | 非确认类失败（如 `LOCAL_DISK_FULL`）**不消耗** token，可用原 token 重试至有效期结束 | — |
| 存储 | 进程内存 LRU（容量 = 并发确认上限 32），**不落库** | 进程重启 → 全部失效，用户重走确认 |
| 审计 | 每次「签发 / 使用 / 因 STALE 拒绝」都写 `audit` 表（`confirm.issue` / `confirm.use` / `confirm.stale`） | — |

digest 必须**唯一实现**（`internal/api/confirm.go`），禁止各端点各写一份：

```go
// 影响面摘要：与路径顺序无关，同时绑住「条数」与「总字节」，
// 防止「100 个 1MB」被悄悄换成「1 个 100MB」。
func ImpactDigest(paths []string, totalBytes int64) string {
    sorted := append([]string(nil), paths...)
    sort.Strings(sorted)
    h := sha256.New()
    for _, p := range sorted {
        h.Write([]byte(strings.ToLower(p))) // Windows 大小写不敏感，归一小写保证确定性
        h.Write([]byte{0})                  // 分隔符：防 "a/b"+"c" 与 "a"+"b/c" 撞成同一串
    }
    fmt.Fprintf(h, "|%d|%d", len(sorted), totalBytes)
    return hex.EncodeToString(h.Sum(nil))
}
```

#### 12.4.4 四个端点的确认条件（openapi 已逐个对齐）

| 端点 | 何时要求确认 | 403 `data` | 409 语义 |
| --- | --- | --- | --- |
| `POST /files/delete` | `len(paths) > 50` **或** `totalBytes > 1 GiB`，**且** `mode=permanent` | `ConfirmChallenge` + `confirmWord` | 影响面变化（目录内容期间被改动） |
| `POST /cache/evict` | `scope=all` **或** 预估释放 > 缓存上限 30% | `ConfirmChallenge`（`impact.destructivePoints` 明说「只删本地内容，云端与索引不受影响」） | 影响面变化（淘汰候选期间被回源） |
| `POST /sync-roots/{syncRootId}/direction` | **无条件**（方向变更会决定大批文件的去留） | `ConfirmChallenge`（`impact` = 新方向下的 `toUpload/toDownload/toConflict`） | 影响面变化（后台对账推进导致预估变了） |
| `DELETE /accounts/{id}` | 任何删除 | `ConfirmChallenge` | 影响面变化（期间新增了同步盘 / 挂载） |

> 1. `mode=trash` 的删除**不要求确认**——可恢复，风险已由回收站承担（§9.5）。
> 2. `DELETE /accounts/{id}` 的 `confirmAlias` 参数**保留**，作为额外的防误删校验（必须与账号别名逐字符相等），但**不再产生错误码**；不一致时仍返回 403 `SYS_CONFIRM_REQUIRED`。
> 3. `DELETE /sync-roots/{id}`、`DELETE /mounts/{id}` 不要求确认（解绑不删数据；`purgeCache` 走 `?mode=`，由 UI 自行二次确认）。

#### 12.4.5 与 SRS 的对应关系（避免两边各写一套）

| SRS 条款 | 在本设计的落地 |
| --- | --- |
| FR-24 删除确认词 | `ConfirmChallenge.confirmWord` 字段；前端**禁止**自造确认词文案 |
| FR-24「展示影响面」 | `ConfirmImpact.pathCount / totalBytes / samplePaths / destructivePoints`，全部由服务端计算 |
| NFR 安全「危险操作二次确认」 | 本节 403/409 双态 + 10 分钟 TTL + 单次使用 + 审计留痕 |
| 错误码九族口径 | 全库只有 **2 个**确认码：`SYS_CONFIRM_REQUIRED`(403) / `SYS_CONFIRM_STALE`(409)；1.2.0 的 `DELETE_` 前缀 2 个变体与 `PARAM_` 前缀 1 个变体**已全部删除**（对照表见 §12.1） |

### 12.5 错误响应示例与统一处理'''
s = s.replace(old_d, sec124)

# E) 「前端约定」段后追加 §12.6 契约自检
anchor_e = '前端约定：`AUTH_*` → 跳账号页并高亮「重新授权」；`LIMIT_*` → 顶部黄色横幅 + 倒计时；`LOCAL_*` → 引导磁盘清理；`SYS_WINFSP_MISSING` → 引导安装。'
assert s.count(anchor_e) == 1, 'E'
sec126 = anchor_e + '''
补充：【评审 P0-04 整改】`SYS_CONFIRM_REQUIRED`(403) → 服务端已附 `ConfirmChallenge`，前端**直接弹出确认框**，禁止把 403 当「无权限」提示；`SYS_CONFIRM_STALE`(409) → 用响应里的**新** `ConfirmChallenge` 原地刷新确认框，不要关掉重来。

### 12.6 契约自检与复现命令（CI 必跑）

三条断言，任一失败即阻断合并（`make api-check`）：

1. `docs/openapi.yaml` 可被 YAML 解析，且**所有 `$ref` 均可解析**（未解析数必须为 0）；
2. 规模数字与 §1.1、§12 章首、§12.2 小计、§14、§17.5、附录 A 中写的一致；
3. **SDD §12.2 的端点清单与 openapi 的 `paths × methods` 集合 diff = 0**。

**断言 1 + 2：规模与 `$ref` 完整性**

```bash
# 依赖：pyyaml（python -m pip install pyyaml）
python scripts/api-check.py docs/openapi.yaml
```

脚本内容（`scripts/api-check.py`，随仓库提交）：

```python
import re, sys, yaml

raw  = open("docs/openapi.yaml", encoding="utf-8").read()
doc  = yaml.safe_load(raw)
M    = {"get", "post", "put", "patch", "delete", "head", "options", "trace"}
P    = doc["paths"]
ops  = sum(1 for v in P.values() for m in v if m in M)
refs = set(re.findall(r'\\$ref:\\s*"([^"]+)"', raw))
bad  = []
for r in sorted(refs):
    cur, ok = doc, r.startswith("#/")
    for part in (r[2:].split("/") if ok else []):
        if isinstance(cur, dict) and part in cur:
            cur = cur[part]
        else:
            ok = False
            break
    if not ok:
        bad.append(r)
print("version      :", doc["info"]["version"])
print("paths        :", len(P))
print("operations   :", ops)
print("schemas      :", len(doc["components"]["schemas"]))
print("responses    :", len(doc["components"]["responses"]))
print("parameters   :", len(doc["components"].get("parameters", {})))
print("lines        :", raw.count("\\n"))
print("refs         :", len(refs), "unresolved:", len(bad))
print("RESULT       :", "PASS" if not bad else "FAIL %s" % bad)
sys.exit(0 if not bad else 1)
```

实测输出（1.3.0，2026-11-14 本机）：

```
version      : 1.3.0
paths        : 75
operations   : 86
schemas      : 39
responses    : 10
parameters   : 6
lines        : 3498
refs         : 53 unresolved: 0
RESULT       : PASS
```

> 1.2.0 实测为 `paths 66 / operations 76 / schemas 33 / lines 2704`。**本文所有位置一律引用 1.3.0 的实测数字**；
> 1.2.0 数字只在说明「本轮增量」时出现（见 §1.1、§12.2 小计）。

**断言 3：§12.2 清单 ↔ openapi diff = 0**

```bash
python scripts/api-diff.py
```

```python
import re, sys, yaml

spec = yaml.safe_load(open("docs/openapi.yaml", encoding="utf-8"))
api  = {(m.upper(), p) for p, ops in spec["paths"].items()
        for m in ops if m in ("get", "post", "patch", "delete", "put")}
doc  = open("docs/开发规格文档.md", encoding="utf-8").read()
sec  = doc.split("### 12.2 端点清单")[1].split("### 12.3")[0]
sdd  = {(m, p) for m, p in re.findall(
        r'^\\|\\s*\\d+\\s*\\|\\s*(GET|POST|PATCH|DELETE|PUT)\\s*\\|\\s*`([^`]+)`', sec, re.M)}
missing, extra = sorted(api - sdd), sorted(sdd - api)
print("openapi operations=%d  sdd§12.2 operations=%d" % (len(api), len(sdd)))
print("missing(契约有文档无):", missing or "none")
print("extra  (文档有契约无):", extra or "none")
ok = (not missing) and (not extra) and len(api) == 86 and len(spec["paths"]) == 75
print("RESULT:", "PASS diff=0" if ok else "FAIL")
sys.exit(0 if ok else 1)
```

实测输出：

```
openapi operations=86  sdd§12.2 operations=86
missing(契约有文档无): none
extra  (文档有契约无): none
RESULT: PASS diff=0
```

> `make api-check` = 断言 1+2 → 断言 3 顺序执行；T-02 的 CI 配置必须挂上。
> **任何一次 PR 让 diff 非 0、或让上文任一处规模数字漂移，一律按 P1 缺陷处理。**
'''
s = s.replace(anchor_e, sec126)

# F) 修正两处错误的 §12.6 交叉引用（目录枚举应为 §10.5）
s = s.replace('（§12.6） | `fs/winfsp/dirops.go` 基准测试', '（§10.5） | `fs/winfsp/dirops.go` 基准测试')
s = s.replace('但要走内存快路径，见 §12.6）', '但要走内存快路径，见 §10.5）')

# G) 两处「复现命令见 §12.5」→ §12.6
s = s.replace('且可由 §12.5 给出的命令复现', '且可由 §12.6 给出的命令复现')
s = s.replace('复现命令见 §12.5，CI 必须断言', '复现命令见 §12.6，CI 必须断言')

open(p, 'w', encoding='utf-8', newline='\n').write(s)
print('patched, lines =', s.count('\n') + 1)
