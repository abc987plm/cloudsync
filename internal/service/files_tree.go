// files_tree.go：目录树懒加载（GET /files/tree）与索引搜索（GET /files/search）的服务层。
//
// tree 的数据源为什么是**驱动而不是索引**（SDD §7.3 的显式偏离，见增量设计 §R1）：
//   - 未对账账号的索引是空的，而 tree 是浏览入口，空树等于功能不可用；
//   - 更致命的是索引树**不完整**：对账 poll 路径建行时 `entryToNode` 传
//     parentID=0 → `parent_id` 落 NULL，只有全量扫描才回填。按 parent_id 查会
//     "少几条"，比空树更难排查。
//
// 索引在这里只用于 `cacheState` 富化（`sync_state` 点查），不参与树的形状。
package service

import (
	"context"
	"strings"
	"sync"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
	"github.com/cloudsync/drive/internal/store/sqlite"
)

// 树的规模约束（单一真源，UAT 与文档都引用这里）。
const (
	// treeMaxChildren 是单次 tree 返回的条目上限（= 驱动分页上限）。
	treeMaxChildren = model.PageMaxLimit
	// treeDepth2MaxDirs 是 depth=2 预取时最多展开的目录数。
	// 超限的目录保持 hasChildren=true，由前端按需再请求。
	treeDepth2MaxDirs = 100
	// treeExpandConcurrency 是预取的并发上限（对限流敏感的驱动不能打满）。
	treeExpandConcurrency = 4
	// treeDepth2MaxNodes 是 depth=2 输出的兜底上限。
	//
	// 100 个目录 × 每个 1000 条 = 10 万条响应会把前端卡死；这里给一个硬上限，
	// 超出即停止展开（剩余目录仍有 hasChildren=true，语义不失真）。
	treeDepth2MaxNodes = 5000
)

// TreeMaxChildren 导出单次 tree 的条目上限（API 层用它判断"是否可能被截断"）。
func TreeMaxChildren() int { return treeMaxChildren }

// TreeChildren 返回某目录的直接子项；depth=2 时额外预取下一层。
//
// depth 语义：**展开轮数**（1 = 只列本层；2 = 再展开本层的目录子项一层）。
// `path` 指向文件时返回 400 `PARAM_CLOUD_NOT_DIR`——返回空树会被误读成
// "这个目录是空的"，那是不可恢复的误导。
func (s *Service) TreeChildren(ctx context.Context, path string, depth int) (*model.TreeResult, error) {
	if depth <= 0 {
		depth = 1
	}
	if depth > 2 {
		depth = 2 // 契约 maximum=2
	}
	p, err := model.ParseCloudPath(path)
	if err != nil {
		return nil, err
	}
	d, acc, err := s.driverForCloudPath(ctx, p)
	if err != nil {
		return nil, err
	}
	ent, err := d.Stat(ctx, p)
	if err != nil {
		return nil, err
	}
	if !ent.IsDir {
		return nil, model.E(model.CodeParamCloudNotDir, "%s 是文件，目录树只能展开目录", path)
	}
	roots, err := s.opt.Store.SyncRoots().ListByAccount(ctx, acc.ID)
	if err != nil {
		return nil, err
	}
	res, err := d.List(ctx, p, model.Page{Limit: treeMaxChildren})
	if err != nil {
		return nil, err
	}

	out := &model.TreeResult{Nodes: make([]model.TreeNode, 0, len(res.Entries))}
	dirs := make([]model.CloudPath, 0, 8)
	for i := range res.Entries {
		e := &res.Entries[i]
		child := p.Join(model.EscapeSegment(e.Name))
		out.Nodes = append(out.Nodes, s.treeNode(ctx, roots, acc.ID, child, e))
		if e.IsDir {
			dirs = append(dirs, child)
		}
	}
	// 展开轮数（契约的 depth 只有 1 / 2 两档）：
	//   1 = 只列本层，不预取；
	//   2 = 预取**两层**（本层的目录各展开一层，再展开其中的目录一层）。
	// 为什么不是"只多展开一层"：T02 验收点⑥ 的期望输出是 `a/{b/{c}}, a/f.txt`
	// 在 depth=2 下返回 4 条（a、b、f.txt、c）——c 在第三层，因此 depth=2 必须是
	// 两轮展开（增量设计 §R1.4 的"每个目录子项各 1 次"只描述了一轮，与验收点
	// 冲突，已按验收点实现并在交付报告中登记）。
	rounds := 0
	if depth >= 2 {
		rounds = 2
	}
	// 展开目录的**累计**预算：超限的目录保持 hasChildren=true，由前端按需展开
	// （depth=2 是"尽力预取"，不是"保证两层全量"）。
	budget := treeDepth2MaxDirs
	for round := 0; round < rounds; round++ {
		if len(dirs) == 0 || len(out.Nodes) >= treeDepth2MaxNodes || budget <= 0 {
			break
		}
		batch := dirs
		if len(batch) > budget {
			batch = batch[:budget]
		}
		budget -= len(batch)
		var children []model.TreeNode
		dirs, children = s.expandDirs(ctx, d, roots, acc.ID, batch)
		out.Nodes = append(out.Nodes, children...)
	}
	if len(out.Nodes) > treeDepth2MaxNodes {
		out.Nodes = out.Nodes[:treeDepth2MaxNodes]
	}
	return out, nil
}

