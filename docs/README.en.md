# CloudSync Drive

> A Windows desktop tool for multi-cloud aggregation, sync drives, and local cache placeholders

CloudSync Drive is a local daemon written in Go. It aggregates multiple cloud accounts into a unified virtual file tree, provides two-way sync, content caching and placeholder files, and exposes every operation through a local HTTP API and an embedded Web UI. The front end requires no build step, and the deliverable is a single executable.

- **License**: [AGPL-3.0-or-later](../LICENSE)
- **Chinese version**: [README.md](../README.md)
- **Target platform**: Windows 10/11 x64 (the core is pure Go and can be compiled and unit-tested on Linux/macOS)
- **Module path**: `github.com/cloudsync/drive`
- **Go version**: 1.25+

---

## Feature Status

Status markers: **[Implemented]** engineering closed with test anchors · **[Partial]** data plane in place, full path pending · **[Planned]** not started.

| Capability | Status | Notes |
|---|---|---|
| Local daemon, single-instance lock, config migration | [Implemented] | Graceful shutdown; forward-compatible `config.json` schema |
| Encrypted credential storage | [Implemented] | `%APPDATA%\CloudSyncDrive\secrets.dat` |
| WebDAV driver | [Implemented] | The real driver used for M1 end-to-end acceptance |
| Tianyi Cloud Drive (189) driver | [Implemented] | Dual-protocol fallback + dual spaces; real-account acceptance pending |
| mock driver | [Implemented] | Unit tests, contract tests, and UI demo |
| Driver catalog candidates | [Implemented] | 76 metadata stubs, searchable but not connectable |
| File browse / upload / download / delete / move / copy / search | [Implemented] | Dangerous operations require a second-step confirmation |
| Sync drive and conflict handling | [Implemented] | 20 end-to-end scenarios + full state-machine coverage |
| Content cache data plane | [Implemented] | Cache policies `hybrid` / `lru` / `lfu` |
| Dual placeholder implementation | [Implemented] | Native CfAPI + L1 fallback, runtime adaptation on cold start |
| Transfer engine | [Partial] | Queue, upload, download, and resumable transfer present; chunk planner / standalone gate not split out |
| Long-running stability | [Planned] | Only a 1-hour proportional smoke test so far; 72-hour run not executed |
| WinFsp drive letter mounting | [Partial] | Mounting works in the single `CGO_ENABLED=0` binary (no MinGW needed); mount / readdir / unmount / 8 concurrent volumes pass automated checks — Explorer presentation and 24h stability still need a real-machine window |
| Cache / mount HTTP APIs | [Implemented] | All 14 contract operations (`/cache/*` ×7 + `/mounts/*` ×7) wired up |
| Auto-start / four-state tray / Shell badge | [Planned] | Config fields reserved; Windows-side implementation not landed |
| Weiyun / S3 drivers | [Planned] | Not integrated |

By contract coverage: **88 of 95 operations are reachable**, 2 are equivalent implementations, and 5 are pending (1 M4 authentication, 4 M5 completion). By task coverage: of 44 valid tasks, 30 are complete, 5 partial, and 9 not started. See [`开发进度.md`](../开发进度.md).

---

## Quick Start

### 1. Build

```bash
# PowerShell script (recommended; injects version/commit/build time)
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build.ps1 -Version 0.3.0

# Or use Make (install make on Windows yourself; targets only forward to the script above)
make build VERSION=0.3.0
```

The binary lands at `dist/cloudsync.exe`. `CGO_ENABLED=0` is the default, so MinGW is not required.

You can also run from source in the foreground: `go run ./cmd/cloudsync`.

### 2. Run

```powershell
dist\cloudsync.exe --log-console
```

Open <http://127.0.0.1:5244> in a browser to see the embedded Web UI. It has six tabs: Files, Accounts, Drivers, Sync Drive, Transfers, and About.

Command-line options:

