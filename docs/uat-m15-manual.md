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

## UAT-21 授权登录全链路（真机 transport 注入遗留项）

- **自动化证据**（已过）：
  - `internal/service/authsession_test.go`：Start → Poll（快照回放 waiting→scanned→confirmed）
    → Finish（凭证经 DPAPI 落库 + 会话销毁）全回路；过期/未知/未授权收口三类错误；
    20 并发 Poll 只消费一次确认态；TTL 清理。
  - `internal/api/handlers_auth_test.go`：`POST /auth/sessions` / `GET /auth/sessions/{id}`
    的 Envelope/traceId、敏感字段零回显、未授权收口 401、未知会话 404、CSRF 拒绝。
  - `internal/webui/ui_runtime_test.go`：Node 真执行 `renderAuthArea()`，四种授权方式控件断言。
- **遗留人工判据（真机 transport 注入）**：
  1. 实现注入真实 HTTP transport：构造 `alist189dual.Options{QRTransport: 实现 QRTransport 的真实实现}`
     并替换 `DefaultOptions()` 中的装配点（当前 `AuthFlow` 未注入时回退
     `NewSnapshotQRTransport()`，仅回放脱敏占位 Cookie，不能用于真实登录）；
  2. 真机扫码生成**可渲染的真实二维码 PNG**（快照层只有 4 字节 PNG 魔数占位）；
  3. 真实 Cookie 经 `POST /accounts{authSessionId}` 收口后，天翼 Web 面 `List(root)` 成功；
  4. 扫码 ≤90s（UAT-21 原判据）、重启后账号仍「已连接」。
- **前置条件**：真实天翼账号（非会员）+ 手机 App；可访问 open.e.189.cn 的网络。

## 其余 M1.5 真机项（占位，由对应任务补充）

| UAT | 内容 | 任务 |
| --- | --- | --- |
| UAT-24 | 限速徽标口径（天翼非会员 ≈200–256KB/s） | T-37/Spike-9 |
| UAT-25~30 | 4 驱动交叉挂载 / 协议变更隔离 / panic 熔断 / 体积·启动·崩溃基线 | T-41 |
