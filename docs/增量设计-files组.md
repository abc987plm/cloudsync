# 增量设计：files 组 5 端点（M3）

> 范围：`GET /files/tree`、`POST /files/delete`、`POST /files/move`、`POST /files/copy`、`GET /files/search`
> 性质：**增量设计**（既有 7 条 files 路由行为零改动）
> 约束：不新增第三方依赖、不改 `go.mod`；扩展 `confirm.go` 必须保住 `/sync-roots/{id}/direction` 语义
> 验证基线：`go test ./...` 全绿；只用 mock 驱动即可覆盖全部验收点

---

## 1. 决策摘要表（5 端点 × 一句话）

| 端点 | 一句话决策 |
| --- | --- |
| `GET /files/tree` | **数据源走驱动 `List`（真实数据），不走索引**——索引的 `parent_id` 在对账 poll 路径写的是 NULL，以索引为树会漏条目；`cacheState` 只在路径落在同步盘内时用 `sync_state` 点查富化，`hasChildren` 取 `isDir`（乐观 true） |
| `POST /files/delete` | 影响面**从驱动递归聚合**（不是从索引求和），超 5000 条 / 5s 预算则 `bytes=0`（未知）并**强制确认**；触发条件是 `len(paths)>50 或 展开条目数>50 或 bytes>1GB`（路径集摘要进 token）；`permanent` 下发 `confirmWord="永久删除"` |
| `POST /files/move` | 请求级校验先做（`MOVE_INTO_SELF` / `CLOUD_NESTED` / 跨账号），再做**逐条顺序执行、单条失败不中断**；跨账号**本期拒绝（501，relay 引擎不存在，建任务只会立刻 failed）**；缺 `Idempotency-Key` 按既有裁决记警告不拒绝 |
| `POST /files/copy` | 语义对齐 move（同一套请求级校验 + 逐条执行）；`SupportsCopy=false` 时**不降级**、逐条 `failed{DRIVER_UNSUPPORTED}` 且 `degraded=false`（下载→上传降级留 M5），目录 + `recursive=false` 直接逐条拒绝 |
| `GET /files/search` | 默认仅索引、`LIMIT 5001` 探测截断、`maxResults` 回显 5000；前缀匹配用**范围比较**（`name_lower >= ? AND < ?`）而不是 `LIKE`（BINARY 排序规则下 `LIKE` 吃不到索引）；`deep=1` **不静默假支持**，走既有 `unsupportedTo501` 返回 501 |

---

## 2. 六点裁决（结论 / 理由 / 代价与遗留）

### R1 `tree` 的数据源

**结论**

1. **主数据源 = 驱动**：每个请求先 `Stat(parent)`（拿 `IsDir`、给出准确的 `CLOUD_NOT_FOUND`/非目录错误），再 `List(parent, Limit=1000)`；**不用 `nodes` 表做主树**。
   `path` 指向文件时 → `400 PARAM_CLOUD_NOT_DIR`（复用 `CodeParamCloudNotDir`，与 `handleDownload` 同口径），不返回空树（空树会被误读成"这个目录是空的"）。
2. **索引只用于 `cacheState`**：当 `path` 落在某个同步盘（`sync_roots.cloud_rel_path` 最长前缀匹配）内时，对每个子项调用 `SyncStates().Get(rootID, 子项相对盘根的路径)` 取 `cacheState`；查不到 / 不在盘内 → `"uncached"`。不引入任何新 store 方法。
   **tree 的 `cacheState` 是真实值**（盘内真查 `sync_state`、盘外恒 `uncached` 也是真值，因为盘外不进缓存）；**`/files/search` 的 `items` 没有这个字段**（§8 U8），两处**不共用**"缺字段 → uncached"的兜底逻辑：tree 的 uncached 是"确定没有缓存"，search 的缺字段是"未查"，UI 必须分别渲染。
3. **`hasChildren`**：
   - `isDir=false` → `false`；
   - `isDir=true` → **恒 `true`**（乐观）。
   - **不用 `child_count` 判定**：`child_count=-1` 表示"未完整枚举"，而目录列为空既可能是真空也可能是没对账；`false` 会让用户永远看不到可展开的目录（不可恢复的 UI 缺陷），`true` 只多一次展开请求（展开为空即折叠）。代价明确：空目录会多一次 `tree` 请求。
4. **`depth` = 展开轮数**（`path` 自身不计入 `nodes[]`）：
   - `depth=1` → 只列本层（1 次 `List(parent)`，不再展开，`rounds=0`）；
   - `depth=2` → 本层 + **再展开两轮**（合计至多三层，`rounds=2`）。

   不查多层 SQL，而是「1 次 `List(parent)` + 每轮对当前层的 **目录** 子项各 1 次 `List`」；并发上限 4，展开目录受 `treeDepth2MaxDirs=100` 的**累计**预算与 `treeDepth2MaxNodes=5000` 的节点硬上限约束，超限的目录保持 `hasChildren=true` 由前端按需展开（`depth=2` 是"尽力预取"，不是"保证三层全量"）。

   返回层数 = `1 + rounds(depth)`（`rounds(1)=0`、`rounds(2)=2`）——**不是** uniform 的 `depth+1`：`depth=1` 是懒加载路径，必须严格只返回一层（多返回会破坏"展开才请求"的成本模型，见下方"代价"）。因此 `path` 取账号根、`depth=2` 时 `a/{b/{c}}, a/f.txt` 返回 4 条（`a、b、f.txt、c`），与 §6 T02 验收点⑥ 一致；`depth=1` 对同一数据只返回 1 条（`a`）。
5. 单次最多返回 `treeMaxChildren=1000` 个条目（驱动 `PageMaxLimit`）；超出部分本期不返回（契约无 `cursor` 参数），服务端记 `files.tree.truncated` debug 日志。

**理由（为什么不用索引做主树）**

- 索引对"未对账账号"是**空的**——tree 是浏览入口，空树等于功能不可用。
- 更要命的是索引树**不完整**：对账 poll 路径建行时 `entryToNode(root, e, cloudRel, 0, now)` 传 `parentID=0` → `parent_id` 落 **NULL**（`internal/sync/reconcile.go:892-917`、`1600`、`1627`），只有全量扫描经 `UpdateChildCountByPath` 回填 `parent_id`。因此 `WHERE parent_id = X` 会漏掉 poll 新建的行——"少几条"比"空树"更难排查。
- SDD §7.3 写的 "只查一层 `parent_id = X`" 在这两个前提下不成立，本设计**显式偏离**并在 §8 登记；等 poll 路径也回填 `parent_id` 之后可再切 index-first（tree 的对外形状不变）。

**代价与遗留**

- 每个 tree 请求至少 1 次 `Stat` + 1 次 `List`（浏览器展开一棵树 = 每层各一次往返），对限流敏感的驱动（百度/阿里）比查库贵一个数量级；靠前端展开时才有请求、以及 `depth=2` 预取来摊薄。
- `hasChildren` 对空目录是"假 true"。
- `cacheState` 只覆盖同步盘内条目；盘外恒 `uncached`（这是准确的，不是缺省值）。
- 契约的 tree 节点**没有 `isDir`**，`depth=2` 的扁平列表无法区分"空目录"和"文件"——建议契约补 `isDir`（见 §8 U1，属兼容性新增字段）。

### R2 `delete` 的影响面聚合

**结论**

| 项 | 口径 |
| --- | --- |
| 数据源 | **驱动递归聚合**（`Stat` 定位 + 目录逐层 `List`），**不用索引求和** |
| 预算 | `deleteAggregateMaxEntries=5000` 条 / `deleteAggregateTimeout=5s`，二者任一超限 → `Incomplete=true` |
| `files` | **递归展开后的条目数**（目录自身计 1 + 子树内全部非 trashed 条目），按去重后的目标集计 |
| `bytes` | 展开后所有**文件**的 `size` 求和；`size_known=false` 的条目按 0 计并把 `Incomplete=true` |
| `sample` | 展开顺序的**前 5 条路径**（`batchSampleLimit=5`，与 `challengeSampleLimit` 同值），文件优先，含目录自身时目录在前 |
| 触发条件 | `len(paths) > 50` **或** `impact.files > 50` **或** `impact.bytes > 1GB` **或** `impact.Incomplete` |
| `bytes=0` 的含义 | 沿用契约「0 = 未知/未聚合」；`Incomplete=true` 时强制给 0 并强制确认 |
| 令牌绑定（`deleteTokenOf`） | 摘要 = `mode \| pathsDigest \| Files \| Bytes \| Incomplete \| ExpandedDigest`。`pathsDigest` = 提交路径集**排序后**拼接（顺序无关）；`ExpandedDigest` = 展开后完整条目集排序摘要；`Sample` **不进**摘要（只取 5 条且列举顺序敏感，进去会让正常重放无谓 409） |

**理由**

- **不能从索引求和**：索引可能压根没有该目录（未对账），此时 `SUM(size)=0` → 5GB 的删除**不触发确认**，这是安全漏洞而不是性能问题。安全门槛只能架在"真实数据"上。
- **阈值必须包含展开条目数**：契约文字是「`paths` 数量 > 50 或合计字节 > 1GB」。但"提交 1 个含 10000 个 1KB 文件的目录"在契约口径下不触发确认（`paths=1`、`bytes<1GB`），而用户会一次性丢 10000 个文件——这与 FR-24「危险操作二次确认」的意图直接冲突。本设计把「展开条目数 > 50」也作为触发条件，它是契约要求的**超集**（多确认、不少确认），不改变 FR-24 / T-15 验收点⑤「51 个文件批量删除必触发确认」的判定结果（`len(paths)=51` 或 `files=51` 两条路都会命中）。
- **`Incomplete` 也触发确认**：聚合不完整时我们无法证明它"安全"，按危险处理（安全默认）。
- `files` 取展开数而不是提交数，是因为确认框要回答的是「我会丢多少个文件」，不是「请求里有多少个字符串」；`BatchResult` 的粒度仍是提交的 `paths`（见 R5），两者职责不同：**影响面给用户看，`BatchResult` 给重试逻辑用**。

**代价与遗留**

