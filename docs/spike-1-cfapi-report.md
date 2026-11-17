# Spike-1 门禁结论报告：CfAPI 在本环境判定为「不可行 → ADR-01 降级 L1」

- 任务：SDD §16 R1（L4933）/ §16.2 硬门禁（L4942-4955）/ ADR-01（§4.1 L501-554）
- 程序：`cmd/spike-cfapi/`（纯 syscall / CldApi.dll，CGO_ENABLED=0，约 640 行）
- 主机：Windows build 26200.9711（Win11），NTFS，CldFlt 驱动 Running/Auto
- 判定日期：2026-11-17
- **结论：SPIKE FAIL —— CfRegisterSyncRoot 被 CldFlt 驱动以 E_ACCESSDENIED 拒绝，无法进入水合链路 → 触发 ADR-01 降级 L1。**

## 1. 判据结果（SDD §16 R1）

| 判据 | 结果 | 说明 |
| --- | --- | --- |
| ① 双击后 500ms 内收到 FETCH_DATA | 不可达 | 卡在注册阶段，无法连接同步根 |
| ② notepad 打开内容正确 | 不可达 | 同上 |
| ③ 连续 100 次双击无卡死 | 不可达 | 同上 |
| ④ 卸载重装后注册可复用 | 不可达 | 同上 |
| 阻断原因 | `CfRegisterSyncRoot` 返回 `HRESULT=0x80070005 (E_ACCESSDENIED / ERROR_CLOUD_FILE_ACCESS_DENIED)` | 4 条判据的前置条件「注册同步根」即失败 |

## 2. 诊断过程（排除「代码 bug」而非环境门禁）

按顺序逐项排除，确认不是实现错误：

1. **GetLastError 误判**：初版用 `Proc.Call` 第三返回值判成败，读到被忽略的 `CfUnregisterSyncRoot` 污染的过期值（伪报 `NOT_UNDER_SYNC_ROOT`）。改为只读 r1 的 HRESULT。
2. **枚举值错误**：`CF_HYDRATION_POLICY_PRIMARY` 真值 `PARTIAL=0/PROGRESSIVE=1/FULL=2/ALWAYS_FULL=3`，初始写成 `FULL=0`（实为不支持的 PARTIAL）。已修正。
3. **结构体布局错误（关键 bug）**：`CF_SYNC_REGISTRATION` 真布局为
   `StructSize/ProviderName/ProviderVersion/SyncRootIdentity(+Len)/FileIdentity(+Len)/ProviderId(GUID 按值,末尾)`，
   共 72 字节；初版把 ProviderId 当指针放第 4 位。修正后 **HRESULT 从 `0x80070057 (E_INVALIDARG)` 变为 `0x80070005 (E_ACCESSDENIED)`** —— 证明参数已被 API 正确解析，进入权限校验阶段。
4. **路径/卷**：NTFS，`GetVolumePathName` 正常；%TEMP% 与项目内 D: 目录均试，一致失败。
5. **目录 ACL**：`CreateFile(WRITE_DATA|WRITE_DAC)` 返回 OK（handle 有效），显式 icacls 授 FULL 后仍失败。
6. **权限/会话**：管理员 Token、High IL、Session 1（与 explorer 同）；关闭工具沙箱后仍失败；PowerShell 原生启动同样失败；组策略 CloudContent/CloudFiles 无拦截项；非域（WORKGROUP）。
7. **参数矩阵**：13 组变体（28B/32B policies、有/无 identity、fixed/zero GUID、4 种 hydration policy、所有 register flags 含 `CF_REGISTER_FLAG_UPDATE`、微软官方示例形态）**全部返回同一个 E_ACCESSDENIED**。
8. **全新路径**：从未注册过的全新目录，`CfUnregisterSyncRoot` 也返回 E_ACCESSDENIED（正常应为 `STATUS_CLOUD_FILE_NOT_UNDER_SYNC_ROOT`）—— 说明 CldFlt 驱动**在进程级拒绝同步根 IPC**，与具体路径无关。

## 3. 判定

R1 判据前置条件（注册同步根）在本环境不可达成，且失败模式为驱动级 E_ACCESSDENIED（属 ADR-01 L1 所列「CfAPI 部分/整体不可用」情形）。按硬门禁规则「2 人日内跑不通 → 立即触发 ADR-01 降级 L1，不占 M3 时间盒」，判定：

**降级 L1**：保留占位展示（大小/属性/仅在线图标），把「打开即回源」改为「打开前拦截」；FR-42「大小一致率 100%」仍成立，FR-43「首字节 ≤2s / 边下边读」不成立，需产品按 §18-Q2 确认验收口径调整为「≤2s 弹下载提示，≤5s 可读」（SDD §16.3 U3）。最差兜底 L2（WinFsp junction）。

## 4. 遗留价值

- `cmd/spike-cfapi/` 的 syscall 绑定（结构体布局/HRESULT 处理/枚举值）已按微软官方 cldapi.h 校正，是可复用的正确基线；若后续在允许的部署环境（真机 + 正式安装器 + 完整 token）复核通过，可直接支撑 T-19。
- 本环境结论仅代表当前沙箱/驱动策略；正式用户机（非受管、完整 Cloud Files onboarding）仍有可能通过，建议按 SDD §16.3 U3 把 FR-43 验收降级与产品确认列入 M3 计划。

## 5. 验证命令

```
/tmp/spike-cfapi.exe --mode verify    # → SPIKE-FAIL, E_ACCESSDENIED
/tmp/spike-cfapi.exe --mode diag      # 参数矩阵（13 变体）全部 E_ACCESSDENIED
go build ./...                         # OK
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build ./...  # OK
go vet ./...                           # OK
```
