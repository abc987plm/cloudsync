// Package secret 实现凭证的静态加密存储（T-09，SRS NFR 安全条目：DPAPI）。
//
// 原则：**凭证永远不进 SQLite**（索引库可能被用户拷走排障），而是存到
// 数据目录下的 secrets.dat，Windows 上整文件经 DPAPI（CryptProtectData）
// 加密——密钥由当前用户 + 本机派生，拷到别的机器/用户名下无法解密。
//
// 非 Windows（CI 的 ubuntu job）：降级为明文 JSON 并在加载时打 WARN，
// 保证测试可跑、生产（Windows 优先）走 DPAPI。
package secret