- 聚合是 O(子树规模) 的驱动调用：删一个 2 万文件的目录要分页 `List` 20+ 次，5s 预算内可能拿不全 → `Incomplete=true`，用户看到"影响面未完全聚合"仍可继续（安全但信息少）。
- 首调（403）与重放（校验 token）**各聚合一次**，加上真正删除，最坏 3 次遍历。可接受（危险操作低频），已用 5s 预算封顶。
- 索引加速（`rel_path` 前缀 `SUM(size)`）作为 M5 优化项预留；`nodes.rel_path` 上没有可用索引（`idx_nodes_path` 是 `(account_id, rel_path_hash)`），现在做只会引入"索引过期导致漏报"的新风险。
- **`Incomplete=true` 时令牌只绑定了"预算内那部分"展开集**：预算外的子项发生变化不会让令牌失效，也就是说超预算目录的确认仍是**按规模**、不是**按内容**。彻底闭合只有一条路——"超预算即判 STALE，要求用户改用更小的路径集"，代价是超大目录**彻底无法批量删除**（用户只能拆成多次小批，每次都重新确认）。这是产品取舍，已裁决**不修**（§8 U12），与 `bytes=0` 的语义并列记在这里，别让后来人以为绑了 `ExpandedDigest` 就 100% 按内容确认了。
- 已封堵的脆弱点（回归基线）：`ExpandedDigest` 让"等量替换"（删 1 个 1 字节文件、再从别处复制进 1 个 1 字节文件，`Files`/`Bytes` 都不变）从"可复用旧令牌"变成 **409 `SYS_CONFIRM_STALE`**；QA 的 `TestQA_DeleteTokenBindsExpandedSet` 同时给了正向对照（重新取令牌、不变更直接重放 → 200），保证"同一集合摘要稳定、不会因列举顺序抖动误判"。
- **TOCTOU 未被消除，只是被收窄**（§8 U13，**已知边界，不做**）：从"确认通过"到"逐条 `Delete` 执行完"之间没有目录级锁。`ExpandedDigest` 把窗口从"整个确认期"缩到"重放时的聚合完成 → 最后一条删除"，但 5000 条批量可能跑几十秒，窗口仍在。**为什么不加锁**：进程内互斥只能挡住我们自己的写，挡不住云端其它客户端（手机 App / 另一台机器）——它给的是**假保证**；真锁需要云端侧的目录级乐观并发（多数驱动不支持），或逐条 `DeleteOptions.IfMatchEtag` 条件删除（驱动支持度参差，会把一次批量变成 N 次条件删除 + 逐条 mismatch 语义）。影响面限于"用户已确认的那个目录"，不是任意路径。

### R3 `delete` 的 `mode` 语义

**结论**

1. **`trash`**：`driver.Delete(p, DeleteOptions{Trash:true})`；先做能力闸门——`cap.SupportsTrash=false` 时**拒绝整批**，**绝不**把 `trash` 静默落到永久删除。
   **实现回写（2026-xx 落地核对）**：出口由本文档初版的 `400 PARAM_INVALID` 改为 **`501`**（`unsupportedTo501` + `DRIVER_UNSUPPORTED`，msg：「该驱动不支持回收站，请改用 mode=permanent 显式确认永久删除」），与跨账号 move/copy、配额/诊断的既有 501 口径一致。**这是更好的选择，本文档采纳实现**。契约侧已由第二十二轮回写补齐：`/files/delete` 现声明 **200/400/403/409/501/503**（U11 关闭，见 `docs/openapi.yaml` 该路径的 responses）。闸门位置不变：**在签发挑战之前**，一条都不删。
2. **`permanent`**：`DeleteOptions{Trash:false}`；挑战里下发 `confirmWord = "永久删除"`（**4 个汉字，无空格，前端原样展示并要求手输**），`reason` = 「将永久删除 N 个条目（M 字节），云端不可恢复」。
3. **`trash` 的分支说明**：本轮**不复用** `service.DeleteFile`（它内部固定 `Trash:true` 且是单路径、不返回逐条结果），而是在 `files_batch.go` 内新建 `DeleteBatch`，逐条调用驱动；`DeleteFile` 与 `DELETE /files` 的行为零改动。
4. **部分失败**：`BatchResult.failed[]` 的元素 = **用户提交的那个 path**（不是展开后的每个文件），`code = model.CodeOf(err)`、`msg` 取 `AppError.Msg`；失败不中断后续路径。
5. **主动去重/覆盖**：提交集合里若既有 `a` 又有 `a/b`，则 `a/b` 视为被 `a` 覆盖——不再单独调用驱动，但仍计入 `succeeded`（它确实被删了），避免"删了两遍、第二遍报 404"的噪音。
6. 不存在的路径 → 该条 `failed{CLOUD_NOT_FOUND}`，整体仍 200（契约无 404 响应）。

**理由**

- `trash` 落到永久删除是**不可恢复的静默降级**，比报错严重得多（FR-24 的整个前提是"用户知道后果"）。能力闸门放在最前面，且是在签发挑战**之前**（不接受"先确认再告诉你做不了"）。
- `confirmWord` 的校验边界：**本文档初版判断"服务端无法校验"已被实现推翻**——实现给 body 加了 `confirmWord` 字段并在服务端比对（`validateDeleteConfirmWord`：`permanent` 必填、trim 后必须字面等于「永久删除」；`trash` 忽略该字段不报错）。这比初版方案好，`FR-24` 的手输确认从"UI 协议"升级为"服务端强制"。代价是**契约必须立刻跟上**（body 增 `confirmWord`），否则就是"实现了契约未声明的参数"（§8 U2，已从"建议"升级为"阻塞回写项"）。
- `BatchResult` 以提交路径为粒度，是因为失败重试由 UI 按 `failed[].path` 重发；若按展开后的文件粒度，重试会重发 `a/b.txt` 这类子路径，语义上用户从未"提交过"它。

**代价与遗留**

- `confirmWord` 可被绕过（前端不发就是不输）；真正的强制手段只能靠契约加字段（§8 U2）。
- `trash` 在"驱动声明支持但实际不支持"时会得到驱动层错误，逐条进 `failed`（可接受）。

### R4 `search` 的 `deep=1` 与 `scope`

**结论**

`scope` 三档的 SQL（全部 `is_trashed = 0`，全部 `LIMIT 5001` 探测）：

| scope | 条件 | 索引可用性 |
| --- | --- | --- |
| `dir` | `account_id = ? AND rel_path >= ? AND rel_path < ?`（`?` = 目录的相对路径与其"加 `/` 后的上界"） | 走 `idx_nodes_list` 的 `account_id` 前缀 → 账号内行扫描（10 万行 ≈ 30–60ms） |
| `account` | `account_id = ? AND name_lower >= ? AND name_lower < ?` | 新增 `idx_nodes_search (name_lower)` 范围扫描 + 账号残差过滤 |
| `all` | `name_lower >= ? AND name_lower < ?`（**不带 `account_id`**） | 同上，纯索引范围扫描，命中 5000 即提前终止 |

1. **前缀匹配用范围比较，不用 `LIKE`**：`name_lower` 是默认 BINARY 排序规则，SQLite 的 `LIKE` 优化只在 `case_sensitive_like=ON` 或列声明 `COLLATE NOCASE` 时生效——现在的 schema 两者都不是，`LIKE 'kw%'` **吃不到索引**。改用 `>= lo AND < hi`（`lo = model.LowerASCII(q)`，`hi` = 把 `lo` 最后一个 rune +1；末位是 `0x10FFFF` 时退化为 `lo + "\U0010FFFF"`）可强制走范围扫描。这与 SDD §7.3 的 `LIKE 'kw%'` 写法不同，但**目标一致**（前缀匹配走索引），且不依赖 PRAGMA。
2. `scope=dir` **语义 = 该目录的整棵子树**（递归），用 `rel_path` 范围表达而**不用 `parent_id`**——理由同 R1（poll 写 NULL，`parent_id` 有洞）。`path` 本身不计入结果（用 `rel_path > 目录路径 + "/"` 的下界排除自身）。
3. `deep=1`（"走服务端搜索或递归扫描"）**本期不实现**，返回 **`501`**，做法是**复用既有** `unsupportedTo501(err, msg)`（`internal/api/handlers_account_ops.go:51`）把 `DRIVER_UNSUPPORTED` 重映射成 501，msg 为「deep=1 需要对驱动做递归扫描，M5 随 FTS5 一并提供；当前仅索引搜索」。**不静默按索引返回**——那会让前端在"深层文件搜不到"时以为是"没有这个文件"。
   **为什么不新造 `SYS_UNSUPPORTED` 码**：`model/errors_test.go` 的 `TestCodeTableComplete` 把 `SYS_` 族限定在 `{500, 409, 403}`，501 会被直接判红；而且既有约定就是"不支持的能力用 `DRIVER_UNSUPPORTED` 重映射 501"（配额/诊断两处已这么干），新造码会让同一类失败出现两种口径。
4. `q` 去除首尾空白后为空 → `400 PARAM_INVALID`（契约 `minLength: 1`）。
5. `truncated = 命中数 > 5000`（`LIMIT 5001` 探测），`maxResults` 恒等于 `searchMaxResults`（**同一个常量**，定义在 `internal/store/sqlite/search.go`），响应里回显，前端禁止硬编码。

**理由**

- `all` 跨账号：`nodes` 表按 `account_id` 分区，单条不带 `account_id` 的 SQL 天然跨账号，不需要 union；代价是范围扫描跨账号，命中 5000 即停。
- `deep=1` 明确 501 而不是假装支持：这是"不要静默假装"的正面要求。选 `501` 而不是 `400`，是让"参数形状合法但能力未实现"与"参数非法"在日志/监控上可区分。
- 阈值常量只在 `sqlite/search.go` 定义一次，`service` 与 `api` 都读它（`sqlite.SearchMaxResults()` 导出），保证 `LIMIT`、`truncated`、`maxResults` 三者永远同源（UAT-34）。

**代价与遗留**

- `scope=dir` 在校验账号内的行数扫描，200 万条目时 ~1s；M5 FTS5（trigram）落地后改为 `nodes_fts` + `rel_path` 前缀双条件。
- `all` 在关键词极常见时（如"报告"）会扫很多行才凑满 5000；可接受（有 `LIMIT` 兜底）。
- `LIKE` 只做前缀，中缀搜索明确留 M5（与 SDD §7.3 一致）。

### R5 `move` / `copy` 的批内语义

**结论**

1. **两阶段**：先做**请求级校验**（任一不合法 → 整批 400，任何副作用之前），再做**逐条执行**。
   - 请求级：`PARAM_MOVE_INTO_SELF`、`PARAM_CLOUD_NESTED`、跨账号（见 4）、`PARAM_INVALID`（`srcs` 空 / `dst` 非法 / `recursive=false` 且 `srcs` 含目录在 copy 中逐条判定，不占请求级）。
   - 逐条：`PARAM_CASE_COLLISION`、`CLOUD_CONFLICT`、`CLOUD_NOT_FOUND`、`PARAM_QUOTA_EXCEEDED` 等 → 进 `failed[]`，不中断后续。
2. **`PARAM_MOVE_INTO_SELF` 用段边界比较**：
   ```go
   // 双向都要拒绝：src 是 dst 的祖先、或 dst 是 src 的祖先（后者会造出环）。
   func isSelfOrDescendant(p, ancestor string) bool {
       return p == ancestor || strings.HasPrefix(p, ancestor+"/")
   }
   // 判 a/b 与 a/bc：必须比 ancestor+"/"，直接 HasPrefix(p, "a/b") 会把 a/bc 误判成子项
   ```
   请求级拒绝（只要有**任一** `src` 命中即整批 400），因为这是"请求本身非法"而不是"某条执行失败"。
