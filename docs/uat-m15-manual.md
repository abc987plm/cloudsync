# M1.5 人工 UAT 清单（真机项）

> 覆盖 T-35~T-41 全部「自动化不可证」的真机判据；每项标注**自动化证据**
> （已由单测证明的部分）与**遗留人工判据**（必须真机验证的部分）。
> 执行人：主理人（需要真实天翼账号 + 真实家庭组）。执行环境：Windows 10/11 真机。

## UAT-21 天翼扫码接入 ≤90s（T-37 验收①）

- **自动化证据**（已过）：`internal/driver/alist189dual/auth_test.go`
  - 轮询回路按 `docs/api-snapshots/189/qrcode-status.json` 快照回放（httptest）；
  - 轮询间隔 2s / 会话超时 120s / 二维码过期自动刷新 / ctx 取消即断；
  - Cookie 必需字段（`COOKIE_LOGIN_USER`）缺失即拒绝接入。
- **遗留人工判据**：
  1. 真实手机扫码 → 客户端在 ≤90s 内显示「已接入」（表计时）；
  2. 二维码在真实页面可渲染、可扫（快照层只回放 PNG 占位字节）；
  3. 扫码后云端昵称正确回填账号页；
  4. 网页协议用取得的 Cookie 真实 List 个人云根成功。
- **前置条件**：真实天翼账号 1 个；手机端「天翼云盘」App 可登录。

## UAT-22 双空间并列互不干扰（T-37 验收②）

- **自动化证据**（已过）：`space_test.go TestDualSpacesNoCrosstalk`
  - 个人云/家庭云请求各自命中各自资源面（路径断言零串扰）；
  - 家庭云 display_name 含组名模板但路径段恒定（`家庭云`）。
- **遗留人工判据**：
  1. 真实家庭组下家庭云根可见、可浏览、可下载；
  2. 家庭云 10 类写操作（上传/删除/改名/移动/建目录等）全部被 UI 禁用或本地拦截，
     且诊断日志显示 `PERM_READONLY(space_readonly)`；
  3. 改家庭组名后 `space_id`/`path_segment` 不变（改的是 display_name）；
  4. 两个空间配额独立展示（允许 5% 误差）。
- **前置条件**：天翼账号带真实家庭组（家庭成员 ≥2）；家庭组内角色为只读成员
  的账号 1 个（验只读拦截）。

## UAT-23 189pc 失败 1min 内降级 189（T-37 验收③）

- **自动化证据**（已过）：`selector_test.go TestDegradeWithinOneMinute`
  - 189pc 连续 3 次解析失败 → 同一调用内完成降级并在 web 面重试成功；
  - 注入时钟下决策时延 ≈0（远小于 1min）；聚合通知恰 1 次；
  - 24h 静默重试恢复 / 用户锁定阻止自动切换 / 失败率 >50% 降级。
- **遗留人工判据**：
  1. 真机注入协议变更（hosts 屏蔽 pc 接口域名）→ 1min 内 UI 出现
     「已降级为网页协议」提示（恰一次，可「不再提示」）；
  2. 降级期间账号页 AccountID 不变、同步盘绑定不变（对账无感）；
  3. 24h 后（或手动点「重试增强模式」）恢复通知出现。
- **前置条件**：无特殊前置（hosts 注入即可）；与 UAT-21 同账号。

## UAT-21 授权登录全链路（真实 transport 已实现，待真实账号验证）

> **状态更新（用户真机实测反馈驱动）**：用户实测发现旧默认注入是
> `SnapshotQRTransport`（合成假链接 `token=snap-token` + 4 字节 PNG 魔数），
> 扫码授权无法打开。**已完成真实 HTTP transport 实现并设为生产默认**，
> 仅剩「真实账号真机验证」。

- **自动化证据**（已过）：
  - `internal/service/authsession_test.go`：Start → Poll（快照回放 waiting→scanned→confirmed）
    → Finish（凭证经 DPAPI 落库 + 会话销毁）全回路；过期/未知/未授权收口三类错误；
    20 并发 Poll 只消费一次确认态；TTL 清理。
  - `internal/api/handlers_auth_test.go`：`POST /auth/sessions` / `GET /auth/sessions/{id}`
    的 Envelope/traceId、敏感字段零回显、未授权收口 401、未知会话 404、CSRF 拒绝。
  - `internal/webui/ui_runtime_test.go`：Node 真执行 `renderAuthArea()`，四种授权方式控件断言。
  - **`internal/driver/alist189dual/qrhttp_test.go`（新增，已过 6 例）**：httptest 模拟真实
    5 端点（unifyLoginForPC.action / getUUID.do / image.do / qrcodeLoginState.do /
    getSessionForPC.action + redirectUrl Set-Cookie），验证 waiting→scanned→confirmed
    状态映射、header/参数（reqId/lt/paramId/uuid/encryuuid/date/timeStamp）、cookiejar 复用、
    必需 Cookie 提取、token 附加保留、过期/非 2xx/缺字段错误路径、PollAuth 集成。
