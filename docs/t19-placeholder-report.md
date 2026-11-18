# T-19 占位双实现 + 运行时自适应 实现报告

- 任务：SDD §4.1 L525-592 运行时自适应五项 + §15 T-19 重定义（L4814）
- 前置：Spike-1 门禁 FAIL → 用户裁决运行时自适应（2026-11-18）
- 状态：**完成**；L1 判据本机实测全过；原生路径绑定经注入假实现断言调用序列（真机判据标注 UAT）
- 分支点：分 3 个 commit（flaky 修复 / 探测+L1 占位 / 原生绑定+切换面）

## 1. Commit 清单

| Commit | 内容 |
| --- | --- |
| `b6e000e` | fix(189): fetchTokens 归一化确定性（驼峰键优先，蛇形永不覆盖）+ 表驱动 100 次回归 |
| `518643d` | feat(m3): T-19a CfAPI 探测包提取（winfs/cfapi）+ L1 稀疏占位 + 对账占位钩子 |
| 本次 | feat(m3): T-19b 原生占位绑定接线 + 探测决策/持久化 + /settings 切换面 |

## 2. 架构落地（SDD §4.1 五项逐条）

**① 启动探测**：`internal/winfs/cfapi/probe_windows.go` 的 `Probe()`——
`%LOCALAPPDATA%\CloudSyncDrive\cfapi-probe` 临时目录试注册 → 立即反注册 → 删除目录。
绑定从 Spike-1 校正实现原样提取（72B CF_SYNC_REGISTRATION / ProviderId 按值 / 只读 r1），
`cmd/spike-cfapi` 重构为复用该包（诊断工具保留，`--mode diag` 回归通过：8 变体本环境恒
E_ACCESSDENIED，与 Spike-1 报告一致）。探测过程中修复一个提取引入的真实 bug：
`windows.GUIDFromString`（CLSIDFromString）要求花括号形态，裸 GUID 解析失败会让
诊断矩阵误报 E_INVALIDARG —— 已在 parseGUID 自动补括号。

**② 决策 + 持久化**：`internal/app/placeholder_probe.go` PlaceholderController——
auto 每次冷启动重探；force_l1 / winfsp_junction 跳过探测直接生效；force_cfapi 决策不受
探测影响但探测结果供诊断。结论写 `config.json → placeholder.probe={available,at,hresult,mode,reason}`。
旧 `placeholder.engine` 三值一次性迁移（cfapi→cfapi、hydrate_on_open→l1、winfsp_junction→winfsp_junction），
已合法 Mode 不被覆盖，非法值回退 auto。

**③ L1 占位展示**：`internal/winfs/l1/sparse_windows.go`——FSCTL_SET_SPARSE +
SetEndOfFile + **FSCTL_SET_ZERO_DATA 解分配**（实测仅稀疏伸长会残留一个 64KB 压缩单元
的分配，显式解分配后 ≥1 簇文件物理占用严格为 0）+ FILE_ATTRIBUTE_OFFLINE + 云端 mtime
回填。对账集成：`sync.PlaceholderCreator` 接口（`internal/sync/placeholder.go`）+
reconcile 仅云端收集 + 创建后落基线（占位=云端逐字节物化，用户覆盖后按本地修改上传，
不误入 Q11 冲突）。状态机新增 `PlaceholderFirstSync` 偏差：占位引擎启用时首同步仅云端
文件落 cloud_only（建占位）而非 pending_download（省整文件下载流量）。

**④ 原生占位绑定**：`cfapi.Provider` 接口（RegisterSyncRoot/UnregisterSyncRoot/
CreatePlaceholders/Available）+ `cfapi.Creator`（幂等注册 → 批量占位，单批 ≤100，
逐条 entry-level HRESULT 检查）。假实现 `NewFakeProvider` 断言调用序列与参数。

