//go:build windows

package main

import (
	"context"
	"encoding/binary"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"Metabox-Nexus-PlayerCap/player/applemusic/mem"
)

// ── Apple Music：换歌后为当前歌全扫 ──

// fakeAM 是假的 Apple Music 进程：位置结构按地址给，全扫交出 songs，ReadBytes 按存储地址交出其 Sig。
type fakeAM struct {
	twins map[uintptr]mem.Twin
	songs []mem.NowPlaying
	scans int
}

func (f *fakeAM) Valid() bool { return true }
func (f *fakeAM) Close()      {}
func (f *fakeAM) ReadTwin(addr uintptr) (mem.Twin, bool) {
	t, ok := f.twins[addr]
	return t, ok
}
func (f *fakeAM) ReadBytes(addr uintptr, n int) ([]byte, bool) {
	for _, s := range f.songs {
		if s.Addr == addr && len(s.Sig) == n {
			return s.Sig, true
		}
	}
	return nil, false
}
func (f *fakeAM) Scan(bool, func()) mem.Snapshot {
	f.scans++
	return mem.Snapshot{Songs: append([]mem.NowPlaying(nil), f.songs...)}
}

type amRig struct {
	t        *testing.T
	f        *fakeAM
	a        *amReader
	clk      time.Time
	lastScan *amScan
}

const amTestTwin = 0x10

// newAMRig 位置结构已认定、时长 200 s（认定过程另见 TestAmCandObserve）。
func newAMRig(t *testing.T) *amRig {
	r := &amRig{t: t, f: &fakeAM{twins: map[uintptr]mem.Twin{amTestTwin: {Dur: 200}}}, clk: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}
	r.a = newAMReader(r.f)
	r.a.now = func() time.Time { return r.clk }
	r.a.twin = amTestTwin
	return r
}

// run 按 100 ms 一拍读 d 时长，返回最后一拍的读数。
func (r *amRig) run(d time.Duration) amReading {
	r.t.Helper()
	var rd amReading
	for end := r.clk.Add(d); r.clk.Before(end); r.clk = r.clk.Add(100 * time.Millisecond) {
		v, err := r.a.read(context.Background())
		if err != nil {
			r.t.Fatal(err)
		}
		if rd = v.(amReading); rd.Scan != nil {
			r.lastScan = rd.Scan
		}
	}
	return rd
}

func (r *amRig) wantStore(rd amReading, title, when string) {
	r.t.Helper()
	if rd.Store == nil || rd.Store.Title != title {
		r.t.Fatalf("%s：代表存储应为 %s，得 %+v", when, title, rd.Store)
	}
}

func amNP(title string, addr uintptr) mem.NowPlaying {
	return mem.NowPlaying{Title: title, Artist: "A", Full: true, Addr: addr, Sig: []byte(title)}
}

// 旧副本残留：换歌后上一首的存储原样留着（盯梢看不出变化），新歌存储在新地址。换歌即全扫，记录换到新歌；逐份记录
// 标出旧副本是上一首期间就在的，选出的是新地址那份。
//
// 变异自证（2026-12-01）：readTwin 换歌分支不排全扫（不置 songScanAt）时，本用例与 TestAmShortLoadLateStore 记录
// 停在 A、TestAmSongScanBudget 换歌后全扫 0 次，三者变红；还原后转绿。
func TestAmSongChangeRescan(t *testing.T) {
	r := newAMRig(t)
	songA, songB := amNP("A", 0x100), amNP("B", 0x200)
	r.f.songs = []mem.NowPlaying{songA}
	r.wantStore(r.run(3*time.Second), "A", "第一首")
	r.f.twins[amTestTwin] = mem.Twin{Dur: 240}
	r.f.songs = []mem.NowPlaying{songA, songB}
	r.wantStore(r.run(time.Second), "B", "换歌后 1 s")
	sc := r.lastScan
	if sc.Pick == nil || sc.Pick.Title != "B" || sc.Pick.Addr != "0x200" || sc.Pick.Prev != "" || !sc.Pick.Full {
		t.Fatalf("选出的应是新地址的 B：%+v", sc.Pick)
	}
	if len(sc.Stores) != 2 || len(sc.Stores[0].List) != 1 || len(sc.Stores[1].List) != 1 ||
		sc.Stores[0].List[0].Prev != amPrevSame || sc.Stores[1].List[0].Prev != "" {
		t.Fatalf("逐份记录应标出 A 是上一首期间就在的：%+v", sc.Stores)
	}
}

