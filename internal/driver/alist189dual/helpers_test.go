// SPDX-License-Identifier: AGPL-3.0-or-later
// helpers_test.go —— alist189dual 测试基座（fake 面 / 注入时钟 / 计数器）。
package alist189dual

import (
	"context"
	"encoding/json"
	"io"
	"sync/atomic"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// baseTime 是注入时钟的基准。
var baseTime = time.Date(2026, 11, 17, 10, 0, 0, 0, time.FixedZone("+8", 8*3600))

// clockMut 是可推进的注入时钟（验收③④⑥ 的时延断言全走它，零 sleep）。
type clockMut struct{ cur time.Time }

func newClock() *clockMut               { return &clockMut{cur: baseTime} }
func (c *clockMut) Now() time.Time      { return c.cur }
func (c *clockMut) Add(d time.Duration) { c.cur = c.cur.Add(d) }

// dualFakeBase 是 Driver 的"全不支持"默认实现（测试面基座）。
type dualFakeBase struct{}

func (dualFakeBase) Meta() driver.Meta                               { return Descriptor().Meta }
func (dualFakeBase) Init(context.Context, model.AccountConfig) error { return nil }
func (dualFakeBase) Close() error                                    { return nil }
func (dualFakeBase) Capability() model.Capability {
	return capsWeb()
}
func (dualFakeBase) Probe(context.Context, string) (model.Capability, error) {
	return dualFakeBase{}.Capability(), nil
}
func (dualFakeBase) Spaces(context.Context) ([]model.SpaceInfo, error) { return nil, nil }
func (dualFakeBase) AuthFlow(context.Context, driver.AuthRequest) (driver.AuthSession, error) {
	return driver.AuthSession{}, model.ErrUnsupported
}
func (dualFakeBase) Quota(context.Context, string) (model.Quota, error) {
	return model.UnknownQuota(), nil
}
func (dualFakeBase) AuthProbe(context.Context) (*model.AuthProbeResult, error) {
	return &model.AuthProbeResult{Verdict: model.ProbeOK, HTTPStatus: 200}, nil
}
func (dualFakeBase) List(context.Context, model.CloudPath, model.Page) (*model.ListResult, error) {
	return &model.ListResult{}, nil
}
func (dualFakeBase) Stat(context.Context, model.CloudPath) (*model.CloudEntry, error) {
	return nil, model.ErrUnsupported
}
func (dualFakeBase) Delta(context.Context, model.DeltaCursor, model.DeltaBudget) (*model.DeltaResult, error) {
	return nil, model.ErrUnsupported
}
func (dualFakeBase) Mkdir(context.Context, model.CloudPath, string) (*model.CloudEntry, error) {
	return &model.CloudEntry{}, nil
}
func (dualFakeBase) Move(context.Context, model.CloudPath, model.CloudPath) error { return nil }
func (dualFakeBase) Copy(context.Context, model.CloudPath, model.CloudPath) error { return nil }
func (dualFakeBase) Delete(context.Context, model.CloudPath, driver.DeleteOptions) error {
	return nil
}
func (dualFakeBase) Download(context.Context, model.CloudPath, io.Writer, driver.DownloadOptions) error {
	return nil
}
func (dualFakeBase) DownloadRange(context.Context, model.CloudPath, int64, int64, []byte) (int, error) {
	return 0, model.ErrUnsupported
}
func (dualFakeBase) Upload(context.Context, driver.UploadSession, io.ReaderAt) (*model.CloudEntry, error) {
	return &model.CloudEntry{}, nil
}
func (dualFakeBase) CreateUploadSession(context.Context, model.CloudPath, int64, model.Plan) (model.UploadSessionData, error) {
	return model.UploadSessionData{}, model.ErrUnsupported
}
func (dualFakeBase) ResumeUploadSession(context.Context, model.UploadSessionData, model.CloudPath, int64) (bool, error) {
	return false, model.ErrUnsupported
}
func (dualFakeBase) CompleteUpload(context.Context, model.UploadSessionData) (*model.CloudEntry, error) {
	return &model.CloudEntry{}, nil
}
func (dualFakeBase) AbortUpload(context.Context, model.UploadSessionData) error { return nil }

// jsonSyntaxErr 构造一个真实的 *json.SyntaxError（该类型字段未导出，只能
// 经 json.Unmarshal 天然产生）。
func jsonSyntaxErr() error {
	var v map[string]any
	err := json.Unmarshal([]byte("{invalid"), &v)
	return err
}

// parseFailFace 是恒返回 JSON 解析错误的协议面（IsParseFailure=true，验收③ 输入）。
type parseFailFace struct{ dualFakeBase }

func (f *parseFailFace) List(context.Context, model.CloudPath, model.Page) (*model.ListResult, error) {
	return nil, jsonSyntaxErr()
}

// okFace 是正常面（计数打通路径）。
type okFace struct {
	dualFakeBase
	hits atomic.Int32
}

func (f *okFace) List(context.Context, model.CloudPath, model.Page) (*model.ListResult, error) {
	f.hits.Add(1)
	return &model.ListResult{}, nil
}

// countingFace 是「按路径计数」的协议面：给验收②（双空间互不干扰的路径断言）
// 与验收⑤（家庭云写操作 0 请求）做底层计数。
type countingFace struct {
	dualFakeBase
	// reqBySeg 记录 rel 首段 → 请求次数（测试直接读，无需锁——单 goroutine 断言前先等 wg）。
	reqBySeg map[string]*atomic.Int32
	// pc 面：Range 支持声明。
	rangeOK bool
}

func newCountingFace(rangeOK bool) *countingFace {
	return &countingFace{reqBySeg: map[string]*atomic.Int32{}, rangeOK: rangeOK}
}

// segOf 取路径首段（测试断言键）。
func segOf(rel string) string {
	for i := 0; i < len(rel); i++ {
		if rel[i] == '/' {
			return rel[:i]
		}
	}
	return rel
}

func (f *countingFace) hit(rel string) {
	m := f.reqBySeg[segOf(rel)]
	if m == nil {
		m = &atomic.Int32{}
		f.reqBySeg[segOf(rel)] = m
	}
	m.Add(1)
}

func (f *countingFace) List(_ context.Context, p model.CloudPath, _ model.Page) (*model.ListResult, error) {
	f.hit(p.RelPath)
	return &model.ListResult{}, nil
}

func (f *countingFace) Stat(_ context.Context, p model.CloudPath) (*model.CloudEntry, error) {
	f.hit(p.RelPath)
	return &model.CloudEntry{Name: segOf(p.RelPath)}, nil
}

func (f *countingFace) Mkdir(_ context.Context, p model.CloudPath, name string) (*model.CloudEntry, error) {
	f.hit(p.RelPath)
	return &model.CloudEntry{Name: name}, nil
}

func (f *countingFace) Move(context.Context, model.CloudPath, model.CloudPath) error { return nil }
func (f *countingFace) Copy(context.Context, model.CloudPath, model.CloudPath) error { return nil }
func (f *countingFace) Delete(_ context.Context, p model.CloudPath, _ driver.DeleteOptions) error {
	f.hit(p.RelPath)
	return nil
}
