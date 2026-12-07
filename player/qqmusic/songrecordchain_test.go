package qqmusic

// 本文件只测 readURLChain 按一跳指针链分段读取当前歌曲 UTF-16 网址（#238 设计 §4.2）及 chainStatus 的上报码与原因原文。
// 地址空间是假的（fakeSpace / memSource 桩）。

import (
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"Metabox-Nexus-PlayerCap/player/qqmusic/assoc"
)

const (
	testChainRoot = 0x10000 // 模拟 QQMusic.dll+RVA 的链根地址（映像区）
	testChainPage = 0x20000 // 第 1 页（可读私有区，0x20000..0x20FFF）
)

// chainRootRegion 构造一个映像区，在 testChainRoot 处写入指向 ptr 的 32 位小端指针。
func chainRootRegion(ptr uint32) fakeRegion {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], ptr)
	return fakeRegion{
		memRegion: memRegion{base: testChainRoot, size: 4, state: windows.MEM_COMMIT, protect: windows.PAGE_READWRITE, typ: memImage},
		data:      b[:],
	}
}

// chainSpace 构造包含链根与一个或多个数据区域的假地址空间，另在地址 0 放一个合法网址确保 ptr==0 由代码主动拒绝。
func chainSpace(ptr uint32, regions ...fakeRegion) *fakeSpace {
	rs := make([]fakeRegion, 0, len(regions)+2)
	rs = append(rs, privRegion(0, utf16z("http://stream4.qqmusic.qq.com/000ZeroPage001.wma")))
	rs = append(rs, chainRootRegion(ptr))
	rs = append(rs, regions...)
	return &fakeSpace{regions: rs, log: true}
}

func TestChainStatusCodesAndReasons(t *testing.T) {
	cases := []struct {
		st     chainStatus
		name   string
		code   string
		reason string
	}{
		{chainNone, "chainNone", "none", ""},
		{chainReadOK, "chainReadOK", "ok", ""},
		{chainFound, "chainFound", "found", ""},
		{chainPtrErr, "chainPtrErr", "ptr_read_err", "pointer read failed"},
		{chainPtrZero, "chainPtrZero", "null_ptr", "null pointer"},
		{chainStrErr, "chainStrErr", "str_read_err", "URL string read failed"},
		{chainMalformed, "chainMalformed", "malformed", "malformed song URL"},
		{chainMismatch, "chainMismatch", "mismatch", "song ID mismatch"},
		{chainPending, "chainPending", "pending", "pending song ID completion"},
	}
	seen := map[chainStatus]string{}
	for _, c := range cases {
		if prev, dup := seen[c.st]; dup {
			t.Fatalf("%s 与 %s 取值相同（%d）", prev, c.name, c.st)
		}
		seen[c.st] = c.name
		if got := c.st.reportCode(); got != c.code {
			t.Errorf("%s.reportCode() = %q，want %q", c.name, got, c.code)
		}
		if got := c.st.reason(); got != c.reason {
			t.Errorf("%s.reason() = %q，want %q", c.name, got, c.reason)
		}
	}
}