3. **逐条顺序执行，不并发**：`rename` 策略的后缀选择依赖前一条的结果；并发会让 `a (1)` 撞车；驱动侧限流也吃不消。
4. **`conflictPolicy` 落地**（`ask` 是默认值）：

   | policy | 目标已存在时 |
   | --- | --- |
   | `ask` | 该条 `failed{CLOUD_CONFLICT, "目标已存在；批量端点无法交互，请指定 conflictPolicy"}`（**不是 400 整批**：批量 UI 拿到逐条失败后再弹冲突框、换 policy 重放） |
   | `skip` | 不调用驱动，计 `succeeded`（"已是期望状态"；`BatchResult` 无 `skipped` 字段，用 `succeeded` + info 日志表达） |
   | `overwrite` | 目标是**文件** → 先 `Delete(Trash:true)` 再 `Move`；目标是**已存在目录** → 该条 `failed{PARAM_INVALID, "不支持目录覆盖"}` |
   | `rename` | 探测 `name (1).ext`、`name (2).ext`…最多 `conflictRenameMaxAttempts=50` 次，仍冲突 → `failed{SYS_INTERNAL}` |

   `PARAM_CASE_COLLISION`：目标目录里已有仅大小写不同的同名项时该条 `failed{PARAM_CASE_COLLISION}`（Windows 落盘会撞，必须在云端就拒绝）。
   **两类探测必须分开做，别混成一次 List**（这是本节最容易被实现偷懒的地方）：
   - **存在性**（`ask`/`skip`/`overwrite` 用）→ `Stat(dst/name)` 精确单点查询，O(1)，不依赖列举；
   - **大小写碰撞**（`rename` 与全部策略都建议做）→ 只能拿到目标目录的**全部** `name_lower` 集合才能判（`Stat("A.txt")` 查不出云端同时存在 `a.txt`），因此必须**翻页到底**，不能只看首页。`mock.List` 单页上限是 `PageMaxLimit=1000`，目标目录 >1000 条时只看首页必然漏判——后果是 Windows 上静默覆盖/丢文件。
     预算 `conflictProbeMaxEntries = 5000`；同一请求内**按目标目录缓存一次**（把 O(N_src × N_dir) 降到 O(N_dir)）。超预算时**fail-closed**：该条 `failed{SYS_INTERNAL, "目标目录条目超过 5000，未能完成大小写碰撞校验"}`——宁可不做，也不放一个可能丢文件的移动过去（登记 §8 U10）。
     "按目标目录只列举一次"这条有 QA 的护栏用例盯着（3 个 `src` 同一 `dst` → 目标目录 `List` 调用计数增量必须为 1），它专门抓"每条 src 各翻一遍"这种朴素修法。

     **超预算的失败粒度 = 逐条 `failed`（整体仍 200），不是整批 5xx**（QA 已按此写断言，实现者不得改）：
     - `move`/`copy` 的 `dst` 是**单值**，所以整批所有 `src` 共用同一个目标目录；但"所有条都失败"和"整批拒绝"是两件不同的事：前者由 `failed[]` 表达、后者只能靠状态码。选前者是因为它会**自然落到客户端已有的那条分支**上（"看 `failed[]` 逐条重试"），不需要为它新增一条 5xx 分支。
     - 契约的 `/files/move` 只声明 400/403/409/503，没有 500；返回 500 会让通用错误 UI 显示"内部错误，请提交诊断包"——这是在报 bug，而事实是"目标目录太大，我们证明不了安全"，属环境事实而非缺陷，重试也不会变好。
     - 返回 400 更糟：参数完全合法，400 会让前端以为"我请求写错了"。
     - **顺序要求**：探测必须在**任何驱动写操作之前**完成（`dst` 单值 ⇒ 第一次 `Move` 之前就该知道 capped），否则会出现"前 3 条已移动、第 4 条才发现证明不了"的半执行状态——这是 fail-closed 的关键，不是细节。
     - 前端**禁止**用 `failed[].msg` 文本匹配来识别这一情形（中文文案会变）；要可编程区分就得走新增错误码流程（§8 新增码须过 `TestCodeTableComplete` 的族-状态约束），别在字符串上做约定。
5. **`PARAM_CLOUD_NESTED`**：按同步盘归属判定——`src` 属于同步盘 A（`rel_path` 前缀最长匹配 `sync_roots.cloud_rel_path`），而 `dst` 落在**另一个**同步盘 B 的路径内 → 请求级 400。理由：同一文件被两个同步盘管理就是 §9.9 禁止的嵌套语义，reter 到磁盘后会产生双写。复用 `SyncRoots().ListByAccount()` 做前缀匹配（**不复用** `ValidateDirectionForCloudPath`：那是"方向 × 空间只读"校验，管的是另一件事，借用会让人误以为嵌套校验藏在方向里）。
6. **跨账号**：`src` 与 `dst` 的账号不同（`accountByPath` 解析出的 `Account.ID` 不等）→ **本期请求级拒绝**：`501`（复用 `unsupportedTo501`，错误码仍是 `DRIVER_UNSUPPORTED`），msg「跨账号移动/复制需要 relay 中转引擎（transport/relay 未建），当前版本不支持」。
   理由：`model.TransferRelay` 只有枚举，`transport.Engine.execute` 的 `default` 分支会直接把它判成 `DRIVER_UNSUPPORTED`（`internal/transport/engine.go:496-509`）——**建任务等于建一条立刻 failed 的死任务**，而契约要求"只受理并返回任务 ID"，那就是**假成功**。宁可报明确的不支持，也不给一个永远不动的 `relayTaskIds`。因此本期 `relayTaskIds` 恒为 `[]`（字段保留，形状不变）。
   选 501 而不是 400：`DRIVER_UNSUPPORTED` 元数据表里就是 503，直接 `model.E` 出去会得到 503（"驱动挂了"），语义错；`400` 又会被理解成"参数写错了"。501 = "服务端不支持该请求"，与本项目配额/诊断两处的既有口径一致。
7. **`SupportsMove=false` 的降级由 service 做**：`Move` 返回 `DRIVER_UNSUPPORTED` 时改走 `Copy` + `Delete(Trash:true)`（驱动契约明确允许这条降级链，`internal/driver/driver.go:255-262`）。**`SupportsCopy=false` 的 copy 降级本期不做**：它需要"下载到暂存盘 → 建上传任务 → 等完成"，是异步编排，塞进同步 handler 会把危险操作变成不确定状态。结论：`cap.SupportsCopy=false` 时**逐条** `failed{DRIVER_UNSUPPORTED, "该驱动无原生复制，逐字节复制（下载→上传）将于 M5 提供"}`，响应 `degraded=false`。
   **`degraded` 的语义边界**：`degraded=true` 只在"**真的降级执行成功**"时出现（本期恒为 `false`，字段保留）。这样前端看到 `degraded=true` 就可以理解为"结果是字节级复制出来的"，不会误判。
8. **`recursive`（copy）**：`recursive=false` 且 `src` 是目录 → 该条 `failed{PARAM_INVALID, "recursive=false 不支持目录复制"}`；`recursive=true`（默认）交给驱动 `Copy`（mock 的 `relocate` 已实现子树复制）。
9. `PARAM_QUOTA_EXCEEDED`（copy）：只有**能拿到配额快照**（`accounts.quota_total > 0`）时才粗判——`quota_used + Σ(文件 src 的 size)` 超 `quota_total` → 请求级 400；目录 src 的体量不估（`Incomplete`），交给驱动报错。宁可漏判也不误判（误判会挡住合法的复制）。
10. **`SYS_BUSY`（409）本期不主动产生**：单进程 + UI 串行，同账号并发 move 只会得到驱动层 `CLOUD_CONFLICT` 并进 `failed[]`，语义更准。契约位保留（`SYS_BUSY` 只在驱动返回可判忙错误时透传），登记为 §8 U4。

**理由**

- 请求级 vs 逐条的分界线是"**有没有副作用**"：`MOVE_INTO_SELF` 这类错误在写之前就能确定，整批拒绝最安全（避免"删了 3 个才发现第 4 个非法"）；而"目标已存在"是执行期事实，只能逐条。
- `ask` 在批量端点里必须降级成"该条失败"：HTTP 一次性请求无法承载"逐条交互决策"，硬造一个同步阻塞的 `ask` 会让请求挂住。UI 拿到 `failed[]` 后再弹框重放，是正确的两阶段。

**代价与遗留**

- 跨账号 move/copy 在 relay 引擎建好之前完全不可用（功能缺口，非 bug）。
- 无原生 copy 的驱动上 copy 不可用（同上）。
- 逐条顺序执行：100 个 src 的批 = 100 次串行驱动调用，最坏数十秒；本期不加并发（正确性优先），M5 可加"按账号分组的受控并发"。

### R6 幂等实现

**结论**

1. **缺头不拒绝**（既有裁决）：`Idempotency-Key` 缺失时记 `SYS` 级警告日志 `files.idempotency.missing`（字段 `endpoint`、`idem_missing=true`），该请求**不做幂等保护**，正常执行。
2. **带头就真的幂等**，最小可行实现是**内存表**（`internal/api/idempotency.go`）：

   ```go
   const idempotencyTTL = 24 * time.Hour // 与 SDD §7.1 的 idempotency_keys.expires_at 同口径

   type idemResult struct { Status int; Data json.RawMessage }
   type idemEntry struct { PayloadHash string; Result idemResult; ExpiresAt int64 }
   type idempotencyTable struct { mu sync.Mutex; m map[string]idemEntry }
   ```
   - 表键 = `"<endpoint>\x00<key>"`（**必须带端点前缀**：同一个 key 被前端复用在不同端点上不该串味）。
   - `begin(ep, key, hash)`：不存在 → `(nil, nil)` 正常执行；存在 + 指纹相同 + 未过期 → 返回快照**原样回放**；存在 + 指纹不同 → `409 SYS_IDEMPOTENCY_CONFLICT`；过期 → 覆盖。
   - `commit(ep, key, hash, status, data)`：**只缓存 2xx**。
   - 回放用 `writeJSON(w, r, cached.Status, Envelope{Code:0, Message:"ok", TraceID: traceIDOf(r), Data: cached.Data})`（traceId 用**本次**的，其余原样）。
3. **指纹必须排除 `confirmToken`**：`hash = sha256(endpoint || 规范化请求体)`，规范化体里**去掉** `confirmToken`。
   否则「首调 403 → 带 token 重放」会被判成"同 key 不同 payload"→ 409，确认流永远走不通。
