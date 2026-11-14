# -*- coding: utf-8 -*-
"""SDD §15：补 M1.5（T-35~T-41）+ V1.x（T-42~T-45）+ 任务统计 + 依赖图 + 人日分解（P0-01 / P1-06 / P1-15）"""
p = 'docs/开发规格文档.md'
s = open(p, encoding='utf-8').read()


def rep(o, n, c=1):
    global s
    assert s.count(o) == c, (s.count(o), o[:70])
    s = s.replace(o, n)


# ---------- 1. M1.5 插在 M1 DoD 之后 ----------
anchor_m1 = '**M1 交付判定（DoD）**：在干净 Windows 上装 WinFsp → 启动 exe → 浏览器加 1 个 WebDAV 账号 → 浏览 → 上传 500MB 文件 → 下载回来 → 哈希一致。**这就是 SRS §10.3 M1「内核联通」的最小可用闭环。**'
rep(anchor_m1, anchor_m1 + '''

### M1.5 驱动扩展（3 周，6 个任务）【评审 P0-01 整改 2026-11-14】

> **为什么单开一个里程碑而不是塞进 M1/M2**：天翼云盘（FR-1A~FR-1K）与驱动抽象 v2 是**增量需求**，它改的是 `Driver` 接口与 `accounts` 表结构（迁移 v2），
> 与 M1 的「最小闭环」目标正交。放进 M1 会把"跑通"这条验收线拖长；放进 M2 又会与同步引擎的排期抢同一批人。单列 **M1.5** 可以在 M1 收尾时并行启动，
> 且它的退出条件是**独立可判的**（4 驱动交叉 + `Capability` 全量单测 + 许可证 CI 绿）。
> **任务编号沿用《增量设计-驱动扩展》§12.2/§12.3 的 T-35~T-44**，不重排基线 T-01~T-34（避免两份文档编号打架）；
> T-38 已作废（原 OneDrive，D3 降级为 P1 的 T-43），编号**保留占位不复用**。

| ID | 名称 | 涉及文件 | 依赖 | 优先级 | 人日 | 验收点（摘要，完整判据见增量设计 §12.2） |
| --- | --- | --- | --- | --- | --- | --- |
| **T-35** | 驱动抽象 v2 + 存储迁移 v2 + `SnapshotDelta` | `internal/model/{capability,path,account,transfer}.go` `driver/{driver,registry,safecall}.go` `sync/delta/{deltasource,snapshot}.go` `migrations/0002_driver_matrix.sql` `store/sqlite/{spaces,authprobes,driversources}.go` | T-03,T-04 | P0 | 11 | ①`Capability` 五组新语义单测全覆盖；②两段式 `Validate()`（结构 <0.5ms/驱动）；③迁移 1→2 在 0 行/200 万行两库成功；④`SnapshotDelta` 与 `provider` 型 delta 语义等价（§6.6.1 差分对比留作 T-43 交叉验证） |
| **T-36** | alist 移植 + `alistadapter` + 许可证/合规 CI 门禁 | `third_party/alist/**`（最小闭包+`go.mod`+`LICENSE`+`NOTICE`+`PROVENANCE.yaml`）`driver/alistadapter/{adapter,obj,link,streamer,storage,conf,capability,errmap,loghook}.go` `scripts/{sync-alist,gen-notices,check-license-compat}.ps1` `LICENSE` `NOTICE` | T-35 | P0 | 14 | ①`go list -m all` 依赖闭包 ≤18；②`alistadapter` 通过 mock 契约测试；③**元数据桩注册**（§5.2）首屏 ≈8ms/≤80KB；④许可证 CI 对 62 个驱动全绿，`AGPL-3.0-or-later` 回填完整（P1-07）；⑤准入检查器最小子集**并入本任务**（P2-13：不单列任务） |
| **T-37** | 天翼云盘驱动（双协议 + 双空间 + 降级状态机） | `driver/alist189dual/{register,selector,space,capability,auth,errmap,probe}.go` `docs/admission/189.md` `docs/api-snapshots/189/*` | T-36,T-39 | P0 | 10 | ①扫码接入 ≤90s（UAT-21）；②双空间并列互不干扰（UAT-22）；③`189pc` 失败 1min 内降级 `189`（UAT-23）；④降级不改变账号 ID 与同步盘绑定；⑤家庭云 10 类写操作本地拦截（云端请求数 = 0）；⑥15 分钟探测预算达标（FR-1I） |
| ~~T-38~~ | ~~OneDrive 驱动~~ | — | — | — | 0 | **【作废】D3 将 OneDrive 移出 MVP → 见 T-43（V1.1）**；编号不复用 |
| **T-39** | 凭证模型 v2 + 主动探测 + 错误码扩展 | `model/{account,errors}.go` `authprobe/{loop,policy,classify}.go` `driver/httpclient/tokensource.go` `api/handlers_account.go` `notify/*` `web/src/locales/zh-CN.json` | T-35 | P0 | 7 | ①三种 `CredentialKind` 各走通 1 个；②探测与刷新共用 singleflight（20 并发只 1 请求）；③探测失败 7 分类各命中；④网络抖动不误判；⑤1h 3 次验证码 → 暂停；⑥**账号 8 态与 §7.2 `errmap.go` 映射层一致**（P2-04） |
| **T-40** | 驱动目录 UI + 能力矩阵对比 + 多空间账号页 + 关于页源码入口 | `web/src/pages/{DriverCatalog,About}.tsx` `components/{DriverSearch,DriverCard,CapabilityCompare,SpaceTree,ProtocolBadge,ThrottleBadge,SourceOfferLink}.tsx` `pages/{Accounts,Files}.tsx` `store/queries.ts` `api/types.ts` | T-09,T-35 | P0 | 10 | ①40+ 驱动「有明确目标」P95 ≤3 次点击；②首屏 ≤50 条虚拟滚动；③风险=高 100% 带「受限接入」角标；④**`ThrottleBadge` 严格按 §增量设计 6.2.1 三态**（`MembershipProbeable=false` 恒「未知」、零推断词，UAT-24 新判据）；⑤双空间并列根 + 家庭云只读态（UAT-22）；⑥「关于」页三处源码入口可达且与 `GET /compliance/source` 一致 |
| **T-41** | M1.5 集成与回归（4 驱动交叉 + UAT-21~30 + 体积/启动/崩溃基线） | 全部 `*_test.go` + `scripts/bench-{install-size,startup,crash}.ps1` + `driver/mock` 多空间场景 + 测试凭证库 | T-36,T-37,T-39,T-40 | P0 | 6 | ①4 驱动两两组合同时挂载互不干扰（UAT-25）；②注入天翼协议变更 → 其余 3 驱动可用性 100%（UAT-27）；③注入 panic → `DRIVER_PANIC` 隔离 + 连续 3 次熔断且不扩散；④UAT-21~30 全通过（UAT-24/26 按修订后判据）；⑤安装体积/启动/崩溃基线达标 |

**M1.5 交付判定（DoD）**：4 个 P0 驱动可在同一实例内共存 → 天翼双空间各自浏览/下载 → 强制 `189pc` 失败后自动降级且用户只看到一次提示 →
驱动目录页可见 40+ 驱动并按分级分区 → `make license-check` 与 `make api-check` 双绿。''')

