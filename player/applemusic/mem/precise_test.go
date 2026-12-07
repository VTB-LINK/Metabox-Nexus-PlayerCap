package mem

import (
	"encoding/binary"
	"math"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

// fakeProcMem 模拟跨进程只读内存与私有读写堆扫描，供精确模式离线确定性测试使用。
type fakeProcMem struct {
	regions   []fakeRegion
	scanCount int
	onRead    func(addr uintptr, n int)
}

type fakeRegion struct {
	base uintptr
	data []byte
}

func (f *fakeProcMem) addRegion(base uintptr, size int) *fakeRegion {
	f.regions = append(f.regions, fakeRegion{base: base, data: make([]byte, size)})
	return &f.regions[len(f.regions)-1]
}

func (f *fakeProcMem) putBytes(addr uintptr, b []byte) {
	for i := range f.regions {
		rg := &f.regions[i]
		if addr >= rg.base && addr+uintptr(len(b)) <= rg.base+uintptr(len(rg.data)) {
			copy(rg.data[addr-rg.base:], b)
			return
		}
	}
	panic("fakeProcMem.putBytes: address out of range")
}

func (f *fakeProcMem) putU64(addr uintptr, v uint64) {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], v)
	f.putBytes(addr, b[:])
}

func (f *fakeProcMem) putU32(addr uintptr, v uint32) {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], v)
	f.putBytes(addr, b[:])
}

func (f *fakeProcMem) putU8(addr uintptr, v uint8) {
	f.putBytes(addr, []byte{v})
}

func (f *fakeProcMem) putF64(addr uintptr, v float64) {
	f.putU64(addr, math.Float64bits(v))
}

func (f *fakeProcMem) writeHString(hdrAddr, bufAddr uintptr, flags uint32, s string, withNUL bool) {
	u := utf16.Encode([]rune(s))
	f.putU32(hdrAddr+0, flags)
	f.putU32(hdrAddr+4, uint32(len(u)))
	f.putU64(hdrAddr+16, uint64(bufAddr))
	raw := make([]byte, (len(u)+1)*2)
	for i, c := range u {
		binary.LittleEndian.PutUint16(raw[i*2:], c)
	}
	if !withNUL {
		binary.LittleEndian.PutUint16(raw[len(u)*2:], 0x0041)
	}
	f.putBytes(bufAddr, raw)
}

func (f *fakeProcMem) readAt(addr uintptr, buf []byte) bool {
	if addr < minUserAddr || addr > maxUserAddr || len(buf) == 0 {
		return false
	}
	for i := range f.regions {
		rg := &f.regions[i]
		if addr >= rg.base && addr+uintptr(len(buf)) <= rg.base+uintptr(len(rg.data)) {
			copy(buf, rg.data[addr-rg.base:addr-rg.base+uintptr(len(buf))])
			if f.onRead != nil {
				f.onRead(addr, len(buf))
			}
			return true
		}
	}
	return false
}

func (f *fakeProcMem) scanRegions(fn func(base uintptr, data []byte) bool) {
	f.scanCount++
	for i := range f.regions {
		if !fn(f.regions[i].base, f.regions[i].data) {
			return
		}
	}
}

// 变异自证（实测）：
//   - 去掉 readHStringFrom 末尾 NUL（uint16 == 0x0000）检查 →「缺少结尾 NUL」用例变红；
//   - 去掉 readHStringFrom 的 flags ∈ {0, 1} 检查 →「非法 flags / 伪结构体指针」用例变红。
func TestReadHStringRejectsNonHStringStruct(t *testing.T) {
	m := &fakeProcMem{}
	m.addRegion(0x100000, 0x20000)

	// 1. 合法常规字符串（flags=0 和 flags=1，含中文与代理对 emoji）
	m.writeHString(0x100100, 0x101000, 0, "Hello 世界 🎵", true)
	if got, ok := readHStringFrom(m, 0x100100); !ok || got != "Hello 世界 🎵" {
		t.Fatalf("合法 HSTRING(flags=0) 解码失败: got=(%q, %v)", got, ok)
	}
	m.writeHString(0x100120, 0x101100, 1, "FastRef", true)
	if got, ok := readHStringFrom(m, 0x100120); !ok || got != "FastRef" {
		t.Fatalf("合法 HSTRING(flags=1) 解码失败: got=(%q, %v)", got, ok)
	}

	// 2. length == 0 立即返回 ("", true)
	m.putU32(0x100140+0, 0)
	m.putU32(0x100140+4, 0)
	m.putU64(0x100140+16, 0)
	if got, ok := readHStringFrom(m, 0x100140); !ok || got != "" {
		t.Fatalf("length==0 应返回 (\"\", true)，got=(%q, %v)", got, ok)
	}

	// 3. 越界指针
	for _, badPtr := range []uintptr{0, 0x100, 0xFFFF, 0x800000000000} {
		if got, ok := readHStringFrom(m, badPtr); ok {
			t.Errorf("越界指针 %#x 应拒收，却返回 %q", badPtr, got)
		}
	}

	// 4. 非法 flags（模拟 state_out.txt +0x1C0 伪结构体指针形态：+0x00 是指针低 32 位而非 0/1）
	m.writeHString(0x100200, 0x101200, 0xFFDB6500, "garbled", true)
	if got, ok := readHStringFrom(m, 0x100200); ok {
		t.Errorf("非法 flags(0xFFDB6500) 伪结构体应拒收，却返回 %q", got)
	}
	m.writeHString(0x100220, 0x101220, 2, "badflag", true)
	if got, ok := readHStringFrom(m, 0x100220); ok {
		t.Errorf("非法 flags(2) 应拒收，却返回 %q", got)
	}

	// 5. 越界 length (> 8192)
	m.putU32(0x100240+0, 0)
	m.putU32(0x100240+4, 8193)
	m.putU64(0x100240+16, 0x101300)
	if got, ok := readHStringFrom(m, 0x100240); ok {
		t.Errorf("超长 length(8193) 应拒收，却返回 %q", got)
	}

	// 6. 非法 dataPtr
	m.putU32(0x100260+0, 0)
	m.putU32(0x100260+4, 4)
	m.putU64(0x100260+16, 0x800000001234)
	if got, ok := readHStringFrom(m, 0x100260); ok {
		t.Errorf("非法 dataPtr 应拒收，却返回 %q", got)
	}

	// 7. 缺少结尾 NUL（非 0x0000）
	m.writeHString(0x100280, 0x101400, 0, "NoNullTerm", false)
	if got, ok := readHStringFrom(m, 0x100280); ok {
		t.Errorf("缺少结尾 NUL 的伪 HSTRING 应拒收，却返回 %q", got)
	}

	// 8. 数据区不可读
	m.putU32(0x1002A0+0, 0)
	m.putU32(0x1002A0+4, 16)
	m.putU64(0x1002A0+16, 0x999000) // 未映射
	if got, ok := readHStringFrom(m, 0x1002A0); ok {
		t.Errorf("不可读 dataPtr 应拒收，却返回 %q", got)
	}
}

func TestParseMetricsJSON(t *testing.T) {
	// 1. 数字 subscription-adam-id（实测形态）
	raw1 := `{"store-front":"143444-2,42 t:music31","ids":{"lyric-id":"AP_1110121977","subscription-adam-id":1110121977}}`
	parsed, hasIDs, adam, lyr, sf := parseMetricsJSON(raw1)
	if !parsed || !hasIDs || adam != "1110121977" || lyr != "AP_1110121977" || sf != "143444-2,42 t:music31" {
		t.Fatalf("数字 adam-id 解析失败: parsed=%v hasIDs=%v adam=%q lyr=%q sf=%q", parsed, hasIDs, adam, lyr, sf)
	}

	// 2. 字符串 subscription-adam-id
	raw2 := `{"store-front":"143441-1,29","ids":{"lyric-id":"LYR_42","subscription-adam-id":"1552791427"}}`
	parsed, hasIDs, adam, lyr, sf = parseMetricsJSON(raw2)
	if !parsed || !hasIDs || adam != "1552791427" || lyr != "LYR_42" || sf != "143441-1,29" {
		t.Fatalf("字符串 adam-id 解析失败: parsed=%v hasIDs=%v adam=%q lyr=%q sf=%q", parsed, hasIDs, adam, lyr, sf)
	}

	// 3. 在线纯音乐：ids 存在但 lyric-id 为空，adam-id 为 0
	raw3 := `{"store-front":"cn","ids":{"lyric-id":"","subscription-adam-id":0}}`
	parsed, hasIDs, adam, lyr, sf = parseMetricsJSON(raw3)
	if !parsed || !hasIDs || adam != "" || lyr != "" || sf != "cn" {
		t.Fatalf("空 lyric-id / 零 adam-id 解析失败: parsed=%v hasIDs=%v adam=%q lyr=%q sf=%q", parsed, hasIDs, adam, lyr, sf)
	}

	// 4. 非法 JSON 容错
	parsed, hasIDs, adam, lyr, sf = parseMetricsJSON("{broken json")
	if parsed || hasIDs || adam != "" || lyr != "" || sf != "" {
		t.Fatalf("非法 JSON 应返回零值: parsed=%v hasIDs=%v", parsed, hasIDs)
	}
}

