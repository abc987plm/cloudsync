// handlers_files_tree.go：目录树懒加载（GET /files/tree，M3）。
//
// 数据源与豁免（增量设计 §R1）：树走**驱动 List**，不走索引导航——
// 索引的 parent_id 在对账 poll 路径写 NULL，以索引为树会漏条目；
// 索引只用于把 `cacheState` 富化。
package api

import (
	"net/http"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/service"
)

// handleFilesTree 实现 GET /files/tree?path=&depth=。
//
// 状态码：
//   - 200：`{nodes:[{path,name,isDir,hasChildren,cacheState}]}`
//   - 400：path 缺失/非法（PARAM_INVALID）
//   - 400：path 指向文件（PARAM_CLOUD_NOT_DIR）——返回空树会被误读成"空目录"
//   - 404：path 不存在（CLOUD_NOT_FOUND，由驱动 Stat 给出）
func (s *Server) handleFilesTree(w http.ResponseWriter, r *http.Request) {
	path, err := requirePath(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	depth := queryInt(r, "depth", 1, 2)
	res, err := s.svc.TreeChildren(r.Context(), path, depth)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if len(res.Nodes) >= service.TreeMaxChildren() {
		// 单次最多返回 treeMaxChildren 条（驱动分页上限）。本期契约没有 cursor
		// 参数，所以只能靠这条 debug 日志让"目录大到看不全"可观测。
		s.opt.Logger.DebugContext(r.Context(), "files.tree.truncated",
			"path", path, "children", len(res.Nodes))
	}
	WriteOK(w, r, res)
}

// 编译期断言：tree 的响应类型来自 model（契约形状单一真源）。
var _ = model.TreeResult{}
