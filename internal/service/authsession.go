// SPDX-License-Identifier: AGPL-3.0-or-later
// authsession.go：授权会话的 service 层状态机（POST/GET /auth/sessions 的后端）。
//
// 设计要点：
//   - HTTP 是"启动会话 → 多次 GET 查状态"模型，驱动侧的 RunQRSession 是
//     一次性阻塞编排，不能直接复用；service 持有 driver.AuthPoller 句柄
//     （等价于持有 transport），每次 Poll 只推进一步。
//   - 会话表用独立 authMu（不与 drivers 锁竞争）；每个会话另有 pollMu，
//     保证并发 Poll 只消费一次确认态（第二个请求看到终态直接返回）。
//   - 敏感面（Credentials/Settings/QRImagePNG 原文）只存内存会话，绝不进
//     对外 AuthSession 视图；落库由 CreateAccount 经 DPAPI 完成。
package service

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// authSessionTTL 是无 ExpiresAt 声明驱动的兜底会话有效期。
const authSessionTTL = 10 * time.Minute

// authSessionState 是一条进行中的授权会话（内存态，不落库）。
type authSessionState struct {
	id              string // 对外 sessionId（uuid，跨驱动唯一）
	driverSessionID string // 驱动侧会话句柄（快照 transport 恒 snap-token）
	driveID         string
	alias           string
	authKind        model.AuthKind
	inst            driver.Driver // 授权专用驱动实例（未 Init，仅 AuthFlow/Poll/Close）
	poller          driver.AuthPoller
	// pollMu 保证同一会话的确认态只被消费一次（并发 GET 不重复领凭证）。
	pollMu sync.Mutex
	// 会话状态与结果凭证（受 Service.authMu 保护）。
	session     driver.AuthSession
	credentials map[string]string
	settings    map[string]string
	nickname    string
	createdAt   time.Time
	expiresAt   time.Time
}

// publicView 返回可安全出 API 的会话视图（敏感字段一律不带出）。
func (s *authSessionState) publicView() *driver.AuthSession {
	return &driver.AuthSession{
		SessionID: s.id,
		QRContent: s.session.QRContent,
		ExpiresAt: s.expiresAt,
		Status:    s.session.Status,
		Nickname:  s.nickname,
		// QRImagePNG / Credentials / Settings 均 json:"-" 且此处不赋值。
	}
}

// StartAuthSession 启动一次授权会话：
// 取驱动 Factory 创建未 Init 实例 → AuthFlow → 登记会话表 → 返回公开视图。
//
// 敏感字段（二维码 PNG、凭证）留在内存会话里，API 响应只带 qrContent 文本
// 与 sessionId；handler 另从会话内取 PNG 编成 openapi 的 qrPngBase64。
func (s *Service) StartAuthSession(ctx context.Context, driveID, alias string,
	extra map[string]string) (*driver.AuthSession, error) {

	desc, ok := s.reg.Get(driveID)
	if !ok {
		return nil, model.E(model.CodeCloudNotFound, "未知驱动: %s", driveID)
	}
	if desc.MetadataOnly || desc.Factory == nil {
		return nil, model.E(model.CodeDriverUnsupported,
			"驱动 %s 仅有元数据桩，不支持授权接入", driveID)
	}
	kind := driverAuthKind(desc, extra)
	inst := desc.Factory()
	if inst == nil {
		return nil, model.E(model.CodeSysInternal, "驱动 %s 的工厂返回 nil", driveID)
	}
	var flow driver.AuthSession
	// 授权调用同样走 SafeCall（SDD §4.4 C1）：驱动 AuthFlow 里的 panic
	// 一律转 DRIVER_PANIC，不许带走守护进程。
	if err := driver.SafeCall(func() error {
		var ferr error
		flow, ferr = inst.AuthFlow(ctx, driver.AuthRequest{
			Kind: kind, Alias: alias, Extra: extra,
		})
		return ferr
	}); err != nil {
		_ = inst.Close()
		return nil, err
	}

	now := time.Now()
	id := uuid.NewString()
	expires := flow.ExpiresAt
	if expires.IsZero() || !expires.After(now) {
		expires = now.Add(authSessionTTL)
	}
	st := &authSessionState{
		id:              id,
		driverSessionID: flow.SessionID,
		driveID:         driveID,
		alias:           alias,
		authKind:        kind,
		inst:            inst,
		poller:          pollerOf(inst),
		session:         flow,
		credentials:     copyMap(flow.Credentials),
		settings:        copyMap(flow.Settings),
		nickname:        flow.Nickname,
		createdAt:       now,
		expiresAt:       expires,
	}
	// AuthFlow 直接返回 authorized（如 mock BasicAuth）时不需要 poller，
	// 驱动实例由 FinishAuthSession 创建账号后释放。
	s.authMu.Lock()
	if s.authSessions == nil {
		s.authSessions = make(map[string]*authSessionState, 4)
	}
	s.purgeExpiredLocked(now)
	s.authSessions[id] = st
	s.authMu.Unlock()
	return st.publicView(), nil
}

