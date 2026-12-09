package sqlite

// 本文件实现 transfer_tasks / transfer_chunks 的读写（单线程传输引擎的持久化层）。

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// transferColumns 是 transfer_tasks 的列顺序（与 DDL 一致）。
const transferColumns = `id, kind, priority, account_id, drive_id, node_id, sync_root_id,
	src_path, dst_path, file_key, size, plan_json, chunk_bitmap, chunk_count, chunk_size,
	uploaded_bytes, remote_session, state, attempt, max_attempt, next_retry_at,
	error_code, error_detail, src_fingerprint, batch_id,
	created_at, started_at, finished_at, updated_at`

// transferStore 实现 store.TransferTaskStore。
type transferStore struct{ db *DB }

// chunkStore 实现 store.TransferChunkStore。
type chunkStore struct{ db *DB }

// Create 实现 store.TransferTaskStore。
func (t *transferStore) Create(ctx context.Context, task *model.TransferTask) error {
	if task == nil || strings.TrimSpace(task.ID) == "" {
		return model.E(model.CodeParamInvalid, "传输任务缺少 ID")
	}
	if task.State == "" {
		task.State = model.TransferQueued
	}
	if task.MaxAttempt <= 0 {
		task.MaxAttempt = 5
	}
	if task.CreatedAt == 0 {
		task.CreatedAt = nowMillis()
	}
	if task.UpdatedAt == 0 {
		task.UpdatedAt = task.CreatedAt
	}
	if task.Kind == "" {
		return model.E(model.CodeParamInvalid, "传输任务缺少 kind")
	}
	return t.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO transfer_tasks (`+transferColumns+`) VALUES
			 (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			task.ID, string(task.Kind), task.Priority, task.AccountID, task.DriveID,
			nullableInt64(task.NodeID), nullableString(task.SyncRootID),
			task.SrcPath, task.DstPath, task.FileKey, task.Size, task.PlanJSON,
			task.ChunkBitmap, task.ChunkCount, task.ChunkSize,
			task.UploadedBytes, task.RemoteSession, string(task.State), task.Attempt, task.MaxAttempt,
			nullableInt64(task.NextRetryAt), nullableStr(task.ErrorCode), task.ErrorDetail,
			task.SrcFingerprint, task.BatchID,
			task.CreatedAt, task.StartedAt, task.FinishedAt, task.UpdatedAt)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "创建传输任务失败 id=%s", task.ID)
		}
		return nil
	})
}

// Get 实现 store.TransferTaskStore。
func (t *transferStore) Get(ctx context.Context, id string) (*model.TransferTask, error) {
	row := t.db.read.QueryRowContext(ctx,
		"SELECT "+transferColumns+" FROM transfer_tasks WHERE id = ? LIMIT 1", id)
	task, err := scanTransfer(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, model.Wrap(model.CodeStoreNotFound, store.ErrTransferNotFound,
				"传输任务不存在 id=%s", id)
		}
		return nil, err
	}
	return task, nil
}

// List 实现 store.TransferTaskStore（队列顺序：priority DESC, created_at ASC）。
func (t *transferStore) List(ctx context.Context, q store.TransferQuery) ([]model.TransferTask, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	var (
		sb   strings.Builder
		args []any
	)
	sb.WriteString("SELECT " + transferColumns + " FROM transfer_tasks")
	var where []string
	if q.AccountID != "" {
		where = append(where, "account_id = ?")
		args = append(args, q.AccountID)
	}
	if len(q.States) > 0 {
		ph := placeholders(len(q.States))
		where = append(where, "state IN ("+ph+")")
		for _, s := range q.States {
			args = append(args, string(s))
		}
	}
	if len(where) > 0 {
		sb.WriteString(" WHERE " + strings.Join(where, " AND "))
	}
	sb.WriteString(" ORDER BY priority DESC, created_at ASC, id ASC LIMIT ?")
	args = append(args, limit)

	rows, err := t.db.read.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "查询传输任务失败")
	}
	defer func() { _ = rows.Close() }()
	out := make([]model.TransferTask, 0, limit)
	for rows.Next() {
		task, scanErr := scanTransfer(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, *task)
	}
	if err := rows.Err(); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "遍历传输任务失败")
	}
	return out, nil
}

