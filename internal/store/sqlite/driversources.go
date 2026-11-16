package sqlite

import (
	"context"
	"database/sql"
	"strings"

	"github.com/cloudsync/drive/internal/model"
)

// driverSourceStore 实现 store.DriverSourceStore（driver_sources 表）。
//
// 不加外键：TierOptional 驱动在安装前可能不在 drives 表中，
// 因此本表的写入完全独立于驱动注册镜像（drives）。
type driverSourceStore struct{ db *DB }

// driverSourceCols 是读侧列清单。
const driverSourceCols = `drive_id, origin, license, derived, tier, host,
	upstream_url, upstream_commit, source_offer, source_sha256,
	cleanroom_record, admission_report, admission_passed, installed_at, updated_at`

// Upsert 实现 store.DriverSourceStore（按 drive_id 覆盖写）。
func (s *driverSourceStore) Upsert(ctx context.Context, src *model.DriverSource) error {
	if strings.TrimSpace(src.DriveID) == "" {
		return model.E(model.CodeParamInvalid, "driver_sources.drive_id 不得为空")
	}
	if !src.Origin.IsValid() {
		return model.E(model.CodeParamInvalid, "driver_sources.origin 非法: %q", src.Origin)
	}
	if strings.TrimSpace(src.License) == "" {
		return model.E(model.CodeParamInvalid, "driver_sources.license 不得为空（SPDX 标识）")
	}
	if src.UpdatedAt == 0 {
		return model.E(model.CodeParamInvalid, "driver_sources.updated_at 不得为 0: %s", src.DriveID)
	}
	if src.InstalledAt == 0 {
		src.InstalledAt = src.UpdatedAt
	}
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO driver_sources (`+driverSourceCols+`)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT (drive_id) DO UPDATE SET
				origin=excluded.origin,
				license=excluded.license,
				derived=excluded.derived,
				tier=excluded.tier,
				host=excluded.host,
				upstream_url=excluded.upstream_url,
				upstream_commit=excluded.upstream_commit,
				source_offer=excluded.source_offer,
				source_sha256=excluded.source_sha256,
				cleanroom_record=excluded.cleanroom_record,
				admission_report=excluded.admission_report,
				admission_passed=excluded.admission_passed,
				installed_at=excluded.installed_at,
				updated_at=excluded.updated_at`,
			src.DriveID, string(src.Origin), src.License, boolInt(src.Derived), src.Tier, src.Host,
			src.UpstreamURL, src.UpstreamCommit, src.SourceOffer, src.SourceSHA256,
			src.CleanroomRecord, src.AdmissionReport, boolInt(src.AdmissionPassed), src.InstalledAt, src.UpdatedAt)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "写入驱动来源失败: %s", src.DriveID)
		}
		return nil
	})
}

// Get 实现 store.DriverSourceStore。
func (s *driverSourceStore) Get(ctx context.Context, driveID string) (*model.DriverSource, error) {
	row := s.db.read.QueryRowContext(ctx,
		`SELECT `+driverSourceCols+` FROM driver_sources WHERE drive_id = ?`, driveID)
	return scanDriverSource(row)
}

// List 实现 store.DriverSourceStore（按 drive_id 排序，输出稳定可断言）。
func (s *driverSourceStore) List(ctx context.Context) ([]model.DriverSource, error) {
	rows, err := s.db.read.QueryContext(ctx,
		`SELECT `+driverSourceCols+` FROM driver_sources ORDER BY drive_id`)
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "列举驱动来源失败")
	}
	defer func() { _ = rows.Close() }()
	out := make([]model.DriverSource, 0, 8)
	for rows.Next() {
		src, err := scanDriverSource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *src)
	}
	return out, rows.Err()
}

// ListByTier 实现 store.DriverSourceStore（idx_sources_tier 命中）。
func (s *driverSourceStore) ListByTier(ctx context.Context, tier string) ([]model.DriverSource, error) {
	rows, err := s.db.read.QueryContext(ctx,
		`SELECT `+driverSourceCols+` FROM driver_sources WHERE tier = ? ORDER BY drive_id`, tier)
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "按分级列举驱动来源失败: %s", tier)
	}
	defer func() { _ = rows.Close() }()
	out := make([]model.DriverSource, 0, 8)
	for rows.Next() {
		src, err := scanDriverSource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *src)
	}
	return out, rows.Err()
}

// Count 实现 store.DriverSourceStore。
func (s *driverSourceStore) Count(ctx context.Context) (int64, error) {
	var n int64
	if err := s.db.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM driver_sources`).Scan(&n); err != nil {
		return 0, model.Wrap(model.CodeStoreIO, err, "统计驱动来源失败")
	}
	return n, nil
}

// scanDriverSource 把一行 driver_sources 扫成行模型。
func scanDriverSource(row interface {
	Scan(dest ...any) error
}) (*model.DriverSource, error) {
	var src model.DriverSource
	var origin string
	var derived, admissionPassed int64
	err := row.Scan(&src.DriveID, &origin, &src.License, &derived, &src.Tier, &src.Host,
		&src.UpstreamURL, &src.UpstreamCommit, &src.SourceOffer, &src.SourceSHA256,
		&src.CleanroomRecord, &src.AdmissionReport, &admissionPassed, &src.InstalledAt, &src.UpdatedAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, model.E(model.CodeStoreNotFound, "驱动来源不存在")
		}
		return nil, model.Wrap(model.CodeStoreIO, err, "读取驱动来源失败")
	}
	src.Origin = model.DriverOrigin(origin)
	src.Derived = derived != 0
	src.AdmissionPassed = admissionPassed != 0
	return &src, nil
}