// 变异自证（实测）：去掉 selectCMTimebase 多候选极差 > 0.05s 的歧义拒锁分支后，
// 双竞争时间线用例返回 AgentClockCMTimebase 而非 AgentClockAmbiguousTB，本用例变红。
func TestSelectCMTimebaseFiltersAndAmbiguity(t *testing.T) {
	const (
		qpcSec   = 1000.0
		uiPosSec = 50.0
		durSec   = 200.0
	)
	mkValid := func(addr uintptr, c0Sec, a0Sec, rate float64) tbCandidate {
		return tbCandidate{
			addr:     addr,
			masterTB: 0,
			a0Val:    int64(a0Sec * 1e9),
			a0Scale:  1_000_000_000,
			a0Flags:  1,
			rate:     rate,
			c0Val:    int64(c0Sec * 1e9),
			c0Scale:  1_000_000_000,
			c0Flags:  1,
		}
	}

	// 1. 混合各类应被过滤的垃圾候选 + 1 个合法候选 → 唯一命中合法者
	good := mkValid(0x2000100, 40.0, 989.5, 1.0) // t_tb = 40 + (1000 - 989.5)*1 = 50.5 (delta=+0.5)
	cands := []tbCandidate{
		// a0 == 0 纪元时钟
		{addr: 0x1001, masterTB: 0, a0Val: 0, a0Scale: 1e9, a0Flags: 1, rate: 1.0, c0Val: 8_000_000 * 1e9, c0Scale: 1e9, c0Flags: 1},
		// masterTB != 0（子时间基）
		func() tbCandidate { c := good; c.addr = 0x1002; c.masterTB = 0x9999; return c }(),
		// a0 无效（flags & 1 == 0）
		func() tbCandidate { c := good; c.addr = 0x1003; c.a0Flags = 0; return c }(),
		// c0 Indefinite（flags & 0x1C != 0）
		func() tbCandidate { c := good; c.addr = 0x1004; c.c0Flags = 1 | 0x10; return c }(),
		// a0.timescale != 1e9
		func() tbCandidate { c := good; c.addr = 0x1005; c.a0Scale = 48000; return c }(),
		// c0.timescale <= 0
		func() tbCandidate { c := good; c.addr = 0x1006; c.c0Scale = 0; return c }(),
		// c0Sec > durSec + 2.0
		mkValid(0x1007, 205.0, 999.0, 1.0),
		// rate 越界（< 0.25 或 > 4.0）
		mkValid(0x1008, 50.5, 1000.0, 0.0),
		mkValid(0x1009, 50.5, 1000.0, 5.0),
		// t_tb - uiPosSec 超出 [-0.5, +2.5]
		mkValid(0x100A, 48.0, 1000.0, 1.0), // delta = -2.0
		mkValid(0x100B, 53.0, 1000.0, 1.0), // delta = +3.0
		good,
	}
	got := selectCMTimebase(cands, uiPosSec, durSec, qpcSec)
	if got.Kind != AgentClockCMTimebase || got.TBAddr != good.addr || math.Abs(got.TBPosSec-50.5) > 1e-6 {
		t.Fatalf("应唯一选中合法候选 0x%X (50.5s)，got %+v", good.addr, got)
	}

	// 2. 两个竞争候选极差 > 0.05s（50.2s 与 51.0s）→ 判歧义拒锁
	ambig := selectCMTimebase([]tbCandidate{
		mkValid(0x3001, 50.2, 1000.0, 1.0),
		mkValid(0x3002, 51.0, 1000.0, 1.0),
	}, uiPosSec, durSec, qpcSec)
	if ambig.Kind != AgentClockAmbiguousTB || ambig.TBAddr != 0 {
		t.Fatalf("竞争双候选应返回 AgentClockAmbiguousTB 不锁定，got %+v", ambig)
	}

	// 3. 两个同步候选极差 <= 0.05s（50.20s 与 50.24s）→ 允许绑定
	synced := selectCMTimebase([]tbCandidate{
		mkValid(0x4001, 50.20, 1000.0, 1.0),
		mkValid(0x4002, 50.24, 1000.0, 1.0),
	}, uiPosSec, durSec, qpcSec)
	if synced.Kind != AgentClockCMTimebase || synced.TBAddr == 0 {
		t.Fatalf("极差 <= 0.05s 的同源候选应允许绑定，got %+v", synced)
	}
}

func TestPreciseReaderUISteadyStateZeroScanAndBackoff(t *testing.T) {
	m := &fakeProcMem{}
	m.addRegion(0x200000, 0x20000)

	const svcBase uintptr = 0x7FF000000000
	spec := knownUISpec11792

	// 构造 Player 单例 @ 0x201000
	const (
		playerRoot uintptr = 0x201000
		iPlayer    uintptr = playerRoot + 0x10
		psAddr     uintptr = 0x202000
		npiAddr    uintptr = 0x203000
		artAddr    uintptr = 0x204000
		uriAddr    uintptr = 0x205000
		lyrAddr    uintptr = 0x206000
	)
	m.putU64(playerRoot, uint64(svcBase+spec.PlayerRootVT))
	m.putU64(iPlayer, uint64(svcBase+spec.IPlayerVT))
	m.putU64(iPlayer+spec.OffNowPlayingItem, uint64(npiAddr))
	m.putU64(iPlayer+spec.OffPlayerState, uint64(psAddr))

	// IPlayerState: playing (CanPause=1)
	m.putU64(psAddr, uint64(svcBase+spec.IPlayerStateVT))
	m.putU8(psAddr+spec.OffCanPlay, 0)
	m.putU8(psAddr+spec.OffCanPause, 1)
	m.putU8(psAddr+spec.OffCanStop, 1)

	// INowPlayingItem
	m.putU64(npiAddr, uint64(svcBase+spec.INowPlayingItemVT))
	m.putU64(npiAddr+spec.OffPlayQueueItemID, 1919)
	m.writeHString(0x207000, 0x208000, 0, "Test Song", true)
	m.writeHString(0x207020, 0x208200, 0, "Artist A — Album B", true)
	m.putU64(npiAddr+spec.OffName, 0x207000)
	m.putU64(npiAddr+spec.OffSubtitle, 0x207020)
	m.putU8(npiAddr+spec.OffIsPlaceholder, 0)
	m.putU8(npiAddr+spec.OffIsRadio, 0)
	m.putU8(npiAddr+spec.OffCanBePositioned, 1)
	m.putU64(npiAddr+spec.OffCurrentPosition, uint64(int64(42.5*1e7)))
	m.putU64(npiAddr+spec.OffDuration, uint64(int64(210.0*1e7)))
	m.putU64(npiAddr+spec.OffArtwork, uint64(artAddr))
	m.putU64(npiAddr+spec.OffLyricsInfo, uint64(lyrAddr))

	// Artwork -> Uri -> HSTRING
	m.putU64(artAddr, uint64(svcBase+spec.ArtworkVT))
	m.putU64(artAddr+spec.OffArtworkURI, uint64(uriAddr))
	m.writeHString(0x207040, 0x208400, 0, "amp-artwork-id://1.dbid/0EFF839F-C5DD-4299-BDE1-8C2980BDA4B0_1.1", true)
	m.putU64(uriAddr+spec.OffURIHString, 0x207040)

	// LyricsInfo -> MetricsJSON
	m.putU64(lyrAddr, uint64(svcBase+spec.LyricsInfoVT))
	m.writeHString(0x207060, 0x208600, 0, `{"store-front":"cn","ids":{"lyric-id":"AP_123","subscription-adam-id":123}}`, true)
	m.putU64(lyrAddr+spec.OffMetricsJSON, 0x207060)

	pr := &PreciseReader{
		uiSpec:  spec,
		svcBase: svcBase,
		uiMem:   m,
	}

	t0 := time.Unix(1000, 0)
	snap, err := pr.ReadUI(t0)
	if err != nil {
		t.Fatalf("首次 ReadUI 失败: %v", err)
	}
	if m.scanCount != 1 {
		t.Fatalf("首次 ReadUI 应扫描 1 次，got %d", m.scanCount)
	}
	if snap.Kind != UIStateHasItem || !snap.IsPlaying || snap.PlayQueueItemID != 1919 ||
		snap.Name != "Test Song" || snap.Subtitle != "Artist A — Album B" ||
		math.Abs(snap.UIPosSec-42.5) > 1e-6 || math.Abs(snap.DurSec-210.0) > 1e-6 ||
		snap.ArtworkURI != "amp-artwork-id://1.dbid/0EFF839F-C5DD-4299-BDE1-8C2980BDA4B0_1.1" ||
		!snap.HasLyricsInfo || !snap.HasMetricsIDs || snap.AdamID != "123" || snap.LyricID != "AP_123" || snap.Storefront != "cn" {
		t.Fatalf("首次 ReadUI 快照不符: %+v", snap)
	}

	// 稳态连续 5 次读取：零堆扫！同时验证电台 IsPlaying = !CanPlay && CanStop 分支
	m.putU8(psAddr+spec.OffCanPlay, 0)
	m.putU8(psAddr+spec.OffCanPause, 0)
	m.putU8(psAddr+spec.OffCanStop, 1)
	for i := 1; i <= 5; i++ {
		snap, err = pr.ReadUI(t0.Add(time.Duration(i) * 50 * time.Millisecond))
		if err != nil || snap.Kind != UIStateHasItem || !snap.IsPlaying {
			t.Fatalf("稳态 ReadUI #%d（电台分支）失败: snap=%+v err=%v", i, snap, err)
		}
	}
	if m.scanCount != 1 {
		t.Fatalf("稳态读 UI 必须零堆扫，scanCount 仍应为 1，got %d", m.scanCount)
	}

	// INowPlayingItem == 0 → UIStateNoSong
	m.putU64(iPlayer+spec.OffNowPlayingItem, 0)
	m.putU8(psAddr+spec.OffCanStop, 0)
	snap, err = pr.ReadUI(t0.Add(500 * time.Millisecond))
	if err != nil || snap.Kind != UIStateNoSong || snap.IsPlaying {
		t.Fatalf("无曲目时应返回 UIStateNoSong，got %+v err=%v", snap, err)
	}

	// 破坏 playerRoot 首 qword → 立即清缓存重扫（scanCount=2），未命中后按 1s / 2s / 5s 退避
	m.putU64(playerRoot, 0xDEADBEEF)
	tFail := t0.Add(1 * time.Second)
	snap, _ = pr.ReadUI(tFail)
	if snap.Kind != UIStateIndeterminate || m.scanCount != 2 {
		t.Fatalf("vtable 失配应立即重扫 1 次并返回 Indeterminate，got kind=%v scanCount=%d", snap.Kind, m.scanCount)
	}
	// 500ms 后仍在 1s 退避期内 → 不扫描
	snap, _ = pr.ReadUI(tFail.Add(500 * time.Millisecond))
	if snap.Kind != UIStateIndeterminate || m.scanCount != 2 {
		t.Fatalf("1s 退避期内不应扫描，got scanCount=%d", m.scanCount)
	}
	// 1s 后触发第 3 次扫描，进入 2s 退避
	_, _ = pr.ReadUI(tFail.Add(1 * time.Second))
	if m.scanCount != 3 {
		t.Fatalf("1s 后应触发重扫，got scanCount=%d", m.scanCount)
	}
	// 再过 1.5s 仍在 2s 退避期内 → 不扫描
	_, _ = pr.ReadUI(tFail.Add(2500 * time.Millisecond))
	if m.scanCount != 3 {
		t.Fatalf("2s 退避期内不应扫描，got scanCount=%d", m.scanCount)
	}
	// 满 2s（tFail + 3s）触发第 4 次扫描，进入 5s 退避
	_, _ = pr.ReadUI(tFail.Add(3 * time.Second))
	if m.scanCount != 4 {
		t.Fatalf("2s 后应触发重扫，got scanCount=%d", m.scanCount)
	}
	// 再过 4s（tFail + 7s）仍在 5s 退避期内 → 不扫描；满 5s（tFail + 8s）才扫
	_, _ = pr.ReadUI(tFail.Add(7 * time.Second))
	if m.scanCount != 4 {
		t.Fatalf("5s 退避期内不应扫描，got scanCount=%d", m.scanCount)
	}
	_, _ = pr.ReadUI(tFail.Add(8 * time.Second))
	if m.scanCount != 5 {
		t.Fatalf("5s 后应触发重扫，got scanCount=%d", m.scanCount)
	}
}

