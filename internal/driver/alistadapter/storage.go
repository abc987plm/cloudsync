// SPDX-License-Identifier: AGPL-3.0-or-later
// 本文件承载"账号配置 → alist model.Storage"的内存合成。
//
// 上游 alist 把存储配置持久化在 gorm/DB 里（op.MustSaveDriverStorage 回写）；
// 本项目改为：账号配置与凭证由自家 store 承载（secrets.dat 加密），每次
// Init 时在内存合成一份 model.Storage 喂给驱动 —— 必须放内存而不落盘的理由：
// 凭证是敏感数据，alist 的 Addition 是明文 JSON，落盘等于绕过 DPAPI。
//
// 字段注入顺序（后者覆盖前者）：
//  1. Addition 结构体的默认值（GetAddition() 的 JSON 序列化）；
//  2. cfg.Settings 的同名键（非敏感配置，明文存库）—— 只覆盖 Addition
//     里**已存在**的字段，避免把 typo 注入成驱动不认识的新字段；
//  3. cfg.Credentials 的别名键（敏感凭证，DPAPI 加密）—— 别名表见
//     credKeyAliases；凭据最后注入，保证优先级最高。
package alistadapter

import (
	"encoding/json"

	"github.com/cloudsync/drive/internal/model"
	alistdriver "github.com/cloudsync/drive/third_party/alist/core/driver"
	alistmodel "github.com/cloudsync/drive/third_party/alist/core/model"
	alistop "github.com/cloudsync/drive/third_party/alist/core/op"
)

// credKeyAliases 是本项目凭据键 → alist Addition 常见 json 字段的别名表。
//
// 本项目统一用 user/pass/cookie 三键；alist 生态里字段名五花八门
// （username/password/cookie…），别名表把差异收敛在一处。
var credKeyAliases = []struct {
	credKey     string
	additionKey string
}{
	{credKey: "user", additionKey: "username"},
	{credKey: "username", additionKey: "username"},
	{credKey: "pass", additionKey: "password"},
	{credKey: "password", additionKey: "password"},
	{credKey: "cookie", additionKey: "cookie"},
	// 天翼扫码接入（P0 六轮）：扫码确认产出的 189pc 会话 token（驼峰键）
	// → 189pc Addition 的 snake_case 字段，Init 预置后跳过密码登录。
	{credKey: "sessionKey", additionKey: "session_key"},
	{credKey: "sessionSecret", additionKey: "session_secret"},
	{credKey: "accessToken", additionKey: "access_token"},
	{credKey: "refreshToken", additionKey: "refresh_token"},
	{credKey: "loginName", additionKey: "login_name"},
}

// BuildStorage 在内存合成 alist model.Storage。
//
// 参数：
//   - driverID：alist 侧的驱动名（driver.Config().Name，如 "189CloudPC"）；
//   - mountPath：全局唯一挂载点（alist 用它做缓存键），用虚拟路径
//     "/drive/account" 形态保证跨驱动不撞；
//   - addition：目标驱动的 Addition 模板（drv.GetAddition()）；
//   - cfg：账号配置（Settings + Credentials）。
func BuildStorage(driverID, mountPath, accountID string, addition alistdriver.Additional, cfg model.AccountConfig) (alistmodel.Storage, error) {
	// 1) Addition 模板 → map（保留字段默认值与类型信息）。
	raw, err := json.Marshal(addition)
	if err != nil {
		return alistmodel.Storage{}, model.E(model.CodeSysInternal, "序列化 Addition 模板失败: %v", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return alistmodel.Storage{}, model.E(model.CodeSysInternal, "解析 Addition 模板失败: %v", err)
	}
	// 2) 非敏感 Settings：只覆盖 Addition 已存在的字段（防 typo 注入）。
	for k, v := range cfg.Settings {
		if _, ok := fields[k]; ok && v != "" {
			fields[k] = v
		}
	}
	// 3) 敏感凭证：别名覆盖，优先级最高。
	for _, a := range credKeyAliases {
		if _, ok := fields[a.additionKey]; !ok {
			continue
		}
		if v, ok := cfg.Credentials[a.credKey]; ok && v != "" {
			fields[a.additionKey] = v
		}
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return alistmodel.Storage{}, model.E(model.CodeSysInternal, "序列化 Addition 失败: %v", err)
	}
	return alistmodel.Storage{
		MountPath: mountPath,
		Driver:    driverID,
		Status:    alistop.WORK,
		Addition:  string(out),
	}, nil
}
