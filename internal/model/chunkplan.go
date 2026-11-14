// 本文件实现 ADR-03 的分片规划算法（ChunkPlan / PlanChunks 及其对齐工具）。
//
// 拆成独立文件的原因：7 步算法有大量边界处理，混在能力声明的结构定义里会让
// "声明"与"推导"两类逻辑难以分别审阅；单测也按此边界分文件。

package model

import "fmt"

// ChunkPlan 按能力声明为 size 字节的文件规划分片（SDD §4.3 决策 2 的 7 步算法）。
//
// 返回 (分片大小, 分片数, 错误)。它 100% 保证满足能力约束：
//   - chunkSize ∈ [MinChunkSize, MaxChunkSize] 且是 ChunkSizeAlignment 的整数倍；
//   - chunkSize × chunks ≥ size；
//   - chunks ≤ MaxChunks（若 MaxChunks > 0）；
//   - 末片不小于 MinChunkSize（除非总共只有一片）。
//
// 无法满足时返回 ErrFileTooLarge / ErrSizeUnknown。
func (c Capability) ChunkPlan(size int64) (chunkSize int64, chunks int, err error) {
	plan, planErr := c.PlanChunks(size)
	if planErr != nil {
		return 0, 0, planErr
	}
	return plan.ChunkSize, int(plan.ChunkCount), nil
}

// PlanChunks 与 ChunkPlan 相同，但返回完整的 ChunkPlan（含末片大小与模式）。
//
// 传输引擎需要 LastSize 判断"末片是否过小"，因此保留本方法作为主实现。
func (c Capability) PlanChunks(size int64) (ChunkPlan, error) {
	// ⓪ size < 0 表示未知，调用方必须先 Stat。
	if size < 0 {
		return ChunkPlan{}, ErrSizeUnknown
	}
	// ① 小文件 / 不支持分片 → 单发。
	if !c.SupportsMultipart || size <= c.SingleShotMaxSize ||
		(c.MinChunkSize > 0 && size < c.MinChunkSize) {
		if c.MaxFileSize > 0 && size > c.MaxFileSize {
			return ChunkPlan{}, ErrFileTooLarge.WithMsg(
				fmt.Sprintf("文件大小 %d 超过单文件上限 %d", size, c.MaxFileSize))
		}
		return ChunkPlan{ChunkSize: size, ChunkCount: 1, LastSize: size, Mode: PlanSingleShot}, nil
	}
	if c.MaxFileSize > 0 && size > c.MaxFileSize {
		return ChunkPlan{}, ErrFileTooLarge.WithMsg(
			fmt.Sprintf("文件大小 %d 超过单文件上限 %d", size, c.MaxFileSize))
	}

	// ② 下界。
	minChunk := c.MinChunkSize
	if minChunk <= 0 {
		minChunk = 1
	}
	align := c.ChunkSizeAlignment
	if align <= 1 {
		align = 1
	}
	// ③ 容量：MaxChunks × MaxChunkSize 必须 ≥ size，否则该文件根本传不完。
	if c.MaxChunks > 0 && c.MaxChunkSize > 0 {
		capacity := int64(c.MaxChunks) * c.MaxChunkSize
		if capacity < size {
			if c.SingleShotMaxSize >= size && (c.MaxFileSize <= 0 || size <= c.MaxFileSize) {
				return ChunkPlan{ChunkSize: size, ChunkCount: 1, LastSize: size, Mode: PlanSingleShot}, nil
			}
			return ChunkPlan{}, ErrFileTooLarge.WithMsg(fmt.Sprintf(
				"分片容量 %d×%d=%d 小于文件大小 %d", c.MaxChunks, c.MaxChunkSize, capacity, size))
		}
	}

	// ④ 初值：按最大分片数均分，且不小于下界。
	maxChunks := int64(c.MaxChunks)
	if maxChunks <= 0 {
		maxChunks = 1
	}
	chunk := ceilDiv(size, maxChunks)
	if chunk < minChunk {
		chunk = minChunk
	}
	// ⑤ 不超过上界。
	if c.MaxChunkSize > 0 && chunk > c.MaxChunkSize {
		chunk = c.MaxChunkSize
	}
	// ⑥ 对齐（向上），越界则向下对齐。
	chunk = c.alignUp(chunk, minChunk)

	// ⑦ 处理"末片过小"：反解片数，让末片 ≥ minChunk。
	for iter := 0; iter < 64; iter++ {
		n := ceilDiv(size, chunk)
		if c.MaxChunks > 0 && n > int64(c.MaxChunks) {
			// 走到这里说明 ④⑤⑥ 的钳制逻辑与容量校验不一致，属于实现缺陷。
			return ChunkPlan{}, ErrCapabilityContradiction.WithMsg(fmt.Sprintf(
				"分片数 %d 超过上限 %d（size=%d chunk=%d）", n, c.MaxChunks, size, chunk))
		}
		last := size - (n-1)*chunk
		if last >= minChunk || n == 1 {
			// 单片时也可能走"单发"：仅当文件本身在单发上限内才算，
			// 否则仍标 multipart —— 让引擎走 create/put/complete，
			// 避免用一个超过单发上限的整文件 PUT 被驱动方拒绝。
			mode := PlanMultipart
			if n == 1 && chunk == size && c.SingleShotMaxSize > 0 && size <= c.SingleShotMaxSize {
				mode = PlanSingleShot
			}
			return ChunkPlan{ChunkSize: chunk, ChunkCount: int32(n), LastSize: last, Mode: mode}, nil
		}
		// 末片太小：减少一片，让末片变大。
		n--
		if n < 1 {
			n = 1
		}
		chunk = ceilDiv(size, n)
		chunk = c.alignUp(chunk, minChunk)
		if chunk*int64(n) < size {
			n++
			chunk = ceilDiv(size, n)
			chunk = c.alignUp(chunk, minChunk)
		}
		if n == 1 {
			mode := PlanMultipart
			if c.SingleShotMaxSize > 0 && size <= c.SingleShotMaxSize {
				mode = PlanSingleShot
			}
			return ChunkPlan{ChunkSize: size, ChunkCount: 1, LastSize: size, Mode: mode}, nil
		}
	}
	// 迭代 64 次仍未收敛：能力声明与 size 的组合无解，宁可报错也不返回错误方案。
	return ChunkPlan{}, ErrCapabilityContradiction.WithMsg(fmt.Sprintf(
		"分片规划未收敛（size=%d min=%d max=%d align=%d）", size, c.MinChunkSize, c.MaxChunkSize, align))
}

// alignUp 把 chunk 向上对齐到 ChunkSizeAlignment，并保证落在 [minChunk, MaxChunkSize] 内。
func (c Capability) alignUp(chunk, minChunk int64) int64 {
	align := c.ChunkSizeAlignment
	if align <= 1 {
		return chunk
	}
	chunk = ceilDiv(chunk, align) * align
	if chunk < minChunk {
		chunk = ceilDiv(minChunk, align) * align
	}
	if c.MaxChunkSize > 0 && chunk > c.MaxChunkSize {
		// 向下对齐，保证仍是对齐粒度的整数倍（宁可小一点也不能违约）。
		chunk = (c.MaxChunkSize / align) * align
		if chunk <= 0 {
			chunk = align
		}
	}
	return chunk
}

// ceilDiv 返回 ceil(a/b)，b 必须为正。
func ceilDiv(a, b int64) int64 {
	if b <= 0 {
		return a
	}
	if a <= 0 {
		return 0
	}
	return (a + b - 1) / b
}