- **已实现（本次）**：
  1. `internal/driver/alist189dual/qrhttp.go` 的 `HTTPQRTransport`（真实 5 端点，注入
     `*http.Client`/baseURL，零真实网络可测）；`DefaultOptions()` 默认注入它，
     快照传输改为显式注入（现有快照测试全绿、行为未改）。
  2. 二维码 PNG 由 `image.do` 真实字节填充 `ImagePNG` → UI 走 `qrPngBase64` data URI；
     `qrContent` 保留 image.do URL 作「打不开时手动打开」兜底；文案标注「请用天翼云盘 APP 扫码」。
  3. 凭证形态按 alist 实际消费面裁决：**Cookie（COOKIE_LOGIN_USER）为主凭证**
     （GET redirectUrl 让服务端 Set-Cookie 后从 jar 导出），getSessionForPC 的 token
     作 `Tokens` 附加保留——详见 `docs/api-snapshots/189/qr-real-endpoints.json`。
- **遗留人工判据（待真实账号，账号未提供，留待后续）**：
  1. 真机扫码（云盘 APP）→ 真实 PNG 可扫、≤90s、昵称回填；
  2. 真实 Cookie 经 `POST /accounts{authSessionId}` 收口后，天翼 Web 面 `List(root)` 成功；
  3. 重启后账号仍「已连接」；
  4. **风险提示**：若天翼风控要求签名/验证码（httptest 无法覆盖），需真机确认；
     当前 `HTTPQRTransport` 对未知状态码/非 2xx 均返回可诊断错误，不假装成功。
- **前置条件**：真实天翼账号（非会员）+ 手机 App；可访问 open.e.189.cn / cloud.189.cn 的网络。

## UAT-24 限速徽标口径（T-37/Spike-9）

- **自动化证据**（已过）：`internal/model/capability_test.go` `TestThrottleVerdict*` 钉死三态
  （`MembershipProbeable=false` 恒 `unknown`、零推断词）；`internal/api/handlers_catalog_test.go`
  `TestThrottleVerdictUnknownForUnprobeable` 验证 UI 拿到的徽标由服务端唯一判定。
- **遗留人工判据**：
  1. 天翼非会员真实上传观察速率 ≈200–256KB/s，账号卡徽标与人工核对的会员状态一致（判据①）；
  2. 对照账号（`MembershipProbeable=false`）全程只显示「未知」，任务卡/日志/导出物零推断词（判据②）；
  3. 首次建同步盘的一次性限速说明与「不再提示」生效；全程无「失败/网络异常」字样。
- **前置条件**：真实非会员天翼账号 + 1 个不可探测会员状态的对照账号；≥1GB 文件 + 100Mbps 链路。
- **状态**：账号未提供，留待后续。

## UAT-21~UAT-30 自动化覆盖矩阵（T-41 逐条核对）

> 口径：每条 UAT 标出「自动化可证部分（已落测试）」与「真机遗留部分」。
> 用户已选方案：**真机项统一标注「账号未提供，留待后续」**，不阻塞 M1.5 工程收官。
> 自动化门禁：`go test ./... -count=1`（环境敏感的单实例锁用例单独说明）。

