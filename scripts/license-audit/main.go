// SPDX-License-Identifier: LicenseRef-Proprietary
// license-audit：许可证 CI 门禁的执行器（T-36 / P1-07）。
//
// 职责（check-license-compat 的核心逻辑，PowerShell 只做薄封装）：
//  1. 读取 docs/driver-provenance.yaml（驱动与依赖的许可证事实源）；
//  2. 对照全局注册表（import webdav/alistadapter/mock 后自动注册）：
//     每个已注册驱动的 Provenance 必须在 YAML 有条目且 license/origin/host 一致；
//  3. 第三方派生驱动必须 AGPL-3.0-or-later 回填（P1-07）且带 SourceOffer；
//  4. 校验 vendored 树 third_party/alist 的 LICENSE 存在且为 AGPL；
//  5. 依赖闭包表：direct 依赖数量 ≤18（G2 最小依赖闭包断言）。
//
// 用法：go run ./scripts/license-audit [-check]
//
//	-check  校验模式：任何不一致以非零码退出（CI 用）
//	默认    报告模式：打印矩阵与差异（本地诊断用）
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/cloudsync/drive/internal/driver"

	// 驱动注册副作用：与生产二进制完全一致 —— all 是唯一注册点
	//（mock/webdav 经 init() 自注册），alist 派生驱动由装配层显式注册桩
	//（与生产 app 装配一致，见 RegisterStubs 的说明）。
	_ "github.com/cloudsync/drive/internal/driver/all"

	"github.com/cloudsync/drive/internal/driver/alistadapter"
)

// provenanceDoc 是 driver-provenance.yaml 的解析结果。
type provenanceDoc struct {
	// Drivers 是驱动条目（保持文件顺序）。
	Drivers []provEntry
	// Deps 是第三方依赖条目。
	Deps []depEntry
}

// driverOf 返回指定 ID 的条目指针（切片可寻址）。
func (d *provenanceDoc) driverOf(id string) *provEntry {
	for i := range d.Drivers {
		if d.Drivers[i].ID == id {
			return &d.Drivers[i]
		}
	}
	return nil
}

type provEntry struct {
	ID          string
	License     string
	Origin      string
	Host        string
	Upstream    string
	Pinned      string
	SourceOffer string
}

type depEntry struct {
	Name    string
	Version string
	License string
}

// 允许的 SPDX 集合（与 driver.License 枚举同源）。
var allowedSPDX = map[string]bool{
	"proprietary":            true,
	"MIT":                    true,
	"Apache-2.0":             true,
	"BSD-2-Clause":           true,
	"BSD-3-Clause":           true,
	"AGPL-3.0-or-later":      true,
	"LicenseRef-Proprietary": true,
}

