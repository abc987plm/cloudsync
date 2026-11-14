// 本文件承载假驱动的"元信息与会话级"方法（Meta/Init/Close/Capability/Probe/Spaces/AuthFlow/Quota/AuthProbe）。

package mock

import (
	"context"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// ---- Driver 实现 ----

// Meta 实现 driver.Driver。
func (d *Driver) Meta() driver.Meta { return Descriptor().Meta }

// Init 实现 driver.Driver。
func (d *Driver) Init(ctx context.Context, cfg model.AccountConfig) error {
	if err := d.inject(ctx, "Init"); err != nil {
		return err
	}
	if cfg.AccountID == "" {
		return model.E(model.CodeParamInvalid, "mock: 缺少 accountId")
	}
	d.mu.Lock()
	d.cfg = cfg
	d.mu.Unlock()
	return nil
}

// Close 实现 driver.Driver。
func (d *Driver) Close() error {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	return nil
}

// Capability 实现 driver.Driver。
func (d *Driver) Capability() model.Capability {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.caps
}

// Probe 实现 driver.Driver。
func (d *Driver) Probe(ctx context.Context, spaceID string) (model.Capability, error) {
	if err := d.inject(ctx, "Probe"); err != nil {
		return model.Capability{}, err
	}
	return d.Capability(), nil
}

// Spaces 实现 driver.Driver。
func (d *Driver) Spaces(ctx context.Context) ([]model.SpaceInfo, error) {
	if err := d.inject(ctx, "Spaces"); err != nil {
		return nil, err
	}
	caps := d.Capability()
	if len(caps.Spaces) == 0 {
		return []model.SpaceInfo{{
			SpaceSpec: model.SpaceSpec{
				ID: "root", Kind: model.SpacePersonal, DisplayName: "根目录",
				PathSegment: "根目录", QuotaScoped: true,
			},
			State: model.SpaceStateOK,
			Quota: d.quota,
		}}, nil
	}
	out := make([]model.SpaceInfo, 0, len(caps.Spaces))
	for _, s := range caps.Spaces {
		state := model.SpaceStateOK
		if s.Readonly {
			state = model.SpaceStateReadonly
		}
		if s.Hidden {
			state = model.SpaceStateHidden
		}
		out = append(out, model.SpaceInfo{SpaceSpec: s, State: state, Quota: d.quota})
	}
	return out, nil
}

// AuthFlow 实现 driver.Driver：BasicAuth 直接成功。
func (d *Driver) AuthFlow(ctx context.Context, req driver.AuthRequest) (driver.AuthSession, error) {
	if err := d.inject(ctx, "AuthFlow"); err != nil {
		return driver.AuthSession{}, err
	}
	if req.Kind != model.AuthKindBasicAuth {
		return driver.AuthSession{}, model.E(model.CodeDriverUnsupported,
			"mock 仅支持 BasicAuth，收到 %s", req.Kind)
	}
	return driver.AuthSession{
		SessionID:   "mock-session",
		ExpiresAt:   d.now().Add(10 * time.Minute),
		Status:      model.AuthAuthorized,
		Credentials: map[string]string{"user": req.Extra["user"], "pass": req.Extra["pass"]},
		Settings:    map[string]string{"root": req.Extra["root"]},
		Nickname:    "Mock 账号",
	}, nil
}

// Quota 实现 driver.Driver。
func (d *Driver) Quota(ctx context.Context, spaceID string) (model.Quota, error) {
	if err := d.inject(ctx, "Quota"); err != nil {
		return model.Quota{}, err
	}
	return d.quota, nil
}

// AuthProbe 实现 driver.Driver。
func (d *Driver) AuthProbe(ctx context.Context) (*model.AuthProbeResult, error) {
	if err := d.inject(ctx, "AuthProbe"); err != nil {
		return nil, err
	}
	return &model.AuthProbeResult{Verdict: model.ProbeOK, HTTPStatus: 200}, nil
}

// List 实现 driver.Driver。