// expandDirs 并发预取一层目录，返回"更深一层的目录"与"展开出的节点"。
//
// 并发上限 treeExpandConcurrency、目录数上限 treeDepth2MaxDirs：这两条是
// "尽力预取"而不是"保证全量"的边界——超限的目录保持 hasChildren=true，
// 前端展开时再请求，结果完全一样。
func (s *Service) expandDirs(ctx context.Context, d driver.Driver, roots []model.SyncRoot,
	accountID string, dirs []model.CloudPath) ([]model.CloudPath, []model.TreeNode) {

	type slot struct {
		nodes  []model.TreeNode
		next   []model.CloudPath
		failed bool
	}
	slots := make([]slot, len(dirs))
	sem := make(chan struct{}, treeExpandConcurrency)
	var wg sync.WaitGroup
	for i := range dirs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			list, err := d.List(ctx, dirs[idx], model.Page{Limit: treeMaxChildren})
			if err != nil {
				// 单目录列举失败不让整棵树失败：该目录保持 hasChildren=true，
				// 用户展开时会重试（tree 是浏览路径，局部失败不该炸整页）。
				slots[idx].failed = true
				return
			}
			slots[idx].nodes = make([]model.TreeNode, 0, len(list.Entries))
			for j := range list.Entries {
				e := &list.Entries[j]
				child := dirs[idx].Join(model.EscapeSegment(e.Name))
				slots[idx].nodes = append(slots[idx].nodes,
					s.treeNode(ctx, roots, accountID, child, e))
				if e.IsDir {
					slots[idx].next = append(slots[idx].next, child)
				}
			}
		}(i)
	}
	wg.Wait()

	nodes := make([]model.TreeNode, 0, 32)
	next := make([]model.CloudPath, 0, 8)
	for i := range slots {
		nodes = append(nodes, slots[i].nodes...)
		next = append(next, slots[i].next...)
	}
	return next, nodes
}

// treeNode 组装一个 tree 节点（含 cacheState 富化）。
func (s *Service) treeNode(ctx context.Context, roots []model.SyncRoot, accountID string,
	p model.CloudPath, e *model.CloudEntry) model.TreeNode {

	return model.TreeNode{
		Path:  p.String(),
		Name:  e.Name,
		IsDir: e.IsDir,
		// 乐观 true：索引的 child_count 在对账 poll 路径常为 -1（未完整枚举），
		// 用它判 false 会让用户永远看不到可展开的目录；true 的代价只是多一次展开。
		HasChildren: e.IsDir,
		CacheState:  s.cacheStateOf(ctx, roots, accountID, p.RelPath),
	}
}

