// SPDX-License-Identifier: AGPL-3.0-or-later
// space.go —— 双空间 resolver 与家庭云只读强制点（T-37 M4，SDD §5.3.4（4）（5））。
//
// 双空间路径映射（三段式，组名不进路径）：
//
//	space_id:    personal | family          （稳定，DB 用）
//	path_segment: 个人云 | 家庭云             （虚拟路径第 3 段，恒定）
//	display_name: 个人云 | 家庭云（${group}）  （UI 可变；组名绝不进 rel_path）
//
// 家庭云只读（P0 裁决）四重强制点（缺一即视为 P0 缺陷）：
//  1. 能力声明：spaceCapsFold 折叠（capability.go）→ UI 禁用按钮；
//  2. 本文件 GuardWrite：传输引擎 SubmitTask 前的本地拦截（云端请求数 = 0，验收⑤）；
//  3. 挂载层：mode 强制 ro（mount 装配在 service 层读 Spaces() 的 Readonly 位）；
//  4. 同步盘方向校验：PARAM_FAMILY_RO（sync 引擎 ValidateDirection，增量设计 §7.6.1）。
package alist189dual

import (
	"context"
	"strings"

	"github.com/cloudsync/drive/internal/model"
)

// WriteOps 是家庭云本地拦截的 10 类写操作清单（验收⑤，与 driver.Driver 的
// 写面一一对应；每一类在门面层全部本地拦截，云端请求数必须为 0）。
var WriteOps = []string{
	"Upload",              // ① 整文件上传
	"CreateUploadSession", // ② 创建分片会话
	"ResumeUploadSession", // ③ 恢复分片会话
	"PutPart",             // ④ 上传分片
	"CompleteUpload",      // ⑤ 完成上传
	"AbortUpload",         // ⑥ 中止上传
	"Mkdir",               // ⑦ 建目录
	"Move",                // ⑧ 移动/重命名
	"Copy",                // ⑨ 复制
	"Delete",              // ⑩ 删除
}

// ResolveSpaces 枚举双空间（个人云恒在；家庭云 Optional）。
//
// active 是当前生效协议面（家庭云枚举优先走 189pc 的 Family 导出包装；
// 降级态走 web 面——家庭云浏览在 web 协议同样可用）。familyGroup 是
// display_name 的组名模板填充值（空 = 用模板原文）。
//
// parent_cloud_id 不由 List 推导（§5.3.4（4）禁止项）——它是 account_spaces
// 表的持久列，由 service 层在空间落库时写入；本函数只产出 SpaceInfo 声明面。
func ResolveSpaces(ctx context.Context, active *protocolFace, familyGroup string) ([]model.SpaceInfo, error) {
	specs := spaceSpecs()
	out := make([]model.SpaceInfo, 0, len(specs))
	for _, sp := range specs {
		info := model.SpaceInfo{
			SpaceSpec: sp,
			State:     model.SpaceStateOK,
			Quota:     model.UnknownQuota(),
		}
		if sp.ID == SpaceIDFamily {
			info.DisplayName = fillFamilyGroup(sp.DisplayName, familyGroup)
			// 家庭云 Optional：底层枚举失败（无家庭组/接口变更）→ 不可用态，
			// 不报错——个人云必须照常工作（验收②「互不干扰」的前提）。
			if active != nil && !familyAvailable(ctx, active) {
				info.State = model.SpaceStateUnavailable
				info.StateDetail = "家庭空间不可用（无家庭组或枚举失败）"
			}
		}
		out = append(out, info)
	}
	return out, nil
}

// fillFamilyGroup 填充 display_name 的 ${group} 模板（组名可变、不进路径）。
func fillFamilyGroup(display, group string) string {
	return strings.ReplaceAll(display, "${group}", group)
}

// familyAvailable 判断底层是否可枚举家庭云（一次轻量 Stat 探测）。
//
// 为什么用 Stat 而不是 List：Stat 只取根元数据，响应体最小（风控预算 §5.3.4（8））。
func familyAvailable(ctx context.Context, face *protocolFace) bool {
	if face == nil || face.drv == nil {
		return false
	}
	_, err := face.drv.Stat(ctx, model.CloudPath{Drive: DriveID, RelPath: SegmentFamily})
	return err == nil
}

// GuardWrite 是家庭云写操作的本地拦截（验收⑤，四重强制点第 2 点）。
//
// 返回 PERM_READONLY（子码 space_readonly）——调用方在触碰底层 face 之前调用，
// 保证「云端请求数 = 0」。readonly 空间之外（个人云）恒放行。
func GuardWrite(spaceID string, readonly bool) error {
	if spaceID == SpaceIDFamily || readonly {
		return model.E(model.CodePermReadonly, "家庭空间内你的角色为只读（space_readonly）")
	}
	return nil
}

// SpaceForWrite 取写操作目标路径的空间与只读判定（两个路径取更严的一个：
// Move/Copy 的源与目标任一在家庭云即拦截）。
func SpaceForWrite(paths ...model.CloudPath) (spaceID string, err error) {
	for _, p := range paths {
		sid, _, perr := spaceOfPath(p.RelPath)
		if perr != nil {
			return "", perr
		}
		if sid == SpaceIDFamily {
			return sid, GuardWrite(sid, false)
		}
		spaceID = sid
	}
	if spaceID == "" {
		spaceID = SpaceIDPersonal
	}
	return spaceID, nil
}
