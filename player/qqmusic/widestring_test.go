package qqmusic

// 本文件测 ReadWideString 的按页分段读取（#271）：在本进程里分配三页，前两页可读写、第三页不可访问，把串放在页末附近，
// 用本进程句柄经真实的 ReadProcessMemory 读。

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

// u16le 把 s 编为 UTF-16LE 字节；nul 为真时补上结束符。
func u16le(s string, nul bool) []byte {
	u := utf16.Encode([]rune(s))
	if nul {
		u = append(u, 0)
	}
	b := make([]byte, 2*len(u))
	for i, c := range u {
		binary.LittleEndian.PutUint16(b[2*i:], c)
	}
	return b
}

// 结束符之前的各段都读满才算读出；结束符之前有读不出的字节时报读失败、串为空，不交出前半截；读满 maxLen 个码元即止。
//
// 变异自证（2026-12-03，均实测，还原后转绿）：
//   - 恢复一次读 maxLen*2 字节（ReadWide 每段长度改为 limit-len(buf)）：「串在页末结束」「空串占可读区最后 2 字节」
//     「跨两页、在第二页末结束」三例红；
//   - readFull 恒判读满（即旧 ReadBytes 不看结果的读法）：「末一个字符占可读区最后 2 字节」「越过可读区仍无结束符」
//     「奇数地址、可读区末字节为 0」「地址在不可读页」「地址为 0」五例红；
//   - 某段读不满时交出已读到的前半截并判读出：同上五例红；
//   - 每段从本段起点重新按偶数偏移查结束符（跨段的码元不查）：「奇数地址、码元跨页」红；
//   - 读满 maxLen 个码元后还要读结束符：「串长恰为 maxLen、结束符在不可读页」「无结束符，截在 maxLen」两例红。
func TestReadWideStringByPage(t *testing.T) {
	const page = 4096
	base, err := windows.VirtualAlloc(0, 3*page, windows.MEM_COMMIT|windows.MEM_RESERVE, windows.PAGE_READWRITE)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.VirtualFree(base, 0, windows.MEM_RELEASE)
	var old uint32
	if err := windows.VirtualProtect(base+2*page, page, windows.PAGE_NOACCESS, &old); err != nil {
		t.Fatal(err)
	}
	self := windows.CurrentProcess()
	put := func(addr uintptr, b []byte) {
		t.Helper()
		if err := windows.WriteProcessMemory(self, addr, &b[0], uintptr(len(b)), nil); err != nil {
			t.Fatalf("写 %#x 失败：%v", addr, err)
		}
	}
	p1 := base + page    // 第二页（可读）的页首
	end := base + 2*page // 不可访问页的页首，即可读区的末尾
	long := strings.Repeat("y", (page+100-2)/2)
	m := &QQMusicMem{hProcess: uintptr(self)}

	for _, c := range []struct {
		name   string
		addr   uintptr
		data   []byte
		maxLen uint32
		want   string
		ok     bool
	}{
		{"页中间的短串", p1 + 100, u16le("晴天", true), 256, "晴天", true},
		{"页首", p1, u16le("AKMU", true), 256, "AKMU", true},
		{"串在页末结束（结束符占可读区最后 2 字节）", end - 16, u16le("心のプラカード", true), 256, "心のプラカード", true},
		{"空串占可读区最后 2 字节", end - 2, u16le("", true), 256, "", true},
		{"结束符落在下一页（两页都可读）", p1 - 4, u16le("ab", true), 256, "ab", true},
		{"跨两页、在第二页末结束", p1 - 100, u16le(long, true), 3000, long, true},
		{"代理对跨页", p1 - 4, u16le("a\U0001F3B5", true), 256, "a\U0001F3B5", true},
		{"奇数地址、码元跨页", p1 - 3, u16le("AB", true), 256, "AB", true},
		{"串长恰为 maxLen、结束符在不可读页", end - 8, u16le("abcd", false), 4, "abcd", true},
		{"串长恰为 maxLen、其后有结束符", p1 + 100, u16le("abcd", true), 4, "abcd", true},
		{"无结束符，截在 maxLen", p1 + 100, u16le("abcdefgh", false), 4, "abcd", true},
		{"末一个字符占可读区最后 2 字节、结束符在不可读页", end - 4, u16le("ab", false), 256, "", false},
		{"越过可读区仍无结束符", end - 300, u16le("abc", false), 256, "", false},
		{"奇数地址、可读区末字节为 0 而结束符跨进不可读页", end - 3, []byte{'A', 0, 0}, 256, "", false},
		{"地址在不可读页", end + 16, nil, 256, "", false},
		{"地址为 0", 0, nil, 256, "", false},
	} {
		put(base, bytes.Repeat([]byte{0x78}, 2*page)) // 码元 0x7878，不含结束符
		if c.data != nil {
			put(c.addr, c.data)
		}
		got, ok := m.ReadWideString(c.addr, c.maxLen)
		if got != c.want || ok != c.ok {
			t.Errorf("%s：ReadWideString = (%q, %v)，期望 (%q, %v)", c.name, shorten(got), ok, shorten(c.want), c.ok)
		}
	}
}

func shorten(s string) string {
	if r := []rune(s); len(r) > 16 {
		return string(r[:16]) + "…"
	}
	return s
}