// cacheStateOf 在 `sync_state` 里点查条目的缓存状态。
//
// 盘外条目恒返回 "uncached"：这是**准确值**而不是缺省值——不在同步盘内的文件
// 本来就没有本地内容。因此盘外路径直接返回，不做多余的库查询。
func (s *Service) cacheStateOf(ctx context.Context, roots []model.SyncRoot, accountID, relPath string) string {
	root := rootOfRelPath(roots, accountID, relPath)
	if root == nil {
		return string(model.CacheUncached)
	}
	rel, ok := relPathWithinRoot(root, relPath)
	if !ok || rel == "" {
		return string(model.CacheUncached)
	}
	row, err := s.opt.Store.SyncStates().Get(ctx, root.ID, rel)
	if err != nil || row == nil || row.CacheState == "" {
		return string(model.CacheUncached)
	}
	return string(row.CacheState)
}

// SearchFiles 在索引里做前缀检索（deep=1 的递归扫描由 API 层直接 501，不到这里）。
//
// scope 三档都在 store 层实现（一条 SQL），这里只负责：
//  1. 关键词折叠（`model.LowerASCII`，与 `nodes.name_lower` 同源）；
//  2. 把账号 ID 解析成 "/drive/alias" 前缀，拼出**完整虚拟路径**。
func (s *Service) SearchFiles(ctx context.Context, q string, scope store.SearchScope,
	path string) (*model.SearchResult, error) {

	keyword := model.LowerASCII(strings.TrimSpace(q))
	if keyword == "" {
		return nil, model.E(model.CodeParamInvalid, "缺少搜索关键词 q")
	}
	query := store.NodeSearchQuery{
		Scope:   scope,
		Keyword: keyword,
		Limit:   sqlite.SearchMaxResults(),
	}
	switch scope {
	case store.SearchScopeAll:
		// 跨账号：不带 account_id 即天然跨账号（nodes 按 account_id 分区）。
	case store.SearchScopeAccount, store.SearchScopeDir:
		if strings.TrimSpace(path) == "" {
			return nil, model.E(model.CodeParamInvalid, "scope=%s 需要 path 参数", string(scope))
		}
		p, err := model.ParseCloudPath(path)
		if err != nil {
			return nil, err
		}
		acc, err := s.accountByPath(ctx, p)
		if err != nil {
			return nil, err
		}
		query.AccountID = acc.ID
		if scope == store.SearchScopeDir {
			query.ParentRelPath = p.RelPath
		}
	default:
		// 非法取值一律 400，不静默回落默认 scope：静默回落会让"拼错的参数"
		// 表现成"搜到了别的范围的结果"，比报错难排查得多。
		return nil, model.E(model.CodeParamInvalid,
			"非法搜索范围: %s（仅支持 dir/account/all）", string(scope))
	}

	hits, err := s.opt.Store.Nodes().Search(ctx, query)
	if err != nil {
		return nil, err
	}
	prefixes, err := s.accountPathPrefixes(ctx)
	if err != nil {
		return nil, err
	}
	out := &model.SearchResult{
		Items:      make([]model.SearchItem, 0, len(hits.Items)),
		Truncated:  hits.Truncated,
		MaxResults: sqlite.SearchMaxResults(),
	}
	for _, n := range hits.Items {
		prefix, ok := prefixes[n.AccountID]
		if !ok {
			// 账号已删但索引残留：跳过而不是拼出 "/drive//rel" 这种坏路径。
			continue
		}
		item := model.SearchItem{Node: n}
		if n.RelPath == "" {
			item.Path = prefix
		} else {
			item.Path = prefix + "/" + model.EscapePath(n.RelPath)
		}
		out.Items = append(out.Items, item)
	}
	return out, nil
}

// accountPathPrefixes 返回 "账号 ID → /drive/alias" 映射（拼完整虚拟路径用）。
func (s *Service) accountPathPrefixes(ctx context.Context) (map[string]string, error) {
	accounts, err := s.opt.Store.Accounts().List(ctx)
	if err != nil {
		return nil, err
	}
	m := make(map[string]string, len(accounts))
	for _, acc := range accounts {
		m[acc.ID] = "/" + acc.DriveID + "/" + acc.Alias
	}
	return m, nil
}
