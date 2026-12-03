# CloudSync Drive

> 多云盘聚合 + 同步盘 + 本地缓存占位的 Windows 桌面工具

CloudSync Drive 是一个以 Go 编写的本地守护进程：把多个云盘账号聚合成统一的虚拟文件树，提供双向同步、内容缓存与占位文件能力，并通过本地 HTTP API 与内嵌 Web UI 暴露所有操作。前端零构建，产物是单个可执行文件。

- **许可证**：[AGPL-3.0-or-later](LICENSE)
- **English**：[README.en.md](docs/README.en.md)
- **目标平台**：Windows 10/11 x64（核心层为纯 Go，可在 Linux/macOS 上编译与运行单测）
- **模块路径**：`github.com/cloudsync/drive`
- **Go 版本**：1.25+

---

## 功能现状

状态标记：**[已实现]** 工程闭环并有测试锚点 · **[部分]** 数据面已落地、完整链路待补 · **[规划中]** 尚未启动。

| 能力 | 状态 | 说明 |
|---|---|---|
| 本地守护进程、单实例锁、配置迁移 | [已实现] | 优雅退出；`config.json` schema 向前兼容 |
| 凭证加密存储 | [已实现] | `%APPDATA%\CloudSyncDrive\secrets.dat` |
| WebDAV 驱动 | [已实现] | M1 端到端验收所依赖的真实驱动 |
| 天翼云盘（189）驱动 | [已实现] | 双协议降级 + 双空间；真机账号验收待执行 |
| mock 驱动 | [已实现] | 单测、契约测试与 UI 演示 |
| 驱动目录候选池 | [已实现] | 76 个元数据桩，可检索但不可连接 |
| 文件浏览 / 上传 / 下载 / 删除 / 移动 / 复制 / 搜索 | [已实现] | 危险操作带二次确认流 |
| 同步盘与冲突处理 | [已实现] | 20 组端到端场景 + 状态机全覆盖 |
| 内容缓存数据面 | [已实现] | 缓存策略 `hybrid` / `lru` / `lfu` |
| 占位文件双实现 | [已实现] | CfAPI 原生 + L1 回退，冷启动运行时自适应 |
| 传输引擎 | [部分] | 队列、上传、下载、断点续传在；分片计划/独立闸门未拆包 |
| 长稳运行 | [规划中] | 当前仅 1 小时等比冒烟，72 小时未执行 |
| WinFsp 盘符挂载 | [部分] | 单产物即可挂载（`CGO_ENABLED=0`，无需 MinGW）；挂载/列举/卸载/8 卷并发已自动化通过，Explorer 呈现与 24h 长稳待真机 |
| 缓存 / 挂载 HTTP API | [已实现] | 14 条契约操作（`/cache/*` 7 + `/mounts/*` 7）已接通 |
| 开机自启 / 托盘四态 / Shell 角标 | [规划中] | 配置字段已预留，Windows 侧实现未落地 |
| 微云 / S3 驱动 | [规划中] | 尚未接入 |

按契约口径：95 个操作中 **88 个可达**、2 个等价实现、5 个待实现（M4 鉴权 1 / M5 补齐 4）。任务口径：44 个有效任务中完成 30、部分 5、未启动 9。详见 [`开发进度.md`](开发进度.md)。

---

## 快速开始

### 1. 构建

```bash
# PowerShell 脚本（推荐，自动注入版本/commit/构建时间）
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build.ps1 -Version 0.3.0

# 或使用 Make（Windows 需自行安装 make；目标仅转发到上面的脚本）
make build VERSION=0.3.0
```

产物位于 `dist/cloudsync.exe`。默认 `CGO_ENABLED=0`，无需 MinGW。

也可以直接前台运行源码：`go run ./cmd/cloudsync`。

### 2. 启动

```powershell
dist\cloudsync.exe --log-console
```

浏览器打开 <http://127.0.0.1:5244>，即可看到内嵌 Web UI。页面包含文件、账号、驱动、同步盘、传输、关于六个标签。

命令行参数：

| 参数 | 说明 |
|---|---|
| `--config <路径>` | 指定配置文件，默认 `%APPDATA%\CloudSyncDrive\config.json` |
| `--port <0-65535>` | 覆盖 HTTP 端口；`0` 表示使用配置文件的值 |
| `--log-level <ERROR\|WARN\|INFO\|DEBUG>` | 覆盖日志级别 |
| `--log-console` | 日志同时输出到控制台（默认仅写文件） |
| `--version` | 打印版本信息后退出 |
| `--self-test <时长>` | 启动后运行指定时长即退出，用于自检/CI |