4. **只缓存 2xx**：非 2xx 不缓存（否则弱网下"首次失败重试"会拿回同一个失败，永远不会成功）。这与 SDD「重放返回首次结果」不冲突——那条规则针对的是**已成功**的请求。
5. **生命周期**：内存表 + 24h TTL + `begin/commit` 时懒清理（同 `challenges` 的做法，不起后台 goroutine）。进程重启作废——**可接受**：客户端的重试窗口是秒级，重启后重放最坏结果是"再执行一次"，对 delete 是幂等的（第二次逐条 `failed{CLOUD_NOT_FOUND}`），对 move/copy 是 `failed{CLOUD_NOT_FOUND}`，**不产生数据损坏**。

**理由**

- 内存表避免了新表 + 迁移 + 单写者事务，风险最小；而"重启即作废"在本项目里已有先例（`challenges` 也是纯内存，注释明说"危险操作本就该重新确认"）。
- 带端点前缀 + 指纹比对两条一起，才同时挡住"同 key 不同请求"（409）和"同 key 不同端点"（不串味）。
- 排除 `confirmToken` 是本设计最容易踩的坑：不排除的话，加幂等反而让确认流 100% 失败。

**代价与遗留**

- 内存表在多实例部署下失效（本项目是本地单进程客户端，不适用多实例）。
- 24h 的 map 无上限保护：客户端若每请求一个新 key，24h 内会累积。加一条保护：`len(m) > idemMaxEntries(4096)` 时先清过期项、仍超则拒绝缓存（仅记警告，不报错）。
- 失败响应的重放语义与 SDD 表格（"原样返回首次响应"）有差异，已登记 §8 U5。

---

## 3. 新增与修改文件清单

### 新增

| 相对路径 | 职责 |
| --- | --- |
| `internal/store/sqlite/search.go` | 搜索查询：`searchMaxResults=5000`、`SearchMaxResults()` 导出、前缀范围比较、`scope` 三档、`LIMIT 5001` 截断探测 |
| `internal/store/sqlite/search_test.go` | 存储层搜索单测：三档 scope、截断、trashed 过滤、中文/大小写、`idx_nodes_search` 生效（`EXPLAIN QUERY PLAN` 断言） |
| `internal/store/sqlite/migrations/0007_nodes_search_index.sql` | `CREATE INDEX idx_nodes_search ON nodes (name_lower)`（+ 文件头注释说明为什么不是 `(account_id, name_lower)`） |
| `internal/model/batch.go` | `BatchResult` / `BatchItemError` / `MoveResult` / `CopyResult` / `TreeNode` / `TreeResult` / `SearchItem` / `SearchResult` / `MoveConflictPolicy` 及其常量 |
| `internal/service/files_batch.go` | `DeleteImpact` 聚合（`EstimateDelete`）、`DeleteBatch`、`MoveBatch`、`CopyBatch`、批内常量 |
| `internal/service/files_paths.go` | 纯路径校验（无 IO）：`IsSelfOrDescendant`、`ClassifyTargets`（`MOVE_INTO_SELF`/跨账号/同步盘归属）、`NormalizeDeletePaths`（去重 + 祖先覆盖） |
| `internal/service/files_tree.go` | `TreeChildren`（驱动 `List` + `depth=2` 预取 + `cacheState` 富化）、`SearchFiles`（调 store 搜索 + 拼完整虚拟路径） |
| `internal/api/idempotency.go` | 内存幂等表：`begin`/`commit`、指纹计算（排除 `confirmToken`）、缺头警告日志 |
| `internal/api/handlers_files_tree.go` | `handleFilesTree`（`GET /files/tree`） |
| `internal/api/handlers_files_delete.go` | `handleBatchDelete`（`POST /files/delete`，403 签发 → 重放消费 → 执行） |
| `internal/api/handlers_files_move.go` | `handleMove` + `handleCopy`（两个 handler 同文件：共享解码、请求级校验、幂等包装） |
| `internal/api/handlers_files_search.go` | `handleSearchFiles`（`GET /files/search`，`deep=1` → 501） |
| `internal/api/files_group_test.go` | 端点级集成测试：51 条确认、1.2GB 确认、`a/b` vs `a/bc` 前缀陷阱、幂等重放/冲突、search 截断与 `deep=1`、tree `depth=2` |

### 修改

| 相对路径 | 改动 |
| --- | --- |
| `internal/store/store.go` | `NodeStore` 增 `Search(ctx, NodeSearchQuery) (*NodeSearchResult, error)`，并新增这两个参数/结果类型（**全仓只有一个实现** `nodeStore`，加方法不破坏任何 fake） |
| `internal/store/sqlite/migrate.go` | `supportedUserVersion` 6 → 7，注释补 v7 一行（`store_test.go` 断言自动跟随） |
| `internal/api/confirm.go` | `challengeEntry` 的 `RootID` 改为 `Scope`；新增 `issueScopedChallenge` / `consumeScopedChallenge`；`issueChallenge` / `consumeChallenge` 退化为 `Scope="root:"+rootID` 的薄包装（**方向切换语义与测试零变化**） |
| `internal/api/server.go` | 注册 5 条路由（紧跟现有 `/files/*` 之后）；`Server` 增 `idem *idempotencyTable` 字段（惰性初始化，不改 `New` 签名） |

> 明确**不改**：`internal/api/handlers_files.go`（现有 6 个 handler 与 `DELETE /files` 行为）、`internal/service/files.go`、`internal/driver/*`、`go.mod`。

---

## 4. 数据结构定义

```go
// ---------- internal/model/batch.go ----------

// BatchItemError 是 BatchResult.failed 的元素（openapi 内联对象）。
type BatchItemError struct {
	Path string `json:"path"`
	Code string `json:"code"`
	Msg  string `json:"msg"`
}

// BatchResult 是 delete/move/copy 共用的批量结果（openapi BatchResult）。
//
// 粒度约定：Succeeded/Failed 的元素是**用户提交的那个 path**，不是递归展开后的条目。
// 理由：失败重试由 UI 按 failed[].path 重发；若按展开后的文件粒度，
// 重试会重发用户从未提交过的子路径。
type BatchResult struct {
	Succeeded []string         `json:"succeeded"`
	Failed    []BatchItemError `json:"failed"`
}

// EmptyBatchResult 返回已初始化切片的空结果（保证 JSON 是 [] 而不是 null）。
func EmptyBatchResult() *BatchResult {
	return &BatchResult{Succeeded: []string{}, Failed: []BatchItemError{}}
}

// MoveResult 是 POST /files/move 的响应体（BatchResult + relayTaskIds）。
//
// RelayTaskIDs 本期恒为空：跨账号移动在 relay 引擎建好之前被拒绝（见设计 §R5.6），
// 字段保留是为了契约形状稳定，不是"未填充的待办"。
type MoveResult struct {
	BatchResult
	RelayTaskIDs []string `json:"relayTaskIds"`
}

// CopyResult 是 POST /files/copy 的响应体。
//
// Degraded 只在"无原生复制、服务端真的降级为下载→上传并成功"时为 true；
// 本期无降级实现，故恒为 false，且不支持时逐条 failed（不谎报）。
type CopyResult struct {
	BatchResult
	Degraded bool `json:"degraded"`
}

// MoveConflictPolicy 是 move/copy 的批内冲突策略（openapi conflictPolicy）。
//
// 与 model.ConflictPolicy（keep_both/local_win/cloud_win/manual，同步冲突裁决）
// 是**两件事**：前者管"这次移动遇到同名怎么办"，后者管"双端都改了留谁"。
// 因此单开类型，绝不复用，避免读者把两个语义混为一谈。
type MoveConflictPolicy string

// 批内冲突策略枚举。
const (
	MoveConflictSkip      MoveConflictPolicy = "skip"
	MoveConflictOverwrite MoveConflictPolicy = "overwrite"
	MoveConflictRename    MoveConflictPolicy = "rename"
	MoveConflictAsk       MoveConflictPolicy = "ask" // 默认：批量端点无法交互 → 该条失败
)

// IsValid 判断策略是否合法。
func (p MoveConflictPolicy) IsValid() bool {
	switch p {
	case MoveConflictSkip, MoveConflictOverwrite, MoveConflictRename, MoveConflictAsk:
		return true
	}
	return p == ""
}

// TreeNode 是 GET /files/tree 的节点。
type TreeNode struct {
	// Path 是完整虚拟路径（/drive/account/relpath），前端按 path 建树。
	Path string `json:"path"`
	Name string `json:"name"`
	// IsDir 是对 openapi tree 节点的**兼容性扩充**（契约当前未声明，
	// 但 depth=2 的扁平列表没有它就无法区分"空目录"与"文件"）。见 §8 U1。
	IsDir bool `json:"isDir"`
	// HasChildren 对目录恒为 true（乐观）：索引 child_count 在对账 poll 路径缺失，
	// 用 false 会让用户看不到可展开的目录（不可恢复），true 只多一次展开请求。
	HasChildren bool `json:"hasChildren"`
	// CacheState 仅当条目落在同步盘内时为真实值，否则 "uncached"。
	//
	// 注意与 SearchItem 的差异：tree **有**这个字段且值可信（盘内真查 sync_state，
	// 盘外 uncached 也是真值）；/files/search 的 items **没有**该字段（§8 U8）。
	// UI 不要把两处统一成"缺字段→uncached"，那会把"未查"显示成"确定没缓存"。
	CacheState string `json:"cacheState"`
}

// TreeResult 是 GET /files/tree 的响应体。
type TreeResult struct {
	Nodes []TreeNode `json:"nodes"`
}

// SearchItem 是搜索命中的一条（FileEntry 形状）。
//
// 内嵌 model.Node 复用 FileEntry 的字段与 json tag；外层 Path **覆盖**内嵌的
// RelPath（Node 的 `json:"path"`）——编码同名字段时最外层生效，因此这里输出
// 的是完整虚拟路径。这个"遮蔽"是刻意设计，改名或删字段都会破坏契约形状。
//
// 【实测字段集，与 openapi 的 `$ref: FileEntry` 不完全一致，见 §8 U8】
// 实际输出：nodeId/path/name/isDir/size/sizeKnown/mtimeCloud/createdAt/updatedAt/readonly
//          （localName/hashCloud/hashAlgo 视值有无出现）
// 相对 FileEntry 缺：mtimeLocal、syncState、transferState、progress、cacheState、
//          cachedBytes、pinExpireAt、versionSeq、errorCode、errorDetail
// 相对 FileEntry 多：createdAt、updatedAt、hashAlgo
// 这些缺字段是**刻意的**（搜索只投影 nodes 表，不 LEFT JOIN sync_state：5000 条
// 逐条点查会打爆预算）；UI 不得为搜索结果伪造 cacheState（缺省显示为"未知"）。
type SearchItem struct {
	Node
	Path string `json:"path"`
}

// SearchResult 是 GET /files/search 的响应体。
type SearchResult struct {
	Items      []SearchItem `json:"items"`
	Truncated  bool         `json:"truncated"`
	MaxResults int          `json:"maxResults"` // 恒等于 sqlite.SearchMaxResults()，禁止前端硬编码
}
```

