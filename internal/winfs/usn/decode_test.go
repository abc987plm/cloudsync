// decode_test.go：USN_RECORD_V2/V3 解码与事件映射的纯逻辑单测（跨平台可跑）。
package usn

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

// buildV2 构造一条 USN_RECORD_V2 原始字节（含 UTF-16LE 文件名）。
func buildV2(frn, parent, usn uint64, reason, attrs uint32, name string) []byte {
	nameU16 := utf16Encode(name)
	rec := make([]byte, 60)
	length := 60 + len(nameU16)*2
	binary.LittleEndian.PutUint32(rec[0:], uint32(length))
	binary.LittleEndian.PutUint16(rec[4:], usnRecordV2)
	binary.LittleEndian.PutUint16(rec[6:], 0)
	binary.LittleEndian.PutUint64(rec[8:], frn)
	binary.LittleEndian.PutUint64(rec[16:], parent)
	binary.LittleEndian.PutUint64(rec[24:], usn)
	binary.LittleEndian.PutUint64(rec[32:], unixMsToFiletime(1700000000000))
	binary.LittleEndian.PutUint32(rec[40:], reason)
	binary.LittleEndian.PutUint32(rec[52:], attrs)
	binary.LittleEndian.PutUint16(rec[56:], uint16(len(nameU16)*2))
	binary.LittleEndian.PutUint16(rec[58:], 60)
	buf := make([]byte, 0, length)
	buf = append(buf, rec...)
	for _, u := range nameU16 {
		var b2 [2]byte
		binary.LittleEndian.PutUint16(b2[:], u)
		buf = append(buf, b2[:]...)
	}
	return buf
}

// buildV3 构造一条 USN_RECORD_V3（16 字节 FILE_ID_128，记录头 76 字节）。
func buildV3(frn, parent, usn uint64, reason uint32, name string) []byte {
	nameU16 := utf16Encode(name)
	rec := make([]byte, 76)
	length := 76 + len(nameU16)*2
	binary.LittleEndian.PutUint32(rec[0:], uint32(length))
	binary.LittleEndian.PutUint16(rec[4:], usnRecordV3)
	binary.LittleEndian.PutUint16(rec[6:], 0)
	binary.LittleEndian.PutUint64(rec[8:], frn) // FILE_ID_128 低 64 位
	binary.LittleEndian.PutUint64(rec[24:], parent)
	binary.LittleEndian.PutUint64(rec[40:], usn)
	binary.LittleEndian.PutUint64(rec[48:], unixMsToFiletime(1700000000001))
	binary.LittleEndian.PutUint32(rec[56:], reason)
	binary.LittleEndian.PutUint16(rec[72:], uint16(len(nameU16)*2))
	binary.LittleEndian.PutUint16(rec[74:], 76)
	buf := make([]byte, 0, length)
	buf = append(buf, rec...)
	for _, u := range nameU16 {
		var b2 [2]byte
		binary.LittleEndian.PutUint16(b2[:], u)
		buf = append(buf, b2[:]...)
	}
	return buf
}

// utf16Encode 是 utf16.Encode 的测试侧封装。
func utf16Encode(s string) []uint16 {
	out := make([]uint16, 0, len(s))
	for _, r := range s {
		out = append(out, uint16(r))
	}
	return out
}

// unixMsToFiletime 是 filetimeToUnixMs 的逆变换（测试用）。
func unixMsToFiletime(ms int64) uint64 {
	return uint64(ms*10000 + 116444736000000000)
}

func TestDecodeV2(t *testing.T) {
	raw := buildV2(0x11223344, 0x55667788, 4096, ReasonFileCreate|ReasonClose, 0x20, "报告.docx")
	recs, err := DecodeRecords(raw)
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("记录数 = %d", len(recs))
	}
	r := recs[0]
	if r.FRN != 0x11223344 || r.ParentFRN != 0x55667788 || r.Usn != 4096 {
		t.Fatalf("字段不符: %+v", r)
	}
	if r.Name != "报告.docx" {
		t.Fatalf("文件名 = %q", r.Name)
	}
	if r.IsDir() {
		t.Fatal("属性 0x20（ARCHIVE）不是目录，IsDir 应为 false")
	}
	if r.TimestampMs != 1700000000000 {
		t.Fatalf("时间戳 = %d", r.TimestampMs)
	}
	if k := EventKindOf(r.Reason); k != EventCreate {
		t.Fatalf("事件类型 = %s", k)
	}
}