退出码：`0` 正常，`1` 启动失败或已有实例在运行，`2` 参数错误。

### 3. 首次使用

1. 打开 UI 的**账号**页，添加一个 WebDAV 或天翼云盘账号；
2. 在**驱动**页确认驱动状态（候选池中的条目仅展示元数据，不可直接连接）；
3. 在**同步盘**页创建同步根并配置同步方向；
4. 在**传输**页查看上传/下载队列。

---

## 配置

首次启动时若配置文件不存在，程序使用内置默认值。`config.json` 只保存**服务启动前就要读取**的项；运行期设置存放在 SQLite 的 `settings` 表中。

```json
{
  "schema": 1,
  "providerId": "9f2c1a44-7b31-4c8e-a12d-5e713b90cc11",
  "port": 5244,
  "portFallbackTries": 20,
  "accessToken": { "enabled": false, "value": "" },
  "cache": { "root": "", "limitBytes": 21474836480, "policy": "hybrid" },
  "log": { "level": "INFO", "maxSizeMB": 10, "maxFiles": 5 },
  "placeholder": { "engine": "cfapi", "cfapiFallback": "winfsp_junction", "mode": "auto" },
  "startup": { "autoStart": true, "startDelaySec": 5, "minimizeToTray": true },
  "advanced": { "longPath": true, "experimentalDelta": false }
}
```

关键字段：

- `port`：默认 `5244`，端口被占用时按 `portFallbackTries` 次尝试递增；
- `accessToken`：本地 HTTP 服务的访问令牌开关，启用后 API 需要携带令牌；
- `cache.limitBytes`：默认 20 GiB；`policy` 可选 `hybrid` / `lru` / `lfu`；
- `placeholder.mode`：`auto`（默认，冷启动探测 CfAPI 能力后自适应）、`cfapi`、`l1`、`winfsp_junction`；旧字段 `engine` 会一次性迁移到 `mode`。

运行期文件位置：

| 用途 | 路径 |
|---|---|
| 引导配置 | `%APPDATA%\CloudSyncDrive\config.json` |
| 加密凭证 | `%APPDATA%\CloudSyncDrive\secrets.dat` |
| 索引数据库 | `%LOCALAPPDATA%\CloudSyncDrive\index.db` |
| 内容缓存 | `%LOCALAPPDATA%\CloudSyncDrive\cache` |
| JSON 行日志 | `%LOCALAPPDATA%\CloudSyncDrive\logs` |
| 崩溃转储 | `%LOCALAPPDATA%\CloudSyncDrive\crashes` |

非 Windows 平台会退化为 XDG 风格目录，便于 CI 跑纯 Go 单测。

---

## HTTP API

以 [`docs/openapi.yaml`](docs/openapi.yaml) 为唯一权威契约：81 个 path、95 个 operation、50 个 schema。服务默认监听 `127.0.0.1:5244`，`GET /system/info` 可读取版本与提交信息。

契约中标注 `M3 待实现` 的 2 个操作尚未接通（`POST /events/token` + `GET /audit`），调用会返回未实现响应；调用前请对照 `开发进度.md` 第 4 节的待实现清单。M3 缓存与挂载的 14 条操作已于 2026-12-02 工程落地、`/cache/verify` 三条（FR-47 完整性校验作业）于 2026-12-03 落地，但**真机验收未执行**（见 `开发规格文档.md` §15 的 T-20~T-23 判据表）。

---

## 项目结构

```text
cmd/
  cloudsync/          守护进程入口（参数解析、信号与优雅退出）
  diag189/            天翼云盘诊断工具
internal/
  api/                HTTP handler 与路由
  app/                装配与生命周期
  authprobe/          网盘能力探测
  cache/              内容缓存数据面
  config/             引导配置读取、迁移与校验
  driver/             驱动抽象层、WebDAV、mock、alist 适配与天翼双协议
  fs/ model/ store/   文件模型、SQLite 索引
  notify/ secret/     通知与凭证加密
  sync/ transport/    同步引擎与传输队列
  version/ webui/     编译期版本信息、零构建内嵌 UI
  winapi/ winfs/      Windows API、CfAPI 与 L1 占位
scripts/              构建、基准、准入与许可证合规脚本
docs/                 SRS、SDD、OpenAPI、UAT 手册、评审与架构图
third_party/alist/    裁剪后的 alist 驱动代码（AGPL-3.0-or-later）
```

