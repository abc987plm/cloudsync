# -*- coding: utf-8 -*-
"""增量设计：P2-07 命名 / P2-09 失效行标注 / P2-10 R-C1+R-C3 两档 / P2-11 第四类改动 + R16 重估"""
p = 'docs/增量设计-驱动扩展.md'
s = open(p, encoding='utf-8').read()


def rep(o, n, c=1):
    global s
    assert s.count(o) == c, (s.count(o), o[:60])
    s = s.replace(o, n)


# ---------- P2-09：§1.2 失效行标注 ----------
rep('''### 1.2 本次修改的既有章节

| V1.0 章节 | 变更类型 | 变更摘要 | 本文对应 |''',
'''### 1.2 本次修改的既有章节

> **【评审 P2-09 整改 2026-11-14】本表是「v1.1 相对 V1.0」的变更记录，其中 5 处已被 v1.2 推翻或失效，读时必须以 §1.2.1 为准**：
>
> | 本表行 | v1.1 写法 | v1.2 状态 |
> | --- | --- | --- |
> | `§2.1 分层架构` | 新增 L3.5「驱动宿主」层（sidecar 边界） | **【已撤销】** v1.2 单进程，无 sidecar（ADR-05 整章作废）。见 §1.2.1 裁决点 3 |
> | `§2.2 goroutine 全景` | 新增 `driverhost.supervisor` | **【已撤销】** 该 goroutine 不存在；`driver.probeScheduler` 与 `authprobe.loop` **保留** |
> | `§3.1 依赖清单` | 新增 `google.golang.org/grpc`、`google.golang.org/protobuf` | **【已撤销】** 依赖清单**不得**出现 grpc/protobuf（IPC 契约随 sidecar 一并作废）；CI 用 `go list -m all` 反向断言 |
> | `§5.2 驱动注册机制` | 三级注册（Core/Optional/Experimental） | **保留**，但装载方式改为 **build tag 构建变体**（`std`/`full`/`full+exp`），不是 sidecar |
> | `§12.2 端点清单` | +7 path / +7 操作 | **【数字失效】** 以 §14.1 的 v1.2 契约变更为准（当前 1.3.0：75 path / 86 操作） |
>
> 之所以**不删原表**：它是「为什么 v1.2 要推翻 v1.1」的证据链（评审需要能追溯决策变化），删掉会让人误以为 v1.1 从未存在过 sidecar 方案。

| V1.0 章节 | 变更类型 | 变更摘要 | 本文对应 |''')

# ---------- P2-07：SnapshotDelta 命名 ----------
rep('''#### 6.6.1 替代方案：`SnapshotDelta`（等价增量）——D3 的直接后果【v1.2 新增】''',
'''#### 6.6.1 替代方案：`SnapshotDelta`（等价增量）——D3 的直接后果【v1.2 新增】

> **【评审 P2-07 整改 2026-11-14】命名与本质先说清楚，避免被当成"又造了一个增量实现"**：
> `SnapshotDelta` **不是**新的变更检测算法，它是**已有的「扫描式对账（scan-based reconciliation）」在 `DeltaSource` 接口下的实现名**。
> 也就是说：分支②（子树扫描 + 比对）本来就存在（SDD §9.3 首次对账、§9.4 增量对账的扫描分支），
> v1.2 做的事只是**给这条既有路径套上一个接口名**，让它能被 `reconcile` 以「增量」的方式调用，
> 从而让 4 个无 delta API 的驱动也能真实走到增量分支，而不是让分支①成为死代码。
> 因此：**`SnapshotDelta` 的行数增量是"接口化"的增量（≈300 行 `snapshot.go`），不是"重新实现一遍对账"**；
> 它与 `provider` 型 delta 共用同一个 `reconcile` 分支（见下文语义等价性表），**不存在两套增量逻辑**。''')