// ActiveFileKeys 实现 store.TransferActiveKeyStore（可选扩展）。
//
// 用 DISTINCT 直接取键：活动态**行数**可达数十万，而**键数**只与文件数同阶
// （2026-12-10 线上实测 297,544 行走 11,313 键），因此这里不能用「取回全部行
// 再在内存去重」。走 idx_tt_account（account_id, state）索引，无临时表、不分页、
// 不截断——截断正是重复入队的根因（见 store.TransferActiveKeyStore 注释）。
func (t *transferStore) ActiveFileKeys(ctx context.Context, accountID string) ([]string, error) {
	const q = `SELECT DISTINCT file_key FROM transfer_tasks
		WHERE account_id = ? AND state IN (?, ?) AND file_key <> ''
		ORDER BY file_key`
	rows, err := t.db.read.QueryContext(ctx, q,
		accountID, string(model.TransferQueued), string(model.TransferRunning))
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "查询活动任务 FileKey 失败")
	}
	defer func() { _ = rows.Close() }()

	out := make([]string, 0, 64)
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, model.Wrap(model.CodeStoreIO, err, "遍历活动任务 FileKey 失败")
		}
		out = append(out, k)
	}
	if err := rows.Err(); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "遍历活动任务 FileKey 失败")
	}
	return out, nil
}

// NextQueued 实现 store.TransferTaskStore。
func (t *transferStore) NextQueued(ctx context.Context, now int64) (*model.TransferTask, error) {
	row := t.db.read.QueryRowContext(ctx,
		`SELECT `+transferColumns+` FROM transfer_tasks
		 WHERE state = ? AND (next_retry_at IS NULL OR next_retry_at <= ?)
		 ORDER BY priority DESC, created_at ASC, id ASC LIMIT 1`,
		string(model.TransferQueued), now)
	task, err := scanTransfer(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil // 队列空不是错误
		}
		return nil, err
	}
	return task, nil
}

// MarkRunning 实现 store.TransferTaskStore。
//
// 加 state = 'queued' 的守卫（不是 state <> 'running'）：
//  1. 语义正确——引擎的 runTask 只对"从队列里取出、库里仍是 queued"的任务调它；
//  2. 挡住"暂停被 running 抢回"的竞态——用户暂停一个刚被 worker 取出、尚未
//     MarkRunning 的任务时，行已被写成 paused；用 <> 'running' 的旧守卫这次
//     UPDATE 会成功并把 paused 抢回 running，用户看到"暂停成功"但任务还在跑。
//     收紧成 = 'queued' 后，这次 UPDATE 影响 0 行，返回 ErrConcurrentModified，
//     runTask 随即退出，paused 得以保留。
//
// 影响 0 行仍返回 ErrConcurrentModified（调用方据此判断"任务已不是我的了"）。
func (t *transferStore) MarkRunning(ctx context.Context, id string, startedAt int64) error {
	return t.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE transfer_tasks SET state = ?, started_at = ?, updated_at = ?
			 WHERE id = ? AND state = ?`,
			string(model.TransferRunning), startedAt, startedAt, id, string(model.TransferQueued))
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "标记任务运行中失败 id=%s", id)
		}
		if n, raErr := res.RowsAffected(); raErr == nil && n == 0 {
			return model.Wrap(model.CodeStoreNotFound, store.ErrConcurrentModified,
				"任务已不是排队态或不存在 id=%s", id)
		}
		return nil
	})
}

// SaveProgress 实现 store.TransferTaskStore。
func (t *transferStore) SaveProgress(ctx context.Context, id string, uploadedBytes int64, bitmap []byte, session string, attempt int, nextRetryAt *int64) error {
	return t.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var sessionArg any
		if session != "" {
			sessionArg = session
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE transfer_tasks SET uploaded_bytes = ?, chunk_bitmap = ?, remote_session = ?,
			 attempt = ?, next_retry_at = ?, updated_at = ?
			 WHERE id = ?`,
			uploadedBytes, bitmap, sessionArg, attempt, nullableInt64(nextRetryAt), nowMillis(), id); err != nil {
			return model.Wrap(model.CodeStoreIO, err, "保存传输进度失败 id=%s", id)
		}
		return nil
	})
}

