package httpclient

import (
	"sort"
	"sync"
	"time"
)

// metricsSampleSize 是每个主机的延迟样本上限。
const metricsSampleSize = 512

// hostStat 是单个主机的统计。
type hostStat struct {
	total   int64
	success int64
	fail    int64
	retries int64
	ring    []time.Duration
	next    int
}

// Metrics 是请求级指标（成功数 / 失败数 / 重试数 / P95 耗时）。
//
// 维度选 host 而不是 driver：同一个驱动可能访问多个后端（阿里云盘的
// 上传走 preupload/create/put 三个域名），按 host 统计能直接看出"是哪一跳慢"。
type Metrics struct {
	mu   sync.Mutex
	host map[string]*hostStat
}

// NewMetrics 创建指标容器。
func NewMetrics() *Metrics {
	return &Metrics{host: make(map[string]*hostStat, 8)}
}

// Observe 记录一次请求。
func (m *Metrics) Observe(host string, d time.Duration, ok bool, retried bool) {
	if host == "" {
		host = "-"
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	st, exists := m.host[host]
	if !exists {
		st = &hostStat{ring: make([]time.Duration, 0, metricsSampleSize)}
		m.host[host] = st
	}
	st.total++
	if ok {
		st.success++
	} else {
		st.fail++
	}
	if retried {
		st.retries++
	}
	if len(st.ring) < metricsSampleSize {
		st.ring = append(st.ring, d)
	} else {
		st.ring[st.next] = d
		st.next = (st.next + 1) % metricsSampleSize
	}
}

// HostSnapshot 是单个主机的指标快照。
type HostSnapshot struct {
	Host    string  `json:"host"`
	Total   int64   `json:"total"`
	Success int64   `json:"success"`
	Fail    int64   `json:"fail"`
	Retries int64   `json:"retries"`
	AvgMs   float64 `json:"avgMs"`
	P50Ms   float64 `json:"p50Ms"`
	P95Ms   float64 `json:"p95Ms"`
	MaxMs   float64 `json:"maxMs"`
}

// Snapshot 导出全部主机的指标（按主机名排序）。
func (m *Metrics) Snapshot() []HostSnapshot {
	m.mu.Lock()
	hosts := make([]string, 0, len(m.host))
	for h := range m.host {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)
	out := make([]HostSnapshot, 0, len(hosts))
	for _, h := range hosts {
		st := m.host[h]
		snap := HostSnapshot{Host: h, Total: st.total, Success: st.success, Fail: st.fail, Retries: st.retries}
		if len(st.ring) > 0 {
			samples := make([]time.Duration, len(st.ring))
			copy(samples, st.ring)
			sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
			var total time.Duration
			for _, s := range samples {
				total += s
			}
			snap.AvgMs = float64(total.Nanoseconds()) / float64(len(samples)) / 1e6
			snap.P50Ms = float64(samples[len(samples)*50/100]) / 1e6
			snap.P95Ms = float64(samples[len(samples)*95/100]) / 1e6
			snap.MaxMs = float64(samples[len(samples)-1]) / 1e6
		}
		out = append(out, snap)
	}
	m.mu.Unlock()
	return out
}

// GlobalP95Ms 返回所有主机合并后的 P95（粗口径，用于托盘/状态条展示）。
func (m *Metrics) GlobalP95Ms() float64 {
	m.mu.Lock()
	all := make([]time.Duration, 0, 64)
	for _, st := range m.host {
		all = append(all, st.ring...)
	}
	m.mu.Unlock()
	if len(all) == 0 {
		return 0
	}
	sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })
	return float64(all[len(all)*95/100]) / 1e6
}

// Reset 清空指标（测试与"重置统计"按钮用）。
func (m *Metrics) Reset() {
	m.mu.Lock()
	m.host = make(map[string]*hostStat, 8)
	m.mu.Unlock()
}