---

## 开发

```bash
make fmt          # gofmt
make vet          # go vet
make test         # go test -race -count=1 ./...
make lint         # lint 检查（golangci-lint 可选）
make deps-check   # 断言核心层不依赖 cgo 包（CI 门禁）
make bench        # Spike-3 存储基准
make ci           # fmt + vet + test + deps-check + build
```

许可证合规门禁：`powershell -File scripts/check-license-compat.ps1`。它会校验驱动矩阵、`AGPL` 回填断言、SPDX 白名单与 `NOTICE` 是否生成。依赖闭包或驱动矩阵变化后，先运行 `scripts/gen-notices.ps1` 再过门禁。

> 已知待补：T-40 引入的 76 个候选池元数据桩尚未登记到 `driver-provenance.yaml`，`license-audit` 当前会逐条报缺项。这是未接入驱动的台账缺口，不影响已接入驱动的合规声明。

测试基线：27 个测试包全绿，145 个 `*_test.go`。`internal/usn` 包在并发全量运行时偶发系统级 journal 竞争，CI 建议串行执行。

---

## 文档索引

| 文档 | 内容 |
|---|---|
| [`软件需求说明书.md`](docs/软件需求说明书.md) | SRS V1.0-R1，基线功能与非功能需求、UAT 判据 |
| [`增量PRD-驱动扩展.md`](docs/增量PRD-驱动扩展.md) | 天翼云盘扩展需求与裁决 |
| [`开发规格文档.md`](docs/开发规格文档.md) | SDD，唯一编码依据，含任务书与端点清单 |
| [`增量设计-驱动扩展.md`](docs/增量设计-驱动扩展.md) | 驱动抽象 v2、alist 移植与排期 |
| [`增量设计-files组.md`](docs/增量设计-files组.md) | 文件端点组设计 |
| [`openapi.yaml`](docs/openapi.yaml) | HTTP 契约唯一权威 |
| [`CONTRACT-DELTA.md`](docs/CONTRACT-DELTA.md) | 契约增补台账 |
| [`评审报告-需求与规格交叉评审.md`](docs/评审报告-需求与规格交叉评审.md) | 交叉评审结论与整改追踪 |
| [`uat-m15-manual.md`](docs/uat-m15-manual.md) / [`uat-m2-manual.md`](docs/uat-m2-manual.md) | 真机人工验收清单 |
| [`driver-provenance.yaml`](docs/driver-provenance.yaml) | 驱动与依赖许可证事实源 |
| [`开发进度.md`](开发进度.md) | 需求与开发现状对照，带 commit/行号证据 |

---

## 已知限制

- 盘符挂载与缓存/挂载 API 尚未实现，因此 WinFsp 相关能力不可用；
- `/files` 的 `sort` / `order` / `state` / `type` 参数当前保留但不生效；
- `tree` 单次最多返回 1000 条，超出只写 debug 日志，契约暂无 cursor；
- WebDAV 下发的 `hash` 实为 `ETag` 口径，不可当作本地 md5 校验和；
- 通过 `go run` 或未经 `-ldflags` 注入的构建，`--version` 显示 `dev`；
- 真机 UAT（天翼账号相关项）与 72 小时长稳尚未执行。

---

## 许可证

本项目采用 **GNU Affero General Public License v3.0 或更高版本（AGPL-3.0-or-later）**。完整条款见 [`LICENSE`](LICENSE)。

- [`NOTICE`](NOTICE) 列出第三方组件的归属与许可证信息；
- 部分驱动代码派生自 [alist](https://github.com/alist-org/alist) v3.66.0（AGPL-3.0-or-later），已裁剪并重写 import 前缀，源码可通过本仓库获取；
- AGPL 第 13 条要求：若通过网络与用户交互，须向用户提供完整对应源码。本项目以本地桌面程序形态分发，仍按 AGPL 开源。

---

## 致谢

感谢 [alist](https://github.com/alist-org/alist) 项目提供的驱动实现基础，使天翼云盘等驱动的接入成为可能。