func TestPreciseReaderAgentClockCMTimebaseAndAudioEngine(t *testing.T) {
	am := &fakeProcMem{}
	am.addRegion(0x300000, 0x20000)

	const (
		agBase uintptr = 0x7FF600000000
		cmBase uintptr = 0x7FF700000000
		cfBase uintptr = 0x7FF800000000
		tbISA  uintptr = cfBase + 0x1F91E0
		tbTID  uint64  = 42
	)
	// 用静态区模拟 module 内存读（typeID 槽、CF class 表）
	am.addRegion(cmBase+0x1000, 0x1000)
	am.addRegion(cfBase+0x2000, 0x2000)
	am.putU64(cmBase+0x1040, tbTID)                      // TBTypeIDSlotRVA = 0x1040
	am.putU64(cfBase+0x2100+uintptr(tbTID)*8, 0x1157290) // CFClassTableRVA = 0x2100
	am.putU64(cfBase+0x3100+uintptr(tbTID)*8, uint64(tbISA))

	spec := AgentSpec{
		TBOffMasterTB:       0x88,
		TBOffA0:             0xA0,
		TBOffRate:           0xB8,
		TBOffC0:             0xC0,
		TBTypeIDSlotRVA:     0x1040,
		CFClassTableRVA:     0x2100,
		CFObjCClassTableRVA: 0x3100,
		PlayerMgrVT:         0xE391B8,
		AEEnabled:           true,
		OffITPlayer:         0x70,
		OffAudioEngine:      0x1E8,
		OffAESampleRate:     0x10,
		OffAESampleRate2:    0x38,
		OffAEFrames:         0x228,
		KnownVersion:        false, // 未知版本以验证严格契约校验
	}

	writeTB := func(addr uintptr, a0Sec, c0Sec, rate float64) {
		am.putU64(addr+0x00, uint64(tbISA))
		am.putU32(addr+0x08, uint32(tbTID<<8)) // cfinfo 含 typeID
		am.putU64(addr+spec.TBOffMasterTB, 0)
		am.putU64(addr+spec.TBOffA0, uint64(int64(a0Sec*1e9)))
		am.putU32(addr+spec.TBOffA0+8, 1_000_000_000)
		am.putU32(addr+spec.TBOffA0+12, 1)
		am.putF64(addr+spec.TBOffRate, rate)
		am.putU64(addr+spec.TBOffC0, uint64(int64(c0Sec*1e9)))
		am.putU32(addr+spec.TBOffC0+8, 1_000_000_000)
		am.putU32(addr+spec.TBOffC0+12, 1)
	}

	// 同时写入合法 AudioEngine（用于验证 CMTimebase 歧义时不误落入 AudioEngine，以及无 TB 时正常启用）
	const (
		pmAddr uintptr = 0x302000
		itAddr uintptr = 0x303000
		aeAddr uintptr = 0x304000
	)
	am.putU64(pmAddr, uint64(agBase+spec.PlayerMgrVT))
	am.putU64(pmAddr+spec.OffITPlayer, uint64(itAddr))
	am.putU64(itAddr, uint64(agBase+0xD00000)) // 落在 .rdata [0xCFB000, 0x10E0000)
	am.putU64(itAddr+spec.OffAudioEngine, uint64(aeAddr))
	am.putF64(aeAddr+spec.OffAESampleRate, 48000)
	am.putF64(aeAddr+spec.OffAESampleRate2, 48000)
	am.putF64(aeAddr+spec.OffAEFrames, 96000)

	now := time.Unix(2000, 0)
	pr := &PreciseReader{
		agentSpec:       spec,
		agentSpecOK:     true,
		agentBase:       agBase,
		cmBase:          cmBase,
		cfBase:          cfBase,
		agentRdataStart: 0xCFB000,
		agentRdataEnd:   0x10E0000,
		agentMem:        am,
		nowFn:           func() time.Time { return now },
	}

	// 场景 A：单个活跃 CMTimebase → 绑定后稳态零堆扫
	writeTB(0x301000, 990.0, 20.0, 1.0) // qpc=1000 => 30.0s
	s1 := pr.ReadAgentClock(true, 29.5, 200.0, 1000.0)
	if s1.Kind != AgentClockCMTimebase || s1.TBAddr != 0x301000 || math.Abs(s1.TBPosSec-30.0) > 1e-6 {
		t.Fatalf("应锁定 CMTimebase @0x301000 (30.0s)，got %+v", s1)
	}
	scansAfterBind := am.scanCount
	s2 := pr.ReadAgentClock(true, 30.0, 200.0, 1000.5)
	if s2.Kind != AgentClockCMTimebase || math.Abs(s2.TBPosSec-30.5) > 1e-6 || am.scanCount != scansAfterBind {
		t.Fatalf("已绑定 CMTimebase 应零堆扫直读 30.5s，got %+v scans=%d/%d", s2, am.scanCount, scansAfterBind)
	}

	// 场景 B：InvalidateTB 后存在双竞争 CMTimebase（30.0s 与 31.0s）→ 直接返回 AgentClockAmbiguousTB，
	// 退避期内后续拍同样保持 AgentClockAmbiguousTB 且零额外堆扫，不误落入 AudioEngine
	pr.InvalidateTB()
	writeTB(0x301200, 990.0, 21.0, 1.0) // qpc=1000 => 31.0s
	sAmbig := pr.ReadAgentClock(true, 29.8, 200.0, 1000.0)
	if sAmbig.Kind != AgentClockAmbiguousTB {
		t.Fatalf("双竞争 TB 应直接返回 AgentClockAmbiguousTB 而非回落 AudioEngine，got %+v", sAmbig)
	}
	scansAfterAmbig := am.scanCount
	now = now.Add(100 * time.Millisecond)
	sAmbigBackoff := pr.ReadAgentClock(true, 29.9, 200.0, 1000.1)
	if sAmbigBackoff.Kind != AgentClockAmbiguousTB || am.scanCount != scansAfterAmbig {
		t.Fatalf("歧义退避期内应保持 AgentClockAmbiguousTB 且零堆扫，got %+v scans=%d/%d", sAmbigBackoff, am.scanCount, scansAfterAmbig)
	}

	// 场景 C：清除两个 TB，无活跃 CMTimebase 时启用 AudioEngine（未知版本需先观测到播放期间 frames 正向推进）
	am.putU64(0x301000, 0)
	am.putU64(0x301200, 0)
	now = now.Add(2 * time.Second) // 越过 TB 扫描退避
	if sFirst := pr.ReadAgentClock(true, 2.0, 200.0, 1002.0); sFirst.Kind != AgentClockNone {
		t.Fatalf("未知版本首次观测尚未看到帧推进，应先返回 AgentClockNone 交由 UIPos 过渡，got %+v", sFirst)
	}
	am.putF64(aeAddr+spec.OffAEFrames, 98400)
	now = now.Add(50 * time.Millisecond)
	sAE := pr.ReadAgentClock(true, 2.05, 200.0, 1002.05)
	if sAE.Kind != AgentClockAudioEngine || sAE.AEAddr != aeAddr || sAE.AESampleRate != 48000 || sAE.AEFrames != 98400 {
		t.Fatalf("未知版本观测到帧推进后应命中 AudioEngine，got %+v", sAE)
	}

	// 未知版本拒绝非标准采样率（22050）
	am.putF64(aeAddr+spec.OffAESampleRate, 22050)
	am.putF64(aeAddr+spec.OffAESampleRate2, 22050)
	if sBadSR := pr.ReadAgentClock(true, 2.0, 200.0, 1002.1); sBadSR.Kind != AgentClockNone {
		t.Fatalf("未知版本遇到非标准采样率 22050 应拒收返回 AgentClockNone，got %+v", sBadSR)
	}
	// 已知版本允许 [8000, 384000]
	pr.agentSpec.KnownVersion = true
	if sKnownSR := pr.ReadAgentClock(true, 2.0, 200.0, 1002.2); sKnownSR.Kind != AgentClockAudioEngine || sKnownSR.AESampleRate != 22050 {
		t.Fatalf("已知版本应接受 [8000, 384000] 内采样率 22050，got %+v", sKnownSR)
	}
}