func main() {
	check := flag.Bool("check", false, "校验模式（CI）")
	flag.Parse()

	failures := []string{}
	warnings := []string{}
	// 与生产装配一致：先注册 alist 派生驱动的元数据桩。
	if err := alistadapter.DefaultRegistryStubs(); err != nil {
		failures = append(failures, "元数据桩注册失败: "+err.Error())
	}
	doc := readProvenanceDoc("docs/driver-provenance.yaml")

	// ---- ① 注册表 ↔ YAML 交叉校验 ----
	for _, meta := range driver.Default().List() {
		entry := doc.driverOf(meta.ID)
		if entry == nil {
			failures = append(failures,
				fmt.Sprintf("驱动 %s 已注册但 driver-provenance.yaml 缺条目", meta.ID))
			continue
		}
		if string(meta.Provenance.License) != entry.License {
			failures = append(failures, fmt.Sprintf(
				"驱动 %s license 不一致: 注册表=%s yaml=%s", meta.ID, meta.Provenance.License, entry.License))
		}
		if string(meta.Provenance.Origin) != entry.Origin {
			failures = append(failures, fmt.Sprintf(
				"驱动 %s origin 不一致: 注册表=%s yaml=%s", meta.ID, meta.Provenance.Origin, entry.Origin))
		}
		if string(meta.Provenance.Host) != entry.Host {
			failures = append(failures, fmt.Sprintf(
				"驱动 %s host 不一致: 注册表=%s yaml=%s", meta.ID, meta.Provenance.Host, entry.Host))
		}
		if !allowedSPDX[entry.License] {
			failures = append(failures,
				fmt.Sprintf("驱动 %s 使用非白名单 SPDX: %s", meta.ID, entry.License))
		}
		// P1-07：第三方派生必须 AGPL 回填 + SourceOffer。
		if entry.Origin == "third_party" {
			if entry.License != "AGPL-3.0-or-later" {
				failures = append(failures, fmt.Sprintf(
					"驱动 %s 是第三方派生但许可证不是 AGPL-3.0-or-later（P1-07 回填缺失）", meta.ID))
			}
			if entry.SourceOffer == "" {
				failures = append(failures,
					fmt.Sprintf("驱动 %s 缺 sourceOffer（AGPL 合规要求）", meta.ID))
			}
			if entry.Upstream == "" || entry.Pinned == "" {
				failures = append(failures,
					fmt.Sprintf("驱动 %s 缺 upstream/pinned（溯源断链）", meta.ID))
			}
		}
	}

	// ---- ② YAML 中不存在的驱动（漂移警告）----
	known := map[string]bool{}
	for _, meta := range driver.Default().List() {
		known[meta.ID] = true
	}
	for i := range doc.Drivers {
		if id := doc.Drivers[i].ID; !known[id] {
			warnings = append(warnings, fmt.Sprintf(
				"driver-provenance.yaml 有条目但未注册（可能是元数据桩未启用）: %s", id))
		}
	}

	// ---- ③ vendored 树 LICENSE 校验 ----
	if b, err := os.ReadFile(filepath.Join("third_party", "alist", "LICENSE")); err != nil {
		failures = append(failures, "third_party/alist/LICENSE 缺失")
	} else if !strings.Contains(strings.ToUpper(string(b)), "AGPL") {
		failures = append(failures, "third_party/alist/LICENSE 不含 AGPL 字样")
	}

	// ---- ④ 直接依赖闭包 ≤18 ----
	if len(doc.Deps) > 18 {
		failures = append(failures, fmt.Sprintf(
			"直接依赖 %d 个超过 G2 断言上限 18", len(doc.Deps)))
	}
	for _, d := range doc.Deps {
		if !allowedSPDX[d.License] {
			failures = append(failures,
				fmt.Sprintf("依赖 %s 使用非白名单 SPDX: %s", d.Name, d.License))
		}
	}

	// ---- 输出 ----
	out := map[string]any{
		"drivers":  driver.Default().Count(),
		"deps":     len(doc.Deps),
		"failures": failures,
		"warnings": warnings,
	}
	raw, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(raw))
	if *check && len(failures) > 0 {
		os.Exit(1)
	}
}

// ---- 极简 YAML 解析（只认本项目受控格式，见 driver-provenance.yaml 头注）----

var (
	reDriverID = regexp.MustCompile(`^\s*-\s*id:\s*(\S+)`)
	reKey      = regexp.MustCompile(`^\s*([a-zA-Z]+):\s*(\S.*)?$`)
	reDepName  = regexp.MustCompile(`^\s*-\s*name:\s*(\S+)`)
)

// readProvenanceDoc 解析受控格式的 YAML。
// 支持的 schema（缩进两空格，字段顺序无关）：
//
//	drivers:
//	  - id: webdav
//	    license: MIT
//	    origin: self
//	    host: main
//	dependencies:
//	  - name: github.com/x/y
//	    version: v1.2.3
//	    license: MIT
func readProvenanceDoc(path string) provenanceDoc {
	doc := provenanceDoc{}
	f, err := os.Open(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "无法打开 %s: %v\n", path, err)
		os.Exit(1)
	}
	defer f.Close()

	inDeps := false
	var cur *provEntry
	var curDep *depEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "-") {
			// 顶层键：drivers / dependencies。
			inDeps = strings.HasPrefix(trimmed, "dependencies")
			cur, curDep = nil, nil
			continue
		}
		if inDeps {
			if m := reDepName.FindStringSubmatch(line); m != nil {
				doc.Deps = append(doc.Deps, depEntry{Name: m[1]})
				curDep = &doc.Deps[len(doc.Deps)-1]
				continue
			}
			if curDep != nil {
				if m := reKey.FindStringSubmatch(line); m != nil && m[1] == "version" {
					curDep.Version = m[2]
				} else if m := reKey.FindStringSubmatch(line); m != nil && m[1] == "license" {
					curDep.License = m[2]
				}
			}
			continue
		}
		if m := reDriverID.FindStringSubmatch(line); m != nil {
			doc.Drivers = append(doc.Drivers, provEntry{ID: m[1]})
			cur = &doc.Drivers[len(doc.Drivers)-1]
			continue
		}
		if cur != nil {
			if m := reKey.FindStringSubmatch(line); m != nil {
				switch m[1] {
				case "license":
					cur.License = m[2]
				case "origin":
					cur.Origin = m[2]
				case "host":
					cur.Host = m[2]
				case "upstream":
					cur.Upstream = m[2]
				case "pinned":
					cur.Pinned = m[2]
				case "sourceOffer":
					cur.SourceOffer = m[2]
				}
			}
		}
	}
	return doc
}