# ---------- P2-10：R-C1 替代机制 + R-C3 两档 ----------
rep('''| **R-C1** | 全部 `.go` 文件必须有 `SPDX-License-Identifier`；`third_party/` 下每个文件必须在 `PROVENANCE.yaml` 有条目；`third_party/` 下**不得**出现 `conf.Conf =` 的直接赋值（除 `alistadapter/conf.go`） | 构建失败 |''',
'''| **R-C1** | 全部 `.go` 文件必须有 `SPDX-License-Identifier`；`third_party/` 下每个文件必须在 `PROVENANCE.yaml` 有条目；`third_party/` 下**不得**出现 `conf.Conf =` 的直接赋值（除 `alistadapter/conf.go`）。**【评审 P2-10 整改 2026-11-14】P2-10 补充：允许三种「等价可审计」的替代形式**——①`PROVENANCE.yaml` 中标注 `spdxKeep: upstream` 的文件（上游头与 SPDX 冲突、或上游头本身已含 SPDX 但值不同），此时校验器**改为比对上游头原文与 pinned commit 内的原文一致**（`git show <sha>:<path>` 逐字节比对），比"强行加头"更可靠；②生成文件（`*_gen.go` / `*.gen.go`）必须同时含 `// Code generated ... DO NOT EDIT.` 与 SPDX 头，二者缺一即失败（**不给豁免**，因为生成器可以写入头）；③`third_party/` 下的非 Go 资源（`LICENSE`/`NOTICE`/测试夹具）不要求 SPDX 头，但必须在 `PROVENANCE.yaml` 有条目 | 构建失败 |''')
rep('''| **R-C3** | release job：`csd-<ver>-src.tar.gz` 必须存在、可解压、内含 `go.mod`、且**从归档重新构建的产物 sha256 与发布 exe 一致**（可复现构建） | **发布失败** |''',
'''| **R-C3** | release job：`csd-<ver>-src.tar.gz` 必须存在、可解压、内含 `go.mod`。**【评审 P2-10 整改 2026-11-14】明确两档，避免"字节一致"变成不可达的硬门禁**：<br>**① 硬门禁（必须）= 归档可构建**：从归档 `go build` 成功，产物能启动且 `cloudsync.exe --version` 输出与发布包**完全一致**（版本/commit/构建时间戳经 `-ldflags -X` 注入，故可比对）。这一条**任一失败即发布失败**。<br>**② 目标（Goal，非阻断）= 字节一致**：产物 sha256 与发布 exe 相同。受 Go 版本补丁号、构建路径、`-trimpath`、时间戳影响，实践中只在「同机同版本 Go + `-trimpath` + 固定 `SOURCE_DATE_EPOCH`」时可达；**不达标只记 `reproducibility-drift` 告警并在发布说明中声明**，不阻断发布 | ①失败 → **发布失败**；②不达标 → 告警留痕 |''')

# ---------- P2-11：第四类允许的改动 + R16 重估 ----------
rep('''| 冲突处理 | 我们**不修改** `third_party/` 里的上游逻辑（只做删文件与 module path 重写）。所有语义适配都写在 `internal/driver/alistadapter/` 里。这条是硬规矩——一旦允许改上游代码，同步就变成手工 merge，R16 会失控 |''',
'''| 冲突处理 | 我们**不修改** `third_party/` 里的上游逻辑。所有语义适配都写在 `internal/driver/alistadapter/` 里。这条是硬规矩——一旦允许改上游代码，同步就变成手工 merge，R16 会失控 |
| **允许的改动：四类白名单（【评审 P2-11 整改 2026-11-14】）** | ①**删文件**（按 `alist-prune-manifest.yaml` 裁剪）；②**改 module path**（`github.com/alist-org/alist` → `github.com/cloudsync/drive/third_party/alist`）；③**`conf` 冻结**（禁止全局单例写入，见 §3.9）；④**Family 导出包装（v1.2 新增，第四类）**——`189pc` 的家庭云能力只存在于 alist 的**未导出方法**（`FamilyList`/`FamilyTransfer` 等），Go 的包外调用无法直接触达。唯一合法做法是在 `third_party/alist/drivers/189pc/` 内新增一个**只做转发、不含业务逻辑**的导出包装函数（≤20 行，如 `ExportedFamilyList(ctx, ...)`），由 `alistadapter/space.go` 调用。<br>**四条硬约束**：ⓐ包装函数必须逐条记入 `PROVENANCE.yaml`（`kind: export_wrapper`）；ⓑ函数体只允许「解包参数 → 调私有方法 → 原样返回」，**禁止**任何条件分支/重试/字段改写的业务逻辑；ⓒ文件头必须写 `// SPDX-License-Identifier: AGPL-3.0-or-later` + `// 新增：为 Go 包外调用导出上游私有方法（无逻辑修改）`；ⓓ**上游若把该方法改为导出**，下次同步时**必须删除包装函数**（同步脚本检查 `PROVENANCE.yaml` 的 `export_wrapper` 条目，若上游已导出则报错要求人工清理），否则会出现两份同名逻辑 |''')
rep('''| ①单次同步 ≤1.5 人日；②adapter 层改动 ≤500 行；③无「必须改上游逻辑」的情况 |''',
'''| ①单次同步 **1.5–2.5 人日**（【评审 P2-11 整改 2026-11-14】重估：原 1.5 人日未计入「第四类改动 `Family 导出包装` 随上游私有签名漂移而重写」的成本；该项每次同步预留 **0.5–1.0 人日**，用于比对上季度 sha+50 的私有方法签名、修 `export_wrapper` 与补 `PROVENANCE.yaml` 条目）；②adapter 层改动 ≤500 行；③无「必须改上游逻辑」的情况（第四类包装不算，因其无业务逻辑） |''')

open(p, 'w', encoding='utf-8', newline='\n').write(s)
print('ok')