**⑤ 切换面**：`PATCH /settings` 键 `placeholder.mode`（auto/cfapi/l1/winfsp_junction，
即时生效、restartRequired 恒空）+ `placeholder.probe.reprobe=true`（手动重探按钮）；
`GET /settings` 返回 mode/effective/probe 三项。降级提示：`placeholder_downgrade`
通知事件（托盘/黄条文案按 SDD ④）。同盘互斥由 Decider 单点决策保证（同一进程同一
时刻只返回一条路径）。openapi §12.2 无变化（/settings 端点契约既有，本次实现落地）。

## 3. L1 判据实测（本机 Windows 11 26200，`go test ./internal/winfs/l1/ ./internal/sync/`）

| 判据 | 实测 | 结果 |
| --- | --- | --- |
| 占位大小一致率（含 >4GB） | 0/1/4KB/1MB/1GB/4GB+512B/5GB 全部逻辑大小一致；对账抽样 5GB 文件创建成功 | PASS |
| 物理占用 0 | ≥1 簇（4KB+）全部 AllocSize=0（稀疏解分配后）；<1 簇 MFT 常驻 8~104B（文件系统固有语义） | PASS |
| 离线属性 | 全部带 FILE_ATTRIBUTE_OFFLINE；**RECALL_ON_DATA_ACCESS (0x400000) 系统专用位不可由应用设置（文档明令），如实标注偏差** | PASS（含 1 项偏差） |
| 占位重扫不回传 | OFFLINE 文件重扫 → cloud_only + uncached，0 下载任务；真实内容替换 → pending_upload | PASS |
| 降级提示事件 | auto+E_ACCESSDENIED → placeholder_downgrade 事件发出 | PASS |
| force_l1 跳过探测 | Resolve/Reprobe 均不调用探测 | PASS |
| 迁移旧三值 | hydrate_on_open→l1 / cfapi→cfapi / winfsp_junction→winfsp_junction / 幂等 / 回存稳定 | PASS |
| 原生调用序列 | 假 Provider 断言 RegisterSyncRoot(root)→CreatePlaceholders(root,[rel,size,mtime])；幂等不重注册；失败透传 | PASS（注入） |

## 4. 偏差与遗留（4 条）

1. **RECALL_ON_DATA_ACCESS 属性不可设置**：SDD/任务书写 `FILE_ATTRIBUTE_OFFLINE|FILE_ATTRIBUTE_RECALL_ON_DATA_ACCESS`，但后者是系统占位符专用位（微软文档明令应用不得设置，SetFileAttributes 会拒绝/被剥除）。L1 实落 OFFLINE（Explorer 灰 X 语义位），RECALL 位无法达成——建议架构师修正 SDD 措辞。
2. **首同步语义变更**：占位引擎启用时首同步仅云端文件从 pending_download（M2 整文件下载）改为 cloud_only（建占位）。这是 SDD §4.1 切换点表的正确语义，但改变了 M2 行为，请架构师在 SDD §9.2 补记（StateInput.PlaceholderFirstSync 字段已注明）。
3. **<1 簇文件物理占用非 0**：0~4095B 内容 MFT 常驻（8~104B），文件系统固有语义无法归零，FR-42 抽样含 >4GB 大文件场景不受影响。
4. **原生路径真机判据未跑**（本环境探测恒 E_ACCESSDENIED）：CfRegisterSyncRoot/CfCreatePlaceholders 真机调用、Explorer 仅在线图标、8.2 万条 ≤120s 等原生判据标注 UAT，待探测成功的机器验证；绑定层正确性已由 72B 布局断言 + Spike-1 回归（diag 8 变体）+ 假实现序列断言三层保障。

## 5. 验证

```
go build ./...                                   # OK
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build ./...  # OK
go vet ./...                                     # OK
gofmt -l internal/ cmd/                          # 空
go test -p 1 ./... -count=1                      # 27 包全绿（新增 winfs/cfapi、winfs/l1 两组）
cmd/spike-cfapi --mode diag                      # 8 变体恒 E_ACCESSDENIED（与 Spike-1 报告一致）
```