func TestDecodeV3AndMixed(t *testing.T) {
	// 名字长度使 V2 记录总长 = 80（4 对齐，模拟内核 RecordLength 含填充）。
	v2 := buildV2(1, 2, 100, ReasonRenameOldName, 0x20, "old-名0.txt")
	if len(v2)%4 != 0 {
		t.Fatalf("V2 记录长度 %d 不是 4 的倍数（内核不会产生）", len(v2))
	}
	v3 := buildV3(3, 4, 200, ReasonRenameNewName, "new-名.txt")
	// 模拟内核在 V2（80，恰好 8 对齐）后直接放 V3；无额外间隙。
	raw := append(append([]byte{}, v2...), v3...)

	recs, err := DecodeRecords(raw)
	if err != nil {
		t.Fatalf("混合解码失败: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("记录数 = %d（V2+V3 应各 1）: %+v", len(recs), recs)
	}
	if recs[0].Name != "old-名0.txt" || EventKindOf(recs[0].Reason) != EventRenameOld {
		t.Fatalf("V2 记录异常: %+v kind=%s", recs[0], EventKindOf(recs[0].Reason))
	}
	if recs[1].Name != "new-名.txt" || recs[1].FRN != 3 || EventKindOf(recs[1].Reason) != EventRenameNew {
		t.Fatalf("V3 记录异常: %+v", recs[1])
	}
}

func TestDecodeZeroGapBetweenRecords(t *testing.T) {
	// V2（RecordLength=76，含 2 字节填充，4 对齐但非 8 对齐）+ 4 字节 0 间隙
	// （V3 必须 8 对齐，内核在此写 0）+ V3（RecordLength=实际长度）。
	v2 := buildV2(1, 2, 100, ReasonFileDelete, 0x20, "old.txt") // 60+14 = 74
	if len(v2) != 74 {
		t.Fatalf("构造长度不符: %d", len(v2))
	}
	v2[0], v2[1], v2[2], v2[3] = 76, 0, 0, 0 // RecordLength 含填充
	v2 = append(v2, 0, 0)                    // 填充本体
	gap := []byte{0, 0, 0, 0}                // 76 → 80 的对齐间隙
	v3 := buildV3(3, 4, 200, ReasonRenameNewName, "new.txt")

	raw := append(append(v2, gap...), v3...)
	recs, err := DecodeRecords(raw)
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if len(recs) != 2 || recs[0].Name != "old.txt" || recs[1].Name != "new.txt" {
		t.Fatalf("0 间隙解码异常: %+v", recs)
	}
}

func TestDecodeCorruptStops(t *testing.T) {
	// 第一条合法 + 一条烂长度头（0x7FFFFFFF）→ 报错；容错策略是返回已解出的部分（1 条）。
	broken := append(buildV2(1, 2, 3, ReasonFileCreate, 0, "a.txt"), 0xFF, 0xFF, 0xFF, 0xFF)
	recs, err := DecodeRecords(broken)
	if err == nil {
		t.Fatal("烂长度必须报错")
	}
	if len(recs) != 1 {
		t.Fatalf("烂记录前应解出 1 条，实际 %d", len(recs))
	}
}

func TestEventKindOf(t *testing.T) {
	cases := []struct {
		reason uint32
		want   string
	}{
		{ReasonFileCreate, EventCreate},
		{ReasonFileDelete, EventDelete},
		{ReasonDataOverwrite | ReasonClose, EventModify},
		{ReasonDataExtend, EventModify},
		{ReasonDataTruncation, EventModify},
		{ReasonRenameOldName | ReasonClose, EventRenameOld},
		{ReasonRenameNewName | ReasonClose, EventRenameNew},
		{ReasonHardLinkChange, EventHardLink},
		{ReasonEAChange, EventEAChange},
		{ReasonClose, EventClose},
		{0, EventUnknown},
		{0x00008000, EventUnknown}, // 未订阅位
	}
	for _, c := range cases {
		if got := EventKindOf(c.reason); got != c.want {
			t.Fatalf("reason=%#x kind=%s，期望 %s", c.reason, got, c.want)
		}
	}
}

func TestSubscriptionMaskCoversAllMappedReasons(t *testing.T) {
	// 除 CLOSE 外，所有映射到非 unknown 的位都必须在订阅掩码里（否则漏事件）。
	for _, bit := range []uint32{
		ReasonFileCreate, ReasonFileDelete, ReasonDataOverwrite, ReasonDataExtend,
		ReasonDataTruncation, ReasonRenameOldName, ReasonRenameNewName,
		ReasonHardLinkChange, ReasonEAChange,
	} {
		if SubscriptionMask&bit == 0 {
			t.Fatalf("订阅掩码缺 %#x", bit)
		}
	}
}

func TestJournalDeletedErrorIs(t *testing.T) {
	e := &JournalEntryDeletedError{VolumePath: `\\.\C:`, JournalID: 7, SavedCursorUSN: 100}
	if !errors.Is(e, ErrJournalEntryDeleted) {
		t.Fatal("同类错误应匹配锚点")
	}
	if !errors.Is(error(ErrJournalEntryDeleted), ErrJournalEntryDeleted) {
		t.Fatal("锚点自匹配失败")
	}
	if !bytes.Contains([]byte(e.Error()), []byte("全量对账")) {
		t.Fatalf("错误文案缺全量对账提示: %s", e.Error())
	}
}