# ---------- 2. V1.x 任务（插在 M5 表后、任务统计前）----------
anchor_stat = '**任务统计**：M1 = 10 个，M2 = 7 个，M3 = 6 个，M4 = 5 个，M5 = 6 个，**共 34 个任务**。'
rep(anchor_stat, '''### V1.x 交付（P1/P2，不阻塞 MVP）

| ID | 名称 | 涉及文件 | 依赖 | 优先级 | 人日 | 验收点（摘要） |
| --- | --- | --- | --- | --- | --- | --- |
| **T-42** | 社区驱动框架与准入检查器 | `cmd/csdcli/admission.go` `internal/pluginhost/*` `api/handlers_drivers.go` `docs/admission/README.md` | T-36 | P1 | 5 | ①`csdcli admission verify` 输出 8 项逐项结论，不合规样例全拦；②缺 `license` 的 manifest 不进任何分区；③准入不通过强制 `TierExperimental`；④安装/卸载/启停可回滚 |
| **T-43** | OneDrive 驱动（Graph API + 真 delta） | `driver/onedrive/{register,driver,auth,graph,delta,capability}.go` `docs/cleanroom/onedrive.md` | T-35 | P1 | 7 | ①OAuth + DPAPI 落库；②首次全量 → 改 1 文件 → 二次增量只返回 1 条；③`DeltaBudget` 截断生效；④**与 `SnapshotDelta` 差分对比语义一致**（FR-34 豁免的唯一解除条件） |
| **T-44** | alist 驱动批量导入（方案 A 红利） | `third_party/alist/drivers/*` `docs/driver-provenance.yaml` `docs/admission/*` `cmd/gen-imports` | T-36 | P2 | 3（覆盖 10 个驱动） | ①10 驱动经 adapter 接入（平均 0.3 人日/驱动）；②每个 5 条 CRUD smoke；③准入不通过者**不进** `full+exp`；④体积增量 ≤ S3 预算 |
| **T-45** | **卸载器（FR-55）【评审 P1-15 整改 2026-11-14】** | `installer/{uninstall.ps1,uninstall_gui.ps1}` `scripts/package.ps1`（Inno Setup 卸载段）`internal/app/uninstall_guard_windows.go` `docs/运营手册-卸载与残留清理.md` | T-27 | **P0** | 2 | ①卸载后盘符**立即**可被其他程序占用（100%，10 次压测）；②`%LOCALAPPDATA%` 缓存/索引/日志默认清理，用户数据（同步盘本地目录）**永不删除**；③可选「保留配置」勾选项；④卸载前若检测到运行中进程 → 提示先退出而非强杀（避免丢 5s 检查点）；⑤卸载后注册表无残留键（`HKCU\\Software\\CloudSyncDrive` 清空）；⑥WinFsp **不**随卸载移除（用户可能还有其他软件在用），改为提示一行 |

**任务统计**：M1 = 10 个，M1.5 = **6 个**（T-35/T-36/T-37/T-39/T-40/T-41；T-38 作废不复用），M2 = 7 个，M3 = 6 个，M4 = 5 个，M5 = 6 个，V1.x = **4 个**（T-42~T-45），**共 44 个任务**（基线 34 + 增量 6 + V1.x 4）。

> **T-45 的定位（避免与 74.5 口径打架）**：T-45 属于 **V1.0 基线范围补漏**（FR-55 是基线 P0 需求，原任务清单漏列），
> **不计入增量 74.5 人日**。74.5 是「相对 v1.0 基线的 MVP 增量」，基线本身的投入以周为单位衡量（13.5 周），
> 两者不同口径、不可相加——与《增量设计-驱动扩展》§12 的「口径分界」一致。''')