| UAT | 判据摘要 | 自动化证据（测试锚点） | 真机遗留 | 状态 |
| --- | --- | --- | --- | --- |
| **UAT-21** | 天翼扫码接入 ≤90s、排第一、重启仍连接 | `alist189dual/auth_test.go`（快照回放 2s/120s/取消）；`internal/service/authsession_test.go`（全回路 + 20 并发幂等）；`internal/api/handlers_auth_test.go`（三端点 Envelope/CSRF/零回显）；`internal/webui/ui_runtime_test.go`（Node 真执行渲染） | 真扫码 PNG 可渲染、真实 Cookie List、≤90s 计时、昵称回填 | 账号未提供，留待后续 |
| **UAT-22** | 双空间并列、家庭云只读、同名文件互不干扰、关开关零删本地 | `alist189dual/space_test.go TestDualSpacesNoCrosstalk`；`internal/service/t41_cross_test.go TestT41MockMultiSpaceScenario`（双根/只读态/路径段稳定/同名文件隔离）；`handlers_catalog_test.go`（只读方向强制点 400） | 真实家庭组双根可见、10 类写操作本地拦截日志、改名后段不变、配额独立 | 账号未提供，留待后续 |
| **UAT-23** | Cookie 失效 ≤1 周期转需重新授权 + 缓存可读写 + 续跑 | `alist189dual/selector_test.go TestDegradeWithinOneMinute`；`authprobe/loop_test.go` + `policy.go`（探测周期/停调度）；`transport/engine_test.go`（积压续跑、重传 ≤5% 的引擎面） | 真机失效注入 + 托盘黄告警文案 + 重传字节实测 | 账号未提供，留待后续 |
| **UAT-24** | 徽标三态一致率 100% / 不可判定恒未知零推断词 | `model/capability_test.go TestThrottleVerdict*`；`handlers_catalog_test.go TestThrottleVerdictUnknownForUnprobeable` | 1GB 上传速率实测、3 账号一致率人工核对 | 账号未提供，留待后续 |
| **UAT-25** | 4 驱动两两组合同时挂载互不干扰、文件落对账号 | **`internal/service/t41_cross_test.go TestT41FourDriverPairwiseIsolation`**（C(4,2)=6 组双账号并发 List/Download/Upload + 4 同步盘归属断言，零串号） | 真实 4 家云同时挂载 + WinFsp 盘符可见 + 真机盘符映射 | 账号未提供，留待后续 |
| **UAT-26** | 能力矩阵标注降级、无静默降级 | `model/capability_test.go`（能力声明 4 组合 13 项）；`alistadapter/errmap_test.go`（错误映射）；`internal/api/handlers_catalog_test.go`（矩阵端点逐项可查） | 自建不支持 Range/MOVE 的 WebDAV 真机降级演示、占位大文件提示 | 账号未提供，留待后续 |
| **UAT-27** | 注入天翼协议变更 → 其余 3 驱动可用性 100%、队列不堵塞 | **`internal/service/t41_isolation_test.go TestT41ProtocolChangeIsolation`**（真实 transport.Engine 4 账号任务，被注入账号终态失败且 Attempt=1，其余 3 账号 100% done + List 全绿）；**`internal/driver/t41_isolation_test.go`**（DRIVER_PROTOCOL_CHANGED 错误分类 + 不触发 panic 熔断） | 真机 mitm 篡改响应、错误页 3 条自救路径点击、CSV 导出、恢复后补齐 | 账号未提供，留待后续 |
| **UAT-28** | 40+ 驱动搜索命中、首屏 ≤50、高风险角标、键盘可达 | `internal/driver/all/catalog_test.go`（76 桩/口径漏斗/检索）；`handlers_catalog_test.go`（分页钳制 + 角标双向蕴含 + 无硬编码清单结构断言 + P95 口径） | 真机 P95 <300ms 与纯键盘 Tab/Enter/Esc 走查 | 账号未提供，留待后续 |
| **UAT-29** | 许可证覆盖 100%、来源可查、AGPL 源码入口可达 | `scripts/check-license-compat.ps1`（五条门禁）+ `gen-notices.ps1`；`handlers_catalog_test.go`（`/compliance/source` 与 UI 一致） | 安装包与配置目录全文检索许可证声明（人工） | 账号未提供，留待后续 |
| **UAT-30** | 体积 ≤33.8MB、冷启动 ≤5s/首屏 ≤3s、元数据不阻塞首屏 | **`scripts/bench-install-size.ps1`**（实测 13.53MB strip 构建，76 桩源码 21.9KB，远低于 80KB 增量上限）；**`scripts/bench-startup.ps1`**（--version P50≈58ms，--self-test=200ms 总 446ms ≪5s）；基线 JSON 落 `docs/api-snapshots/t41-*.json` | 干净 Win11 虚机冷启动到托盘/首屏真机计时 | 账号未提供，留待后续 |

### UAT-27 / UAT-25 的 panic 熔断补充（T-41 验收③）

- **自动化证据**：`internal/driver/t41_isolation_test.go`
  - `TestT41PanicBreakerIsPerInstance`：4 独立 Guard 实例，1 个连续 3 次 panic 转 DRIVER_PANIC 后熔断
    （DRIVER_PANIC_DISABLED / 30min），其余 3 个并发 20 轮成功率 100%，其 breaker 零污染；
  - `TestT41BreakerResetRestoresVictim`：`POST /drivers/{id}/reset-breaker` 的等价 Reset 路径恢复，
    且不影响其余驱动；熔断时长常量对齐 SDD §4.4 的 30 分钟；
  - `safecall_test.go` 既有的 `TestGuardConvertsPanic` / `TestGuardBreakerDisables` 为单层基线。
- **真机遗留**：真驱动 panic 注入（强制越界/空指针）与托盘告警观测 —— 账号未提供，留待后续。

### 体积归因（回应「76 桩是否异常膨胀」）

- 76 候选桩是**编译期常量表**（`internal/driver/all/catalog.go` 21.9KB 源码），仅在
  `init()` 里做 map 写入，无 IO、无 `Validate()` 全量规则；注册表实测 80 条（4 真实 + 76 桩）。
- strip 构建（`CGO_ENABLED=0` + `-ldflags "-s -w"`）实测 exe **13.53MB**，对比 S1 预算
  33.8MB / 红线 40MB 有充足余量；M2.0.0 基线 exe 16.76MB（未 strip），两次构建 flags 不同，
  **不可直接相减归因**。体积的主要贡献者是 alist 依赖闭包 + 天翼双协议 + Web UI 内联，
  桩的二进制增量远小于 SDD §5.2 的 80KB 上限。
- 复测：`powershell -File scripts/bench-install-size.ps1`（产出 `t41-install-size.json`）。
