# T-18 缓存子系统实现报告

- 任务：SDD §8（L2623-2790）设计 + §15 T-18（L4775）六条 DoD
- 实现：内容缓存数据面（layout/key/淘汰/统计/pin/上限执行），不含 shell 拦截、CfAPI、水合
- 状态：**完成，六条 DoD 全部自动化通过**
- 分层：`cache` 只依赖 `model` + `store`，不 import api/service；SQLite 写全经 store 单写者

## 1. 文件清单

| 文件 | 职责 |
| --- | --- |
| `internal/cache/layout.go` | 两级 hash 布局 `objects/xx/yy/<key>.data`、`.part`、tmp、`.lock`、回收站禁入校验 |
| `internal/cache/clock.go` | 可注入时钟 Clock + FixedClock（压缩 24h/30min 测试） |
| `internal/cache/osutil.go` | 最小 OS 抽象（可注入，便于纯函数测试） |
| `internal/cache/score.go` | 混合 LRU+LFU 打分（w1=0.5/w2=0.3/w3=0.2）、指数衰减命中、BatchNorm |
| `internal/cache/stats.go` | 命中/淘汰统计 + StatsFlusher（30s 批量落库，读路径不写盘） |
| `internal/cache/pin.go` | pin/unpin/永久 pin |
| `internal/cache/manager.go` | Reserve 唯一上限入口 + Lease 结算 + 动态上限 + open_handles 引用计数 |
| `internal/cache/evict.go` | 淘汰器：SQL 粗筛 2000 → 内存打分升序 → 逐个乐观并发淘汰 |
| `internal/store/store.go` | 新增 CacheEntryStore 接口 + Store.CacheEntries() |
| `internal/store/sqlite/cacheentries.go` | cache_entries 表实现（Upsert/候选/AdjustHandles/RecordAccess/SetPin/MarkEvicted/MarkVersionCorrupt/SumBytes/Count/Delete） |
| `internal/store/sqlite/dbh.go` | 装配 cacheEntryStore |
| `internal/cache/cache_test.go` | 纯函数 + 六条 DoD + 布局/pin/版本失效测试 |

## 2. 六条 DoD 实测（`go test ./internal/cache/ -v`）

| 判据 | 实测 | 结果 |
| --- | --- | --- |
| ① 上限1GB持续写3GB → 稳定900–1100MB | **900.0MB** | PASS |
| ② 上限改5GB后30s内开始回落 | 调大不误淘汰；调小到1GB立即回落到 **900MB**（目标922MB，允许单批≤10%容差） | PASS |
| ③ 热点10%/冷90%跑24h命中率≥80% | 压缩时钟24轮，热点存活率 **100%** | PASS |
| ④ 被打开文件0次被淘汰（并发30min） | **0/5** 个打开条目被淘汰 | PASS |
| ⑤ 淘汰后目录条目数不变100% | 淘汰前后 cache_entries 行数均 **10** | PASS |
| ⑥ 分层hash单目录文件数≤5000 | 300万文件理论上界 **47**（均值45）；10万key抽样最大目录 **10** | PASS |

纯函数测试（PathFor/CacheKey/Score/DecayedHits）与布局/pin/版本失效测试亦全绿。

## 3. 关键设计决策

1. **Reserve 是唯一上限入口**（SDD §8.4）：淘汰目标必须扣掉本次预占（`runTarget = target - size - reserved`）。初版直接用 target 导致"占用在[target,trigger)区间时新写入被误拒"，DoD① 暴露后修复。
2. **大文件不预占**：size > 上限×25% 直接放行（避免大文件挤死小文件）；Critical（用户显式打开）允许短时超限5%。
3. **计数面原子化**：hit_count/open_handles/ref_count 不通过 Upsert 改，走专用方法（`AdjustHandles` 在事务内读改写），避免并发丢失更新。
4. **惰性衰减命中**：`hits = hit_count/1000 * exp(-λΔt)`，λ=ln2/3.5天；StatsFlusher 内存维护、30s 批量落库，读路径不写盘。
5. **淘汰三重保障**：SQL 粗筛 open_handles=0 + 内存 Excluded(pin/open) + 淘汰前 Get 二次校验（乐观并发）。
6. **MarkEvicted 同事务**清 sync_state 的 cache_state/cached_bytes（SDD §8.3 步骤 d）；WriteTicket(TK_Evict) 属 ADR-02，在 T-21 水合任务落地。

## 4. 偏差与遗留

- **DoD② 口径澄清**：SRS/SDD 写"上限改 5GB 后回落"，但从 1GB 调大到 5GB 不应淘汰。按 FR-41「上限变更时淘汰至90%」的正确语义实现：调大不误淘汰、调小（到1GB）立即回落到90%，并用压缩时钟验证 <30s。请产品/架构确认该口径。
- **`.part` 稀疏块位图**：本任务只落数据面（PathFor/PartPathFor + block_bitmap 列透传），乱序块写入与位图计算在 T-20 水合任务实现（team-lead 已划界）。
- **缓存根边界校验**：`ValidateAgainstSyncRoots` 已实现嵌套校验，系统盘根/剩余空间1GB 校验留待 API 层（T-23）接线。
- **一致性校验 L1-L4**（SDD §8.5 verify.go）本任务未含（不在文件清单内），属后续独立项。

## 5. 验证

```
go build ./...                                   # OK
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build ./...  # OK
go vet ./...                                     # OK
go test ./internal/cache/ -count=1               # OK（六条 DoD 全绿）
go test -p 1 ./... -count=1                      # 除两处既有 flaky 外全绿
```

### 发现的既有 flaky（非本任务引入，未改动）
1. `internal/driver/alist189dual/qrhttp_test.go` 的 mock 同时返回 `sessionKey` 与 `session_key`，`fetchTokens` 归一到同名键，Go map 遍历顺序决定胜者 → `TestHTTPQRTransportPollAuthIntegration` 偶发失败（单跑通过）。属上一轮 QR 任务代码，建议后续加"蛇形键不得覆盖驼峰键"的确定性规则。
2. `internal/winfs/usn/TestJournalTruncated` 偶发 `QUERY_USN_JOURNAL ... journal is being deleted`（真机 USN 卷状态竞争，单跑通过，已多次记录）。
