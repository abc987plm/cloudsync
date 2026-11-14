// 本文件承载 WebDAV 的"服务端能力实测"（只读、零副作用）。
//
// 三条原则：
//  1. 探测失败**不影响**驱动可用性 —— 探测只是把声明校准得更准，
//     网络抖动时宁可保留乐观声明，也不该让账号进只读保护态；
//  2. 探测必须只读：不创建探针文件、不移动任何对象（原因见 driver.go 头注释）；
//  3. 结论必须可解释：每一项都对应 probeFacts 的一个字段，且能写成一句人话塞给用户。

package webdav

import (
	"context"
	"net/http"
	"strings"

	"github.com/cloudsync/drive/internal/model"
)

// detect 实测服务端能力。
//
// 返回的 facts 里 MoveSupported/CopySupported 默认 true（乐观），
// 只有在 OPTIONS 明确给出"不含该方法的 Allow"时才转 false。
func (c *client) detect(ctx context.Context) (probeFacts, error) {
	// 乐观默认：声明里没写就当有，等真实调用失败再翻转。
	facts := probeFacts{MoveSupported: true, CopySupported: true}

	// ① 连通性 + 认证：这一步失败必须向上抛，因为账号确实不可用。
	if _, err := c.propfind(ctx, "", 0); err != nil {
		return facts, err
	}

	// ② OPTIONS 只作"负向信号"。
	//
	// 为什么不作正向信号：大量实现在 Allow 里把所有方法都列出来（包括被前置
	// 网关拦掉的 MOVE），据此判定"支持"会误判；但反过来，Allow 里**没有** MOVE
	// 是可信的——服务器主动声明了自己不接受它。
	if hdr, status, err := c.options(ctx); err == nil && status >= 200 && status < 300 {
		if allow := strings.TrimSpace(hdr.Get("Allow")); allow != "" {
			facts.MoveSupported = allowContains(allow, "MOVE")
			facts.CopySupported = allowContains(allow, "COPY")
		}
	}

	// ③ Range 实测（唯一需要读数据的一项）。
	facts.RangeOK, facts.RangeProbed = c.probeRange(ctx)
	return facts, nil
}

// allowContains 判断 Allow 头里是否含某个方法（逗号分隔，忽略大小写）。
func allowContains(allow, method string) bool {
	for _, item := range strings.Split(allow, ",") {
		if strings.EqualFold(strings.TrimSpace(item), method) {
			return true
		}
	}
	return false
}

// probeRange 实测 Range 支持情况。
//
// 返回 (是否支持, 是否得到了结论)。没有可探测的文件时返回 (false, false)，
// 上层据此保留乐观声明 —— 把"没测"当"不支持"会让空账号的并发被无谓压到 1。
func (c *client) probeRange(ctx context.Context) (supported bool, probed bool) {
	ms, err := c.propfind(ctx, "", 1)
	if err != nil {
		return false, false
	}
	for _, r := range ms.Responses {
		ent, eerr := c.entryOf(r)
		if eerr != nil || ent.IsDir || !ent.SizeKnown || ent.Size < 1 {
			continue
		}
		return c.rangeProbeOn(ctx, ent.CloudID)
	}
	return false, false
}

// rangeProbeOn 对单个文件发 1 字节 Range 请求。
//
// 判定依据（RFC 7233）：
//   - 206 + Content-Range: bytes 0-0/N → 支持；
//   - 200 → 服务器忽略了 Range，**不支持**（这是最需要抓的降级场景：
//     若误判为支持，断点续传会把每次续传都变成全量重下）；
//   - 其余状态码（403/404/416…）→ 不下结论。
func (c *client) rangeProbeOn(ctx context.Context, rel string) (bool, bool) {
	resp, err := c.get(ctx, rel, &model.ByteRange{Start: 0, Length: 1})
	if err != nil {
		return false, false
	}
	defer drain(resp)
	switch resp.StatusCode {
	case http.StatusPartialContent:
		cr := strings.ToLower(resp.Header.Get("Content-Range"))
		return strings.Contains(cr, "bytes"), true
	case http.StatusOK:
		return false, true
	default:
		return false, false
	}
}
