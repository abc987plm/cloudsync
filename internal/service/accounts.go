// accounts.go：账号生命周期（创建校验 → 行 + 凭证分离存储 → 删除级联）。

package service

import (
	"context"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// AccountRequest 是创建/更新账号的请求（凭证字段绝不进索引库，只进 secrets.dat）。
type AccountRequest struct {
	DriveID     string            `json:"driveId"`
	Alias       string            `json:"alias"`
	Settings    map[string]string `json:"settings"`
	Credentials map[string]string `json:"credentials"`
	// AuthSessionID 非空表示从授权会话取凭证（openapi POST /accounts 已定义
	// authSessionId；扫码授权完成后前端只传会话 ID，凭证不出浏览器更不出 API）。
	AuthSessionID string `json:"authSessionId,omitempty"`
}

// AccountDTO 是账号的对外形态（含能力与配额，绝不含凭证）。
type AccountDTO struct {
	model.Account
	Capability model.Capability `json:"capability"`
}

// CreateAccount 创建账号：驱动先做一次真实 Init（连通性/凭证校验），
// 通过才落库——宁可创建失败，也不要落一个"看起来加上了其实连不上"的死账号。
func (s *Service) CreateAccount(ctx context.Context, req AccountRequest) (*AccountDTO, error) {
	// 授权会话收口（authSessionId）：会话内凭证优先于请求体，别名请求优先。
	// 会话未授权、已过期或驱动不匹配时 fail fast，绝不落"看起来能用"的死账号。
	if req.AuthSessionID != "" {
		st, err := s.authSessionForAccount(req.AuthSessionID, req.DriveID)
		if err != nil {
			return nil, err
		}
		req.DriveID = st.driveID
		if req.Alias == "" {
			req.Alias = st.alias
		}
		req.Credentials = mergeMap(st.credentials, req.Credentials)
		req.Settings = mergeMap(st.settings, req.Settings)
	}
	if _, ok := s.reg.Get(req.DriveID); !ok {
		return nil, model.E(model.CodeDriverUnsupported, "未知驱动：%s（可用驱动见 /drivers）", req.DriveID)
	}
	if err := model.ValidateAccountAlias(req.Alias); err != nil {
		return nil, err
	}
	if _, err := s.opt.Store.Accounts().GetByAlias(ctx, req.Alias); err == nil {
		return nil, model.E(model.CodeParamAliasDuplicate, "别名 %q 已被占用", req.Alias)
	}
	meta, _ := s.reg.Get(req.DriveID)
	id := newAccountID()

	cfg := model.AccountConfig{
		AccountID:   id,
		DriveID:     req.DriveID,
		Alias:       req.Alias,
		Settings:    orEmpty(req.Settings),
		Credentials: orEmpty(req.Credentials),
	}
	d, err := s.reg.New(ctx, cfg)
	if err != nil {
		return nil, err // Init 失败：不落库，用户改完重试
	}

	// 驱动镜像（accounts.drive_id 的外键目标，必须先于账号行写入）。
	if err := s.opt.Store.UpsertDrive(ctx, req.DriveID, meta.Meta.Name, meta.Meta.Version, meta.Caps); err != nil {
		_ = d.Close()
		return nil, err
	}

	acc := &model.Account{
		ID: id, DriveID: req.DriveID, Alias: req.Alias,
		Status: model.AccountNormal, Nickname: req.Alias,
	}
	if err := s.opt.Store.Accounts().Create(ctx, acc); err != nil {
		_ = d.Close()
		return nil, err
	}
	if err := s.saveSettings(ctx, id, cfg.Settings); err != nil {
		return nil, err
	}
	if err := s.opt.Secrets.Put(id, cfg.Credentials); err != nil {
		_ = s.opt.Store.Accounts().Delete(ctx, id)
		_ = d.Close()
		return nil, err
	}
	caps := d.Capability()
	_ = s.opt.Store.Accounts().UpdateCaps(ctx, id, &caps, nowMillis())

	// 配额尽力而为：拿不到不影响账号可用性（只影响容量显示）。
	if q, qErr := d.Quota(ctx, ""); qErr == nil {
		_ = s.opt.Store.Accounts().UpdateQuota(ctx, id, q)
		acc.QuotaTotal, acc.QuotaUsed, acc.QuotaFetchedAt = q.Total, q.Used, nowMillis()
	}

	s.mu.Lock()
	s.drivers[id] = d
	s.mu.Unlock()
	// 授权会话只在账号成功落盘后销毁（失败保留，用户可改别名重试）。
	s.consumeAuthSession(req.AuthSessionID)
	return &AccountDTO{Account: *acc, Capability: caps}, nil
}

// mergeMap 合并两张配置表：base 先写入，override 同键覆盖（返回新 map）。
func mergeMap(base, override map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(override))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range override {
		out[k] = v
	}
	return out
}

