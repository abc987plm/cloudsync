# alist 准入评审记录

- **日期**：2026-02-06
- **评审人**：T-36（工程实现随附评审，team-lead 终审）
- **上游**：https://github.com/alist-org/alist @ v3.66.0
- **许可证**：AGPL-3.0-or-later
- **准入目的**：以最小裁剪 vendored 的方式复用 alist 的网盘驱动实现
  （M1.5 先接天翼 189/189pc），替代逐驱动逆向重写（对应 SDD §15 T-36）。

## 1. 许可证合规

- [x] 上游 LICENSE 与声明的 SPDX 一致（AGPL-3.0-or-later，见 third_party/alist/LICENSE）
- [x] 许可证在白名单内
- [x] AGPL 组件：sourceOffer = https://github.com/cloudsync/drive，vendored 树随仓库发布
- [x] NOTICE 已重新生成（scripts/gen-notices.ps1，驱动 3 个 + 依赖 16 个）

## 2. 供应链安全

- [x] 版本以 tag v3.66.0 锁定（PROVENANCE.yaml pinnedVersion）
- [x] 拉取通道 goproxy.cn（GitHub 直连被网络代理拦截），go.sum 校验和在位
- [x] 直接依赖闭包 16 个 ≤ 18 断言（license-audit -check 实测）

## 3. 裁剪与改动

- [x] 裁剪清单 alist-prune-manifest.yaml：20 包最小闭包，编译通过
- [x] 改动类别：module_path_rewrite / prune / conf_freeze / internal_dir_rename /
      minimal_op / gorm_model_prune（PROVENANCE.yaml modifications 全量声明）
- [x] 未修改上游逻辑；op_minimal.go 是唯一新增实现（签名对齐上游，见文件头注）

## 4. 架构约束

- [x] check-alist-import.ps1 PASS（third_party/alist 仅被 alistadapter 引用）
- [x] mock 契约测试全绿（adapter/errmap/obj/conf/storage/stub，无真实网络请求）
- [x] 元数据桩首屏实测 26.6µs / 矩阵 < 80KB（远低于 8ms/80KB 预算）

## 5. 运行风险

- [x] 189：AccessCookieWeb + RiskMedium；189pc：AccessPrivateClient + RiskMedium
- [x] RiskMedium 不触发「受限接入」角标（RiskHigh 才触发）；matrix 已声明

## 结论

有条件批准：条件为本轮 vendored 树与 PROVENANCE/prune-manifest 一同提交，
后续任何对树的改动必须先更新 PROVENANCE.yaml 的 modifications 再动代码。