// 短加载窗口：时长归零只 100 ms（加载中的全扫只看到旧存储），新歌存储开播 2 s 后才出现，晚于换歌后 1.5 s 的核对。
// 只剩上一首期间就在的副本时按退避重扫，取到新歌。
//
// 变异自证（2026-12-01）：scan 里不把「选出的是上一首期间就在的副本」算作没取到（retry 只看 adopt）时本用例与
// TestAmSongScanBudget 变红，还原后转绿。
func TestAmShortLoadLateStore(t *testing.T) {
	r := newAMRig(t)
	songA, songB := amNP("A", 0x100), amNP("B", 0x200)
	r.f.songs = []mem.NowPlaying{songA}
	r.run(3 * time.Second)
	r.f.twins[amTestTwin] = mem.Twin{Dur: 0}
	r.run(100 * time.Millisecond)
	r.f.twins[amTestTwin] = mem.Twin{Dur: 240}
	r.wantStore(r.run(2*time.Second), "A", "新歌存储出现前")
	r.f.songs = []mem.NowPlaying{songA, songB}
	r.wantStore(r.run(3*time.Second), "B", "新歌存储出现后")
}

// 存储一直暂缺：只剩上一首期间就在的副本时按 amTitleSteps 退避重扫，走完一遍即停；歌手为空的标题稳住前也算没取到。
//
// 变异自证（2026-12-01）：去掉 scheduleSongScan 的次数上限、改为同生产停在末档一直扫时，换歌后 5 分钟内全扫 11 次
// （期望 9），本用例变红；还原后转绿。
func TestAmSongScanBudget(t *testing.T) {
	r := newAMRig(t)
	r.f.songs = []mem.NowPlaying{amNP("A", 0x100)}
	r.run(3 * time.Second)
	before := r.f.scans
	r.f.twins[amTestTwin] = mem.Twin{Dur: 240}
	r.wantStore(r.run(5*time.Minute), "A", "新歌存储一直没出现")
	if got, want := r.f.scans-before, 1+len(amTitleSteps); got != want {
		t.Fatalf("换歌后全扫 %d 次，期望 %d（换歌一次 + 退避 %d 次）", got, want, len(amTitleSteps))
	}
	// 新歌存储换歌即在、歌手非空：换歌一次 + 1.5 s 核对一次
	r = newAMRig(t)
	r.f.songs = []mem.NowPlaying{amNP("A", 0x100)}
	r.run(3 * time.Second)
	before = r.f.scans
	r.f.twins[amTestTwin] = mem.Twin{Dur: 240}
	r.f.songs = append(r.f.songs, amNP("B", 0x200))
	r.run(time.Minute)
	if got := r.f.scans - before; got != 2 {
		t.Fatalf("取到新歌后全扫 %d 次，期望 2（换歌一次、核对一次）", got)
	}
	// 歌手为空的标题：稳住 amEmptyHold 前不采用、继续重扫，稳住后采用
	r = newAMRig(t)
	empty := mem.NowPlaying{Title: "正在连接…", Full: true, Addr: 0x300, Sig: []byte("E")}
	r.f.songs = []mem.NowPlaying{empty}
	r.run(500 * time.Millisecond)
	if r.a.song.resolved {
		t.Fatal("歌手为空的标题未稳住 1.5 s 不应采用")
	}
	r.run(2 * time.Second)
	if !r.a.song.resolved || r.a.song.title != "正在连接…" {
		t.Fatalf("稳住后应采用：%+v", r.a.song)
	}
}

// ── QQ 音乐：读取核对 ──

// fakeQQMem 是假的进程内存：起始地址 → 可读字节；跨出某一块即读不满。
type fakeQQMem map[uintptr][]byte

func (m fakeQQMem) read(addr uintptr, n int) ([]byte, bool) {
	for base, b := range m {
		if addr >= base && addr+uintptr(n) <= base+uintptr(len(b)) {
			return b[addr-base : addr-base+uintptr(n)], true
		}
	}
	return make([]byte, n), false
}

func le(vs ...uint32) []byte {
	b := make([]byte, 4*len(vs))
	for i, v := range vs {
		binary.LittleEndian.PutUint32(b[4*i:], v)
	}
	return b
}