// ListAccounts 列出全部账号（含能力快照）。
func (s *Service) ListAccounts(ctx context.Context) ([]AccountDTO, error) {
	accs, err := s.opt.Store.Accounts().List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]AccountDTO, 0, len(accs))
	for i := range accs {
		dto := AccountDTO{Account: accs[i]}
		if d, err := s.Driver(ctx, accs[i].ID); err == nil {
			dto.Capability = d.Capability()
		}
		out = append(out, dto)
	}
	return out, nil
}

// GetAccount 取单个账号。
func (s *Service) GetAccount(ctx context.Context, id string) (*AccountDTO, error) {
	acc, err := s.opt.Store.Accounts().Get(ctx, id)
	if err != nil {
		return nil, err
	}
	dto := &AccountDTO{Account: *acc}
	if d, err := s.Driver(ctx, id); err == nil {
		dto.Capability = d.Capability()
	}
	return dto, nil
}

// UpdateAccount 更新别名/配置/凭证：重建驱动实例并重新校验。
//
// 失败时保留旧实例与旧配置（更新是原子的：要么全成功，要么当没发生）。
func (s *Service) UpdateAccount(ctx context.Context, id string, req AccountRequest) (*AccountDTO, error) {
	acc, err := s.opt.Store.Accounts().Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if req.Alias != "" && req.Alias != acc.Alias {
		if err := model.ValidateAccountAlias(req.Alias); err != nil {
			return nil, err
		}
		if _, err := s.opt.Store.Accounts().GetByAlias(ctx, req.Alias); err == nil {
			return nil, model.E(model.CodeParamAliasDuplicate, "别名 %q 已被占用", req.Alias)
		}
		acc.Alias = req.Alias
	}

	// 合并语义：请求里给的字段覆盖旧值，没给的保留。
	settings, _ := s.loadSettings(ctx, acc)
	creds := s.opt.Secrets.Get(id)
	for k, v := range orEmpty(req.Settings) {
		settings[k] = v
	}
	for k, v := range orEmpty(req.Credentials) {
		creds[k] = v
	}

	cfg := model.AccountConfig{
		AccountID: id, DriveID: acc.DriveID, Alias: acc.Alias,
		Settings: settings, Credentials: creds,
	}
	d, err := s.reg.New(ctx, cfg)
	if err != nil {
		return nil, err // 校验失败：旧实例未动
	}
	if err := s.saveSettings(ctx, id, settings); err != nil {
		_ = d.Close()
		return nil, err
	}
	if err := s.opt.Secrets.Put(id, creds); err != nil {
		_ = d.Close()
		return nil, err
	}
	s.dropDriver(id)
	s.mu.Lock()
	s.drivers[id] = d
	s.mu.Unlock()
	if err := s.opt.Store.Accounts().UpdateAlias(ctx, id, acc.Alias); err != nil {
		return nil, err
	}
	if err := s.opt.Store.Accounts().UpdateStatus(ctx, id, model.AccountNormal, ""); err != nil {
		return nil, err
	}
	return s.GetAccount(ctx, id)
}

// DeleteAccount 删除账号：行 + 配置 + 凭证 + 驱动实例一起清（孤儿凭证等于泄漏的密码）。
//
// M1 不级联取消传输任务（FK ON DELETE CASCADE 会清 transfer_tasks 行，
// 引擎读不到任务自然跳过；内存队列里的残留 ID 在 runTask 里被状态检查拦下）。
func (s *Service) DeleteAccount(ctx context.Context, id string) error {
	if _, err := s.opt.Store.Accounts().Get(ctx, id); err != nil {
		return err
	}
	s.dropDriver(id)
	if err := s.opt.Store.Accounts().Delete(ctx, id); err != nil {
		return err
	}
	_ = s.opt.Store.Settings().Delete(ctx, id, settingsScope)
	if err := s.opt.Secrets.Delete(id); err != nil {
		return err
	}
	return nil
}

// TestAccount 做一次轻量连通性探测（驱动能力探测会顺带校验凭证）。
func (s *Service) TestAccount(ctx context.Context, id string) error {
	d, err := s.Driver(ctx, id)
	if err != nil {
		return err
	}
	acc, err := s.opt.Store.Accounts().Get(ctx, id)
	if err != nil {
		return err
	}
	caps, err := d.Probe(ctx, "")
	if err != nil {
		_ = s.opt.Store.Accounts().UpdateStatus(ctx, id, model.AccountNetworkError, err.Error())
		return err
	}
	_ = s.opt.Store.Accounts().UpdateCaps(ctx, id, &caps, nowMillis())
	if q, qErr := d.Quota(ctx, ""); qErr == nil {
		_ = s.opt.Store.Accounts().UpdateQuota(ctx, id, q)
		acc.QuotaFetchedAt = nowMillis()
	}
	return s.opt.Store.Accounts().UpdateStatus(ctx, id, model.AccountNormal, "")
}

// ListDrivers 返回驱动目录（供账号添加页）。
func (s *Service) ListDrivers() []driver.Meta {
	return s.reg.List()
}

// orEmpty 防 nil map。
func orEmpty(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

// nowMillis 当前毫秒。
func nowMillis() int64 { return nowFn() }
