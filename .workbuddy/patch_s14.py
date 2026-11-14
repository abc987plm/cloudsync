# -*- coding: utf-8 -*-
"""SDD §14 文件清单补齐增量文件（P0-01 / P1-15 / 幂等表 store / 确认流 / 回收站 / delta）"""
p = 'docs/开发规格文档.md'
s = open(p, encoding='utf-8').read()


def rep(o, n, c=1):
    global s
    assert s.count(o) == c, (s.count(o), o[:70])
    s = s.replace(o, n)


# 1) cmd/：准入检查器 + 批量导入生成器
rep('''│  └─ csdcli/
│     └─ main.go                                160    开发期 CLI（健康检查/触发对账/导出诊断包）''',
    '''│  ├─ csdcli/
│  │  ├─ main.go                                160    开发期 CLI（健康检查/触发对账/导出诊断包）
│  │  └─ admission.go                           220    【T-42】驱动准入检查器（FR-1J 八项逐项结论）
│  └─ gen-imports/
│     └─ main.go                                180    【T-44】按 yaml 生成驱动注册桩 + 元数据桩（§5.2）''')

# 2) model/：凭证策略
rep('''│  │  ├─ account.go                             180    Account/Quota/AuthKind''',
    '''│  │  ├─ account.go                             240    Account/Quota/AuthKind/CredentialPolicy（§18-Q16）''')

# 3) store：迁移 v2 + 新表
rep('''│  │  │  ├─ migrations/0001_init.sql            340    §7.2 全量 DDL''',
    '''│  │  │  ├─ migrations/0001_init.sql            340    §7.2 全量 DDL
│  │  │  ├─ migrations/0002_driver_matrix.sql   220    【T-35】多空间/探测/驱动来源/幂等键等增量列''')
rep('''│  │  │  └─ search.go                           180    前缀 + FTS5''',
    '''│  │  │  ├─ search.go                           180    前缀 + FTS5（LIMIT 5000，§7.3）
│  │  │  ├─ idempotency.go                      160    §7.2 第 17 张表：幂等键读写/过期清理
│  │  │  ├─ spaces.go                           180    【T-35】多空间（SpaceSpec 落库）
│  │  │  ├─ authprobes.go                       140    【T-39】探测记账（间隔/失败连击/验证码窗口）
│  │  │  └─ driversources.go                    160    【T-36】驱动来源与许可证（/compliance/source 数据源）''')

# 4) driver/：safecall + mock + 增量驱动
rep('''│  │  ├─ registry.go                            180    注册表 + 能力矩阵''',
    '''│  │  ├─ registry.go                            220    注册表 + 能力矩阵 + 三级分级（core/optional/experimental）
│  │  ├─ safecall.go                            120    【T-35】panic 隔离（DRIVER_PANIC / 连续 3 次熔断）
│  │  ├─ mock/driver.go                         380    全接口 mock（单测/契约桩，含多空间与 panic 注入）''')

# 5) sync/：delta + trash + 同步根校验
rep('''│  │  └─ deadletter.go                          180''',
    '''│  │  └─ deadletter.go                          180
│  │  ├─ delta/
│  │  │  ├─ deltasource.go                      180    【T-35】DeltaSource 接口（provider / snapshot 两实现共用 reconcile 分支）
│  │  │  └─ snapshot.go                         300    【T-35】SnapshotDelta：扫描式对账（分支②）
│  │  ├─ trash.go                               240    §9.5 回收站 .cloudsync-trash/（跨卷 copy→verify→rename）
│  │  └─ syncroot.go                            260    同步根校验：嵌套/系统目录/大小写冲突/家庭云方向（§7.6.1）''')

# 6) api/：确认流 + 驱动/合规 handler
rep('''│  │  ├─ dto.go                                 420    请求/响应结构''',
    '''│  │  ├─ dto.go                                 480    请求/响应结构
│  │  ├─ confirm.go                             220    【P0-04】ConfirmChallenge：ImpactDigest/签发/校验/作废
│  │  ├─ idempotency.go                         180    【P1-14】Idempotency-Key 中间件（重放返回首次结果）''')
rep('''│  │  └─ handlers_settings.go                   260''',
    '''│  │  ├─ handlers_settings.go                   260
│  │  ├─ handlers_drivers.go                    260    /drivers/{id}、reset-breaker、capability-matrix
│  │  └─ handlers_compliance.go                 120    /compliance/source（AGPL 义务 O-3 机器可读入口）''')

# 7) 新增内部包：authprobe / pluginhost
rep('''│  ├─ diag/''',
    '''│  ├─ authprobe/
│  │  ├─ loop.go                                220    【T-39】探测循环（15min，仅活跃账号）
│  │  ├─ policy.go                              160    间隔自适应/退避/暂停
│  │  └─ classify.go                            220    探测结论 7 分类（含 PANIC/PROTOCOL_CHANGED 判定）
│  ├─ pluginhost/                               —      【T-42】P1：社区驱动宿主（manifest/沙箱/npipe，MVP 不实现）
│  ├─ diag/''')

# 8) 目录树末尾：third_party + installer + scripts 新增
rep('''└─ scripts/
   ├─ dev.ps1                                   120    一键起后端+前端 dev server
   ├─ build.ps1                                 120    cgo 构建 + 版本注入
   ├─ package.ps1                               140    Inno Setup 打包 + 签名
   └─ bench-store.ps1                            80    Spike-3 基准脚本''',
    '''├─ third_party/
│  └─ alist/                                   ≈6,800  【T-36】最小闭包（AGPL-3.0-or-later，含 LICENSE/NOTICE/PROVENANCE.yaml）
├─ installer/
│  ├─ cloudsync.iss                            180    Inno Setup 脚本（含卸载段）
│  ├─ uninstall.ps1                            120    【T-45】静默卸载（保留用户数据）
│  └─ uninstall_gui.ps1                        160    【T-45】卸载向导（可选保留配置）
└─ scripts/
   ├─ dev.ps1                                   120    一键起后端+前端 dev server
   ├─ build.ps1                                 140    cgo 构建 + 版本注入
   ├─ package.ps1                               180    Inno Setup 打包 + 签名
   ├─ bench-store.ps1                            80    Spike-3 基准脚本
   ├─ sync-alist.ps1                            120    【T-36】alist 最小闭包同步 + 差异清单
   ├─ gen-notices.ps1                           100    【T-36】生成 NOTICE/PROVENANCE
   ├─ check-license-compat.ps1                  120    【T-36】许可证兼容性 CI 门禁（AGPL 回填校验）
   ├─ bench-install-size.ps1                     80    【T-41】安装体积基线
   ├─ bench-startup.ps1                          90    【T-41】启动耗时基线
   ├─ bench-crash.ps1                            90    【T-41】崩溃/隔离基线
   ├─ api-check.py                              120    【§12.6】openapi 规模 + $ref + 清单 diff=0（CI 必跑）
   └─ api-diff.py                                60    【§12.6】§12.2 ↔ openapi 清单比对''')

open(p, 'w', encoding='utf-8', newline='\n').write(s)
print('ok')