// 宽字符串布局与结构 2：各处指针所指按 ReadWideString 的读法（按页分段读到结束符）都读满才算读满；指针为 0 的不读；
// 任一处读不满报出是哪一处。SSO 布局：堆串按 ssoFromBuf 的条件读 length 字节，内联串不读堆。
//
// 变异自证（2026-12-01）：check 里 wide 不看所指读取的结果时「歌手所指读不满」「结构 2 歌名所指读不满」两例变红；
// SSO 分支不读堆串时「堆串读不满」一例变红；还原后转绿。
// 变异自证（2026-12-03）：wide 改回一次读 512 字节（c.read(uintptr(p), 512)）时「歌手在可读块末尾结束」一例变红；
// 还原后转绿。
func TestQQCheck(t *testing.T) {
	const dll = 0x10000000
	wideLay := qqLayout{Struct1: 0x100, Struct2Ptr: 0x200, NameOff: 0x0, SingerOff: 0x4, SongIDOff: 0x8, Wide: true}
	wideMem := func() fakeQQMem {
		return fakeQQMem{
			dll + 0x100: le(0x20000000, 0x20001000, 7), // 歌名指针、歌手指针、songID
			dll + 0x200: le(0x30000000),                // 结构 2 指针
			0x30000000:  append(make([]byte, 0x64), le(0x20000000, 0)...),
			0x20000000:  make([]byte, 512),
			0x20001000:  make([]byte, 512),
		}
	}
	run := func(name string, lay qqLayout, m fakeQQMem, want string) {
		t.Helper()
		c := &qqCheck{dll: dll, lay: lay, read: m.read}
		got := c.check()
		if (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("%s：得 %q，期望含 %q", name, got, want)
		}
	}
	run("都读满", wideLay, wideMem(), "")
	// 歌手所指放在可读块末尾，块止于页界（0x20002000）：结束符在块内即读满，不要求其后还有 512 字节（#271）。
	m := wideMem()
	m[dll+0x100] = le(0x20000000, 0x20001FF6, 7)
	m[0x20001FF6] = []byte{'A', 0, 'K', 0, 'M', 0, 'U', 0, 0, 0}
	run("歌手在可读块末尾结束", wideLay, m, "")
	m[0x20001FF6] = []byte{'A', 0, 'K', 0, 'M', 0, 'U', 0, 'X', 0}
	run("歌手所指读不满（可读块内无结束符）", wideLay, m, "歌手 0x20001ff6 读到结束符之前未读满")
	m = wideMem()
	m[0x20001000] = make([]byte, 300)
	run("歌手所指读不满（一页内读不满）", wideLay, m, "歌手 0x20001000 读到结束符之前未读满")
	m = wideMem()
	m[0x30000000] = append(make([]byte, 0x64), le(0x40000000, 0)...)
	run("结构 2 歌名所指读不满", wideLay, m, "结构 2 歌名 0x40000000")
	m = wideMem()
	delete(m, 0x30000000)
	run("结构 2 读不出", wideLay, m, "结构 2 歌名指针")
	m = wideMem()
	m[dll+0x200] = le(0)
	delete(m, 0x30000000)
	run("结构 2 指针为 0 不读", wideLay, m, "")
	m = wideMem()
	m[dll+0x100] = le(0, 0x20001000, 7)
	delete(m, 0x20000000)
	m[0x30000000] = append(make([]byte, 0x64), le(0, 0)...)
	run("歌名指针为 0 不读", wideLay, m, "")
	lay := wideLay
	lay.Struct2Ptr = 0
	m = wideMem()
	m[dll+0x100] = le(0x20000000, 0x20001000)
	run("songID 读不满", lay, m, "songID")

	ssoLay := qqLayout{Struct1: 0x100, NameOff: 0x0, SingerOff: 0x18, SongIDOff: 0x30}
	sso := func(length, capacity, ptr uint32) []byte { return append(le(ptr, 0, 0, 0), le(length, capacity)...) }
	ssoMem := func(heap int) fakeQQMem {
		return fakeQQMem{
			dll + 0x100: append(append(sso(5, 31, 0x20000000), sso(3, 15, 0xDEAD)...), le(7)...), // 歌名堆串、歌手内联
			0x20000000:  make([]byte, heap),
		}
	}
	run("SSO 都读满（内联串不读堆）", ssoLay, ssoMem(5), "")
	run("堆串读不满", ssoLay, ssoMem(4), "歌名堆串 0x20000000 读 5 字节未读满")
	m = ssoMem(5)
	m[dll+0x100] = m[dll+0x100][:0x20]
	run("SSO 快照读不满", ssoLay, m, "歌手 0x10000118 读 24 字节未读满")
}

// rpm 按 ReadProcessMemory 的返回值与实际读到的字节数判读满：读本进程里一页可读、下一页不可访问的内存。
//
// 变异自证（2026-12-01）：rpm 恒判读满时后两项变红，还原后转绿。只看返回值、或只看字节数的变体在本用例下都仍判对
// （跨页时 ReadProcessMemory 既返回失败、读到的字节数也不足），两项都核对照的是 readPlayState 的写法。
func TestQQCheckRPM(t *testing.T) {
	const page = 4096
	base, err := windows.VirtualAlloc(0, 2*page, windows.MEM_COMMIT|windows.MEM_RESERVE, windows.PAGE_READWRITE)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.VirtualFree(base, 0, windows.MEM_RELEASE)
	var old uint32
	if err := windows.VirtualProtect(base+page, page, windows.PAGE_NOACCESS, &old); err != nil {
		t.Fatal(err)
	}
	c := &qqCheck{h: windows.CurrentProcess()}
	if _, ok := c.rpm(base+page-8, 8); !ok {
		t.Error("可读页内应读满")
	}
	if _, ok := c.rpm(base+page-8, 16); ok {
		t.Error("跨进不可访问页应判未读满")
	}
	if _, ok := c.rpm(base+page, 4); ok {
		t.Error("不可访问页应判未读满")
	}
}