// SetState 实现 store.TransferTaskStore。
func (t *transferStore) SetState(ctx context.Context, id string, state model.TransferState, code, detail string, finishedAt int64) error {
	return t.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE transfer_tasks SET state = ?, error_code = ?, error_detail = ?,
			 finished_at = ?, updated_at = ?
			 WHERE id = ?`,
			string(state), nullableStr(code), detail, finishedAt, nowMillis(), id); err != nil {
			return model.Wrap(model.CodeStoreIO, err, "更新任务状态失败 id=%s", id)
		}
		return nil
	})
}

// ResetRunningToQueued 实现 store.TransferTaskStore。
func (t *transferStore) ResetRunningToQueued(ctx context.Context) (int64, error) {
	var affected int64
	err := t.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE transfer_tasks SET state = ?, updated_at = ?
			 WHERE state = ?`,
			string(model.TransferQueued), nowMillis(), string(model.TransferRunning))
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "重启降级 running→queued 失败")
		}
		if n, raErr := res.RowsAffected(); raErr == nil {
			affected = n
		}
		return nil
	})
	return affected, err
}

// CountByState 实现 store.TransferTaskStore。
func (t *transferStore) CountByState(ctx context.Context) (map[model.TransferState]int64, error) {
	rows, err := t.db.read.QueryContext(ctx,
		"SELECT state, COUNT(*) FROM transfer_tasks GROUP BY state")
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "统计传输任务状态失败")
	}
	defer func() { _ = rows.Close() }()
	out := make(map[model.TransferState]int64, 8)
	for rows.Next() {
		var (
			state string
			n     int64
		)
		if err := rows.Scan(&state, &n); err != nil {
			return nil, model.Wrap(model.CodeStoreIO, err, "读取任务状态统计失败")
		}
		out[model.TransferState(state)] = n
	}
	if err := rows.Err(); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "遍历任务状态统计失败")
	}
	return out, nil
}

// Delete 实现 store.TransferTaskStore（分片由外键级联删除）。
func (t *transferStore) Delete(ctx context.Context, id string) error {
	return t.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM transfer_tasks WHERE id = ?", id); err != nil {
			return model.Wrap(model.CodeStoreIO, err, "删除传输任务失败 id=%s", id)
		}
		return nil
	})
}

// PutChunks 实现 store.TransferChunkStore。
func (c *chunkStore) PutChunks(ctx context.Context, chunks []model.Chunk) error {
	if len(chunks) == 0 {
		return nil
	}
	// 每行 7 个参数 → 单语句最多 140 行（140×7=980 < 999）。
	const chunkBatchMax = 140
	for start := 0; start < len(chunks); start += chunkBatchMax {
		end := min(start+chunkBatchMax, len(chunks))
		batch := chunks[start:end]
		err := c.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
			var (
				sb   = make([]byte, 0, len(batch)*64)
				args = make([]any, 0, len(batch)*7)
			)
			sb = append(sb, `INSERT INTO transfer_chunks
				(task_id, part_no, offset, length, etag, state, attempts, updated_at) VALUES `...)
			for i, ch := range batch {
				if i > 0 {
					sb = append(sb, ',')
				}
				sb = append(sb, "(?,?,?,?,?,?,?,?)"...)
				state := ch.State
				if state == "" {
					state = "pending"
				}
				updatedAt := ch.UpdatedAt
				if updatedAt == 0 {
					updatedAt = nowMillis()
				}
				args = append(args, ch.TaskID, ch.PartNo, ch.Offset, ch.Length,
					nullableStr(ch.ETag), state, ch.Attempts, updatedAt)
			}
			sb = append(sb, ` ON CONFLICT(task_id, part_no) DO UPDATE SET
				offset = excluded.offset, length = excluded.length,
				etag = excluded.etag, state = excluded.state, attempts = excluded.attempts,
				updated_at = excluded.updated_at`...)
			if _, err := tx.ExecContext(ctx, string(sb), args...); err != nil {
				return model.Wrap(model.CodeStoreIO, err, "写入分片明细失败（%d 行）", len(batch))
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// ListChunks 实现 store.TransferChunkStore。
func (c *chunkStore) ListChunks(ctx context.Context, taskID string) ([]model.Chunk, error) {
	rows, err := c.db.read.QueryContext(ctx,
		`SELECT task_id, part_no, offset, length, etag, state, attempts, updated_at
		 FROM transfer_chunks WHERE task_id = ? ORDER BY part_no ASC`, taskID)
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "查询分片明细失败")
	}
	defer func() { _ = rows.Close() }()
	out := make([]model.Chunk, 0, 16)
	for rows.Next() {
		var (
			ch    model.Chunk
			etag  sql.NullString
			state string
		)
		if err := rows.Scan(&ch.TaskID, &ch.PartNo, &ch.Offset, &ch.Length, &etag, &state, &ch.Attempts, &ch.UpdatedAt); err != nil {
			return nil, model.Wrap(model.CodeStoreIO, err, "读取分片明细失败")
		}
		if etag.Valid {
			ch.ETag = etag.String
		}
		ch.State = state
		out = append(out, ch)
	}
	if err := rows.Err(); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "遍历分片明细失败")
	}
	return out, nil
}