// PollAuthSession 单步推进授权状态；终态（authorized/denied/expired/failed）
// 直接返回缓存结果，不再调用驱动（防止重复消费确认态）。
func (s *Service) PollAuthSession(ctx context.Context, sessionID string) (*driver.AuthSession, error) {
	now := time.Now()
	s.authMu.Lock()
	if s.authSessions == nil {
		s.authSessions = make(map[string]*authSessionState, 4)
	}
	// 目标会话先判过期（AUTH_EXPIRED 401），再清理其他会话——
	// 否则被清理后与"未知会话"不可区分（404）。
	st := s.authSessions[sessionID]
	targetExpired := st != nil && (now.After(st.expiresAt) || st.session.Status == model.AuthExpired)
	if targetExpired {
		delete(s.authSessions, sessionID)
		if st.inst != nil {
			_ = st.inst.Close()
		}
	}
	s.purgeExpiredLocked(now)
	st = s.authSessions[sessionID]
	s.authMu.Unlock()
	if st == nil {
		if targetExpired {
			return nil, model.E(model.CodeAuthExpired, "授权会话已过期，请重新发起")
		}
		return nil, model.E(model.CodeCloudNotFound, "授权会话不存在或已过期: %s", sessionID)
	}

	st.pollMu.Lock()
	defer st.pollMu.Unlock()

	s.authMu.Lock()
	status := st.session.Status
	if status == model.AuthExpired || now.After(st.expiresAt) {
		delete(s.authSessions, sessionID)
		s.authMu.Unlock()
		return nil, model.E(model.CodeAuthExpired, "授权会话已过期，请重新发起")
	}
	if isAuthTerminal(status) {
		view := st.publicView()
		s.authMu.Unlock()
		return view, nil
	}
	s.authMu.Unlock()

	if st.poller == nil {
		return nil, model.E(model.CodeDriverUnsupported,
			"驱动 %s 不支持会话式授权轮询", st.driveID)
	}
	var next driver.AuthSession
	if err := driver.SafeCall(func() error {
		var perr error
		next, perr = st.poller.PollAuth(ctx, st.driverSessionID)
		return perr
	}); err != nil {
		return nil, err
	}
	s.authMu.Lock()
	st.session.Status = next.Status
	if next.Status == model.AuthAuthorized {
		// 确认态凭证只保存在内存会话，API 视图永不回显。
		st.credentials = copyMap(next.Credentials)
		st.settings = copyMap(next.Settings)
		st.nickname = next.Nickname
	}
	view := st.publicView()
	s.authMu.Unlock()
	return view, nil
}

// AuthSessionQRPng 取会话内的二维码 PNG（供 API 编成 openapi 的
// qrPngBase64 字段；本方法只被 handler 调用，不进入业务层数据流）。
func (s *Service) AuthSessionQRPng(sessionID string) []byte {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	st := s.authSessions[sessionID]
	if st == nil || len(st.session.QRImagePNG) == 0 {
		return nil
	}
	return append([]byte(nil), st.session.QRImagePNG...)
}

// FinishAuthSession 是授权会话的收口：把会话内凭证经 CreateAccount 加密
// 落盘（CreateAccount 内部做 DPAPI 存储 + 驱动 Init 校验 + 会话销毁）。
func (s *Service) FinishAuthSession(ctx context.Context, sessionID, alias string) (*AccountDTO, error) {
	return s.CreateAccount(ctx, AccountRequest{AuthSessionID: sessionID, Alias: alias})
}

// authSessionForAccount 供 CreateAccount 读取会话凭证（合并优先级：
// 会话内凭证 > 请求显式凭证；别名取请求值优先）。
func (s *Service) authSessionForAccount(sessionID, driveID string) (*authSessionState, error) {
	if sessionID == "" {
		return nil, nil
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	st := s.authSessions[sessionID]
	if st == nil {
		return nil, model.E(model.CodeCloudNotFound, "授权会话不存在或已过期: %s", sessionID)
	}
	if st.session.Status != model.AuthAuthorized {
		return nil, model.E(model.CodeAuthInvalidGrant, "授权尚未完成: %s", sessionID)
	}
	if driveID != "" && driveID != st.driveID {
		return nil, model.E(model.CodeParamInvalid,
			"授权会话属于驱动 %s，不能用于 %s", st.driveID, driveID)
	}
	return st, nil
}

// consumeAuthSession 账号创建成功后销毁会话并释放驱动实例（幂等）。
func (s *Service) consumeAuthSession(sessionID string) {
	if sessionID == "" {
		return
	}
	s.authMu.Lock()
	st := s.authSessions[sessionID]
	delete(s.authSessions, sessionID)
	s.authMu.Unlock()
	if st != nil && st.inst != nil {
		_ = st.inst.Close()
	}
}

// purgeExpiredLocked 清理过期会话（调用方持 authMu）；释放相关驱动实例。
func (s *Service) purgeExpiredLocked(now time.Time) {
	for id, st := range s.authSessions {
		if now.After(st.expiresAt) {
			delete(s.authSessions, id)
			if st.inst != nil {
				_ = st.inst.Close()
			}
		}
	}
}

// driverAuthKind 选择授权方式：extra["authKind"] 显式指定优先，否则取
// 驱动 Meta.AuthKinds 的第一项（天翼 = QRCode，mock = BasicAuth）。
func driverAuthKind(desc driver.Descriptor, extra map[string]string) model.AuthKind {
	if raw := extra["authKind"]; raw != "" {
		for _, k := range desc.Meta.AuthKinds {
			if string(k) == raw {
				return k
			}
		}
	}
	if len(desc.Meta.AuthKinds) > 0 {
		return desc.Meta.AuthKinds[0]
	}
	return model.AuthKindBasicAuth
}

// pollerOf 把驱动实例适配为 AuthPoller（未实现的驱动在 Poll 时报
// DRIVER_UNSUPPORTED；AuthFlow 直接 authorized 的场景无需 poller）。
func pollerOf(d driver.Driver) driver.AuthPoller {
	p, _ := d.(driver.AuthPoller)
	return p
}

func isAuthTerminal(status model.AuthStatus) bool {
	switch status {
	case model.AuthAuthorized, model.AuthDenied, model.AuthExpired, model.AuthFailed:
		return true
	default:
		return false
	}
}

func copyMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