// TestReadURLChain 覆盖读链的正常路径（不缓存终点地址）、指针与串读取错误、128 码元上限（含代理对按码元计数）、页末不跨页（#271）、
// 奇数地址跨页（含 NUL 跨页）、非对齐双零字节不误截断与 32 位地址顶端溢出保护。
func TestReadURLChain(t *testing.T) {
	const (
		urlID  = "http://streamundefined.qqmusic.qq.com/268359544.wma"
		urlMid = "http://stream4.qqmusic.qq.com/000JptHs40Om4N.wma"
	)

	t.Run("id 键与 mid 键带 NUL 正常读出且不缓存终点地址", func(t *testing.T) {
		page := make([]byte, wideReadPage)
		copy(page[0:], utf16z(urlID))
		copy(page[0x400:], utf16z(urlMid))
		s := chainSpace(testChainPage, privRegion(testChainPage, page))

		got, st := readURLChain(s.source(), testChainRoot)
		if st != chainReadOK || got != urlID {
			t.Fatalf("第 1 次读 = (%q, %s)，want (%q, ok)", got, st.reportCode(), urlID)
		}

		// 链根改指新地址：连续第二次调用必须重读链根并返回新地址的网址。
		binary.LittleEndian.PutUint32(s.regions[1].data, testChainPage+0x400)
		got, st = readURLChain(s.source(), testChainRoot)
		if st != chainReadOK || got != urlMid {
			t.Fatalf("第 2 次读 = (%q, %s)，want (%q, ok)", got, st.reportCode(), urlMid)
		}
	})

	t.Run("读指针失败、只读到 3 字节与指针为 0 区分上报", func(t *testing.T) {
		if chainPtrErr == chainPtrZero {
			t.Fatal("chainPtrErr 与 chainPtrZero 不得相等")
		}

		// 1. 读指针返回错误（链根不在任何可读区）
		sErr := &fakeSpace{}
		if got, st := readURLChain(sErr.source(), testChainRoot); st != chainPtrErr || got != "" {
			t.Fatalf("读指针报错 = (%q, %s)，want (\"\", ptr_read_err)", got, st.reportCode())
		}

		// 2. 读指针只读到 3 字节（带错误）
		sShortErr := &fakeSpace{regions: []fakeRegion{
			{memRegion: memRegion{base: testChainRoot, size: 3, state: windows.MEM_COMMIT, protect: windows.PAGE_READWRITE, typ: memImage}, data: []byte{1, 2, 3}},
		}}
		if got, st := readURLChain(sShortErr.source(), testChainRoot); st != chainPtrErr || got != "" {
			t.Fatalf("读指针 3 字节（带错）= (%q, %s)，want (\"\", ptr_read_err)", got, st.reportCode())
		}

		// 3. 读指针只读到 3 字节（err 为 nil）
		srcShortNil := memSource{
			read: func(addr uintptr, buf []byte) (int, error) { return 3, nil },
		}
		if got, st := readURLChain(srcShortNil, testChainRoot); st != chainPtrErr || got != "" {
			t.Fatalf("读指针 3 字节（err=nil）= (%q, %s)，want (\"\", ptr_read_err)", got, st.reportCode())
		}

		// 4. 链根地址为 0 或 src.read 为 nil 的防御守卫
		if got, st := readURLChain(srcShortNil, 0); st != chainPtrErr || got != "" {
			t.Fatalf("链根为 0 = (%q, %s)，want (\"\", ptr_read_err)", got, st.reportCode())
		}
		if got, st := readURLChain(memSource{}, testChainRoot); st != chainPtrErr || got != "" {
			t.Fatalf("src.read 为 nil = (%q, %s)，want (\"\", ptr_read_err)", got, st.reportCode())
		}

		// 5. 链根 4 字节为 0：必须返回 chainPtrZero，且不读取 0 地址处放着的合法网址。
		sZero := chainSpace(0)
		if got, st := readURLChain(sZero.source(), testChainRoot); st != chainPtrZero || got != "" {
			t.Fatalf("指针为 0 = (%q, %s)，want (\"\", null_ptr)", got, st.reportCode())
		}
		for _, rd := range sZero.reads {
			if rd.addr == 0 {
				t.Fatal("指针为 0 时仍发起了地址 0 的读请求")
			}
		}
	})

	t.Run("指针非 0 但目标页不可读或只读到半段", func(t *testing.T) {
		// 目标页不存在
		sUnreadable := chainSpace(0x7000_0000)
		if got, st := readURLChain(sUnreadable.source(), testChainRoot); st != chainStrErr || got != "" {
			t.Fatalf("目标页不可读 = (%q, %s)，want (\"\", str_read_err)", got, st.reportCode())
		}

		// 目标页读到半段返回短读与错误（即便前段恰好含一段网址，读不满本段仍应报 str_read_err）
		page := make([]byte, wideReadPage)
		copy(page, utf16z(urlMid))
		sHalf := chainSpace(testChainPage, privRegion(testChainPage, page))
		sHalf.fail = func(addr uintptr, n int) int {
			if addr == testChainPage {
				return 16
			}
			return -1
		}
		if got, st := readURLChain(sHalf.source(), testChainRoot); st != chainStrErr || got != "" {
			t.Fatalf("目标页半段失败 = (%q, %s)，want (\"\", str_read_err)", got, st.reportCode())
		}

		// src.read 返回 err == nil 但短读
		srcHalfNil := memSource{
			read: func(addr uintptr, buf []byte) (int, error) {
				if addr == testChainRoot {
					binary.LittleEndian.PutUint32(buf, testChainPage)
					return 4, nil
				}
				return len(buf) - 2, nil
			},
		}
		if got, st := readURLChain(srcHalfNil, testChainRoot); st != chainStrErr || got != "" {
			t.Fatalf("目标页半段（err=nil）= (%q, %s)，want (\"\", str_read_err)", got, st.reportCode())
		}
	})

	t.Run("长度上限 127 码元加 NUL 通过，128 码元无 NUL 失败", func(t *testing.T) {
		// "http://stream4.qqmusic.qq.com/"(30) + 93位mid + ".wma"(4) = 127 个码元，加 NUL 恰 128 个码元 = 256 字节。
		mid93 := "a" + strings.Repeat("0", 92)
		url127 := "http://stream4.qqmusic.qq.com/" + mid93 + ".wma"
		if len(url127) != assoc.ChainURLMax-1 {
			t.Fatalf("构造的 url127 长度 %d，want %d", len(url127), assoc.ChainURLMax-1)
		}
		page := make([]byte, wideReadPage)
		copy(page, utf16z(url127))
		s127 := chainSpace(testChainPage, privRegion(testChainPage, page))
		if got, st := readURLChain(s127.source(), testChainRoot); st != chainReadOK || got != url127 {
			t.Fatalf("127 码元加 NUL = (%q, %s)，want (%q, ok)", got, st.reportCode(), url127)
		}

		// 128 个正文码元、NUL 在第 129 个码元（256 字节内无 NUL）：必须返回 chainStrErr。
		url128 := "http://stream4.qqmusic.qq.com/" + "a" + strings.Repeat("0", 93) + ".wma"
		if len(url128) != assoc.ChainURLMax {
			t.Fatalf("构造的 url128 长度 %d，want %d", len(url128), assoc.ChainURLMax)
		}
		page128 := make([]byte, wideReadPage)
		copy(page128, utf16z(url128))
		s128 := chainSpace(testChainPage, privRegion(testChainPage, page128))
		if got, st := readURLChain(s128.source(), testChainRoot); st != chainStrErr || got != "" {
			t.Fatalf("128 码元无 NUL = (%q, %s)，want (\"\", str_read_err)", got, st.reportCode())
		}

		// 含 1 个合法代理对（2 个 UTF-16 码元、1 个 rune）：共 128 个 UTF-16 码元（127 个 rune），NUL 在第 129 个码元。
		// 必须按 UTF-16 码元上限判无 NUL（chainStrErr），不得误按 rune 计数当作已到 NUL 或 chainMalformed。
		surrogate128 := make([]uint16, 0, assoc.ChainURLMax+1)
		for _, r := range "http://stream4.qqmusic.qq.com/" + strings.Repeat("a", 92) {
			surrogate128 = append(surrogate128, uint16(r))
		}
		surrogate128 = append(surrogate128, 0xD83D, 0xDE00) // U+1F600，占 2 码元
		for _, r := range ".wma" {
			surrogate128 = append(surrogate128, uint16(r))
		}
		if len(surrogate128) != assoc.ChainURLMax {
			t.Fatalf("代理对用例码元数 %d，want %d", len(surrogate128), assoc.ChainURLMax)
		}
		surrogate128 = append(surrogate128, 0) // 第 129 个码元才是 NUL
		raw := make([]byte, 2*len(surrogate128))
		for i, u := range surrogate128 {
			binary.LittleEndian.PutUint16(raw[2*i:], u)
		}
		pageSur := make([]byte, wideReadPage)
		copy(pageSur, raw)
		sSur := chainSpace(testChainPage, privRegion(testChainPage, pageSur))
		if got, st := readURLChain(sSur.source(), testChainRoot); st != chainStrErr || got != "" {
			t.Fatalf("128 码元含代理对且无 NUL = (%q, %s)，want (\"\", str_read_err)", got, st.reportCode())
		}
	})

	t.Run("串在页末、NUL 在本页而下一页不可读时不跨页（#271）", func(t *testing.T) {
		nextPage := uintptr(testChainPage + wideReadPage) // 0x21000（不可读）
		raw := utf16z(urlMid)                             // 含 NUL 共 98 字节
		start := nextPage - uintptr(len(raw))             // NUL 恰占本页最后 2 字节（0x20FFE..0x20FFF）
		page := make([]byte, wideReadPage)
		copy(page[start-testChainPage:], raw)
		s := chainSpace(uint32(start), privRegion(testChainPage, page))

		got, st := readURLChain(s.source(), testChainRoot)
		if st != chainReadOK || got != urlMid {
			t.Fatalf("页末含 NUL = (%q, %s)，want (%q, ok)", got, st.reportCode(), urlMid)
		}
		for _, rd := range s.reads {
			if rd.addr >= nextPage || rd.addr+uintptr(rd.n) > nextPage {
				t.Fatalf("NUL 在本页内却发起了越页读请求：addr=%#x n=%d（nextPage=%#x）", rd.addr, rd.n, nextPage)
			}
		}

		// 本页内无 NUL（NUL 落在不可读的下一页）：必须返回 chainStrErr。
		startNoNUL := nextPage - uintptr(len(raw)-2) // 正文占满到 0x20FFF，NUL 在 0x21000
		page2 := make([]byte, wideReadPage)
		copy(page2[startNoNUL-testChainPage:], raw[:len(raw)-2])
		s2 := chainSpace(uint32(startNoNUL), privRegion(testChainPage, page2))
		if got, st := readURLChain(s2.source(), testChainRoot); st != chainStrErr || got != "" {
			t.Fatalf("本页无 NUL 且下一页不可读 = (%q, %s)，want (\"\", str_read_err)", got, st.reportCode())
		}
	})

	t.Run("奇数地址起、码元及 NUL 跨页界", func(t *testing.T) {
		nextPage := uintptr(testChainPage + wideReadPage) // 0x21000
		raw := utf16z(urlID)                              // 51 字符 + NUL = 104 字节

		// 1. 0x20FF1 起（本页 15 字节：7 个完整码元 + 第 8 个码元低字节，余下在 0x21000 页）
		twoPages := make([]byte, 2*wideReadPage)
		startOdd := uintptr(0x20FF1)
		copy(twoPages[startOdd-testChainPage:], raw)
		sOdd := chainSpace(uint32(startOdd), privRegion(testChainPage, twoPages))
		if got, st := readURLChain(sOdd.source(), testChainRoot); st != chainReadOK || got != urlID {
			t.Fatalf("奇数地址 0x20FF1 跨页 = (%q, %s)，want (%q, ok)", got, st.reportCode(), urlID)
		}

		// 2. NUL 码元本身跨 0x21000 页界（低字节 0x00 在 0x20FFF，高字节 0x00 在 0x21000）：两页可读时通过。
		startSplitNUL := nextPage - uintptr(len(raw)-1) // 奇数地址
		if startSplitNUL%2 == 0 {
			t.Fatalf("startSplitNUL %#x 应为奇数", startSplitNUL)
		}
		twoPages2 := make([]byte, 2*wideReadPage)
		copy(twoPages2[startSplitNUL-testChainPage:], raw)
		sSplitOK := chainSpace(uint32(startSplitNUL), privRegion(testChainPage, twoPages2))
		if got, st := readURLChain(sSplitOK.source(), testChainRoot); st != chainReadOK || got != urlID {
			t.Fatalf("奇数地址 NUL 跨页（两页可读）= (%q, %s)，want (%q, ok)", got, st.reportCode(), urlID)
		}

		// 3. NUL 码元跨 0x21000 页界但下一页不可读：不得把 0x20FFF 的单字节 0x00 误判为完整 UTF-16 NUL。
		onePage := make([]byte, wideReadPage)
		copy(onePage[startSplitNUL-testChainPage:], raw[:len(raw)-1])
		sSplitBad := chainSpace(uint32(startSplitNUL), privRegion(testChainPage, onePage))
		if got, st := readURLChain(sSplitBad.source(), testChainRoot); st != chainStrErr || got != "" {
			t.Fatalf("奇数地址 NUL 跨进不可读页 = (%q, %s)，want (\"\", str_read_err)", got, st.reportCode())
		}

		// 4. 起于 0x20FFF（本页仅剩 1 字节，首码元跨页，两页可读）
		twoPages3 := make([]byte, 2*wideReadPage)
		startLastByte := nextPage - 1
		copy(twoPages3[startLastByte-testChainPage:], raw)
		sLastByte := chainSpace(uint32(startLastByte), privRegion(testChainPage, twoPages3))
		if got, st := readURLChain(sLastByte.source(), testChainRoot); st != chainReadOK || got != urlID {
			t.Fatalf("起于 0x20FFF 跨页 = (%q, %s)，want (%q, ok)", got, st.reportCode(), urlID)
		}
	})

	t.Run("非对齐双零字节不误判为 NUL", func(t *testing.T) {
		// 合法网址末尾字符 'a'(0x61, 0x00) 紧跟码元 0x4200(0x00, 0x42) 会在奇数偏移形成 0x00 0x00，
		// 必须按双字节对齐码元判断 NUL：后续带 NUL 时应归为格式不合，无 NUL 时应报 str_read_err，绝不得误返回 ok。
		units := make([]uint16, 0, assoc.ChainURLMax)
		for _, r := range urlID {
			units = append(units, uint16(r))
		}
		units = append(units, 0x4200) // 低字节 0x00 紧贴 'a' 的高字节 0x00
		withNUL := append(append([]uint16(nil), units...), 0)
		rawWithNUL := make([]byte, 2*len(withNUL))
		for i, u := range withNUL {
			binary.LittleEndian.PutUint16(rawWithNUL[2*i:], u)
		}
		page1 := make([]byte, wideReadPage)
		copy(page1, rawWithNUL)
		s1 := chainSpace(testChainPage, privRegion(testChainPage, page1))
		if got, st := readURLChain(s1.source(), testChainRoot); st != chainMalformed || got != "" {
			t.Fatalf("非对齐双零后带 NUL = (%q, %s)，want (\"\", malformed)", got, st.reportCode())
		}

		noNUL := append([]uint16(nil), units...)
		for len(noNUL) < assoc.ChainURLMax {
			noNUL = append(noNUL, 'x')
		}
		rawNoNUL := make([]byte, 2*len(noNUL))
		for i, u := range noNUL {
			binary.LittleEndian.PutUint16(rawNoNUL[2*i:], u)
		}
		page2 := make([]byte, wideReadPage)
		copy(page2, rawNoNUL)
		s2 := chainSpace(testChainPage, privRegion(testChainPage, page2))
		if got, st := readURLChain(s2.source(), testChainRoot); st != chainStrErr || got != "" {
			t.Fatalf("非对齐双零且 128 码元无 NUL = (%q, %s)，want (\"\", str_read_err)", got, st.reportCode())
		}
	})

	t.Run("32 位地址空间顶端溢出保护", func(t *testing.T) {
		var sawOverflow bool
		src := memSource{
			read: func(addr uintptr, buf []byte) (int, error) {
				if addr == testChainRoot {
					binary.LittleEndian.PutUint32(buf, 0xFFFFFFF0)
					return 4, nil
				}
				if uint64(addr) > 0xFFFFFFFF || addr < 0xFFFF0000 {
					sawOverflow = true
					return 0, errors.New("overflowed address")
				}
				// 填满非 NUL 字节，迫使循环推进到 0x100000000
				for i := range buf {
					buf[i] = 'A'
				}
				return len(buf), nil
			},
		}
		if got, st := readURLChain(src, testChainRoot); st != chainStrErr || got != "" {
			t.Fatalf("32 位顶端无 NUL = (%q, %s)，want (\"\", str_read_err)", got, st.reportCode())
		}
		if sawOverflow {
			t.Fatal("地址推进越过 32 位上限 0xFFFFFFFF 后仍发起了读请求")
		}
	})
}

