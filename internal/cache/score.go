package cache

import (
	"math"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// 评分权重与常量（SDD §8.3 L2689-2697，SRS 给定 w1/w2/w3）。
const (
	WeightRecency   = 0.5
	WeightFrequency = 0.3
	WeightSize      = 0.2

	// T½ = 7 天：recency = 2^(-Δt/T½)。
	scoreHalfLife = 7 * 24 * time.Hour

	// λ = ln2 / 3.5 天：衰减命中计数（等价 7 日滑窗）。
	decayLambdaPerSec = math.Ln2 / (3.5 * 24 * 3600.0)

	oneMB int64 = 1 << 20
)

// Excluded 判断条目是否禁止淘汰（pin 未过期 / 永久 pin / 正在打开）。
// SDD §8.3「正在打开的文件不被淘汰」+ FR-45「pin 目录内文件不淘汰」。
func Excluded(e model.CacheEntry, nowMs int64) bool {
	if e.OpenHandles > 0 {
		return true
	}
	if e.PinExpireAt != nil {
		p := *e.PinExpireAt
		if p == -1 || p > nowMs { // -1 = 永久 pin
			return true
		}
	}
	return false
}

// DecayedHits 读取时的惰性衰减命中数：hit_count/1000 * exp(-λ*(now-hit_decay_at))。
func DecayedHits(hitCountMilli, hitDecayMs, nowMs int64) float64 {
	if hitCountMilli <= 0 {
		return 0
	}
	hits := float64(hitCountMilli) / 1000.0
	if hitDecayMs > 0 && nowMs > hitDecayMs {
		dtSec := float64(nowMs-hitDecayMs) / 1000.0
		hits *= math.Exp(-decayLambdaPerSec * dtSec)
	}
	return hits
}

// NextHitCount 计算一次新访问后的 (hit_count=round(hits*1000), hit_decay_at)。
func NextHitCount(hitCountMilli, hitDecayMs, nowMs int64) (int64, int64) {
	hits := DecayedHits(hitCountMilli, hitDecayMs, nowMs) + 1.0
	return int64(math.Round(hits * 1000.0)), nowMs
}

// Score 计算淘汰分数（**越低越该淘汰**，与 SDD §8.3 L2727「升序先走」一致）。
//
//	score = w1*recency + w2*frequency + w3*size_penalty
//	recency      = 2^(-Δt/T½)                       T½=7d
//	frequency    = ln(1+decayedHits)/ln(1+maxHits)   ∈ [0,1]
//	size_penalty = 1 - min(1, log2(size/1MB)/log2(maxSize/1MB))  大文件分低
//
// maxHits / maxSize 是本批候选的最大值与最大尺寸，用于归一；调用方先扫一遍候选求出。
func Score(e model.CacheEntry, nowMs int64, maxHits float64, maxSize int64) float64 {
	if Excluded(e, nowMs) {
		return math.Inf(1)
	}
	// recency
	dtSec := float64(nowMs-e.LastAccessAt) / 1000.0
	if dtSec < 0 {
		dtSec = 0
	}
	recency := math.Pow(2, -dtSec/scoreHalfLife.Seconds())

	// frequency（衰减命中归一）
	hits := DecayedHits(e.HitCount, e.HitDecayAt, nowMs)
	frequency := 0.0
	if maxHits > 0 {
		frequency = math.Log1p(hits) / math.Log1p(maxHits)
		if frequency < 0 {
			frequency = 0
		} else if frequency > 1 {
			frequency = 1
		}
	}

	// size penalty（大文件分低 → 更易淘汰）
	sizePenalty := 1.0
	size := e.Size
	if size < 0 {
		size = 0
	}
	if maxSize > oneMB && size > oneMB {
		ratio := math.Log2(float64(size)/float64(oneMB)) / math.Log2(float64(maxSize)/float64(oneMB))
		if ratio > 1 {
			ratio = 1
		}
		if ratio < 0 {
			ratio = 0
		}
		sizePenalty = 1 - ratio
	}

	return WeightRecency*recency + WeightFrequency*frequency + WeightSize*sizePenalty
}

// BatchNorm 扫描候选求 maxHits / maxSize（供 Score 归一，避免 O(n²)）。
func BatchNorm(cands []model.CacheEntry, nowMs int64) (maxHits float64, maxSize int64) {
	for _, e := range cands {
		if h := DecayedHits(e.HitCount, e.HitDecayAt, nowMs); h > maxHits {
			maxHits = h
		}
		if e.Size > maxSize {
			maxSize = e.Size
		}
	}
	return maxHits, maxSize
}