| Option | Description |
|---|---|
| `--config <path>` | Config file path; defaults to `%APPDATA%\CloudSyncDrive\config.json` |
| `--port <0-65535>` | Override the HTTP port; `0` means use the value from the config file |
| `--log-level <ERROR\|WARN\|INFO\|DEBUG>` | Override the log level |
| `--log-console` | Also write logs to the console (files only by default) |
| `--version` | Print version information and exit |
| `--self-test <duration>` | Run for the given duration after startup, then exit (self-test/CI) |

Exit codes: `0` success, `1` startup failure or another instance already running, `2` invalid arguments.

### 3. First Use

1. Open the **Accounts** tab in the UI and add a WebDAV or Tianyi Cloud Drive account;
2. Check driver status on the **Drivers** tab (catalog entries expose metadata only and cannot be connected to directly);
3. Create a sync root and configure its direction on the **Sync Drive** tab;
4. Watch the upload/download queue on the **Transfers** tab.

---

## Configuration

On first startup, if no config file exists, built-in defaults are used. `config.json` only holds values that **must be read before the service starts**; runtime settings live in the SQLite `settings` table.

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

Key fields:

- `port`: defaults to `5244`; when occupied, increments up to `portFallbackTries` times;
- `accessToken`: access-token switch for the local HTTP service; when enabled, API calls must carry a token;
- `cache.limitBytes`: 20 GiB by default; `policy` accepts `hybrid` / `lru` / `lfu`;
- `placeholder.mode`: `auto` (default, probes CfAPI capability on cold start), `cfapi`, `l1`, or `winfsp_junction`; the legacy `engine` field is migrated to `mode` once.

Runtime file locations:

| Purpose | Path |
|---|---|
| Bootstrap config | `%APPDATA%\CloudSyncDrive\config.json` |
| Encrypted credentials | `%APPDATA%\CloudSyncDrive\secrets.dat` |
| Index database | `%LOCALAPPDATA%\CloudSyncDrive\index.db` |
| Content cache | `%LOCALAPPDATA%\CloudSyncDrive\cache` |
| JSON-line logs | `%LOCALAPPDATA%\CloudSyncDrive\logs` |
| Crash dumps | `%LOCALAPPDATA%\CloudSyncDrive\crashes` |

On non-Windows platforms these fall back to XDG-style directories so CI can run pure-Go unit tests.

---

## HTTP API

[`openapi.yaml`](openapi.yaml) is the single authoritative contract: 81 paths, 95 operations, and 50 schemas. The service listens on `127.0.0.1:5244` by default; `GET /system/info` returns version and commit information.

The 2 operations still marked `M3 待实现` in the contract are not wired up yet (`POST /events/token` and `GET /audit`) and return a not-implemented response; check section 4 of [`开发进度.md`](../开发进度.md) before calling them. The 14 M3 cache/mount operations landed in engineering terms on 2026-12-02 and the three `/cache/verify` operations (FR-47 integrity-check job) landed on 2026-12-03, but **real-machine acceptance has not been executed** (see the T-20~T-23 criteria table in section 15 of [`开发规格文档.md`](开发规格文档.md)).

---

## Project Structure

```text
cmd/
  cloudsync/          daemon entry point (flags, signals, graceful shutdown)
  diag189/            Tianyi Cloud Drive diagnostic tool
internal/
  api/                HTTP handlers and routing
  app/                wiring and lifecycle
  authprobe/          cloud capability probing
  cache/              content cache data plane
  config/             bootstrap config loading, migration, validation
  driver/             driver abstraction, WebDAV, mock, alist adapter, Tianyi dual-protocol
  fs/ model/ store/   file model and SQLite index
  notify/ secret/     notifications and credential encryption
  sync/ transport/    sync engine and transfer queue
  version/ webui/     build-time version info, zero-build embedded UI
  winapi/ winfs/      Windows API, CfAPI, and L1 placeholders
scripts/              build, benchmark, admission, and license-compliance scripts
docs/                 SRS, SDD, OpenAPI, UAT manuals, reviews, and diagrams
third_party/alist/    trimmed alist driver code (AGPL-3.0-or-later)
```