// TestReadURLChainUnpairedSurrogateMalformed 钉住 Review Focus：UTF-16 链串含不成对代理项（解码为 U+FFFD）或非 .wma
// 内容但在 128 码元内有 NUL 时，readURLChain 在 NUL 处截断并归为格式不合（chainMalformed），与无 NUL/读失败的
// chainStrErr 严格区分。
func TestReadURLChainUnpairedSurrogateMalformed(t *testing.T) {
	if chainMalformed == chainStrErr {
		t.Fatal("chainMalformed 与 chainStrErr 不得相等")
	}

	encodeUnits := func(units []uint16) []byte {
		b := make([]byte, 2*len(units))
		for i, u := range units {
			binary.LittleEndian.PutUint16(b[2*i:], u)
		}
		return b
	}
	withUnit := func(prefix string, bad uint16, suffix string) []byte {
		var u []uint16
		for _, r := range prefix {
			u = append(u, uint16(r))
		}
		u = append(u, bad)
		for _, r := range suffix {
			u = append(u, uint16(r))
		}
		u = append(u, 0)
		return encodeUnits(u)
	}

	cases := []struct {
		name string
		raw  []byte
	}{
		{"含不成对高代理项 0xD800 的 .wma 网址（带 NUL）", withUnit("http://stream4.qqmusic.qq.com/000Jpt", 0xD800, ".wma")},
		{"含不成对低代理项 0xDC00 的 .wma 网址（带 NUL）", withUnit("http://stream4.qqmusic.qq.com/000Jpt", 0xDC00, ".wma")},
		{"含合法代理对非 ASCII 字符的 .wma 网址（带 NUL）", utf16z("http://stream4.qqmusic.qq.com/abc\U0001F3B5.wma")},
		{"普通非 .wma 串（带 NUL）", utf16z("not a song url")},
		{"非 .wma 扩展名（.mp3，带 NUL）", utf16z("http://stream4.qqmusic.qq.com/000JptHs40Om4N.mp3")},
		{"本地路径（带 NUL）", utf16z(`E:\music\song.flac`)},
		{"带尾部参数的记录串（带 NUL）", utf16z("http://stream4.qqmusic.qq.com/000JptHs40Om4N.wma0=000JptHs40Om4N&")},
		{"空串（首码元即 NUL）", utf16z("")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			page := make([]byte, wideReadPage)
			copy(page, c.raw)
			s := chainSpace(testChainPage, privRegion(testChainPage, page))
			got, st := readURLChain(s.source(), testChainRoot)
			if st != chainMalformed || got != "" {
				t.Fatalf("readURLChain = (%q, %s)，want (\"\", malformed)", got, st.reportCode())
			}
		})
	}
}