func TestPreciseReaderUnknownVersionAudioEngineAdvanceContract(t *testing.T) {
	const (
		agBase  uintptr = 0x7FF600000000
		pmAddr  uintptr = 0x302000
		itAddr  uintptr = 0x303000
		aeAddr1 uintptr = 0x304000
		aeAddr2 uintptr = 0x305000
	)
	spec := AgentSpec{
		TBOffMasterTB:    0x88,
		TBOffA0:          0xA0,
		TBOffRate:        0xB8,
		TBOffC0:          0xC0,
		PlayerMgrVT:      0xE391B8,
		AEEnabled:        true,
		OffITPlayer:      0x70,
		OffAudioEngine:   0x1E8,
		OffAESampleRate:  0x10,
		OffAESampleRate2: 0x38,
		OffAEFrames:      0x228,
		KnownVersion:     false,
	}

	newHarness := func() (*PreciseReader, *fakeProcMem, *time.Time) {
		am := &fakeProcMem{}
		am.addRegion(0x300000, 0x20000)
		am.putU64(pmAddr, uint64(agBase+spec.PlayerMgrVT))
		am.putU64(pmAddr+spec.OffITPlayer, uint64(itAddr))
		am.putU64(itAddr, uint64(agBase+0xD00000))
		am.putU64(itAddr+spec.OffAudioEngine, uint64(aeAddr1))
		am.putF64(aeAddr1+spec.OffAESampleRate, 48000)
		am.putF64(aeAddr1+spec.OffAESampleRate2, 48000)
		am.putF64(aeAddr1+spec.OffAEFrames, 96000)
		am.putF64(aeAddr2+spec.OffAESampleRate, 48000)
		am.putF64(aeAddr2+spec.OffAESampleRate2, 48000)
		am.putF64(aeAddr2+spec.OffAEFrames, 96000)

		now := time.Unix(3000, 0)
		pr := &PreciseReader{
			agentSpec:       spec,
			agentSpecOK:     true,
			agentBase:       agBase,
			agentRdataStart: 0xCFB000,
			agentRdataEnd:   0x10E0000,
			agentMem:        am,
			nowFn:           func() time.Time { return now },
		}
		return pr, am, &now
	}

	// 1. 恒定 frames=96000 跨超过 2s：始终返回 AgentClockNone，超时满 2s 后禁用本会话 AudioEngine
	t.Run("ConstantFramesDisablesAudioEngineAfterTimeout", func(t *testing.T) {
		pr, am, now := newHarness()
		for _, dt := range []time.Duration{0, 500 * time.Millisecond, 1500 * time.Millisecond, 2 * time.Second, 2500 * time.Millisecond} {
			*now = time.Unix(3000, 0).Add(dt)
			s := pr.ReadAgentClock(true, 10.0, 200.0, 100.0+dt.Seconds())
			if s.Kind != AgentClockNone {
				t.Fatalf("dt=%v 恒定帧计数不得放行 AudioEngine，got %+v", dt, s)
			}
		}
		// 超时禁用后，即使 frames 后续发生变化也不再恢复（直至重新附着）
		*now = time.Unix(3000, 0).Add(3 * time.Second)
		am.putF64(aeAddr1+spec.OffAEFrames, 120000)
		if s := pr.ReadAgentClock(true, 11.0, 200.0, 103.0); s.Kind != AgentClockNone {
			t.Fatalf("超时禁用后不应再返回 AudioEngine，got %+v", s)
		}
		*now = time.Unix(3000, 0).Add(3100 * time.Millisecond)
		am.putF64(aeAddr1+spec.OffAEFrames, 124800)
		if s := pr.ReadAgentClock(true, 11.1, 200.0, 103.1); s.Kind != AgentClockNone {
			t.Fatalf("超时禁用后即使继续推进也不应恢复，got %+v", s)
		}
	})

	// 2. 同一 aeAddr 播放期间正向推进 96000 -> 98400 放行；已验证后若持续冻结满 2s 同样契约失败禁用
	t.Run("ForwardAdvanceVerifiesAndLaterFreezeDisables", func(t *testing.T) {
		pr, am, now := newHarness()
		if s := pr.ReadAgentClock(true, 10.0, 200.0, 100.0); s.Kind != AgentClockNone {
			t.Fatalf("首拍应返回 AgentClockNone 记录起点，got %+v", s)
		}
		*now = now.Add(50 * time.Millisecond)
		am.putF64(aeAddr1+spec.OffAEFrames, 98400)
		s := pr.ReadAgentClock(true, 10.05, 200.0, 100.05)
		if s.Kind != AgentClockAudioEngine || s.AEAddr != aeAddr1 || s.AEFrames != 98400 {
			t.Fatalf("正向推进后应放行 AgentClockAudioEngine，got %+v", s)
		}
		// 未满 2s 间歇未推进（如高频轮询同一音频块内）仍维持放行
		*now = now.Add(500 * time.Millisecond)
		if s2 := pr.ReadAgentClock(true, 10.55, 200.0, 100.55); s2.Kind != AgentClockAudioEngine {
			t.Fatalf("已验证且冻结未满 2s 应维持 AudioEngine，got %+v", s2)
		}
		// 同 aeAddr 持续冻结满 2s → 契约失败禁用
		*now = now.Add(1500 * time.Millisecond)
		if s3 := pr.ReadAgentClock(true, 12.05, 200.0, 102.05); s3.Kind != AgentClockNone {
			t.Fatalf("已验证后持续冻结满 2s 应禁用并返回 AgentClockNone，got %+v", s3)
		}
		*now = now.Add(100 * time.Millisecond)
		am.putF64(aeAddr1+spec.OffAEFrames, 105600)
		if s4 := pr.ReadAgentClock(true, 12.15, 200.0, 102.15); s4.Kind != AgentClockNone {
			t.Fatalf("冻结禁用后直至重附着前应持续返回 AgentClockNone，got %+v", s4)
		}
	})

	// 3. 暂停、引擎重建（aeAddr 变化）与重新附着正确重置状态
	t.Run("PauseRebuildAndReattachResetState", func(t *testing.T) {
		pr, am, now := newHarness()

		// 3a. 未验证前暂停：t=0 观测 -> t=1.5s 暂停（重置起点）-> t=5s 恢复 -> t=5.1s 推进验证通过
		if s := pr.ReadAgentClock(true, 10.0, 200.0, 100.0); s.Kind != AgentClockNone {
			t.Fatalf("t=0 首拍应返回 AgentClockNone，got %+v", s)
		}
		*now = now.Add(1500 * time.Millisecond)
		if s := pr.ReadAgentClock(false, 10.0, 200.0, 101.5); s.Kind != AgentClockNone {
			t.Fatalf("未验证且暂停时应返回 AgentClockNone，got %+v", s)
		}
		*now = now.Add(3500 * time.Millisecond)
		if s := pr.ReadAgentClock(true, 10.0, 200.0, 105.0); s.Kind != AgentClockNone {
			t.Fatalf("暂停后恢复首拍应重新起算起点而非直接超时，got %+v", s)
		}
		*now = now.Add(100 * time.Millisecond)
		am.putF64(aeAddr1+spec.OffAEFrames, 98400)
		if s := pr.ReadAgentClock(true, 10.1, 200.0, 105.1); s.Kind != AgentClockAudioEngine {
			t.Fatalf("暂停恢复后正向推进应验证通过，got %+v", s)
		}
		// 已验证后长暂停（>2s）不触发冻结失败
		*now = now.Add(5 * time.Second)
		if s := pr.ReadAgentClock(false, 10.1, 200.0, 110.1); s.Kind != AgentClockAudioEngine {
			t.Fatalf("已验证后暂停不应被误判失败，got %+v", s)
		}

		// 3b. 引擎重建（aeAddr1 -> aeAddr2）重置观察起点
		pr2, am2, now2 := newHarness()
		if s := pr2.ReadAgentClock(true, 10.0, 200.0, 100.0); s.Kind != AgentClockNone {
			t.Fatalf("aeAddr1 首拍应返回 AgentClockNone，got %+v", s)
		}
		*now2 = now2.Add(1500 * time.Millisecond)
		am2.putU64(itAddr+spec.OffAudioEngine, uint64(aeAddr2))
		if s := pr2.ReadAgentClock(true, 10.0, 200.0, 101.5); s.Kind != AgentClockNone {
			t.Fatalf("切换至 aeAddr2 首拍应重置起点，got %+v", s)
		}
		*now2 = now2.Add(1000 * time.Millisecond) // 距 aeAddr1 已 2.5s，但距 aeAddr2 仅 1.0s
		if s := pr2.ReadAgentClock(true, 10.0, 200.0, 102.5); s.Kind != AgentClockNone {
			t.Fatalf("aeAddr2 仅观测 1s 应仍处于观察期，got %+v", s)
		}
		*now2 = now2.Add(100 * time.Millisecond)
		am2.putF64(aeAddr2+spec.OffAEFrames, 98400)
		if s := pr2.ReadAgentClock(true, 10.1, 200.0, 102.6); s.Kind != AgentClockAudioEngine || s.AEAddr != aeAddr2 {
			t.Fatalf("引擎重建后 aeAddr2 推进应正常放行（不被 aeAddr1 旧起点误超时），got %+v", s)
		}

		// 3c. 重新附着（closeAgent / resetAgentState）清除契约失败禁用状态
		pr3, am3, now3 := newHarness()
		_ = pr3.ReadAgentClock(true, 10.0, 200.0, 100.0)
		*now3 = now3.Add(2100 * time.Millisecond)
		if s := pr3.ReadAgentClock(true, 10.0, 200.0, 102.1); s.Kind != AgentClockNone {
			t.Fatalf("冻结满 2s 应禁用 AudioEngine，got %+v", s)
		}
		// 模拟 Agent 进程重启并重新附着
		pr3.closeAgent()
		pr3.agentBase = agBase
		pr3.agentMem = am3
		*now3 = now3.Add(100 * time.Millisecond)
		if s := pr3.ReadAgentClock(true, 10.0, 200.0, 102.2); s.Kind != AgentClockNone {
			t.Fatalf("重附着后首拍应重新开始观察并返回 AgentClockNone，got %+v", s)
		}
		*now3 = now3.Add(50 * time.Millisecond)
		am3.putF64(aeAddr1+spec.OffAEFrames, 98400)
		if s := pr3.ReadAgentClock(true, 10.05, 200.0, 102.25); s.Kind != AgentClockAudioEngine {
			t.Fatalf("重附着后正常推进应恢复 AudioEngine，got %+v", s)
		}
	})

	// 4. 同 aeAddr 播放期间帧计数回退归零（换歌/跳转重置）：重建基线，推进即恢复且不被旧高水位误禁用；若停滞于 0 满 2s 则正确禁用
	t.Run("FrameResetRebaselinesAndStallAtZeroDisables", func(t *testing.T) {
		// 4a. 477600 -> 480000 验证通过后回退至 0，再每 50ms +2400 持续超过 2.5s（始终 < 480000）
		pr, am, now := newHarness()
		am.putF64(aeAddr1+spec.OffAEFrames, 477600)
		if s := pr.ReadAgentClock(true, 9.95, 200.0, 100.0); s.Kind != AgentClockNone {
			t.Fatalf("首拍应返回 AgentClockNone，got %+v", s)
		}
		*now = now.Add(50 * time.Millisecond)
		am.putF64(aeAddr1+spec.OffAEFrames, 480000)
		if s := pr.ReadAgentClock(true, 10.0, 200.0, 100.05); s.Kind != AgentClockAudioEngine || s.AEFrames != 480000 {
			t.Fatalf("477600 -> 480000 推进后应验证放行，got %+v", s)
		}

		// 回退到 0：当拍重建基线并返回 AgentClockNone
		*now = now.Add(50 * time.Millisecond)
		am.putF64(aeAddr1+spec.OffAEFrames, 0)
		if s := pr.ReadAgentClock(true, 0.0, 200.0, 100.10); s.Kind != AgentClockNone {
			t.Fatalf("帧计数回退归零当拍应返回 AgentClockNone 重建基线，got %+v", s)
		}

		// 随后每 50ms 增长 2400 持续 2.6s（52 拍，终值 124800 仍远低于旧高水位 480000）
		for step := 1; step <= 52; step++ {
			*now = now.Add(50 * time.Millisecond)
			wantFrames := float64(step * 2400)
			am.putF64(aeAddr1+spec.OffAEFrames, wantFrames)
			s := pr.ReadAgentClock(true, float64(step)*0.05, 200.0, 100.10+float64(step)*0.05)
			if s.Kind != AgentClockAudioEngine || s.AEAddr != aeAddr1 || s.AEFrames != wantFrames {
				t.Fatalf("step=%d (elapsed=%v, frames=%.0f) 回退后正常推进不应被旧高水位误禁用，got %+v",
					step, time.Duration(step)*50*time.Millisecond, wantFrames, s)
			}
		}

		// 4b. 同 aeAddr 验证通过后回退至 0 并持续停滞在 0 满 2s -> 正确触发 aeContractFailed 禁用
		pr2, am2, now2 := newHarness()
		am2.putF64(aeAddr1+spec.OffAEFrames, 477600)
		_ = pr2.ReadAgentClock(true, 9.95, 200.0, 100.0)
		*now2 = now2.Add(50 * time.Millisecond)
		am2.putF64(aeAddr1+spec.OffAEFrames, 480000)
		if s := pr2.ReadAgentClock(true, 10.0, 200.0, 100.05); s.Kind != AgentClockAudioEngine {
			t.Fatalf("应先验证放行，got %+v", s)
		}

		// 回退到 0 并持续停滞满 2s
		*now2 = now2.Add(50 * time.Millisecond)
		am2.putF64(aeAddr1+spec.OffAEFrames, 0)
		if s := pr2.ReadAgentClock(true, 0.0, 200.0, 100.10); s.Kind != AgentClockNone {
			t.Fatalf("回退到 0 当拍应返回 AgentClockNone，got %+v", s)
		}
		for _, dt := range []time.Duration{500 * time.Millisecond, 1000 * time.Millisecond, 500 * time.Millisecond} {
			*now2 = now2.Add(dt)
			if s := pr2.ReadAgentClock(true, 0.5, 200.0, 102.10); s.Kind != AgentClockNone {
				t.Fatalf("停滞于 0 期间不得放行 AudioEngine，got %+v", s)
			}
		}
		// 满 2s 触发禁用后，后续即便帧数开始上涨也不再恢复（直至重附着）
		*now2 = now2.Add(50 * time.Millisecond)
		am2.putF64(aeAddr1+spec.OffAEFrames, 2400)
		if s := pr2.ReadAgentClock(true, 1.0, 200.0, 102.15); s.Kind != AgentClockNone {
			t.Fatalf("回退至 0 停滞满 2s 禁用后不应再恢复，got %+v", s)
		}
		*now2 = now2.Add(50 * time.Millisecond)
		am2.putF64(aeAddr1+spec.OffAEFrames, 4800)
		if s := pr2.ReadAgentClock(true, 1.05, 200.0, 102.20); s.Kind != AgentClockNone {
			t.Fatalf("禁用后继续推进仍应保持 AgentClockNone，got %+v", s)
		}
	})
}

