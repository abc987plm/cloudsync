// SPDX-License-Identifier: AGPL-3.0-or-later
// 本文件承载 alist 派生驱动的元数据桩注册（增量设计 §5.2）。
//
// §5.2 语义：**目录里能看到但点不动** —— 元数据桩只提供 Meta + Caps，
// 不提供 Factory（Registry.New 会拒事实例化并返回 DRIVER_UNSUPPORTED）。
// 这些驱动经由 alist 适配层（Host=alist_host）接入，代码来自 AGPL-3.0
// 上游，provenance 与许可证由 docs/driver-provenance.yaml 与
// third_party/alist/PROVENANCE.yaml 承载（CI 门禁 scripts/check-license-compat）。
//
// 首屏预算（验收 ≈8ms/≤80KB）：桩注册只做内存结构构造 + Validate，
// 基准测试 BenchmarkStubFirstScreen 钉住数字。
package alistadapter

import (
	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// AlistedUpstream 是 vendored alist 的上游标识（与 PROVENANCE.yaml 同源）。
const (
	AlistedUpstreamURL    = "https://github.com/alist-org/alist"
	AlistedUpstreamTag    = "v3.66.0"
	AlistedSourceOfferURL = "https://github.com/cloudsync/drive"
)

// DriverID189 / DriverID189PC 是元数据桩的驱动 ID（虚拟路径第 1 段）。
const (
	DriverID189   = "189"
	DriverID189PC = "189pc"
)

// stubVersion 是桩的展示版本（跟随上游 tag）。
const stubVersion = "3.66.0"

// Stub189 返回天翼云盘（Web 弱协议）的元数据桩描述。
func Stub189() driver.Descriptor {
	return stubDescriptor(DriverID189, "天翼云盘（Web）", model.AuthKindCookieString, "189Cloud")
}

// Stub189PC 返回天翼云盘 PC（强协议）的元数据桩描述。
func Stub189PC() driver.Descriptor {
	return stubDescriptor(DriverID189PC, "天翼云盘 PC", model.AuthKindBasicAuth, "189CloudPC")
}

// stubDescriptor 组装一个 alist_host 元数据桩。
func stubDescriptor(id, name string, auth model.AuthKind, alistName string) driver.Descriptor {
	meta := driver.Meta{
		ID:         id,
		Name:       name,
		Version:    stubVersion,
		AuthKinds:  []model.AuthKind{auth},
		SearchKeys: []string{"天翼", "云盘", "中国电信", "189", "alist"},
		RiskLevel:  model.RiskMedium,
		Homepage:   "https://cloud.189.cn/",
		Credential: model.CredentialPolicy{
			Kind:          model.CredSessionCookie,
			RequiresProbe: true,
		},
		Provenance: driver.Provenance{
			Origin:         driver.OriginThirdParty,
			License:        driver.LicenseAGPL3,
			UpstreamURL:    AlistedUpstreamURL,
			UpstreamCommit: AlistedUpstreamTag,
			Derived:        true,
			Host:           driver.HostAlistHost,
			SourceOffer:    AlistedSourceOfferURL,
		},
	}
	meta.Tier = driver.TierOptional
	meta.Category = driver.CategoryDomesticMain
	caps := DefaultCapability(meta)
	caps.DriveID = id
	caps.DriveVer = stubVersion
	caps.AccessMode = model.AccessCookieWeb
	if id == DriverID189PC {
		// 189PC 是模拟客户端的强协议。
		caps.AccessMode = model.AccessPrivateClient
	}
	return driver.Descriptor{
		Meta:         meta,
		Caps:         caps.Normalize(),
		MetadataOnly: true, // §5.2：只注册元数据桩，不提供 Factory
	}
}

// RegisterStubs 把 alist 派生驱动的元数据桩注册进注册表。
//
// T-37 起 "189" 由真实驱动（alist189dual，含 Factory）注册，本函数不再
// 注册其桩（重复注册会 panic）；Stub189() 保留为可独立调用的声明
// （测试与降级展示面使用）。Stub189PC（无 Factory 的展示桩）继续在此注册。
//
// 与 webdav 的 init() 自注册不同，本包不使用 init()：派生驱动默认
// 不参与首屏（是否纳入由 app 装配层显式调用），避免测试与工具链
// 引入本包时产生注册表副作用。
func RegisterStubs(r *driver.Registry) error {
	for _, d := range []driver.Descriptor{Stub189PC()} {
		if err := r.RegisterDescriptor(d); err != nil {
			return err
		}
	}
	return nil
}

// DefaultRegistryStubs 把桩注册进全局注册表（app 装配层调用）。
func DefaultRegistryStubs() error {
	return RegisterStubs(driver.Default())
}
