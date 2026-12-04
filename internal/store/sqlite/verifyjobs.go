// SPDX-License-Identifier: AGPL-3.0-or-later
// verifyjobs.go —— verify_jobs 表的实现（FR-47「落表 + 断点续传」，migration v9）。
//
// 所有写经 db.wr 单写者；读走 db.read 连接池。时间列统一 Unix 毫秒，
// 0 = 未知/未结束（禁止秒口径）。
//
// 落库频率的口径（重要）：进度**每页一次**（UpdateVerifyJobProgress），不是每条一次。
// 校验是 10ms/条的长跑作业，若每条都写库，写事务会把 IO 打满，~~校验变慢~~（反而更慢）
// 并放大 WAL。一页 200 条 ≈ 2s，页边界落库足够把"崩溃重扫"控制在最多一页。
package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// verifyJobStore 实现 store.VerifyJobStore。
type verifyJobStore struct{ db *DB }

// verifyJobCols 是读侧列清单（与 model.VerifyJob 字段一一对应）。
const verifyJobCols = `job_id, mode, phase, cursor, checked, inconsistent,
	total, started_at, finished_at`

// CreateVerifyJob 幂等写入一行（受理新作业时调用）。
//
// 为什么用 UPSERT 而不是纯 INSERT：续传回到 running 时复用同一行，用同一条语句
// 覆盖阶段与进度即可，不必再为"重置为 running"增加一个专用方法。
func (s *verifyJobStore) CreateVerifyJob(ctx context.Context, j *model.VerifyJob) error {
	if j == nil || j.JobID == "" {
		return model.E(model.CodeParamInvalid, "verify_jobs.job_id 不得为空")
	}
	if j.Mode == "" || j.Phase == "" {
		return model.E(model.CodeParamInvalid, "verify_jobs 的 mode/phase 不得为空: %s", j.JobID)
	}
	if j.StartedAt <= 0 {
		return model.E(model.CodeParamInvalid, "verify_jobs.started_at 不得为 0: %s", j.JobID)
	}
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO verify_jobs
			(job_id, mode, phase, cursor, checked, inconsistent, total, started_at, finished_at)
			VALUES (?,?,?,?,?,?,?,?,?)
			ON CONFLICT(job_id) DO UPDATE SET
			 mode=excluded.mode, phase=excluded.phase, cursor=excluded.cursor,
			 checked=excluded.checked, inconsistent=excluded.inconsistent,
			 total=excluded.total, started_at=excluded.started_at,
			 finished_at=excluded.finished_at`,
			j.JobID, j.Mode, j.Phase, j.Cursor, j.Checked, j.Inconsistent,
			j.Total, j.StartedAt, j.FinishedAt)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "写入 verify_jobs 失败: %s", j.JobID)
		}
		return nil
	})
}

// GetVerifyJob 按 job_id 读取；不存在返回 ErrNodeNotFound（与其它 Get* 同口径）。
func (s *verifyJobStore) GetVerifyJob(ctx context.Context, jobID string) (*model.VerifyJob, error) {
	var j model.VerifyJob
	err := s.db.read.QueryRowContext(ctx,
		`SELECT `+verifyJobCols+` FROM verify_jobs WHERE job_id=?`, jobID).Scan(
		&j.JobID, &j.Mode, &j.Phase, &j.Cursor, &j.Checked, &j.Inconsistent,
		&j.Total, &j.StartedAt, &j.FinishedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.Wrap(model.CodeStoreNotFound, store.ErrNodeNotFound,
			"校验作业不存在: %s", jobID)
	}
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "读取 verify_jobs 失败: %s", jobID)
	}
	return &j, nil
}

// UpdateVerifyJobProgress 落一页的进度（每页一次）。
//
// atMs 是本次进度确认时刻（Unix 毫秒）。verify_jobs 按任务书只建了「进度 + 起止时间」
// 列，没有 updated_at，因此 atMs 当前不落库；保留参数是为了与其它 Store 的时间入参
// 口径一致（未来若加 updated_at 不用改调用方签名）。绝不用它去覆盖 started_at——
// 两列语义不同，混用会把 ETA 算错。
func (s *verifyJobStore) UpdateVerifyJobProgress(
	ctx context.Context, jobID string, cursor, checked, inconsistent, total, atMs int64) error {
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE verify_jobs SET
			cursor=?, checked=?, inconsistent=?, total=? WHERE job_id=?`,
			cursor, checked, inconsistent, total, jobID)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "更新 verify_jobs 进度失败: %s", jobID)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return model.Wrap(model.CodeStoreNotFound, store.ErrNodeNotFound,
				"校验作业不存在: %s", jobID)
		}
		return nil
	})
}

// FinishVerifyJob 置阶段。finishedAtMs = 0 表示非终态（续传回到 running）。
func (s *verifyJobStore) FinishVerifyJob(ctx context.Context, jobID, phase string, finishedAtMs int64) error {
	if phase == "" {
		return model.E(model.CodeParamInvalid, "verify_jobs.phase 不得为空: %s", jobID)
	}
	if finishedAtMs < 0 {
		return model.E(model.CodeParamInvalid, "verify_jobs.finished_at 不得为负: %s", jobID)
	}
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE verify_jobs SET phase=?, finished_at=? WHERE job_id=?`,
			phase, finishedAtMs, jobID)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "更新 verify_jobs 阶段失败: %s", jobID)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return model.Wrap(model.CodeStoreNotFound, store.ErrNodeNotFound,
				"校验作业不存在: %s", jobID)
		}
		return nil
	})
}

// ListUnfinishedVerifyJobs 返回 phase='running' 的作业，按 started_at 倒序（最新在前）。
// limit <= 0 表示不限制。空集合返回 [] 而不是 nil（避免 JSON null）。
func (s *verifyJobStore) ListUnfinishedVerifyJobs(ctx context.Context, limit int) ([]model.VerifyJob, error) {
	query := `SELECT ` + verifyJobCols + ` FROM verify_jobs
		WHERE phase='running' ORDER BY started_at DESC, job_id DESC`
	args := []any{}
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.read.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "列举未完成校验作业失败")
	}
	defer rows.Close()
	out := make([]model.VerifyJob, 0)
	for rows.Next() {
		var j model.VerifyJob
		if err := rows.Scan(&j.JobID, &j.Mode, &j.Phase, &j.Cursor, &j.Checked,
			&j.Inconsistent, &j.Total, &j.StartedAt, &j.FinishedAt); err != nil {
			return nil, model.Wrap(model.CodeStoreIO, err, "扫描 verify_jobs 失败")
		}
		out = append(out, j)
	}
	if err := rows.Err(); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "遍历 verify_jobs 失败")
	}
	return out, nil
}