func TestPreciseReaderCloseIdempotentAndDoesNotCloseCallerReader(t *testing.T) {
	caller := &Reader{pid: 12345}
	pr := &PreciseReader{r: caller}
	pr.Close()
	pr.Close() // 幂等不 panic
	if caller.PID() != 12345 {
		t.Fatalf("PreciseReader.Close 不应修改调用方的 Reader")
	}
}

func TestPreciseReaderScanTTMLAndQPC(t *testing.T) {
	m := &fakeProcMem{}
	m.addRegion(0x400000, 0x4000)
	doc := `<tt xmlns="http://www.w3.org/ns/ttml" xmlns:itunes="http://music.apple.com/lyric-ttml-internal"><body><p begin="00:01.000" end="00:03.000">line</p></body></tt>`
	m.putBytes(0x400100, utf16LE(doc))

	// 未存活时 ScanTTML 报错
	pr := &PreciseReader{uiMem: m, validFn: func() bool { return false }}
	if _, err := pr.ScanTTML(); err == nil {
		t.Fatal("主进程不存活时 ScanTTML 应返回 error")
	}

	// 存活时只扫出 TTML
	pr.validFn = func() bool { return true }
	docs, err := pr.ScanTTML()
	if err != nil {
		t.Fatalf("ScanTTML 失败: %v", err)
	}
	if len(docs) != 1 || docs[0].Text != doc || len(docs[0].Addrs) != 1 || docs[0].Addrs[0] != 0x400100 {
		t.Fatalf("ScanTTML 结果不符: %+v", docs)
	}

	// QPCSec 单调非负
	q1 := pr.QPCSec()
	q2 := pr.QPCSec()
	if q1 <= 0 || q2 < q1 {
		t.Fatalf("QPCSec 应为正且单调非减: q1=%v q2=%v", q1, q2)
	}
}

func TestPreciseReaderArtworkFallbackFlag(t *testing.T) {
	setup := func(spec UISpec, withArtwork bool) (*PreciseReader, time.Time) {
		m := &fakeProcMem{}
		m.addRegion(0x200000, 0x20000)

		const (
			svcBase    uintptr = 0x7FF000000000
			playerRoot uintptr = 0x201000
			iPlayer    uintptr = playerRoot + 0x10
			psAddr     uintptr = 0x202000
			npiAddr    uintptr = 0x203000
			artAddr    uintptr = 0x204000
			uriAddr    uintptr = 0x205000
		)
		m.putU64(playerRoot, uint64(svcBase+spec.PlayerRootVT))
		m.putU64(iPlayer, uint64(svcBase+spec.IPlayerVT))
		m.putU64(iPlayer+spec.OffNowPlayingItem, uint64(npiAddr))
		m.putU64(iPlayer+spec.OffPlayerState, uint64(psAddr))

		m.putU64(psAddr, uint64(svcBase+spec.IPlayerStateVT))
		m.putU8(psAddr+spec.OffCanPause, 1)

		m.putU64(npiAddr, uint64(svcBase+spec.INowPlayingItemVT))
		m.putU64(npiAddr+spec.OffPlayQueueItemID, 7)
		m.writeHString(0x207000, 0x208000, 0, "Fallback Song", true)
		m.putU64(npiAddr+spec.OffName, 0x207000)
		m.putU8(npiAddr+spec.OffCanBePositioned, 1)
		m.putU64(npiAddr+spec.OffDuration, uint64(int64(180*1e7)))
		if withArtwork {
			m.putU64(npiAddr+spec.OffArtwork, uint64(artAddr))
			m.putU64(artAddr, uint64(svcBase+spec.ArtworkVT))
			if spec.OffArtworkURI != 0 {
				m.putU64(artAddr+spec.OffArtworkURI, uint64(uriAddr))
			}
			if spec.OffURIHString != 0 {
				m.writeHString(0x207040, 0x208400, 0, "amp-artwork-id://1.dbid/0EFF839F-C5DD-4299-BDE1-8C2980BDA4B0_1.1", true)
				m.putU64(uriAddr+spec.OffURIHString, 0x207040)
			}
		}

		return &PreciseReader{
			uiSpec:  spec,
			svcBase: svcBase,
			uiMem:   m,
		}, time.Unix(1000, 0)
	}

	// 1. 正常完整 spec（有合法 Artwork URI 与无 Artwork 均）→ ArtworkFallback 必须为 false
	prNormal, t0 := setup(knownUISpec11792, true)
	snap, err := prNormal.ReadUI(t0)
	if err != nil || snap.Kind != UIStateHasItem {
		t.Fatalf("正常 spec ReadUI 失败: snap=%+v err=%v", snap, err)
	}
	if snap.ArtworkFallback || snap.ArtworkURI == "" {
		t.Fatalf("正常 spec 且合法 Artwork 下应返回 ArtworkURI 且 ArtworkFallback=false，got fallback=%v uri=%q", snap.ArtworkFallback, snap.ArtworkURI)
	}

	// 2. Artwork != 0 且 OffArtworkURI == 0 → ArtworkFallback 必须为 true
	specNoArtURI := knownUISpec11792
	specNoArtURI.OffArtworkURI = 0
	prNoArtURI, t0 := setup(specNoArtURI, true)
	snap, err = prNoArtURI.ReadUI(t0)
	if err != nil || snap.Kind != UIStateHasItem {
		t.Fatalf("OffArtworkURI==0 ReadUI 失败: snap=%+v err=%v", snap, err)
	}
	if !snap.ArtworkFallback || snap.ArtworkURI != "" {
		t.Fatalf("Artwork!=0 且 OffArtworkURI==0 时应置 ArtworkFallback=true 且 ArtworkURI=\"\"，got fallback=%v uri=%q", snap.ArtworkFallback, snap.ArtworkURI)
	}

	// 3. Artwork != 0 且 OffURIHString == 0 → ArtworkFallback 必须为 true
	specNoURIHStr := knownUISpec11792
	specNoURIHStr.OffURIHString = 0
	prNoURIHStr, t0 := setup(specNoURIHStr, true)
	snap, err = prNoURIHStr.ReadUI(t0)
	if err != nil || snap.Kind != UIStateHasItem {
		t.Fatalf("OffURIHString==0 ReadUI 失败: snap=%+v err=%v", snap, err)
	}
	if !snap.ArtworkFallback || snap.ArtworkURI != "" {
		t.Fatalf("Artwork!=0 且 OffURIHString==0 时应置 ArtworkFallback=true 且 ArtworkURI=\"\"，got fallback=%v uri=%q", snap.ArtworkFallback, snap.ArtworkURI)
	}

	// 4. Artwork == 0（明确无封面对象）：即使 OffArtworkURI == 0 亦保持 ArtworkFallback=false（零全扫）
	prNoArt, t0 := setup(specNoArtURI, false)
	snap, err = prNoArt.ReadUI(t0)
	if err != nil || snap.Kind != UIStateHasItem {
		t.Fatalf("Artwork==0 ReadUI 失败: snap=%+v err=%v", snap, err)
	}
	if snap.ArtworkFallback || snap.ArtworkURI != "" {
		t.Fatalf("Artwork==0 时应保持 ArtworkFallback=false 且 ArtworkURI=\"\"，got fallback=%v uri=%q", snap.ArtworkFallback, snap.ArtworkURI)
	}
}