```go
// ---------- internal/store/store.go（新增类型 + 接口方法）----------

// SearchScope 是搜索的账号范围。
type SearchScope string

// 搜索范围枚举（与 openapi /files/search 的 scope 对齐）。
const (
	SearchScopeDir     SearchScope = "dir"     // 某目录的整棵子树
	SearchScopeAccount SearchScope = "account" // 单账号
	SearchScopeAll     SearchScope = "all"     // 跨账号
)

// NodeSearchQuery 是 nodes 表搜索的参数。
type NodeSearchQuery struct {
	Scope     SearchScope
	AccountID string // Scope=All 时忽略
	// ParentRelPath 是 Scope=Dir 的子树根（账号内相对路径，不含自身）。
	ParentRelPath string
	// Keyword 必须已由调用方折叠为 name_lower 的形态（model.LowerASCII）。
	Keyword string
	// Limit 是"要返回的条数"，实现内部另加 1 做截断探测。
	Limit int
}

// NodeSearchResult 是搜索的返回。
type NodeSearchResult struct {
	Items     []model.Node
	Truncated bool
}
```

```go
// ---------- internal/service/files_batch.go ----------

// DeleteImpact 是 delete 的影响面（openapi ConfirmImpact 的数据来源）。
type DeleteImpact struct {
	// Files 是递归展开后的条目数（目录自身 + 子树内全部非 trashed 条目）。
	Files int64
	// Bytes 是展开后所有文件的 size 之和；Incomplete=true 时不可信（回给前端 0）。
	Bytes int64
	// Sample 是展开顺序的前 5 条路径（文件优先），供 UI 渲染"含 xxx"。
	Sample []string
	// Incomplete 表示聚合因预算（5000 条 / 5s）或驱动错误未完成。
	// 语义是"我们无法证明它安全"，因此**强制要求确认**，且 bytes 回 0（未知）。
	Incomplete bool
}

// 批量删除的常量（阈值与预算集中在一处，便于 UAT 断言）。
const (
	// DeleteConfirmFileThreshold 是"必须二次确认"的条目数阈值（契约 50）。
	DeleteConfirmFileThreshold = 50
	// DeleteConfirmBytesThreshold 是"必须二次确认"的字节阈值（契约 1GB）。
	DeleteConfirmBytesThreshold int64 = 1 << 30
	// deleteAggregateMaxEntries 是影响面聚合的条目上限（超出即 Incomplete）。
	deleteAggregateMaxEntries = 5000
	// deleteAggregateTimeout 是影响面聚合的时间上限。
	deleteAggregateTimeout = 5 * time.Second
	// batchSampleLimit 是 impact.sample 的条数（与 challengeSampleLimit 同值）。
	batchSampleLimit = 5
	// conflictRenameMaxAttempts 是 rename 策略的最大探测次数。
	conflictRenameMaxAttempts = 50
)
```

```go
// ---------- internal/api/idempotency.go ----------

// idempotencyTTL 与 SDD §7.1 的 idempotency_keys.expires_at（24h）同口径。
const idempotencyTTL = 24 * time.Hour

// idemMaxEntries 是内存表条目上限（超出则先清过期、仍超则放弃缓存 + 警告）。
const idemMaxEntries = 4096

type idemResult struct {
	Status int
	Data   json.RawMessage
}

type idemEntry struct {
	PayloadHash string
	Result      idemResult
	ExpiresAt   int64
}

// idempotencyTable 是内存幂等表（单进程；进程重启 = 全部作废，可接受）。
type idempotencyTable struct {
	mu sync.Mutex
	m  map[string]idemEntry
}
```

### 类图

```mermaid
classDiagram
    class Server {
        -idem : idempotencyTable
        -challenges : map~string,challengeEntry~
        +handleFilesTree()
        +handleBatchDelete()
        +handleMove()
        +handleCopy()
        +handleSearchFiles()
    }
    class confirmChallenge {
        +ConfirmToken string
        +ExpiresAt int64
        +Impact confirmImpact
        +ConfirmWord *string
        +Reason string
    }
    class challengeEntry {
        +Scope string
        +ExpiresAt int64
    }
    class idempotencyTable {
        +begin(ep, key, hash) (*idemResult, error)
        +commit(ep, key, hash, status, data)
    }
    class Service {
        +EstimateDelete(ctx, paths, permanent) (*DeleteImpact, error)
        +DeleteBatch(ctx, paths, permanent) (*BatchResult, error)
        +MoveBatch(ctx, srcs, dst, policy) (*MoveResult, error)
        +CopyBatch(ctx, srcs, dst, policy, recursive) (*CopyResult, error)
        +TreeChildren(ctx, path, depth) (*TreeResult, error)
        +SearchFiles(ctx, q, scope, path) (*SearchResult, error)
    }
    class BatchResult {
        +Succeeded []string
        +Failed []BatchItemError
    }
    class MoveResult {
        +RelayTaskIDs []string
    }
    class CopyResult {
        +Degraded bool
    }
    class DeleteImpact {
        +Files int64
        +Bytes int64
        +Sample []string
        +Incomplete bool
    }
    class TreeNode
    class SearchResult {
        +Items []SearchItem
        +Truncated bool
        +MaxResults int
    }
    class NodeStore {
        <<interface>>
        +Search(ctx, NodeSearchQuery) (*NodeSearchResult, error)
    }

    Server --> Service : 调用
    Server --> confirmChallenge : 签发(403 data)
    Server --> challengeEntry : 内存表
    Server --> idempotencyTable : 幂等
    MoveResult --|> BatchResult
    CopyResult --|> BatchResult
    Service --> DeleteImpact : 影响面
    Service --> BatchResult : 结果
    Service --> NodeStore : 搜索
    Service --> TreeNode : tree
    Service --> SearchResult : search
```

---

## 5. 关键调用时序

### 5.1 `POST /files/delete` 的 403 → 确认 → 重放闭环

```mermaid
sequenceDiagram
    autonumber
    participant UI
    participant API as Server.handleBatchDelete
    participant Idem as idempotencyTable
    participant Svc as service.DeleteBatch/EstimateDelete
    participant Drv as Driver

    UI->>API: POST /files/delete {paths[],mode}（Idempotency-Key: K）
    API->>Idem: begin("files/delete", K, hash=sha256(endpoint+body 去 confirmToken))
    alt 未带头
        Idem-->>API: 未启用（记 Warn files.idempotency.missing）
    else 命中且指纹相同
        Idem-->>API: 首次结果快照
        API-->>UI: 200 + 首次 BatchResult（不再执行）
    else 命中但指纹不同
        Idem-->>API: 409 SYS_IDEMPOTENCY_CONFLICT
        API-->>UI: 409（同一 key 用于不同请求，属客户端缺陷）
    end

    API->>API: normalizeDeletePaths(paths)（去重 + 祖先覆盖）
    API->>Svc: EstimateDelete(kept, mode==permanent)
    Svc->>Drv: Stat(每条) / List(目录逐层，≤5000 条 & ≤5s)
    Drv-->>Svc: 条目 + size
    Svc-->>API: DeleteImpact{Files,Bytes,Sample,Incomplete}

    alt 需确认（paths>50 或 Files>50 或 Bytes>1GB 或 Incomplete）且无 confirmToken
        API->>API: token = deleteTokenOf(mode, pathsDigest, impact)
        API->>API: issueScopedChallenge("files:delete:"+mode, token, impact, reason, word)
        Note over API: word="永久删除" 仅 mode=permanent；trash 为 nil
        API-->>UI: 403 SYS_CONFIRM_REQUIRED + ConfirmChallenge
        UI->>UI: 用户确认（permanent 需手输"永久删除"）
        UI->>API: POST 同 body + confirmToken（同一 Idempotency-Key K）
        API->>Svc: EstimateDelete 重算（影响面可能已变）
        API->>API: consumeScopedChallenge(scope, token, 新 token)
        alt 影响面已变化 / 令牌过期 / 已用过
            API-->>UI: 409 SYS_CONFIRM_STALE（重新获取 challenge）
        end
    else 需确认但带 confirmToken（未重算过影响面）
        API->>API: 同上重算 + 校验
    end

    API->>Svc: DeleteBatch(kept, mode)
    loop 每条 path（顺序，失败不中断）
        Svc->>Drv: Delete(p, {Trash: mode=="trash"})
        Drv-->>Svc: ok / *AppError
    end
    Svc-->>API: BatchResult{succeeded[],failed[{path,code,msg}]}
    API->>Idem: commit("files/delete", K, hash, 200, data)（仅 2xx）
    API-->>UI: 200 BatchResult
```

### 5.2 `POST /files/move` 的跨账号分支（含本期拒绝路径）

```mermaid
sequenceDiagram
    autonumber
    participant UI
    participant API as Server.handleMove
    participant Svc as service.MoveBatch
    participant Root as SyncRoots()
    participant Drv as Driver

    UI->>API: POST /files/move {srcs[],dst,conflictPolicy}（Idempotency-Key: K）
    API->>Idem: begin(...)（缺失 → Warn，不拒绝）
    API->>API: 解析每条 src 与 dst → model.CloudPath（转义/长度/空段校验）
    API->>Svc: ClassifyTargets(srcs, dst)
    Svc->>Root: ListByAccount(srcAcct) / ListByAccount(dstAcct)
    Root-->>Svc: 同步盘列表

    alt 任一 src 是 dst 自身或后代（或反之）
        Svc-->>API: 400 PARAM_MOVE_INTO_SELF（整批，无副作用）
        API-->>UI: 400
    else src 属于盘 A 而 dst 落在盘 B 内
        Svc-->>API: 400 PARAM_CLOUD_NESTED（整批）
        API-->>UI: 400
    else src 账号 ≠ dst 账号
        Note over Svc: transport.Engine.execute 无 relay 分支（engine.go:496-509），<br/>建任务只会立刻 failed → 不给假成功
        Svc-->>API: 501 DRIVER_UNSUPPORTED「跨账号需 relay 引擎」
        API-->>UI: 501（relayTaskIds 恒 []）
    else 同账号合法
        loop 每个 src（顺序，单条失败不中断）
            Svc->>Drv: Stat(dst/srcName) 冲突探测
            alt policy=ask 且目标存在
                Svc->>Svc: failed{CLOUD_CONFLICT}
            else policy=rename
                Svc->>Drv: Stat("name (n).ext") 直到不存在（≤50 次）
            else policy=overwrite 且目标是文件
                Svc->>Drv: Delete(目标, {Trash:true})
            end
            Svc->>Drv: Move(from,to)（返回 DRIVER_UNSUPPORTED 时降级 Copy+Delete）
            Drv-->>Svc: ok / *AppError
            Svc->>Svc: 追加 succeeded / failed
        end
        Svc-->>API: MoveResult{succeeded,failed,relayTaskIds:[]}
        API->>Idem: commit(200 快照)
        API-->>UI: 200
    end
```

---

## 6. 有序任务列表（5 个，按可独立编译提交排序）