// UpdateChunk 实现 store.TransferChunkStore。
func (c *chunkStore) UpdateChunk(ctx context.Context, taskID string, partNo int32, state, etag string, attempts int, now int64) error {
	return c.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE transfer_chunks SET state = ?, etag = ?, attempts = ?, updated_at = ?
			 WHERE task_id = ? AND part_no = ?`,
			state, nullableStr(etag), attempts, now, taskID, partNo); err != nil {
			return model.Wrap(model.CodeStoreIO, err, "更新分片状态失败 task=%s part=%d", taskID, partNo)
		}
		return nil
	})
}

// CountByState 实现 store.TransferChunkStore。
func (c *chunkStore) CountByState(ctx context.Context, taskID string) (map[string]int64, error) {
	rows, err := c.db.read.QueryContext(ctx,
		"SELECT state, COUNT(*) FROM transfer_chunks WHERE task_id = ? GROUP BY state", taskID)
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "统计分片状态失败")
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]int64, 4)
	for rows.Next() {
		var (
			state string
			n     int64
		)
		if err := rows.Scan(&state, &n); err != nil {
			return nil, model.Wrap(model.CodeStoreIO, err, "读取分片状态统计失败")
		}
		out[state] = n
	}
	if err := rows.Err(); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "遍历分片状态统计失败")
	}
	return out, nil
}

// scanTransfer 读出一行 transfer_tasks。
func scanTransfer(sc rowScanner) (*model.TransferTask, error) {
	var (
		task       model.TransferTask
		kind       string
		nodeID     sql.NullInt64
		syncRootID sql.NullString
		bitmap     []byte
		session    sql.NullString
		state      string
		nextRetry  sql.NullInt64
		errorCode  sql.NullString
		planJSON   string
	)
	err := sc.Scan(
		&task.ID, &kind, &task.Priority, &task.AccountID, &task.DriveID, &nodeID, &syncRootID,
		&task.SrcPath, &task.DstPath, &task.FileKey, &task.Size, &planJSON, &bitmap,
		&task.ChunkCount, &task.ChunkSize, &task.UploadedBytes, &session, &state,
		&task.Attempt, &task.MaxAttempt, &nextRetry, &errorCode, &task.ErrorDetail,
		&task.SrcFingerprint, &task.BatchID,
		&task.CreatedAt, &task.StartedAt, &task.FinishedAt, &task.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		return nil, model.Wrap(model.CodeStoreIO, err, "读取传输任务失败")
	}
	task.Kind = model.TransferKind(kind)
	task.State = model.TransferState(state)
	task.PlanJSON = planJSON
	task.ChunkBitmap = bitmap
	if nodeID.Valid {
		v := nodeID.Int64
		task.NodeID = &v
	}
	if syncRootID.Valid {
		v := syncRootID.String
		task.SyncRootID = &v
	}
	if session.Valid {
		task.RemoteSession = session.String
	}
	if nextRetry.Valid {
		v := nextRetry.Int64
		task.NextRetryAt = &v
	}
	if errorCode.Valid {
		task.ErrorCode = errorCode.String
	}
	return &task, nil
}
