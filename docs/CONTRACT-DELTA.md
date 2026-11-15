# CONTRACT-DELTA 契约增补台账

本文件是项目**唯一授权新增**的 docs 文件（主理人裁定）。所有相对
《开发规格文档》（SDD）/《软件需求说明书》（SRS）/ openapi.yaml 的
契约级增量，逐条登记于此；对应文档的回写由主理人汇总后统一安排。

约定：

- 类型：`错误码`（errors 表新增）/ `Schema`（响应体新增字段或对象）/
  `行为`（不改报文格式但改变对外可观察行为）/ `内部接口`（层间 Go 接口，不出 HTTP）。
- 状态：`已批准` = 主理人明确批准；`待裁决` = 已实现但未获追认。
- 原则：**只加不改**——已发布字段/错误码不得变更含义或删除。

| # | 类型 | 内容 | 位置 | 产生任务 | 需回写文档 | 状态 |
|---|------|------|------|----------|------------|------|
| 1 | 错误码 | 新增 `NET_CANCELED {http:502, retryable:false, class:network}`：用户主动取消 ≠ 超时（超时 retryable=true）。语义：取消后任务必须落终态 canceled，防止"幽灵任务"复活 | `internal/model/errors.go:82`（错误表）、`internal/transport/engine.go`（Cancel 落库） | T-08 传输引擎 | SDD 错误码表；openapi.yaml `ErrorCode` 枚举 | 已批准（主理人，本轮） |
| 2 | Schema | `driver.UploadSession` 新增 `Progress func(sent int64)` 进度回调字段（可为 nil，引擎负责节流；对称于 DownloadOptions.Progress；不保证调用频率与最后一次调用发生在完成时） | `internal/driver/driver.go:181-188` | T-08 传输引擎 | SDD 驱动接口章；openapi 不受影响（Go 内部接口） | 已批准（主理人，本轮） |
| 3 | 行为 | WebDAV 驱动 MOVE/COPY 支持**惰性探测**：首次收到 405/501 才翻转能力位并在同一次调用内透明降级（MOVE→COPY+DELETE、COPY→递归 GET+PUT）；OPTIONS `Allow` 头仅作负向信号；Range 经 1 字节 GET 只读探测（206/200）。API 层 `degraded` 布尔由能力位推导（`!cap.SupportsMove ⇒ degraded=true`），避免 openapi Schema 漂移 | `internal/driver/webdav/capability.go`、`internal/driver/webdav/driver.go:355`（markDegraded） | T-05 WebDAV 驱动 | SDD 降级链小节（FR 降级策略）；E2E 用 `webdav-fixture --no-move/--no-range` 覆盖 | 已批准（主理人，本轮） |
| 4 | 内部接口 | `httpclient.IsIdempotent` 补入 `PROPFIND`：WebDAV 目录枚举是只读操作，503 瞬断必须允许自动重试（此前 PROPFIND 被当作非幂等，一次 503 即失败）。仅一行 + 单测，无其他 httpclient 改动 | `internal/driver/httpclient/retry.go:86`（IsIdempotent）、`transport_test.go`（TestDoRetryPropfindOn503） | 主理人裁定（随 T-05 验收提出，本轮落地） | SDD httpclient 重试策略小节 | 已批准（主理人，本轮） |
| 5 | 内部接口 | `store.AccountStore` 新增 `UpdateAlias(ctx, id, alias)`：T-09 API 测试暴露 `PATCH /accounts/{id}` 改别名从不落库（接口缺方法，内存改完即丢）。sqlite 实现同步更新 `alias + nickname + updated_at`，唯一性仍由 service 层先查 GetByAlias 保证 | `internal/store/store.go`（接口）、`internal/store/sqlite/accounts.go`、`internal/service/accounts.go` | 任务 4（T-09 handler API 测试）发现并修复 | SDD §7.1 store 接口清单 | 已批准（本端点已在 openapi 中定义 PATCH 语义，属实现补全） |
| 6 | 行为 | 新增 `GET /api/v1/events`（SSE 实时推送）：`text/event-stream`，每事件一行 `data: {JSON}`（shape 与传输事件一致：`{kind,taskId,attempt,total,bytes,code,detail,at}`），15s 心跳 `: ping` 注释帧；该端点豁免 `X-CSD-Token` 校验（EventSource 无法自定义请求头），CSRF 中间件对 GET 天然放行；慢订阅者策略 = 每订阅者 64 槽缓冲、满则丢新事件（与 engine.emit 一致），UI 丢帧靠轮询兜底 | `internal/api/handlers_events.go`、`internal/api/server.go`（路由）、`internal/service/broadcaster.go`（扇出器） | 任务 3（SSE 实时进度） | openapi.yaml 新增端点；SDD §3.5（WriteTimeout=0 的理由）与事件流章节 | 已批准（主理人，2026-11-14 裁决：批准，附条件——启用访问令牌后 SSE 改用查询参数传递，列入后续任务） |
| 7 | 行为 | `--log-console` 启动旗标：日志默认仅写文件，加旗标后同时输出到控制台（`logx.Options.AlsoStderr`，前台调试用）；`--log-level` 帮助文本补充日志文件默认路径 `%LOCALAPPDATA%\CloudSyncDrive\logs` | `cmd/cloudsync/main.go`、`internal/app/app.go` | 任务 1（控制台日志修复） | SDD 部署/运维小节（旗标清单） | 已批准（主理人，2026-11-14 裁决；已回写 SDD §13.6 旗标表） |
| 8 | 内部接口 | T-11 Windows API **实现事实**登记（RDCW 与 MFT 枚举的完成/重试机制）：①`ReadDirectoryChangesW`（RDCW）的**完成机制不可依赖 OVERLAPPED/IOCP**——实测完成端口回调在取消场景不可靠；采用**同步调用 + `CancelIoEx` 循环**方案，10 轮开/停压测 **10/10 稳定**；②`FSCTL_ENUM_USN_DATA` 并发 **1784 条/批**，瞬时设备忙按退避**有界重试**，超限上抛并转全量 stat 对账（不静默丢事件）。另两处 WinAPI 常量纠偏已直接回写 SDD §4.2.6：`ERROR_JOURNAL_ENTRY_DELETED=1181`（原误写 1179；1178/1179/1181 统一映射）与 `MFT_ENUM_DATA` V0+`HighUsn=MaxUsn`（`HighUsn=0` 会静默过滤近期变更，实测全卷少 3193 条） | `internal/winfs/rdcw/rdcw_windows.go`、`internal/winfs/usn/`（枚举/读取） | T-11 USN Journal 封装 | SDD 无对应专章（RDCW 仅在 §3.4/§4.2 作为触发器提及），按主理人指示登记本台账；后续若新增 winfs 实现细节章节再回写 | 已批准（主理人，T-11 验收时指定） |
| 9 | 内部接口/行为 | T-14 对账实现偏差汇总（9 条，均不动对外契约；另两条存储层语义级变更——writer 空闲即刷、子项延迟挂父——属重点，已直接回写 SDD §7.1 与 §9.3，不占本条）：①`CloudLister` 收窄为对账专用窄接口；②对账断点 = `nodes.dir_loaded_at` + `settings` KV（重启续跑按此恢复）；③**目录不进 11 态机**（状态机只管文件条目）；④`CacheState` 语义补充；⑤repair 口径明确；⑥mtime 容差分层（云端秒级粒度 vs 本地 NTFS 高精度，比较分两档）；⑦`cloudIdx` 根项 NodeID=0（`rel_path=''` 即根，不入 nodes 表）；⑧全量对账不比对 FRN（云端无 FRN，FRN 仅用于本地 USN 通道的重命名配对）；⑨heavy 分页单测断言修正。摘要为登记口径，实现细节以 `internal/sync/reconcile` 代码与 T-14 验收记录为准 | `internal/sync/reconcile/*`、`internal/store/*` | T-14 对账 | 两条重点 → SDD §7.1（空闲即刷）/ §9.3（延迟挂父）已回写；其余 9 条属实现自由度，登记备查，openapi 不受影响 | 已批准（T-14 验收追认，主理人汇总） |
| 10 | 内部接口/行为 | T-15 冲突与删除策略实现偏差汇总（6 条，均不动对外契约；另三条重点——迁移 0003 conflicts 表重建、confirmToken 确定性摘要、mirror 不打回收站票——已直接回写 SDD §7.2/§7.5、§9.6 批量确认段与 §12.4 补充注、§9.6 删除矩阵）：①冲突打开状态以表为准（open 列表不依赖内存态）；②冲突副本的 sync_state 由 Detect 主动 Upsert（不经事件通道）；③副本动作失败降级 manual、不丢内容；④抽样指纹带 `s1:` 前缀（抽样算法升级可辨、旧指纹不误判）；⑤目录删除不主动删空父目录（留给对账/用户操作）；⑥notify 最小事件面（仅策略要求的聚合通知，不逐条推送）。摘要为登记口径，细节以 `internal/sync/conflict.go`/`delete.go` 与 T-15 验收记录为准 | `internal/sync/conflict.go`、`internal/sync/delete.go`、`internal/store/sqlite/conflicts.go`、`migrations/0003_conflicts_rebuild.sql` | T-15 冲突与删除策略 | 三条重点 → SDD（落点见内容列）；其余 6 条属实现自由度，登记备查，openapi 不受影响 | 已批准（T-15 验收追认，主理人汇总） |