### T01 存储层：搜索查询 + 索引迁移

- **涉及文件**
  - 新增 `internal/store/sqlite/search.go`
  - 新增 `internal/store/sqlite/search_test.go`
  - 新增 `internal/store/sqlite/migrations/0007_nodes_search_index.sql`
  - 修改 `internal/store/store.go`（`NodeSearchQuery` / `NodeSearchResult` / `NodeStore.Search`）
  - 修改 `internal/store/sqlite/migrate.go`（`supportedUserVersion` 6→7 + 注释）
- **要点**
  - `const searchMaxResults = 5000` + `func SearchMaxResults() int`（唯一定义点，UAT-34 的 `maxResults` 来源）。
  - 前缀用**范围比较**（`name_lower >= lo AND name_lower < hi`），`hi` 由 `prefixUpperBound(lo)` 计算（最后一个 rune +1，溢出退化为 `lo+"\U0010FFFF"`）；**不要**用 `LIKE 'kw%'`（BINARY 排序规则下吃不到索引）。
  - 三档 scope：`dir` 用 `rel_path` 范围（子树）、`account` 加 `account_id`、`all` 不加；均 `is_trashed = 0`、`LIMIT limit+1` 探测截断。
  - 排序与 List 一致：`is_dir DESC, name_sort ASC, id ASC`。
  - 迁移文件只做 `CREATE INDEX idx_nodes_search ON nodes (name_lower);`，文件头写清"为什么不是 `(account_id, name_lower)`"（`scope=all` 没有账号前缀，带账号的复合索引对它无效）。
- **验收点**
  1. `search_test.go`：账号内前缀命中 3 条、`scope=all` 跨两个账号命中、`scope=dir` 只返回子树且不含目录自身、`is_trashed=1` 不出现。
  2. `LIMIT` 探测：造 `searchMaxResults+5` 条同名前缀数据 → `Truncated=true` 且 `len(Items)==5000`。
  3. `EXPLAIN QUERY PLAN` 断言出现 `USING INDEX idx_nodes_search`（防止后续把范围比较改回 `LIKE` 而性能静默劣化）。
  4. `go test ./internal/store/...` 全绿；`store_test.go` 的 `user_version` 断言自动跟到 7。
- **依赖**：无。

### T02 服务层：批量删除 / 移动 / 复制 / tree / search

- **涉及文件**
  - 新增 `internal/model/batch.go`
  - 新增 `internal/service/files_paths.go`
  - 新增 `internal/service/files_batch.go`
  - 新增 `internal/service/files_tree.go`
- **要点**
  - `files_paths.go` 全部是**纯函数**（无 IO），便于表驱动单测：`IsSelfOrDescendant`（段边界）、`NormalizeDeletePaths`、`ClassifyTargets`（返回请求级错误 / 跨账号标记 / 盘归属）。
  - `EstimateDelete`：驱动递归聚合，5000 条 / 5s 预算，`Incomplete` 语义按 §R2。
  - `DeleteBatch`：`SupportsTrash` 闸门在 `permanent=false` 时前置；逐条 `Delete`，失败进 `failed`。
  - `MoveBatch` / `CopyBatch`：顺序执行、conflictPolicy 四态、`SupportsMove=false` 降级 `Copy+Delete`、`SupportsCopy=false` 逐条 `DRIVER_UNSUPPORTED`（`Degraded=false`）。
  - `TreeChildren`：`Stat` → `List` → `depth=2` 预取（并发 4、上限 100）→ `cacheState` 富化（`SyncStates().Get`，非盘内跳过）。
  - `SearchFiles`：调 `Store.Nodes().Search`，用 `Accounts().List()` 建立 `accountID → "/drive/alias/"` 映射拼完整虚拟路径。
  - 破坏性批操作用 `context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Minute)`（对齐 P0 十六轮根因：请求断开不该让危险操作做一半就死），只读的 tree/search 用 `r.Context()`。
- **验收点**
  1. `files_paths.go` 表驱动：`a/b` 与 `a/bc` **不**被判为父子（前缀陷阱）；`dst == src` 拒绝；`dst` 是 `src` 祖先也拒绝。
  2. `EstimateDelete`：单文件 1.2GB → `Bytes≈1.2e9, Incomplete=false`；含 60 文件的目录 → `Files=61`；把预算改成 1 条（测试内变量）→ `Incomplete=true`。
  3. `DeleteBatch` mock：删 3 条其中 1 条不存在 → `succeeded=2`、`failed=[{path, CLOUD_NOT_FOUND}]`。
  4. `SupportsCopy=false`（构造 `mock.Options{Caps: model.Capability{SupportsCopy:false}}`）：`CopyBatch` 每条失败且 `Degraded=false`。
  5. `MoveBatch` 跨账号 → `501`（code=`DRIVER_UNSUPPORTED`），且**没有**任何 `transfer_tasks` 行（`Transfers().CountByState` 不变）。
  6. `TreeChildren(depth=2)`：`a/{b/{c}}, a/f.txt` → 返回 4 条（a、b、f.txt、c），`c.HasChildren=true`。（`path` 取账号根：`depth=2` = 本层 + 两轮展开，合计至多三层，见 §R1.4 第 4 条。）
- **依赖**：T01（`NodeStore.Search`）。

### T03 API 设施 + `tree` + `delete`（含确认流闭环）

- **涉及文件**
  - 修改 `internal/api/confirm.go`（`Scope` + `issueScopedChallenge` / `consumeScopedChallenge` + `ConfirmWord` 透传）
  - 新增 `internal/api/idempotency.go`
  - 新增 `internal/api/handlers_files_tree.go`
  - 新增 `internal/api/handlers_files_delete.go`
  - 修改 `internal/api/server.go`（`idem` 字段 + `GET /files/tree`、`POST /files/delete` 两条路由）
- **要点**
  - `challengeEntry.RootID` → `Scope`；`issueChallenge`/`consumeChallenge` 变薄包装（`"root:"+rootID`），**`/sync-roots/{id}/direction` 的测试必须原样通过**。
  - `deleteTokenOf(mode, pathsDigest, impact)` 的摘要输入必须含**排序后的路径集摘要**——否则"两组不同的路径、同样的 files/bytes"会得到同一个 token，用户可以确认 A 集合然后删 B 集合。
  - 幂等表：表键带端点前缀、指纹排除 `confirmToken`、只缓存 2xx、`idemMaxEntries` 上限。
  - `handleBatchDelete` 的执行顺序：幂等 begin → 归一化 → 聚合 → 需确认则签发/消费 → 执行 → commit。
- **验收点**
  1. `POST /files/delete` 51 条（不存在也算）→ **403 `SYS_CONFIRM_REQUIRED`**，`data.impact.files==51`、`data.confirmWord==null`（trash）。
  2. 同请求 `mode=permanent` 且 >1GB（单个 1.2GB 文件）→ 403 且 `data.confirmWord=="永久删除"`。
  3. 带 `confirmToken` 重放 → 200 `BatchResult`；**同一 token 用第二次** → 409 `SYS_CONFIRM_STALE`。
  4. 首调拿到 token 后改动文件（再 `mkdir` 一个）再重放 → 409 `SYS_CONFIRM_STALE`（影响面变化）。
  5. 同 `Idempotency-Key` 重放同一请求 → 200 且 `succeeded` 内容与首次一致（第二次没有真的执行：断言 `CallCount("Delete")` 不再增长）。
  6. 同 key 不同 `paths` → 409 `SYS_IDEMPOTENCY_CONFLICT`。
  7. 缺 `Idempotency-Key` → 照常执行（200/403），且日志出现 `files.idempotency.missing`。
  8. `GET /files/tree?path=…&depth=2` → 200，节点含 `path/name/isDir/hasChildren/cacheState`；不存在的 path → 404 `CLOUD_NOT_FOUND`。
- **依赖**：T02。

### T04 `move` / `copy` / `search` handler 与路由

- **涉及文件**
  - 新增 `internal/api/handlers_files_move.go`（`handleMove` + `handleCopy`）
  - 新增 `internal/api/handlers_files_search.go`
  - 修改 `internal/api/server.go`（`POST /files/move`、`POST /files/copy`、`GET /files/search` 三条路由）
- **要点**
  - move/copy 共用：解码（`srcs` 非空、`dst` 非空、policy 合法、`recursive` 只对 copy）→ 幂等 begin → `ClassifyTargets` → 执行 → commit。
  - `ask` 是默认值；`conflictPolicy` 缺省时填 `MoveConflictAsk`。
  - search：`q` 必填（trim 后非空）、`scope` 缺省 `account`、`deep=1` → `unsupportedTo501` 得 501、`deep=0` 走索引；`maxResults` 从 `sqlite.SearchMaxResults()` 取。
  - 契约校验：`scope` 非法值 → 400（不是静默回落默认值）。
  - 两处"能力未实现"的响应都走**既有** `unsupportedTo501`（同包，`handlers_account_ops.go:51`），不新造错误码、不动 `model/errors.go`。
- **验收点**
  1. `MOVE_INTO_SELF`：`srcs=["/mock/acc1/a/b"]`、`dst="/mock/acc1/a/b/c"` → 400 `PARAM_MOVE_INTO_SELF`；`dst="/mock/acc1/a/bc"` → **不**报该错（前缀陷阱）。
  2. `move` 跨账号（两个 mock 账号）→ **501**（`unsupportedTo501`，code=`DRIVER_UNSUPPORTED`），响应无 `relayTaskIds` 数据、`transfer_tasks` 无新增。
  3. `move` policy=ask 且目标同名 → 200，`failed[0].code=="CLOUD_CONFLICT"`；同请求 policy=overwrite → `succeeded` 含该条且目标内容已变。
  4. `copy` `recursive=false` + 目录 src → 200 + `failed[0].code=="PARAM_INVALID"`；`degraded==false`。
  5. `copy` 正常目录 → 目标目录出现同样子树（mock `relocate` 已验证）。
  6. `search`：`deep=1` → 501 且 code=`DRIVER_UNSUPPORTED`（`unsupportedTo501`）；`deep=0` 命中 → `maxResults==5000`；`scope=weird` → 400。
  7. 相同 `Idempotency-Key` 重放 move → 200 且驱动 `Move` 只被调用一次。
- **依赖**：T02（服务层）。与 T03 只共享 `server.go` 的注册表（并行开发需手工合并这几行）。

### T05 端点级回归测试（安全门槛的可机械验证）

- **涉及文件**
  - 新增 `internal/api/files_group_test.go`
  - 新增 `internal/api/files_group_idem_test.go`
  - 新增 `internal/api/files_group_search_tree_test.go`
