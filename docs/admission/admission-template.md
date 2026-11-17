# 准入评审记录（Admission Review）模板
#
# 每个进入 third_party/ 的第三方树必须有一份按本模板填写的
# docs/admission/<name>.md，并通过 scripts/check-admission.ps1。
# 本文件是模板，不参与校验。

# <name> 准入评审记录

- **日期**：YYYY-MM-DD
- **评审人**：（姓名 / 角色）
- **上游**：<URL> @ <tag>
- **许可证**：<SPDX>
- **准入目的**：一句话说明为什么引入（对应 SDD 任务号）

## 1. 许可证合规

- [ ] 上游 LICENSE 与声明的 SPDX 一致
- [ ] 许可证在白名单内（MIT / Apache-2.0 / BSD-2 / BSD-3 / AGPL-3.0-or-later）
- [ ] AGPL 组件：sourceOffer 地址可访问，对应源码与二进制同步发布
- [ ] NOTICE 已重新生成（scripts/gen-notices.ps1）

## 2. 供应链安全

- [ ] 版本以 immutable ref 锁定（tag 或 commit），记录在 PROVENANCE.yaml
- [ ] 拉取通道与校验和记录（go.sum / proxy 校验）
- [ ] 直接依赖闭包数不突破 G2 断言（≤18）

## 3. 裁剪与改动

- [ ] 裁剪清单（prune-manifest）完整，keep 闭包编译通过
- [ ] 全部改动属于 PROVENANCE.yaml 声明的白名单类别
- [ ] 未修改上游逻辑；语义适配全部落在适配层（alistadapter）

## 4. 架构约束

- [ ] import 反向校验通过（scripts/check-alist-import.ps1）
- [ ] 适配层 mock 契约测试全绿（不发真实网络请求）
- [ ] 元数据桩首屏预算实测达标（≈8ms / ≤80KB）

## 5. 运行风险

- [ ] 接入方式分类（AccessMode）与风险等级（RiskLevel）已声明
- [ ] UI 角标需求已登记（RiskHigh 必须展示「受限接入」）

## 结论

（批准 / 有条件批准（列出条件）/ 驳回（列出原因））