func TestPreciseReaderScanNowPlaying(t *testing.T) {
	m := &fakeProcMem{}
	m.addRegion(0x500000, 0x8000)
	img := fakeJPEG(128)
	chain := coverChain("PropStore 曲目", img)
	const off = 0x1230
	m.putBytes(0x500000+off, chain)

	// 未存活或 uiMem==nil 时报错
	prDead := &PreciseReader{uiMem: m, validFn: func() bool { return false }}
	if _, err := prDead.ScanNowPlaying(); err == nil {
		t.Fatal("主进程不存活时 ScanNowPlaying 应返回 error")
	}
	prNilMem := &PreciseReader{validFn: func() bool { return true }}
	if _, err := prNilMem.ScanNowPlaying(); err == nil {
		t.Fatal("uiMem==nil 时 ScanNowPlaying 应返回 error")
	}

	// 存活时扫出 PropStore 并加上区域基址
	pr := &PreciseReader{uiMem: m, validFn: func() bool { return true }}
	list, err := pr.ScanNowPlaying()
	if err != nil {
		t.Fatalf("ScanNowPlaying 失败: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("应扫出 1 条 PropStore，got %d: %+v", len(list), list)
	}
	got := list[0]
	if got.Addr != 0x500000+off || got.Title != "PropStore 曲目" || got.Artist != "歌手" || got.Album != "专辑" || !got.Full || got.CoverMIME != "image/jpeg" || len(got.Cover) != len(img) {
		t.Fatalf("ScanNowPlaying 结果异常: %+v (want addr=%#x)", got, 0x500000+off)
	}
}

func TestPreciseReaderReadArtworkAndQPCSecPureReadOnly(t *testing.T) {
	t.Setenv("USERPROFILE", t.TempDir())
	t.Setenv("LOCALAPPDATA", t.TempDir())

	pr := &PreciseReader{}
	_, _, _ = pr.ReadArtwork("amp-artwork-id://1.dbid/0EFF839F-C5DD-4299-BDE1-8C2980BDA4B0_1.1")
	if pr.store1Dir != "" || pr.radio2Dir != "" || pr.libDir != "" {
		t.Fatalf("ReadArtwork 不应对 *PreciseReader 惰性写回目录字段，got store1=%q radio2=%q lib=%q",
			pr.store1Dir, pr.radio2Dir, pr.libDir)
	}

	q := pr.QPCSec()
	if q <= 0 {
		t.Fatalf("QPCSec 应返回正值，got %v", q)
	}
	if pr.qpf != 0 {
		t.Fatalf("QPCSec 不应对 *PreciseReader 惰性写回 qpf，got %d", pr.qpf)
	}
}

// 变异自证（已实测）：
//   - 去掉 ReadUI 中 readOptHStr 的 off == 0 保护：OffArtist/OffAlbum==0 时误读结构体首槽 +0x00 vtable
//     指针并解出诱饵串 "VTABLE"，本用例（want Artist="" Album=""）变红。
func TestReadUISnapshotOptionalZeroArtistAlbumOffsets(t *testing.T) {
	const (
		svcBase    uintptr = 0x1000000
		playerRoot uintptr = 0x201000
		iPlayer    uintptr = playerRoot + 0x10
		psAddr     uintptr = 0x202000
		npiAddr    uintptr = 0x203000
		artAddr    uintptr = 0x204000
		uriAddr    uintptr = 0x205000
	)
	spec := knownUISpec11792
	spec.OffArtist = 0
	spec.OffAlbum = 0

	newHarness := func(s UISpec) (*PreciseReader, *fakeProcMem, time.Time) {
		m := &fakeProcMem{}
		m.addRegion(0x200000, 0x20000)
		// 将 INowPlayingItem vtable 所在地址也映射到内存，并在其首部构造形似合法 HSTRING 的诱饵内容；
		// 若 readOptHStr(0) 未在 off==0 时提前返回，将误把 +0x00 vtable 指针当作 HSTRING 解码出 "VTABLE"。
		vtableAddr := svcBase + s.INowPlayingItemVT
		m.addRegion(vtableAddr, 0x1000)
		m.writeHString(vtableAddr, vtableAddr+0x100, 1, "VTABLE", true)

		m.putU64(playerRoot, uint64(svcBase+s.PlayerRootVT))
		m.putU64(iPlayer, uint64(svcBase+s.IPlayerVT))
		m.putU64(iPlayer+s.OffNowPlayingItem, uint64(npiAddr))
		m.putU64(iPlayer+s.OffPlayerState, uint64(psAddr))

		m.putU64(psAddr, uint64(svcBase+s.IPlayerStateVT))
		m.putU8(psAddr+s.OffCanPause, 1)

		m.putU64(npiAddr, uint64(vtableAddr))
		m.putU64(npiAddr+s.OffPlayQueueItemID, 42)
		m.writeHString(0x207000, 0x208000, 0, "Zero Offset Song", true)
		m.writeHString(0x207020, 0x208200, 0, "Singer A — Album B", true)
		m.putU64(npiAddr+s.OffName, 0x207000)
		m.putU64(npiAddr+s.OffSubtitle, 0x207020)
		m.putU8(npiAddr+s.OffCanBePositioned, 1)
		m.putU64(npiAddr+s.OffDuration, uint64(int64(200*1e7)))

		return &PreciseReader{
			uiSpec:  s,
			svcBase: svcBase,
			uiMem:   m,
		}, m, time.Unix(1000, 0)
	}

	// 1. OffArtist==0, OffAlbum==0 且 Artwork==0：Artist/Album 必须为 ""（严禁读 +0x00 vtable）、
	//    Subtitle 正常读出、ArtworkFallback==false
	pr, m, t0 := newHarness(spec)
	snap, err := pr.ReadUI(t0)
	if err != nil || snap.Kind != UIStateHasItem {
		t.Fatalf("ReadUI 失败: snap=%+v err=%v", snap, err)
	}
	if snap.Artist != "" || snap.Album != "" {
		t.Fatalf("OffArtist/OffAlbum 为 0 时不得读取 +0x00 vtable 指针，want Artist=\"\" Album=\"\"，got Artist=%q Album=%q", snap.Artist, snap.Album)
	}
	if snap.Name != "Zero Offset Song" || snap.Subtitle != "Singer A — Album B" {
		t.Fatalf("Name/Subtitle 应正常读取，got Name=%q Subtitle=%q", snap.Name, snap.Subtitle)
	}
	if snap.ArtworkURI != "" || snap.ArtworkFallback {
		t.Fatalf("Artwork==0 时应保持 ArtworkURI=\"\" 且 ArtworkFallback=false，got uri=%q fallback=%v", snap.ArtworkURI, snap.ArtworkFallback)
	}

	// 1b. Artwork==0 且即便 OffArtworkURI==0，明确无封面对象时仍保持 ArtworkFallback=false（零全扫）
	specNoArtURI := spec
	specNoArtURI.OffArtworkURI = 0
	prNoArtURI, _, _ := newHarness(specNoArtURI)
	snapNoArt, err := prNoArtURI.ReadUI(t0)
	if err != nil || snapNoArt.Kind != UIStateHasItem {
		t.Fatalf("OffArtworkURI==0 && Artwork==0 ReadUI 失败: snap=%+v err=%v", snapNoArt, err)
	}
	if snapNoArt.ArtworkURI != "" || snapNoArt.ArtworkFallback {
		t.Fatalf("Artwork==0 时即使 OffArtworkURI==0 也必须保持 ArtworkFallback=false，got uri=%q fallback=%v", snapNoArt.ArtworkURI, snapNoArt.ArtworkFallback)
	}

	// 2. Artwork != 0 且 Artwork.Uri 为空串 → ArtworkURI=="" 且 ArtworkFallback=true
	m.putU64(npiAddr+spec.OffArtwork, uint64(artAddr))
	m.putU64(artAddr, uint64(svcBase+spec.ArtworkVT))
	m.putU64(artAddr+spec.OffArtworkURI, uint64(uriAddr))
	m.writeHString(0x207040, 0x208400, 0, "", true)
	m.putU64(uriAddr+spec.OffURIHString, 0x207040)
	snapEmptyURI, err := pr.ReadUI(t0.Add(50 * time.Millisecond))
	if err != nil || snapEmptyURI.Kind != UIStateHasItem {
		t.Fatalf("Artwork.Uri==\"\" ReadUI 失败: snap=%+v err=%v", snapEmptyURI, err)
	}
	if snapEmptyURI.ArtworkURI != "" || !snapEmptyURI.ArtworkFallback {
		t.Fatalf("Artwork!=0 且 Artwork.Uri==\"\" 时应置 ArtworkURI=\"\" 且 ArtworkFallback=true，got uri=%q fallback=%v",
			snapEmptyURI.ArtworkURI, snapEmptyURI.ArtworkFallback)
	}

	// 3. Artwork != 0 且 Artwork.Uri 为非 amp-artwork-id://（不通过 ParseArtworkURI）→ ArtworkURI=="" 且 ArtworkFallback=true
	m.writeHString(0x207060, 0x208600, 0, "https://example.com/embedded.jpg", true)
	m.putU64(uriAddr+spec.OffURIHString, 0x207060)
	snapNonAmp, err := pr.ReadUI(t0.Add(100 * time.Millisecond))
	if err != nil || snapNonAmp.Kind != UIStateHasItem {
		t.Fatalf("非 amp-artwork-id URI ReadUI 失败: snap=%+v err=%v", snapNonAmp, err)
	}
	if snapNonAmp.ArtworkURI != "" || !snapNonAmp.ArtworkFallback {
		t.Fatalf("Artwork!=0 且 URI 非 amp-artwork-id:// 时应置 ArtworkURI=\"\" 且 ArtworkFallback=true，got uri=%q fallback=%v",
			snapNonAmp.ArtworkURI, snapNonAmp.ArtworkFallback)
	}

	// 4. Artwork != 0 且 Artwork.Uri 为合法 amp-artwork-id:// → 正常返回 ArtworkURI 且 ArtworkFallback=false
	const validURI = "amp-artwork-id://1.dbid/0EFF839F-C5DD-4299-BDE1-8C2980BDA4B0_1.1"
	m.writeHString(0x207080, 0x208800, 0, validURI, true)
	m.putU64(uriAddr+spec.OffURIHString, 0x207080)
	snapValid, err := pr.ReadUI(t0.Add(150 * time.Millisecond))
	if err != nil || snapValid.Kind != UIStateHasItem {
		t.Fatalf("合法 Artwork.Uri ReadUI 失败: snap=%+v err=%v", snapValid, err)
	}
	if snapValid.ArtworkURI != validURI || snapValid.ArtworkFallback {
		t.Fatalf("合法 amp-artwork-id URI 应返回原 URI 且 ArtworkFallback=false，got uri=%q fallback=%v",
			snapValid.ArtworkURI, snapValid.ArtworkFallback)
	}
}

func makeFixedLenTTML(tag byte, targetLen int) string {
	prefix := `<tt xmlns="http://www.w3.org/ns/ttml"><body><p begin="00:01.000" end="00:05.000">`
	suffix := `</p></body></tt>`
	padLen := targetLen - len(prefix) - len(suffix)
	if padLen < 0 {
		panic("targetLen too small")
	}
	return prefix + strings.Repeat(string(tag), padLen) + suffix
}

// 变异自证（已实测）：
//   - 把 maxLyricsHStringLen 改回 8192：LargeTTMLCacheAndTrackSwitchAddressReuse 拒收 len=31358 长串
//     （got state=0 len=0）且 4 个 TearGuard 子测试均未触发大串读取，本用例变红；
//   - 去掉 readDirectLyricsTTML 中的 verifyDirectLyricsConsistent 撕裂复读核验：
//     4 个 TearGuard 子测试（LyricsState 翻转 / OffLyricsTTML 换址 / PlayQueueItemID 变化 /
//     INowPlayingItem 换址）当拍均吐出旧正文（got state=3 len=12000），本用例变红。
func TestReadUILyricsTTMLCacheAndTearGuard(t *testing.T) {
	const (
		svcBase    uintptr = 0x7FF000000000
		playerRoot uintptr = 0x201000
		iPlayer    uintptr = playerRoot + 0x10
		psAddr     uintptr = 0x202000
		npiAddr    uintptr = 0x203000
		npiAddr2   uintptr = 0x203400
		lyrAddr    uintptr = 0x206000
		nameHStr   uintptr = 0x207000
		nameBuf    uintptr = 0x208000
		subHStr    uintptr = 0x207020
		subBuf     uintptr = 0x208200
		ttmlHStr   uintptr = 0x207080
		ttmlHStr2  uintptr = 0x2070A0
		ttmlBody   uintptr = 0x210000
		ttmlBody2  uintptr = 0x240000
	)
	spec := knownUISpec11792

	newHarness := func() (*PreciseReader, *fakeProcMem, time.Time) {
		m := &fakeProcMem{}
		// 0x80000 (512KB) 足够容纳多份 31358 字符 UTF-16LE (62718 字节)
		m.addRegion(0x200000, 0x80000)

		m.putU64(playerRoot, uint64(svcBase+spec.PlayerRootVT))
		m.putU64(iPlayer, uint64(svcBase+spec.IPlayerVT))
		m.putU64(iPlayer+spec.OffNowPlayingItem, uint64(npiAddr))
		m.putU64(iPlayer+spec.OffPlayerState, uint64(psAddr))

		m.putU64(psAddr, uint64(svcBase+spec.IPlayerStateVT))
		m.putU8(psAddr+spec.OffCanPause, 1)

		setupNPI := func(addr uintptr, qid uint64) {
			m.putU64(addr, uint64(svcBase+spec.INowPlayingItemVT))
			m.putU64(addr+spec.OffPlayQueueItemID, qid)
			m.putU64(addr+spec.OffName, uint64(nameHStr))
			m.putU64(addr+spec.OffSubtitle, uint64(subHStr))
			m.putU8(addr+spec.OffCanBePositioned, 1)
			m.putU64(addr+spec.OffDuration, uint64(int64(240*1e7)))
			m.putU64(addr+spec.OffLyricsInfo, uint64(lyrAddr))
		}
		m.writeHString(nameHStr, nameBuf, 0, "Song A", true)
		m.writeHString(subHStr, subBuf, 0, "Artist A — Album A", true)
		setupNPI(npiAddr, 1001)
		setupNPI(npiAddr2, 2002)

		m.putU64(lyrAddr, uint64(svcBase+spec.LyricsInfoVT))
		m.putU32(lyrAddr+spec.OffLyricsState, 3)
		m.putU32(lyrAddr+spec.OffLyricsSource, 3)
		m.putU64(lyrAddr+spec.OffLyricsTTML, uint64(ttmlHStr))

		pr := &PreciseReader{
			uiSpec:  spec,
			svcBase: svcBase,
			uiMem:   m,
		}
		return pr, m, time.Unix(1000, 0)
	}

	// 1 & 2. len=31358 大上限 TTML 读取、稳态 24B 头缓存零正文重读、曲目切换 100% 地址复用不串缓存
	t.Run("LargeTTMLCacheAndTrackSwitchAddressReuse", func(t *testing.T) {
		pr, m, t0 := newHarness()
		ttmlA := makeFixedLenTTML('A', 31358)
		ttmlB := makeFixedLenTTML('B', 31358)
		m.writeHString(ttmlHStr, ttmlBody, 0, ttmlA, true)

		// 常规 readHStringFrom 仍保持 8192 上限不变
		if got, ok := readHStringFrom(m, ttmlHStr); ok {
			t.Fatalf("常规 readHStringFrom 必须维持 8192 上限并拒收 31358 长串，却返回 len=%d", len(got))
		}

		bodyReads := 0
		m.onRead = func(addr uintptr, n int) {
			if addr == ttmlBody {
				bodyReads++
			}
		}

		// 第 1 拍：首读成功返回完整 31358 字符 TTML，正文读取 1 次
		snap1, err := pr.ReadUI(t0)
		if err != nil || snap1.Kind != UIStateHasItem {
			t.Fatalf("第 1 拍 ReadUI 失败: snap=%+v err=%v", snap1, err)
		}
		if !snap1.HasDirectLyrics || !snap1.HasLyricsInfo || snap1.LyricsState != 3 || snap1.LyricsSource != 3 || snap1.LyricsTTML != ttmlA {
			t.Fatalf("第 1 拍直读歌词不符: hasDirect=%v hasInfo=%v state=%d src=%d len=%d",
				snap1.HasDirectLyrics, snap1.HasLyricsInfo, snap1.LyricsState, snap1.LyricsSource, len(snap1.LyricsTTML))
		}
		if bodyReads != 1 {
			t.Fatalf("第 1 拍应读取大块正文 1 次，got %d", bodyReads)
		}

		// 第 2 拍：同一曲目与 HSTRING 头不变 → 命中 24B 头缓存，大块正文零重复读取
		snap2, err := pr.ReadUI(t0.Add(50 * time.Millisecond))
		if err != nil || snap2.Kind != UIStateHasItem {
			t.Fatalf("第 2 拍 ReadUI 失败: snap=%+v err=%v", snap2, err)
		}
		if snap2.LyricsState != 3 || snap2.LyricsTTML != ttmlA {
			t.Fatalf("第 2 拍应复用缓存返回完整 TTML，got state=%d len=%d", snap2.LyricsState, len(snap2.LyricsTTML))
		}
		if bodyReads != 1 {
			t.Fatalf("第 2 拍命中 24B 头缓存时大块正文必须零重复读取，got bodyReads=%d", bodyReads)
		}

		// 第 3 拍：不经 LyricsInfo==0 空窗，切到歌曲 B（新 PlayQueueItemID），100% 复用
		// INowPlayingItem/LyricsInfo/HSTRING/dataPtr 地址与相同 31358 长度，仅替换正文为 ttmlB
		m.putU64(npiAddr+spec.OffPlayQueueItemID, 1002)
		m.writeHString(ttmlHStr, ttmlBody, 0, ttmlB, true)
		snap3, err := pr.ReadUI(t0.Add(100 * time.Millisecond))
		if err != nil || snap3.Kind != UIStateHasItem {
			t.Fatalf("第 3 拍切歌 ReadUI 失败: snap=%+v err=%v", snap3, err)
		}
		if snap3.LyricsState != 3 || snap3.LyricsTTML != ttmlB {
			t.Fatalf("同址等长切歌必须失效旧缓存并读出歌曲 B 正文，got state=%d matchA=%v matchB=%v",
				snap3.LyricsState, snap3.LyricsTTML == ttmlA, snap3.LyricsTTML == ttmlB)
		}
		if bodyReads != 2 {
			t.Fatalf("第 3 拍切歌失效缓存后应重读正文（累计 2 次），got %d", bodyReads)
		}

		// 第 4 拍：同 PlayQueueItemID 下仅 Name 变化（电台/同址复用）也必须失效缓存重读
		ttmlC := makeFixedLenTTML('C', 31358)
		m.writeHString(nameHStr, nameBuf, 0, "Song C", true)
		m.writeHString(ttmlHStr, ttmlBody, 0, ttmlC, true)
		snap4, err := pr.ReadUI(t0.Add(150 * time.Millisecond))
		if err != nil || snap4.LyricsTTML != ttmlC || bodyReads != 3 {
			t.Fatalf("Name 变化时应失效旧缓存重读，got matchC=%v bodyReads=%d err=%v", snap4.LyricsTTML == ttmlC, bodyReads, err)
		}

		// 第 5 拍：仅 Subtitle 变化也必须失效缓存重读
		ttmlD := makeFixedLenTTML('D', 31358)
		m.writeHString(subHStr, subBuf, 0, "Artist D — Album D", true)
		m.writeHString(ttmlHStr, ttmlBody, 0, ttmlD, true)
		snap5, err := pr.ReadUI(t0.Add(200 * time.Millisecond))
		if err != nil || snap5.LyricsTTML != ttmlD || bodyReads != 4 {
			t.Fatalf("Subtitle 变化时应失效旧缓存重读，got matchD=%v bodyReads=%d err=%v", snap5.LyricsTTML == ttmlD, bodyReads, err)
		}

		// 第 6 拍：LyricsState == 2 (StaticLyrics) 同样支持直读与缓存
		staticTxt := "Line 1\nLine 2\nStatic plain lyrics"
		m.putU32(lyrAddr+spec.OffLyricsState, 2)
		m.writeHString(ttmlHStr, ttmlBody, 0, staticTxt, true)
		snap6, err := pr.ReadUI(t0.Add(250 * time.Millisecond))
		if err != nil || snap6.LyricsState != 2 || snap6.LyricsTTML != staticTxt || bodyReads != 5 {
			t.Fatalf("LyricsState=2 应正常读出静态歌词，got state=%d text=%q bodyReads=%d", snap6.LyricsState, snap6.LyricsTTML, bodyReads)
		}

		// 第 7 拍：LyricsState 离开 {2,3}（如变为 1=NoLyrics）时清除缓存，再恢复 State=2 同址复用必重读
		m.putU32(lyrAddr+spec.OffLyricsState, 1)
		snap7, err := pr.ReadUI(t0.Add(300 * time.Millisecond))
		if err != nil || snap7.LyricsState != 1 || snap7.LyricsTTML != "" {
			t.Fatalf("LyricsState=1 应清空 LyricsTTML 并保留 state=1，got state=%d text=%q", snap7.LyricsState, snap7.LyricsTTML)
		}
		m.putU32(lyrAddr+spec.OffLyricsState, 2)
		snap8, err := pr.ReadUI(t0.Add(350 * time.Millisecond))
		if err != nil || snap8.LyricsState != 2 || snap8.LyricsTTML != staticTxt || bodyReads != 6 {
			t.Fatalf("离开 {2,3} 清缓存后重回 State=2 应重新读取正文，got bodyReads=%d", bodyReads)
		}

		// 第 8 拍：Close() 必须清除歌词缓存
		pr.Close()
		snap9, err := pr.ReadUI(t0.Add(400 * time.Millisecond))
		if err != nil || snap9.LyricsTTML != staticTxt || bodyReads != 7 {
			t.Fatalf("Close() 应清除歌词缓存，重读后 bodyReads 应为 7，got %d", bodyReads)
		}
	})

	// 2b. HasDirectLyrics 在 LyricsInfo==0 / vtable 失配时保持 true；+OffLyricsTTML==0 异步瞬态保持原始 LyricsState
	t.Run("HasDirectLyricsContractAndNullTTMLTransient", func(t *testing.T) {
		pr, m, t0 := newHarness()
		ttml := makeFixedLenTTML('Z', 1024)
		m.writeHString(ttmlHStr, ttmlBody, 0, ttml, true)

		bodyReads := 0
		m.onRead = func(addr uintptr, n int) {
			if addr == ttmlBody {
				bodyReads++
			}
		}

		// 先写入缓存
		snap, _ := pr.ReadUI(t0)
		if snap.LyricsTTML != ttml || bodyReads != 1 {
			t.Fatalf("初始读取失败: len=%d bodyReads=%d", len(snap.LyricsTTML), bodyReads)
		}

		// LyricsState=3 但 +OffLyricsTTML == 0（异步填充瞬态）：清缓存、保持原始 LyricsState=3 且 LyricsTTML=""
		m.putU64(lyrAddr+spec.OffLyricsTTML, 0)
		snapNull, _ := pr.ReadUI(t0.Add(50 * time.Millisecond))
		if !snapNull.HasDirectLyrics || snapNull.LyricsState != 3 || snapNull.LyricsTTML != "" {
			t.Fatalf("OffLyricsTTML==0 瞬态应保持 LyricsState=3 且 LyricsTTML=\"\"，got hasDirect=%v state=%d ttml=%q",
				snapNull.HasDirectLyrics, snapNull.LyricsState, snapNull.LyricsTTML)
		}
		// 填回原指针后因之前已清缓存，应重读正文
		m.putU64(lyrAddr+spec.OffLyricsTTML, uint64(ttmlHStr))
		snapBack, _ := pr.ReadUI(t0.Add(100 * time.Millisecond))
		if snapBack.LyricsTTML != ttml || bodyReads != 2 {
			t.Fatalf("异步瞬态清缓存后恢复应重读正文，got bodyReads=%d", bodyReads)
		}

		// LyricsInfo == 0（未开面板）：清缓存且 HasDirectLyrics 保持 true
		m.putU64(npiAddr+spec.OffLyricsInfo, 0)
		snapNoPanel, _ := pr.ReadUI(t0.Add(150 * time.Millisecond))
		if snapNoPanel.Kind != UIStateHasItem || !snapNoPanel.HasDirectLyrics || snapNoPanel.HasLyricsInfo || snapNoPanel.LyricsState != 0 || snapNoPanel.LyricsTTML != "" {
			t.Fatalf("LyricsInfo==0 时 HasDirectLyrics 必须保持 true 且无歌词，got %+v", snapNoPanel)
		}

		// 恢复 LyricsInfo 但破坏其 vtable：清缓存且 HasDirectLyrics 仍保持 true
		m.putU64(npiAddr+spec.OffLyricsInfo, uint64(lyrAddr))
		m.putU64(lyrAddr, 0xDEADBEEF)
		snapBadVT, _ := pr.ReadUI(t0.Add(200 * time.Millisecond))
		if snapBadVT.Kind != UIStateHasItem || !snapBadVT.HasDirectLyrics || snapBadVT.LyricsState != 0 || snapBadVT.LyricsTTML != "" {
			t.Fatalf("LyricsInfo vtable 失配时 HasDirectLyrics 仍保持 true 且不读脏数据，got %+v", snapBadVT)
		}
	})

	// 3. 越界 (>524288)、缺 NUL、非法 flags、不可读数据区 → 清缓存并降级 LyricsState=0, LyricsTTML=""
	t.Run("RejectsOversizeMissingNULBadFlagsAndRPMFailure", func(t *testing.T) {
		pr, m, t0 := newHarness()
		// 3a. 越界 length = 524289 (> maxLyricsHStringLen)
		m.putU32(ttmlHStr+0, 0)
		m.putU32(ttmlHStr+4, 524289)
		m.putU64(ttmlHStr+16, uint64(ttmlBody))
		snap, _ := pr.ReadUI(t0)
		if snap.LyricsState != 0 || snap.LyricsTTML != "" {
			t.Fatalf("越界长度 524289 应拒收并降级 LyricsState=0, LyricsTTML=\"\"，got state=%d len=%d", snap.LyricsState, len(snap.LyricsTTML))
		}

		// 3b. 末尾缺少 0x0000 NUL 哨兵
		m.writeHString(ttmlHStr, ttmlBody, 0, makeFixedLenTTML('N', 10000), false)
		snap, _ = pr.ReadUI(t0.Add(50 * time.Millisecond))
		if snap.LyricsState != 0 || snap.LyricsTTML != "" {
			t.Fatalf("末尾缺 NUL 应拒收并降级 LyricsState=0, LyricsTTML=\"\"，got state=%d len=%d", snap.LyricsState, len(snap.LyricsTTML))
		}

		// 3c. 非法 flags=2
		m.writeHString(ttmlHStr, ttmlBody, 2, makeFixedLenTTML('F', 10000), true)
		snap, _ = pr.ReadUI(t0.Add(100 * time.Millisecond))
		if snap.LyricsState != 0 || snap.LyricsTTML != "" {
			t.Fatalf("非法 flags=2 应拒收并降级 LyricsState=0, LyricsTTML=\"\"，got state=%d len=%d", snap.LyricsState, len(snap.LyricsTTML))
		}

		// 3d. dataPtr 指向未映射区（RPM 失败）
		m.putU32(ttmlHStr+0, 0)
		m.putU32(ttmlHStr+4, 100)
		m.putU64(ttmlHStr+16, 0x999000)
		snap, _ = pr.ReadUI(t0.Add(150 * time.Millisecond))
		if snap.LyricsState != 0 || snap.LyricsTTML != "" {
			t.Fatalf("不可读 dataPtr 应拒收并降级 LyricsState=0, LyricsTTML=\"\"，got state=%d len=%d", snap.LyricsState, len(snap.LyricsTTML))
		}
	})

	// 4. 跨进程并发撕裂复读核验：读取大串正文期间关键字段任一变化即拦截，下一拍稳定后正常读出
	tearCases := []struct {
		name           string
		injectTear     func(m *fakeProcMem)
		expectNextSt   uint32
		expectNextTTML string
	}{
		{
			name: "LyricsStateFlippedTo1DuringBodyRead",
			injectTear: func(m *fakeProcMem) {
				m.putU32(lyrAddr+spec.OffLyricsState, 1)
			},
			expectNextSt:   1,
			expectNextTTML: "",
		},
		{
			name: "TTMLPtrSwappedDuringBodyRead",
			injectTear: func(m *fakeProcMem) {
				m.putU64(lyrAddr+spec.OffLyricsTTML, uint64(ttmlHStr2))
			},
			expectNextSt:   3,
			expectNextTTML: makeFixedLenTTML('2', 12000),
		},
		{
			name: "PlayQueueItemIDChangedDuringBodyRead",
			injectTear: func(m *fakeProcMem) {
				m.putU64(npiAddr+spec.OffPlayQueueItemID, 9999)
				m.writeHString(ttmlHStr, ttmlBody, 0, makeFixedLenTTML('Q', 12000), true)
			},
			expectNextSt:   3,
			expectNextTTML: makeFixedLenTTML('Q', 12000),
		},
		{
			name: "NowPlayingItemPtrChangedDuringBodyRead",
			injectTear: func(m *fakeProcMem) {
				m.putU64(iPlayer+spec.OffNowPlayingItem, uint64(npiAddr2))
				m.putU64(lyrAddr+spec.OffLyricsTTML, uint64(ttmlHStr2))
			},
			expectNextSt:   3,
			expectNextTTML: makeFixedLenTTML('2', 12000),
		},
	}

	for _, tc := range tearCases {
		t.Run("TearGuard_"+tc.name, func(t *testing.T) {
			pr, m, t0 := newHarness()
			staleTTML := makeFixedLenTTML('S', 12000)
			newTTML := makeFixedLenTTML('2', 12000)
			m.writeHString(ttmlHStr, ttmlBody, 0, staleTTML, true)
			m.writeHString(ttmlHStr2, ttmlBody2, 0, newTTML, true)

			tornOnce := false
			m.onRead = func(addr uintptr, n int) {
				if addr == ttmlBody && !tornOnce {
					tornOnce = true
					tc.injectTear(m)
				}
			}

			// 撕裂当拍：必须被复读核验拦截，不得吐出旧/半截文本
			snapTear, err := pr.ReadUI(t0)
			if err != nil || snapTear.Kind != UIStateHasItem {
				t.Fatalf("撕裂当拍 ReadUI 异常: snap=%+v err=%v", snapTear, err)
			}
			if !tornOnce {
				t.Fatal("未触发大块正文读取，撕裂注入未生效")
			}
			if snapTear.LyricsState != 0 || snapTear.LyricsTTML != "" {
				t.Fatalf("撕裂当拍应拦截并降级 LyricsState=0, LyricsTTML=\"\"，got state=%d len=%d",
					snapTear.LyricsState, len(snapTear.LyricsTTML))
			}

			// 下一拍稳定后：正常读出稳定状态与最新正文
			snapStable, err := pr.ReadUI(t0.Add(50 * time.Millisecond))
			if err != nil || snapStable.Kind != UIStateHasItem {
				t.Fatalf("稳定拍 ReadUI 异常: snap=%+v err=%v", snapStable, err)
			}
			if snapStable.LyricsState != tc.expectNextSt || snapStable.LyricsTTML != tc.expectNextTTML {
				t.Fatalf("稳定拍结果不符: want state=%d len=%d, got state=%d len=%d match=%v",
					tc.expectNextSt, len(tc.expectNextTTML), snapStable.LyricsState, len(snapStable.LyricsTTML), snapStable.LyricsTTML == tc.expectNextTTML)
			}
		})
	}
}