---

## Development

```bash
make fmt          # gofmt
make vet          # go vet
make test         # go test -race -count=1 ./...
make lint         # lint checks (golangci-lint optional)
make deps-check   # assert the core layer has no cgo dependency (CI gate)
make bench        # Spike-3 storage benchmark
make ci           # fmt + vet + test + deps-check + build
```

License compliance gate: `powershell -File scripts/check-license-compat.ps1`. It checks the driver matrix, AGPL backfill assertions, the SPDX allowlist, and whether `NOTICE` has been generated. After the dependency closure or driver matrix changes, run `scripts/gen-notices.ps1` first and then pass the gate.

> Known gap: the 76 catalog metadata stubs introduced by T-40 have not yet been registered in `driver-provenance.yaml`, so `license-audit` currently reports one missing entry per stub. This is a ledger gap for drivers that are not integrated, and does not affect the compliance declarations of the integrated drivers.

Test baseline: 27 test packages all green, 145 `*_test.go` files. The `internal/usn` package occasionally hits a system-level journal race when the full suite runs in parallel; CI should run it serially.

---

## Documentation Index

| Document | Contents |
|---|---|
| [`README.md`](../README.md) | Chinese version of this document |
| [`软件需求说明书.md`](软件需求说明书.md) | SRS V1.0-R1, baseline functional/non-functional requirements, UAT criteria |
| [`增量PRD-驱动扩展.md`](增量PRD-驱动扩展.md) | Tianyi Cloud Drive extension requirements and decisions |
| [`开发规格文档.md`](开发规格文档.md) | SDD, the only coding authority, with task book and endpoint list |
| [`增量设计-驱动扩展.md`](增量设计-驱动扩展.md) | Driver abstraction v2, alist port, and schedule |
| [`增量设计-files组.md`](增量设计-files组.md) | File endpoint group design |
| [`openapi.yaml`](openapi.yaml) | Authoritative HTTP contract |
| [`CONTRACT-DELTA.md`](CONTRACT-DELTA.md) | Contract amendment ledger |
| [`评审报告-需求与规格交叉评审.md`](评审报告-需求与规格交叉评审.md) | Cross-review conclusions and remediation tracking |
| [`uat-m15-manual.md`](uat-m15-manual.md) / [`uat-m2-manual.md`](uat-m2-manual.md) | Real-machine manual acceptance checklists |
| [`driver-provenance.yaml`](driver-provenance.yaml) | Driver and dependency license source of truth |
| [`开发进度.md`](../开发进度.md) | Requirements vs. development status, with commit/line evidence |

---

## Known Limitations

- Drive letter mounting and the cache/mount APIs are not implemented, so WinFsp-related capabilities are unavailable;
- The `sort` / `order` / `state` / `type` parameters of `/files` are currently retained but have no effect;
- `tree` returns at most 1,000 entries per call; anything beyond that is only logged at debug level, and the contract has no cursor yet;
- The `hash` returned by WebDAV is an `ETag`, not a local md5 checksum;
- Builds made with `go run` or without `-ldflags` injection report `dev` from `--version`;
- Real-machine UAT (Tianyi account items) and the 72-hour stability run have not been executed.

---

## License

This project is licensed under the **GNU Affero General Public License v3.0 or later (AGPL-3.0-or-later)**. See [`LICENSE`](../LICENSE) for the full text.

- [`NOTICE`](../NOTICE) lists third-party component attribution and license information;
- Part of the driver code is derived from [alist](https://github.com/alist-org/alist) v3.66.0 (AGPL-3.0-or-later), trimmed with rewritten import prefixes; its source is available through this repository;
- AGPL section 13 requires that users interacting over a network be offered the complete corresponding source. This project is distributed as a local desktop application and remains open source under the AGPL.

---

## Acknowledgments

Thanks to the [alist](https://github.com/alist-org/alist) project for the driver foundation that made integrations such as Tianyi Cloud Drive possible.
