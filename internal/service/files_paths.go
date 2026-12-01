// files_paths.go：files 组批量的**纯路径判定**（无 IO，便于表驱动单测）。
//
// 为什么把判定与执行分开：`PARAM_MOVE_INTO_SELF` / `PARAM_CLOUD_NESTED` 这类
// 错误在**任何写操作之前**就能确定，必须整批拒绝（避免"删了 3 个才发现第 4 个非法"）。
// 把它们抽成纯函数后，边界条件（尤其是 `a/b` 与 `a/bc` 的前缀陷阱）可以用
// 表驱动测到穷尽，而不必为每条规则造一个驱动。
package service

import (
	"sort"
	"strings"

	"github.com/cloudsync/drive/internal/model"
)

// RelocateKind 区分 move 与 copy（错误文案与降级策略不同）。
type RelocateKind string

// 两种批内搬迁语义。
const (
	// RelocateMove 是移动（同账号走驱动 Move，驱动不支持时降级 Copy+Delete）。
	RelocateMove RelocateKind = "move"
	// RelocateCopy 是复制（驱动无原生复制时逐条失败，本期不做下载→上传降级）。
	RelocateCopy RelocateKind = "copy"
)

// IsSelfOrDescendant 判断 p 是否就是 ancestor 本身或其后代（**按段边界**比较）。
//
// 必须比 `ancestor+"/"` 而不能直接 `HasPrefix(p, ancestor)`：后者会把
// `a/bc` 误判成 `a/b` 的后代——这类误判会让合法请求被 400 挡住，
// 而真正危险的情况（把目录移进自己）反而被同类缺陷掩盖。
func IsSelfOrDescendant(p, ancestor string) bool {
	if ancestor == "" {
		return true // 账号根是任何路径的祖先
	}
	if p == ancestor {
		return true
	}
	return strings.HasPrefix(p, ancestor+"/")
}