- **要点**
  - 复用 `newHarness`；**不改** `handlers_test.go`。新增本文件内的 `seededDescriptor(seed []mock.SeedFile, caps *model.Capability) driver.Descriptor` 帮手，替换 mock 工厂以注入 `InitialFiles`（1.2GB 的 `SeedFile{Size: 1200<<20}` 不落内容，只造元数据——这是"不写 1.2GB 磁盘就能测 1GB 阈值"的关键手法）。
  - 51 条场景：`SeedCount` 或循环 `POST /files/mkdir`，断言 403；60 文件的目录 1 条 path → 断言 403（展开条目数触发）。
- **验收点**
  1. 「51 个文件批量删除必触发确认」（T-15 验收点⑤）在本文件中被**独立**断言一次（不依赖 T03 的用例）。
  2. 1.2GB 单文件 → 403；带 token 重放 → 204/200 且文件真的消失（`GET /files/stat` 404）。
  3. `trash` 后能通过回收站语义确认条目仍在（mock `is_trashed` 后 `List` 不可见、`Stat` 404）。
  4. 全部用例 `go test ./...` 全绿（含既有 `handlers_sync_edit` 方向切换测试未改动）。
- **依赖**：T03、T04。

---

## 7. 共享知识（跨文件约定）

**错误码选择**

| 场景 | 码 | HTTP |
| --- | --- | --- |
| 需二次确认 | `SYS_CONFIRM_REQUIRED` | 403（`data` = `ConfirmChallenge`） |
| 令牌失效/影响面变化/已用过 | `SYS_CONFIRM_STALE` | 409 |
| 同 key 不同 payload | `SYS_IDEMPOTENCY_CONFLICT` | 409 |
| 移动/复制到自身子树 | `PARAM_MOVE_INTO_SELF` | 400（请求级） |
| 目标落在另一同步盘内 | `PARAM_CLOUD_NESTED` | 400（请求级） |
| 目标存在同名（ask 策略） | `CLOUD_CONFLICT` | 逐条 failed，整体 200 |
| 仅大小写不同 | `PARAM_CASE_COLLISION` | 逐条 failed，整体 200 |
| 驱动不支持（跨账号 relay / `deep=1`） | `DRIVER_UNSUPPORTED` + `unsupportedTo501` 重映射 | 501 |
| 单条无原生复制（`SupportsCopy=false`） | `DRIVER_UNSUPPORTED` | 逐条 failed，整体 200 |
| 路径不存在 | `CLOUD_NOT_FOUND` | 逐条 failed，整体 200 |

**失败粒度的唯一判据**（`0883e9f` 的实现已定死，改代码前先看这条）

- **整批拒绝（4xx/5xx，无 `BatchResult`）**：`PARAM_MOVE_INTO_SELF`、`PARAM_CLOUD_NESTED`、`PARAM_CLOUD_NOT_DIR`、`PARAM_INVALID`（`mode`/`paths`/`confirmWord`/`recursive` 形状问题）、`501`（跨账号 relay、`trash` 但驱动无回收站）。共性：**在写操作之前就能确定**，且"改一下请求"才有意义 → 整批拒绝不会让用户以为"部分成功"。
- **逐条 `failed[]`（整体 200）**：`PARAM_CASE_COLLISION`、`CLOUD_CONFLICT`、`CLOUD_NOT_FOUND`、`PARAM_QUOTA_EXCEEDED`、`SYS_INTERNAL`（探测 capped）、`DRIVER_UNSUPPORTED`（单条无原生复制）。共性：**执行期事实**，其它 `src` 仍可成功 → 用 `failed[]` 表达，前端按条重试。
- **`failed[].path` 恒为"用户提交的那个 path"**，不是展开后的子路径（否则重试会重发用户从未提交过的路径）。delete 的展开集只进 `impact`（给用户看），不进 `BatchResult`（给重试逻辑用）。

**日志字段命名**（`s.opt.Logger`，前缀按域）

- `files.delete.confirm_required`：`mode`、`paths`、`files`、`bytes`、`incomplete`
- `files.delete.done`：`mode`、`ok`、`failed`、`dur_ms`
- `files.delete.aggregate_incomplete`：`paths`、`reason`（`budget` / `driver_error`）
- `files.tree.truncated`：`path`、`children`
- `files.search.done`：`scope`、`q_len`（**不记关键词原文**，避免索引文件名进日志）、`hits`、`truncated`、`dur_ms`
- `files.idempotency.missing`：`endpoint`（**SYS 级警告**，既有裁决要求）
- `files.idempotency.conflict` / `files.idempotency.replay`：`endpoint`、`key_prefix`（只记前 8 位）

**常量命名与落点**（单一真源，别复制数字）

- `sqlite.searchMaxResults = 5000` + `sqlite.SearchMaxResults()`
- `service.DeleteConfirmFileThreshold = 50`、`service.DeleteConfirmBytesThreshold = 1<<30`
- `service.deleteAggregateMaxEntries = 5000`、`service.deleteAggregateTimeout = 5s`、`service.batchSampleLimit = 5`
- `service.treeMaxChildren = 1000`、`service.treeDepth2MaxDirs = 100`、`service.treeExpandConcurrency = 4`
- `service.conflictRenameMaxAttempts = 50`
- `service.conflictProbeMaxEntries = 5000`（目标目录列举探测上限；**必须翻页**，超限 fail-closed，见 §R5.4 / §8 U10）
- `api.challengeTTL = 10m`（既有）、`api.idempotencyTTL = 24h`

**context 传递**

- 只读（tree / search）：`r.Context()`（客户端断开就该停）。
- 破坏性批操（delete / move / copy）：`ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Minute)`。理由：请求 ctx 在"响应写完/浏览器断开"时被取消，会把一次批量删除做成"删了一半 + 没有结果可报"——比慢更糟（P0 十六轮同源根因）。

**测试如何构造极端场景**

- **51 个条目**：`mock.Options{SeedCount: 60}`（生成在 `/seed` 下）或循环 `POST /files/mkdir`；两种都要有一个用例。
- **>1GB**：`mock.SeedFile{Path: "big/a.bin", Size: 1200 << 20}` —— mock 只记元数据，**不会真的写 1.2GB 到磁盘**；必须通过本文件内的 `seededDescriptor()` 注入（`newHarness` 的 `harnessOptions` 不改）。
- **目录展开触发**：`SeedFile` 造 `/dir/x1..x60`（每个 1 字节）→ 单条 path=`/mock/acc1/dir` → 403（`files=61`）。
- **幂等重放**：断言 `mock.CallCount("Delete")` / `CallCount("Move")` 不增长，比断言响应体更有力。
- **`SupportsCopy=false`**：`mock.Options{Caps: model.Capability{SupportsCopy: false}}`（`Normalize()` 会补齐其余字段）。
- **断言日志**：`Options{Logger: slog.New(handler)}` 用 `slog` 的 `TextHandler` 写 `bytes.Buffer`，检查 `files.idempotency.missing`（`newHarness` 未传 Logger 时是 `slog.Default()`；本文件可自建 Server 实例或用 `s.opt.Logger` 替换——两条路都在 T05 内实现，不改公共 helper）。

**幂等指纹的构造约定**（实现已按此落地，改一处就会打死确认流）

- 指纹 = `sha256(endpoint || 0x00 || json(canonical))`，其中 `canonical` 是 handler 里**显式构造的匿名结构体**，只含"影响执行结果"的字段：如 `/files/delete` 的 `{paths, mode}`。
- **不要对解码后的 body 结构体整体 `json.Marshal`**：那会把 `confirmToken`（以及 `confirmWord`）算进指纹 → "首调 403 拿 token → 带 token 重放"变成"同 key 不同 payload" → 409 `SYS_IDEMPOTENCY_CONFLICT`，确认流 100% 打不通。显式 canonical 结构体的另一个好处：以后给 body 加纯展示字段不会把所有历史重放判成冲突。
- 序列化失败时退回"每次不同"的指纹（等价于本次不幂等），是**安全的降级方向**，不要改成让请求失败。

**危险操作令牌的构造约定**（`deleteTokenOf`，与幂等指纹是**两件事**，别抄错）

- 定位不同：幂等指纹回答"这是不是同一个请求"（含 endpoint，载荷相同即重放）；确认令牌回答"这次影响面还是用户确认过的那个吗"（**不含 endpoint**，含影响面）。
- 摘要输入：`mode | pathsDigest | Files | Bytes | Incomplete | ExpandedDigest`，六项**缺一不可**：
  - `mode`：`trash` 的令牌不能拿来执行 `permanent`（后果不同）；
  - `pathsDigest`：提交路径集**排序后**拼接，保证"同集合不同顺序"仍同令牌，同时挡住"确认 A 集合、重放删 B 集合"（只放 `Files`/`Bytes` 时，两组等量不同路径会撞成同一令牌）；
  - `ExpandedDigest`：展开后**完整条目集**排序摘要，挡住"等量替换"（计数与字节都不变，但内容换了）；
  - `Sample` **不进**摘要：只取 5 条、且跟着列举顺序变，进来会让正常重放被无谓打断成 409。
- 摘要**必须不含** `confirmToken` / `confirmWord` 本身（否则自己吃自己），也不含 `Idempotency-Key`。

**其它**

- **本组 5 个端点都不写 `nodes` / `sync_state` 索引**：delete/move/copy 只改云端，索引交给对账收敛（`pending_delete` / 下一轮 poll）。理由：handler 里顺手改索引会与对账的"唯一事实来源"打架，且删除的子树范围在云端执行成功后才知道（部分失败时索引会与云端不一致）。tree/search 只读索引或不读索引。
- 所有新增 JSON 字段名必须与 openapi 一字不差（`relayTaskIds`、`maxResults`、`hasChildren`、`cacheState`、`confirmWord`、`expiresAt`）。
- 中文注释只解释"为什么"（例如"为什么 tree 不用索引"、"为什么指纹排除 confirmToken"），不复述代码。
- 不新增第三方依赖、不改 `go.mod`：哈希用 `crypto/sha256`，并发用 `sync`，范围上界用手写 rune 递增。

---

## 8. 待明确事项（需主理人 / 契约回写侧裁决）