# ---------- 3. 依赖图补节点 ----------
rep('''    T04 --> T34[T-34 微云S3]
```''',
    '''    T04 --> T34[T-34 微云S3]
    %% ===== M1.5 驱动扩展（评审 P0-01 增量，可与 M1 并行启动）=====
    T03 --> T35[T-35 驱动v2+迁移]
    T04 --> T35
    T35 --> T36[T-36 alist移植+合规]
    T35 --> T39[T-39 凭证v2+探测]
    T36 --> T37[T-37 天翼双协议]
    T39 --> T37
    T09 --> T40[T-40 驱动目录UI]
    T35 --> T40
    T36 --> T41[T-41 M1.5集成]
    T37 --> T41
    T39 --> T41
    T40 --> T41
    %% ===== V1.x（不阻塞 MVP）=====
    T36 --> T42[T-42 社区框架]
    T35 --> T43[T-43 OneDrive]
    T36 --> T44[T-44 批量导入]
    T27 --> T45[T-45 卸载器]
```''')

# ---------- 4. §15.2 人日分解（P1-06）----------
rep('''## 16. 关键风险与未决事项''',
    '''### 15.2 人日分解（任务 ↔ 人日 ↔ 口径，【评审 P1-06 整改 2026-11-14】）

> **先划口径，再谈数字**（与《增量设计-驱动扩展》§12「口径分界」完全一致，禁止相加）：
> - **产品口径 37–53 人日**：面向业务/客户，只含「产品功能实现」，不含平台改造与返工。
> - **工程口径 74.5 人日（中性，唯一对外报数）**：面向交付排期，含增量全部一次性投入。
> - 两者**不得相加**（会得到 111–127 的假数字）；`74.5 + UAT 人工执行` 同样**禁止**（见下）。

**A. 增量任务 ↔ 人日（可逐行核对的唯一来源：增量设计 §12.2/§12.3 的「人日」列）**

| 任务 | 内容 | 人日 | 计入 74.5 |
| --- | --- | --- | --- |
| T-35 | 驱动抽象 v2 + 迁移 v2 + `SnapshotDelta` | 11 | ✅ |
| T-36 | alist 移植 + `alistadapter` + 合规 CI 门禁（含准入最小子集） | 14 | ✅ |
| T-37 | 天翼云盘（双协议 + 双空间 + 降级） | 10 | ✅ |
| T-39 | 凭证模型 v2 + 主动探测 + 错误码 | 7 | ✅ |
| T-40 | 驱动目录 UI + 能力矩阵 + 多空间账号页 | 10 | ✅ |
| T-41 | M1.5 集成与回归 | 6 | ✅ |
| （不单列任务） | **既有任务范围返工**：T-02/T-03/T-04/T-09/T-10/T-16/T-18/T-23 因接口 v2、8 态、双空间而增加的改动 | 16.5 | ✅ |
| **小计** | | **74.5** | — |

**B. 不进 74.5 的工时（单列，不得相加）**

| 项 | 人日 | 为什么单列 |
| --- | --- | --- |
| UAT-21~30 **人工执行** + 测试凭证准备 + 缺陷复测 + 环境构造 | **4–8**（中性 6） | 随客户环境/账号等级浮动；并入会让「方案 A 净省 13.5」失去可比性。构成见增量 PRD **§12.7**（12 类前置 ≈6.25 人日一次性） |
| V1.x：T-42 / T-43 / T-44 | 5 / 7 / 3 | P1/P2，不阻塞 MVP 验收 |
| T-45 卸载器 | 2 | **V1.0 基线补漏**（FR-55 本就是基线 P0），不属于增量 |

**C. 自检算式**：`11 + 14 + 10 + 7 + 10 + 6 + 16.5 = 74.5` ✅；
与增量设计 §12.5 的「PRD 已覆盖 33（天翼 10 + 能力矩阵/UI 13 + 合规 4 + 回归 6）+ 未覆盖 41.5（接口 v2 11 + alist 14 + 返工 16.5）= 74.5」**逐项吻合**。
两处若出现不一致，以增量设计 §12.5 为准并回改本节（同一数字只允许有一个公式）。

## 16. 关键风险与未决事项''')

open(p, 'w', encoding='utf-8', newline='\n').write(s)
print('ok')