// NormalizeDeletePaths 解析、去重并按"祖先覆盖"裁剪删除目标集。
//
// 规则：
//   - 完全重复的路径只保留一条（同一 path 提交两次不该删两遍）；
//   - 集合里既有 `a` 又有 `a/b` 时丢掉 `a/b`——它已被 `a` 覆盖，仍会被删掉；
//     保留它的唯一后果是驱动第二次调用报 CLOUD_NOT_FOUND，把一次成功的操作
//     渲染成"部分失败"。
//
// 返回的切片保持**用户提交的顺序**（BatchResult 与 sample 都按它呈现），
// 被覆盖项直接剔除。任一路径非法（转义/空段/超长）→ PARAM_* 400。
func NormalizeDeletePaths(paths []string) ([]string, error) {
	parsed := make([]model.CloudPath, len(paths))
	for i, raw := range paths {
		p, err := model.ParseCloudPath(raw)
		if err != nil {
			return nil, err
		}
		parsed[i] = p
	}
	// 先按路径深度升序决定"谁覆盖谁"，再回到提交顺序输出（顺序是契约展示面）。
	order := make([]int, len(parsed))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		return parsed[order[a]].Depth() < parsed[order[b]].Depth()
	})
	kept := make([]bool, len(parsed))
	seenExact := make(map[string]bool, len(parsed))
	for _, idx := range order {
		cur := parsed[idx]
		key := cur.String()
		if seenExact[key] {
			continue // 完全重复
		}
		covered := false
		for j := range parsed {
			if !kept[j] {
				continue
			}
			other := parsed[j]
			if other.Drive != cur.Drive || other.Account != cur.Account {
				continue
			}
			if IsSelfOrDescendant(cur.RelPath, other.RelPath) {
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		seenExact[key] = true
		kept[idx] = true
	}
	out := make([]string, 0, len(paths))
	for i, raw := range paths {
		if kept[i] {
			out = append(out, raw)
		}
	}
	return out, nil
}

// RelocateTargets 是 move/copy **请求级**校验的结果。
type RelocateTargets struct {
	// Srcs 是解析后的源路径（顺序与用户提交一致）。
	Srcs []model.CloudPath
	// Dst 是解析后的目标目录。
	Dst model.CloudPath
	// CrossAccount 为 true 表示 src 与 dst 不属于同一账号。
	//
	// 本期该情形在请求级被拒绝（501，见 MoveBatch），但判定本身放在这里：
	// 它是纯函数，能被表驱动单测覆盖，且未来 relay 引擎就绪后只需删掉
	// "拒绝"那一步，判定逻辑不用重写。
	CrossAccount bool
}

// ClassifyTargets 做 move/copy 的请求级校验（任一不合法 → 整批拒绝，无副作用）。
//
// accountIDs 是"别名 → 账号 ID"的映射（由调用方查库后传入，保持本函数无 IO）；
// roots 是涉及账号的同步盘列表（用于 `PARAM_CLOUD_NESTED`）。
//
// 校验顺序（先便宜后昂贵、先致命后次要）：
//  1. srcs 非空、src/dst 不含账号根本身（`/drive/account` 不能整体搬走）；
//  2. `PARAM_MOVE_INTO_SELF`：src 与 dst 互为祖先（**双向**都拒——dst 是 src 的
//     祖先时执行会造出环，或得到"移到自己所在目录"的空操作）；
//  3. `PARAM_CLOUD_NESTED`：src 在同步盘 A 内、dst 落在同步盘 B 内（同账号）。
//     同一文件被两个同步盘管理就是嵌套语义，reter 到磁盘后会产生双写。
//
// 跨账号不在本函数里报错，只置 CrossAccount——它的响应码（501）属于
// "能力不支持"而非"请求非法"，由服务层决定。
func ClassifyTargets(kind RelocateKind, srcs []model.CloudPath, dst model.CloudPath,
	accountIDs map[string]string, roots []model.SyncRoot) error {
	if kind != RelocateMove && kind != RelocateCopy {
		return model.E(model.CodeParamInvalid, "未知的批量操作类型: %s", string(kind))
	}
	for _, src := range srcs {
		if src.IsAccountRoot() {
			return model.E(model.CodeParamInvalid,
				"不能对整个账号根执行%s: %s", kindText(kind), src.String())
		}
		if src.Drive != dst.Drive {
			return model.E(model.CodeParamInvalid,
				"源与目标不在同一驱动下: %s → %s", src.String(), dst.String())
		}
		if src.Account != dst.Account {
			// 跨账号：交给服务层按"能力不支持"处理（见上）。
			continue
		}
		if IsSelfOrDescendant(src.RelPath, dst.RelPath) {
			return model.E(model.CodeParamMoveIntoSelf,
				"目标目录 %s 位于源 %s 内部，不能%s到自身子目录", dst.String(), src.String(), kindText(kind))
		}
		if IsSelfOrDescendant(dst.RelPath, src.RelPath) {
			return model.E(model.CodeParamMoveIntoSelf,
				"源 %s 位于目标目录 %s 内部，%s会形成环", src.String(), dst.String(), kindText(kind))
		}
	}
	// 同步盘归属：跨盘嵌套（同账号内 dst 落在另一个盘的路径下）。
	//
	// 注意用**账号 ID** 而不是路径里的别名做匹配：sync_roots.account_id 存的是 ID，
	// 直接拿别名比会得到"一条盘都匹配不上"的静默空判定（嵌套校验形同不存在）。
	dstAcctID := accountIDs[dst.Account]
	for _, src := range srcs {
		if src.Account != dst.Account {
			continue
		}
		srcRoot := rootOfRelPath(roots, accountIDs[src.Account], src.RelPath)
		dstRoot := rootOfRelPath(roots, dstAcctID, dst.RelPath)
		if srcRoot != nil && dstRoot != nil && srcRoot.ID != dstRoot.ID {
			return model.E(model.CodeParamCloudNested,
				"源 %s 属于同步盘 %s，目标落在另一个同步盘 %s 内，禁止跨盘嵌套",
				src.String(), srcRoot.CloudRelPath, dstRoot.CloudRelPath)
		}
	}
	return nil
}

// kindText 给出中文动词（错误文案用）。
func kindText(kind RelocateKind) string {
	if kind == RelocateCopy {
		return "复制"
	}
	return "移动"
}

// rootOfRelPath 返回覆盖 relPath 的同步盘（最长前缀匹配，按段边界）。
//
// 最长匹配而非任意匹配：同步盘可以嵌套挂载（`/a` 与 `/a/b` 都是盘），
// 取最长的那条才与"这个文件实际由哪个盘管理"一致。
func rootOfRelPath(roots []model.SyncRoot, accountID, relPath string) *model.SyncRoot {
	var best *model.SyncRoot
	bestLen := -1
	for i := range roots {
		r := &roots[i]
		if r.AccountID != accountID {
			continue
		}
		prefix := strings.Trim(r.CloudRelPath, "/")
		if prefix != "" && !IsSelfOrDescendant(relPath, prefix) {
			continue
		}
		if len(prefix) > bestLen {
			best = r
			bestLen = len(prefix)
		}
	}
	return best
}

// relPathWithinRoot 返回 relPath 相对同步盘根的子路径（不在盘内返回 ("", false)）。
func relPathWithinRoot(root *model.SyncRoot, relPath string) (string, bool) {
	if root == nil {
		return "", false
	}
	prefix := strings.Trim(root.CloudRelPath, "/")
	if prefix == "" {
		return relPath, true
	}
	if relPath == prefix {
		return "", true
	}
	if !strings.HasPrefix(relPath, prefix+"/") {
		return "", false
	}
	return relPath[len(prefix)+1:], true
}

// splitNameExt 把文件名拆成 (主干, 扩展名) 供 rename 策略拼 `name (1).ext`。
//
// 扩展名的边界：最后一个 '.' 且不在首位、不是末位（".gitignore" 与 "a." 都
// 视为"没有扩展名"——它们整体参与改名，否则会拼出 ".gitignore (1)" 这种
// 看起来像图标的怪名）。
func splitNameExt(name string) (string, string) {
	idx := strings.LastIndexByte(name, '.')
	if idx <= 0 || idx == len(name)-1 {
		return name, ""
	}
	return name[:idx], name[idx:]
}