| 编号 | 事项 | 本设计的默认处理 | 建议 |
| --- | --- | --- | --- |
| **U1** | openapi `GET /files/tree` 的节点只有 `path/name/hasChildren/cacheState`，**没有 `isDir`**；`depth=2` 的扁平列表无法区分"空目录"和"文件" | 响应里**多返回** `isDir`（兼容性新增，老前端忽略即可） | 回写 openapi：tree 节点补 `isDir`；顺便考虑补 `nextCursor`（本期 tree 单次上限 1000 条） |
| **U2** | ~~`confirmWord` 服务端无法校验~~ → **实现已推翻本文档初版判断**：body 增了 `confirmWord`，服务端 `validateDeleteConfirmWord` 真比对（`permanent` 必填且 trim 后须字面等于「永久删除」，`trash` 忽略不报错） | 已按实现记入 §R3 | **升级为阻塞回写项**：`/files/delete` 的 request body 必须声明 `confirmWord`（`mode=permanent` 时必填、枚举/字面值写清），否则等于"实现了契约未声明的参数"，旧客户端/生成式客户端会漏填而被 400。这条不回写，FR-24 的服务端强制等于没有契约依据 |
| **U3** | 契约的删除触发条件写的是「`paths` 数量 > 50 **或** 合计字节 > 1GB」，未覆盖"1 个目录含 10000 小文件" | 增加「展开条目数 > 50」与「聚合不完整」两个触发条件（契约要求的**超集**） | 回写 openapi 描述，把三个阈值与"`Incomplete` 视同超限"写明，避免 QA 按旧文字判定 |
| **U4** | `/files/move` 契约把 `SYS_BUSY`（409）列为可能响应 | 本期**不主动产生**（无并发互斥）；仅在驱动返回可判忙错误时透传 | 保持契约不变（"可能"不是"保证"）；M5 若加账号级受控并发再补 |
| **U5** | SDD §7.1 的幂等表语义是"重放原样返回首次响应"，含失败响应；本设计**只缓存 2xx** | 失败不缓存（否则弱网重试永远拿到同一个失败） | 回写 SDD：明确"仅成功响应入表"，或保留 DB 表语义、内存实现标注为差异（二选一，别两处口径不同） |
| **U6** | 跨账号 move/copy 的 `relayTaskIds` 在 relay 引擎建好前无实现 | 请求级 501（`unsupportedTo501` + `DRIVER_UNSUPPORTED`），`relayTaskIds` 恒 `[]` | 回写 openapi 描述：注明"跨账号需 M5 relay 引擎，当前返回 501"（避免读者以为已支持） |
| **U7** | `copy` 的 `degraded`（下载→上传降级）本期未实现 | `SupportsCopy=false` → 逐条 `DRIVER_UNSUPPORTED`，`degraded=false` | 同上：契约描述补"当前未实现降级" |
| **U8** | openapi `/files/search` 的 `items` 声明 `$ref: FileEntry`，实现返回的是 **Node 形状**（`SearchItem` 内嵌 `Node` 再遮蔽 `path`）：缺 10 个字段（`mtimeLocal/syncState/transferState/progress/cacheState/cachedBytes/pinExpireAt/versionSeq/errorCode/errorDetail`）、多 3 个（`createdAt/updatedAt/hashAlgo`）。同类的历史遗留还有 `GET /files` 声明 `FileList`、实际返回 `{entries,nextCursor,hasMore}`——**不是本轮引入，别算到 files 组账上**（QA 已用测试固定实现口径） | 保持实现（Node 形状）；**不补** `syncState`/`cacheState`：搜索走纯索引投影，5000 条逐条 JOIN `sync_state` 会打爆 FR-28 的 P95<300ms。UI 侧缓存徽标对搜索结果显示"未知"，不得伪造。**注意与 tree 的区别**：`/files/tree` 的 `cacheState` 是**真实值**（盘内点查 `sync_state`、盘外 uncached 亦为真），只有 search **没有**该字段——两者的兜底逻辑不可复用，否则"未查"会被渲染成"确定没缓存" | 回写 openapi：新增 `SearchItem` schema（Node 字段 + `path` 覆盖 + `maxResults` 语义），把 `items` 从 `FileEntry` 改过来；若要缓存徽标，另开"搜索结果富化"需求（M5，配 FTS5 一起做批量 JOIN）。`GET /files`→`FileList` 的同类问题单列一张历史遗留票，别混进本轮 |
| **U9** | `PARAM_CASE_COLLISION` 在 `/files/move` 契约里列在 **`400` 描述**，但设计 §R5.4 与实现都是「该条 `failed{PARAM_CASE_COLLISION}`、整体 200」（批量里其它路径必须继续成功） | 按 200 + `failed[]`（语义正确：它是执行期事实，不是请求非法） | 回写 openapi：从 `400` 描述摘掉 `PARAM_CASE_COLLISION`，挪到 200 的 `BatchResult.failed[].code` 说明里。**这是"400 与逐条 failed 混用"的典型症状**——同一错误码不能既是整批拒绝又是单条失败，否则前端无法区分"整批没执行"和"3 条成功 1 条失败"。**回写时必须逐码标注粒度**：同一段 `400` 描述里还躺着 `PARAM_CLOUD_NOT_DIR`（这条确实是**整批 400**，请求指向了文件不是目录），而 `PARAM_CASE_COLLISION` 是**逐条 failed**（`failed[].path` = 用户提交的那个 path，不是展开后的文件）；两个码并排出现最容易被前端当成同一语义处理 |
| **U10** | **源码缺陷（不是文档问题）**：`internal/service/files_batch.go` 的 `listNameMap` 只 `List` 首页、不翻页 → 目标目录 >1000 条（`PageMaxLimit`）时大小写碰撞**漏判**，Windows 落盘会静默覆盖/丢文件 | 设计口径已在 §R5.4 收紧为"翻页到底 + 5000 条预算 + 超限 fail-closed + 按目录缓存一次" | **已修复并验收（`0883e9f`）**：`probeDirNames` 按 `HasMore` 翻页、`conflictProbeMaxEntries=5000` 累计预算、游标不前进也判 capped；`probeFor` 按目标目录缓存一次；`relocateBatch` 在**任何写操作之前**判 capped（整批逐条 `failed{SYS_INTERNAL}`、整体 200）；存在性仍走 `Stat`、未被列举结果耦合。QA 四条全过（1001 条翻页命中、3 src 只 `List` 1 次、5001 条时 `Move` 调用 0 次、`overwrite` 在大目录上仍可覆盖普通文件） |
| **U12** | **已知边界（已裁决不修）**：`Incomplete=true`（超 5000 条 / 5s 预算）时，删除令牌的 `ExpandedDigest` 只覆盖**预算内**那部分展开集，预算外子项变化**不会**触发 409 → 超预算目录的确认是"按规模"而非"按内容" | 保留现状，并在 §R2 代价里与 `bytes=0` 并列写明；UI/文档不得宣称"任何内容变化都会失效" | 不改代码。**唯一彻底闭合方案**是"超预算即判 STALE、要求改用更小路径集"，代价是超大目录**彻底无法批量删**（用户只能拆小批、每批重新确认）——这是产品取舍，若产品侧愿意接受该代价再改判据。若将来接 FTS5/索引聚合能把预算提到 10 万级，这条边界的影响会自然收窄 |
| **U13** | **已知边界（已裁决不做）**：**TOCTOU**——"确认通过"到"逐条 `Delete` 跑完"之间没有目录级锁，期间云端其它客户端（手机/另一台机器）的增删不保证被拦住；`ExpandedDigest` 只把窗口从"整个确认期"缩到"聚合完成 → 最后一条删除" | 保留现状，在 §R2 代价里写明 | 不改代码。**为什么不加锁**：① 进程内互斥只挡我们自己的写，挡不住云端其它写者 → **假保证**（比没有更危险，因为它会让人以为安全）；② 真锁要云端目录级乐观并发，主流驱动不支持；③ 逐条 `DeleteOptions.IfMatchEtag` 条件删除是可行替代，但驱动支持度参差、且把一次批量变成 N 次条件删除 + 逐条 mismatch 语义（UI 要处理"第 300 条失败了"这一类新状态）。影响面限于用户已确认的那个目录。**若将来某驱动稳定支持 IF-MATCH，可按驱动能力开启，而不是全局加锁** |
| **U14** | **已修（`ac40eb2` + `346968a`）**：`copy` 的 `SupportsCopy=false` 判定原在 `executeRelocate`（逐条、**晚于**大小写碰撞探测），导致无原生复制的驱动往 `>5000` 条目目录复制时报 `SYS_INTERNAL`「目标目录条目超过 5000」而非 `DRIVER_UNSUPPORTED`——**同一请求、同一驱动，报错却随目标目录大小变化**，用户会去拆目录、拆完依旧失败 | 预检提到 `relocateBatch` 内 `Stat(dst)` 判完目录之后、`probeFor` **之前**；命中即逐条 `failed{DRIVER_UNSUPPORTED}`、`degraded=false`、零驱动写、**不进入探测**；`executeRelocate` 的同类判定**保留**作纵深防御（不可达兜底）；文案抽 `copyUnsupportedMsg` 常量供两处共用，防漂移 | **为什么算缺陷而不是取舍**：`SupportsCopy` 是**静态能力事实**，「目标目录太大」是**环境事实**，静态事实必须优先——否则同一个能力缺陷的表现会随数据规模漂移，用户拿到的下一步动作（拆目录）是错的。与 U10（漏判碰撞，**多删**风险）、U13（**不修**的 TOCTOU 边界）不是同一件事，别按编号相邻当成同类。硬证据：`TestCopyBatchNoNativeCopyBeatsProbeCap`（`SupportsCopy=false` + 5001 条目 → `DRIVER_UNSUPPORTED` 且 `CallCount("Copy")==0`） |
| **U11** | （**回写前**）契约 `/files/delete` 的响应集合为 **200/403/409/503**，而实现用 `501` 表达"驱动不支持回收站"（`trash` 闸门）、用 `400 PARAM_INVALID` 表达"`confirmWord` 缺失/不匹配"——这两个状态码当时都不在契约声明里；`/files/move`、`/files/copy` 的 501（跨账号，见 U6）同理。**回写后本行的现状描述已不成立，保留仅为记录当初的差异** | 采纳实现：能力缺口一律走 `501`（`unsupportedTo501` 口径，与配额/诊断一致），参数问题走 `400` | 回写 openapi（**第二十二轮已完成，U11 关闭**）：`/files/delete` 响应已补 `400`（`PARAM_INVALID`：`mode` 非法 / `paths` 空 / `confirmWord` 缺失或不匹配）与 `501`（`DRIVER_UNSUPPORTED`：驱动不支持回收站）；move/copy 已补 `501`（跨账号 relay 未实现）。**501 不是 5xx 泛化**，它专指"服务端不支持该请求且重试无用"，与 U6 同一口径，别写成 503 |

---

## 附录：本设计对 SDD 的两处偏离（已在文中标注）

1. **§7.3「目录树懒加载：只查一层 `parent_id = X`」** → 本设计改为驱动 `List` + 索引仅富化 `cacheState`。根因是 `parent_id` 在对账 poll 路径写 NULL（`reconcile.go:892-917` 传 `parentID=0`），索引树不完整；`child_count` 也常为 `-1`。SDD 的 SQL 形状不变，只是不作为 tree 的主数据源。
2. **§7.3「`LIKE 'kw%'` 走 `idx_nodes_name` 前缀匹配」** → 本设计改为 `name_lower` 范围比较 + 新增 `idx_nodes_search (name_lower)`。原因：`idx_nodes_name` 是 `(parent_id, name_lower)`（账号级前缀用不上），且 BINARY 排序规则下 SQLite 不会为 `LIKE` 使用索引（除非 `PRAGMA case_sensitive_like=ON` 或列 `COLLATE NOCASE`，当前 schema 两者皆非）。
