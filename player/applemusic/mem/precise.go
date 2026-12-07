package mem

// 本文件实现 Apple Music 精确模式的跨进程只读采样器（设计 §3.3、§4、§5.2、§6.3）：
//   - OpenPrecise：基于已附加的 AppleMusic.exe 只读句柄解析 UISpec 与可选 AgentSpec；
//   - ReadUI：发现并缓存 AMP.Services.dll 全局 Player 单例，稳态零堆扫直读 IPlayerState /
//     INowPlayingItem / Artwork.Uri / LyricsInfo（MetricsJSON、LyricsState、LyricsSource 与防撕裂大上限 TTML）；
//   - ReadAgentClock：独立按需附着 AMPLibraryAgent.exe，读取第一档 CMTimebase（含候选过滤与
//     0.05s 无歧义门禁）与第二档 AudioEngine（含未知版本契约校验）；
//   - ScanTTML / ReadArtwork / QPCSec。
//
// 严格只读（AGENTS.md §0.1）：不写目标进程内存、不调用 NewCallback，单区 <= 64MB、单次总扫描 <= 1GB。

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"Metabox-Nexus-PlayerCap/i18n"

	"golang.org/x/sys/windows"
)

const (
	agentProcessName = "AMPLibraryAgent.exe"

	minUserAddr uintptr = 0x10000
	maxUserAddr uintptr = 0x7FFFFFFFFFFF

	maxHStringLen       = 8192
	maxLyricsHStringLen = 524288   // 歌词 HSTRING 大上限：512K UTF-16 单元 = 1 MiB
	preciseMaxRegion    = 64 << 20 // 单内存区硬上限 64MB
	preciseMaxScanBytes = 1 << 30  // 单次总扫描字节上限 1GB

	agentAttachInterval    = 2 * time.Second
	aeUnknownFreezeTimeout = 2 * time.Second // 未知版本 AudioEngine 播放期间帧计数连续冻结满 2s 判契约失败
	tbAmbiguityWindow      = 0.05            // 多候选极差 > 0.05s 判歧义拒锁
	cmTimeScaleQPC         = 1_000_000_000
	cmTimeFlagValid        = 1
	cmTimeFlagSpecial      = 0x1C // PositiveInfinity(4) | NegativeInfinity(8) | Indefinite(16)
)

var (
	procQueryPerformanceCounter   = k32.NewProc("QueryPerformanceCounter")
	procQueryPerformanceFrequency = k32.NewProc("QueryPerformanceFrequency")

	scanBackoffSchedule = []time.Duration{
		1 * time.Second,
		2 * time.Second,
		5 * time.Second,
	}
)

// UIStateKind 是精确模式每拍 UI 快照的三分类（设计 §4.1）。
type UIStateKind uint8

const (
	UIStateIndeterminate UIStateKind = iota
	UIStateNoSong
	UIStateHasItem
)

// UISnapshot 是从 AppleMusic.exe 直读的一拍播放状态与曲目元数据。
type UISnapshot struct {
	Kind            UIStateKind
	IsPlaying       bool
	CanPlay         bool
	CanPause        bool
	CanStop         bool
	PlayQueueItemID uint64
	Name            string
	Subtitle        string
	Artist          string
	Album           string
	IsPlaceholder   bool
	IsRadio         bool
	CanBePositioned bool
	UIPosSec        float64
	DurSec          float64
	ArtworkURI      string
	ArtworkFallback bool
	HasLyricsInfo   bool
	HasDirectLyrics bool
	LyricsState     uint32
	LyricsSource    uint32
	LyricsTTML      string
	MetricsParsed   bool
	HasMetricsIDs   bool
	AdamID          string
	LyricID         string
	Storefront      string
}

// AgentClockKind 表示后台 AMPLibraryAgent.exe 时钟采样器的返回档位。
type AgentClockKind uint8

const (
	AgentClockNone AgentClockKind = iota
	AgentClockCMTimebase
	AgentClockAudioEngine
	AgentClockAmbiguousTB
)

// AgentClockSample 是后台高精度时钟的一次采样结果。
type AgentClockSample struct {
	Kind         AgentClockKind
	TBAddr       uintptr
	TBRate       float64
	TBA0Sec      float64
	TBC0Sec      float64
	TBPosSec     float64
	AEAddr       uintptr
	AESampleRate float64
	AEFrames     float64
}

// procMem 抽象跨进程只读内存访问，供离线单测注入确定性内存映像。
type procMem interface {
	readAt(addr uintptr, buf []byte) bool
	scanRegions(fn func(base uintptr, data []byte) bool)
}

// winProcMem 是针对真实 Windows 进程句柄的只读内存读取器。
type winProcMem struct {
	h   windows.Handle
	buf []byte
}

func (w *winProcMem) readAt(addr uintptr, buf []byte) bool {
	if w == nil || w.h == 0 || len(buf) == 0 || !isValidUserAddr(addr) {
		return false
	}
	var n uintptr
	ret, _, _ := procReadProcessMemory.Call(uintptr(w.h), addr,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&n)))
	return ret != 0 && int(n) == len(buf)
}

func (w *winProcMem) scanRegions(fn func(base uintptr, data []byte) bool) {
	if w == nil || w.h == 0 {
		return
	}
	defer func() {
		if cap(w.buf) > preciseMaxRegion {
			w.buf = nil
		}
	}()

	var addr uintptr = minUserAddr
	var totalRead uint64
	for addr < 0x7FFFFFFF0000 {
		var m memoryBasicInformation
		ret, _, _ := procVirtualQueryEx.Call(uintptr(w.h), addr,
			uintptr(unsafe.Pointer(&m)), unsafe.Sizeof(m))
		if ret == 0 {
			return
		}
		next := m.BaseAddress + m.RegionSize
		if next <= addr {
			return
		}
		if m.State == memCommit && m.Type == memPrivate && m.Protect == pageReadWrite &&
			m.RegionSize > 0 && m.RegionSize <= preciseMaxRegion {
			if totalRead+uint64(m.RegionSize) > preciseMaxScanBytes {
				return
			}
			if uintptr(cap(w.buf)) < m.RegionSize {
				w.buf = make([]byte, m.RegionSize)
			}
			chunk := w.buf[:m.RegionSize]
			var read uintptr
			procReadProcessMemory.Call(uintptr(w.h), m.BaseAddress,
				uintptr(unsafe.Pointer(&chunk[0])), m.RegionSize, uintptr(unsafe.Pointer(&read)))
			if read > 0 {
				totalRead += uint64(read)
				if !fn(m.BaseAddress, chunk[:read]) {
					return
				}
			}
		}
		addr = next
	}
}

func isValidUserAddr(addr uintptr) bool {
	return addr >= minUserAddr && addr <= maxUserAddr
}

func readU64From(m procMem, addr uintptr) (uint64, bool) {
	var b [8]byte
	if !m.readAt(addr, b[:]) {
		return 0, false
	}
	return binary.LittleEndian.Uint64(b[:]), true
}

func readU32From(m procMem, addr uintptr) (uint32, bool) {
	var b [4]byte
	if !m.readAt(addr, b[:]) {
		return 0, false
	}
	return binary.LittleEndian.Uint32(b[:]), true
}

func readU8From(m procMem, addr uintptr) (uint8, bool) {
	var b [1]byte
	if !m.readAt(addr, b[:]) {
		return 0, false
	}
	return b[0], true
}

func readF64From(m procMem, addr uintptr) (float64, bool) {
	v, ok := readU64From(m, addr)
	if !ok {
		return 0, false
	}
	return math.Float64frombits(v), true
}

type hstringHeader struct {
	flags   uint32
	length  uint32
	dataPtr uintptr
}

func readHStringHeader(m procMem, hstr uintptr, maxLen uint32) (hstringHeader, bool) {
	if !isValidUserAddr(hstr) {
		return hstringHeader{}, false
	}
	var hdr [24]byte
	if !m.readAt(hstr, hdr[:]) {
		return hstringHeader{}, false
	}
	flags := binary.LittleEndian.Uint32(hdr[0:4])
	if flags != 0 && flags != 1 {
		return hstringHeader{}, false
	}
	length := binary.LittleEndian.Uint32(hdr[4:8])
	if length > maxLen {
		return hstringHeader{}, false
	}
	if length == 0 {
		return hstringHeader{flags: flags, length: 0, dataPtr: 0}, true
	}
	dataPtr := uintptr(binary.LittleEndian.Uint64(hdr[16:24]))
	if !isValidUserAddr(dataPtr) {
		return hstringHeader{}, false
	}
	byteLen := uintptr(length+1) * 2
	if dataPtr+byteLen < dataPtr || dataPtr+byteLen-1 > maxUserAddr {
		return hstringHeader{}, false
	}
	return hstringHeader{flags: flags, length: length, dataPtr: dataPtr}, true
}

func readHStringBody(m procMem, hdr hstringHeader) (string, bool) {
	if hdr.length == 0 {
		return "", true
	}
	raw := make([]byte, int(hdr.length+1)*2)
	if !m.readAt(hdr.dataPtr, raw) {
		return "", false
	}
	if binary.LittleEndian.Uint16(raw[int(hdr.length)*2:]) != 0 {
		return "", false
	}
	u16 := make([]uint16, hdr.length)
	for i := range u16 {
		u16[i] = binary.LittleEndian.Uint16(raw[i*2:])
	}
	return string(utf16.Decode(u16)), true
}

// readHStringFrom 严格按 WinRT HSTRING_HEADER 规范读取跨进程字符串：
// 校验指针范围、flags ∈ {0,1}、length <= 8192、dataPtr 范围与结尾 NUL（uint16 == 0x0000）。
// 任一条件不满足返回 ("", false)，杜绝把非 HSTRING 结构体解成乱码。
func readHStringFrom(m procMem, hstr uintptr) (string, bool) {
	hdr, ok := readHStringHeader(m, hstr, maxHStringLen)
	if !ok {
		return "", false
	}
	return readHStringBody(m, hdr)
}

// parseMetricsJSON 解析 LyricsInfo+0x48 的 MetricsJSON，同时兼容数字与字符串格式的 subscription-adam-id。
func parseMetricsJSON(raw string) (parsed, hasIDs bool, adamID, lyricID, storefront string) {
	if raw == "" {
		return false, false, "", "", ""
	}
	var payload struct {
		Storefront string          `json:"store-front"`
		IDs        json.RawMessage `json:"ids"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return false, false, "", "", ""
	}
	parsed = true
	storefront = strings.TrimSpace(payload.Storefront)

	trimmedIDs := bytes.TrimSpace(payload.IDs)
	if len(trimmedIDs) == 0 || bytes.Equal(trimmedIDs, []byte("null")) {
		return parsed, false, "", "", storefront
	}
	var idsMap map[string]json.RawMessage
	if err := json.Unmarshal(trimmedIDs, &idsMap); err != nil || idsMap == nil {
		return parsed, false, "", "", storefront
	}
	hasIDs = true
	if rawLyric, ok := idsMap["lyric-id"]; ok {
		var s string
		if err := json.Unmarshal(rawLyric, &s); err == nil {
			lyricID = strings.TrimSpace(s)
		}
	}
	if rawAdam, ok := idsMap["subscription-adam-id"]; ok {
		adamID = parseAdamIDToken(rawAdam)
	}
	return parsed, hasIDs, adamID, lyricID, storefront
}

func parseAdamIDToken(raw json.RawMessage) string {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return ""
	}
	// 字符串形式
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return ""
		}
		s = strings.TrimSpace(s)
		if s == "" || s == "0" {
			return ""
		}
		return s
	}
	// 数字形式
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var num json.Number
	if err := dec.Decode(&num); err != nil {
		return ""
	}
	if n, err := strconv.ParseInt(num.String(), 10, 64); err == nil {
		if n <= 0 {
			return ""
		}
		return strconv.FormatInt(n, 10)
	}
	if u, err := strconv.ParseUint(num.String(), 10, 64); err == nil && u > 0 {
		return strconv.FormatUint(u, 10)
	}
	return ""
}

// tbCandidate 是堆扫描收集到的单个 CMTimebase 原始字段。
type tbCandidate struct {
	addr     uintptr
	masterTB uint64
	a0Val    int64
	a0Scale  int32
	a0Flags  uint32
	rate     float64
	c0Val    int64
	c0Scale  int32
	c0Flags  uint32
}

func isValidCMTimeFlags(flags uint32) bool {
	return (flags&cmTimeFlagValid) != 0 && (flags&cmTimeFlagSpecial) == 0
}

func decodeCMTimeAt(buf []byte, off uintptr) (val int64, scale int32, flags uint32, ok bool) {
	if int(off)+16 > len(buf) {
		return 0, 0, 0, false
	}
	val = int64(binary.LittleEndian.Uint64(buf[off:]))
	scale = int32(binary.LittleEndian.Uint32(buf[off+8:]))
	flags = binary.LittleEndian.Uint32(buf[off+12:])
	return val, scale, flags, true
}

// selectCMTimebase 对候选 CMTimebase 执行准入过滤与 0.05s 无歧义门禁（设计 §5.2(1)）。
func selectCMTimebase(cands []tbCandidate, uiPosSec, durSec, qpcSec float64) AgentClockSample {
	var valid []AgentClockSample
	for _, c := range cands {
		if c.masterTB != 0 {
			continue
		}
		if !isValidCMTimeFlags(c.a0Flags) || !isValidCMTimeFlags(c.c0Flags) {
			continue
		}
		if c.a0Val <= 0 || c.a0Scale != cmTimeScaleQPC || c.c0Scale <= 0 {
			continue
		}
		if math.IsNaN(c.rate) || math.IsInf(c.rate, 0) || c.rate < 0.25 || c.rate > 4.0 {
			continue
		}
		a0Sec := float64(c.a0Val) / float64(c.a0Scale)
		c0Sec := float64(c.c0Val) / float64(c.c0Scale)
		if math.IsNaN(c0Sec) || math.IsInf(c0Sec, 0) || c0Sec < 0 || c0Sec > durSec+2.0 {
			continue
		}
		tTB := c0Sec + (qpcSec-a0Sec)*c.rate
		if math.IsNaN(tTB) || math.IsInf(tTB, 0) || tTB < -0.5 || tTB > durSec+2.0 {
			continue
		}
		delta := tTB - uiPosSec
		if delta < -0.5 || delta > 2.5 {
			continue
		}
		valid = append(valid, AgentClockSample{
			Kind:     AgentClockCMTimebase,
			TBAddr:   c.addr,
			TBRate:   c.rate,
			TBA0Sec:  a0Sec,
			TBC0Sec:  c0Sec,
			TBPosSec: tTB,
		})
	}
	if len(valid) == 0 {
		return AgentClockSample{Kind: AgentClockNone}
	}
	if len(valid) >= 2 {
		minT, maxT := valid[0].TBPosSec, valid[0].TBPosSec
		for _, s := range valid[1:] {
			if s.TBPosSec < minT {
				minT = s.TBPosSec
			}
			if s.TBPosSec > maxT {
				maxT = s.TBPosSec
			}
		}
		if maxT-minT > tbAmbiguityWindow {
			return AgentClockSample{Kind: AgentClockAmbiguousTB}
		}
	}
	return valid[0]
}

// lyricsCacheKey 同时绑定父曲目身份与歌词 HSTRING 头字段，避免切歌同址等长复用串缓存。
type lyricsCacheKey struct {
	npiAddr    uintptr
	queueID    uint64
	name       string
	subtitle   string
	lyricsAddr uintptr
	state      uint32
	hstrPtr    uintptr
	hdrFlags   uint32
	hdrLen     uint32
	hdrDataPtr uintptr
}

type lyricsCacheEntry struct {
	valid bool
	key   lyricsCacheKey
	ttml  string
}

// PreciseReader 封装 AppleMusic.exe 与 AMPLibraryAgent.exe 的精确模式只读采样器。
// 不可并发调用；Close() 仅关闭自身打开的 AMPLibraryAgent.exe 句柄，不关闭调用方传入的 *Reader。
type PreciseReader struct {
	r       *Reader
	uiSpec  UISpec
	svcBase uintptr
	uiMem   procMem

	playerRoot       uintptr
	playerNextScan   time.Time
	playerBackoffIdx int
	lyricsCache      lyricsCacheEntry

	// AMPLibraryAgent.exe 独立连接与时钟状态
	agentSpec       AgentSpec
	agentSpecOK     bool
	agentRdataStart uintptr
	agentRdataEnd   uintptr

	agentHandle     windows.Handle
	agentBase       uintptr
	cmBase          uintptr
	cfBase          uintptr
	agentMem        procMem
	agentNextAttach time.Time

	tbTypeID     uint64
	tbISA        uintptr
	tbAddr       uintptr
	tbAmbiguous  bool
	tbNextScan   time.Time
	tbBackoffIdx int

	playerMgrAddr uintptr
	pmNextScan    time.Time
	pmBackoffIdx  int

	// 未知版本 AudioEngine 播放期帧推进契约校验状态（设计 §3.2(2)）
	aeContractFailed bool
	aeVerified       bool
	aeTrackAddr      uintptr
	aeTrackFrames    float64
	aeTrackSince     time.Time

	// 本地封面缓存目录与 QPC 频率
	store1Dir string
	radio2Dir string
	libDir    string
	qpf       int64

	// 测试可注入时钟与存活判定；为 nil 时走真实时间与主 Reader 句柄
	nowFn   func() time.Time
	validFn func() bool
}

// OpenPrecise 基于已附加的 AppleMusic.exe Reader 初始化精确模式采样器。
// 若 UISpec 静态解析与边界校验失败，返回错误以便上层无缝回退至 legacy 扫描引擎；
// 若仅 AgentSpec 不可用，仍正常返回（此时 ReadAgentClock 返回 AgentClockNone，由上层走 UIPos 时钟）。
func OpenPrecise(r *Reader) (*PreciseReader, error) {
	if r == nil || r.h == 0 || !r.Valid() {
		return nil, i18n.Errorf("AppleMusic.exe reader is not attached")
	}
	exePath, err := queryProcessImagePath(r.h)
	if err != nil {
		return nil, i18n.Errorf("failed to query AppleMusic.exe image path: %v", err)
	}
	pkgDir := filepath.Dir(exePath)

	var manifestVer string
	if rawManifest, err := os.ReadFile(filepath.Join(pkgDir, "AppxManifest.xml")); err == nil {
		manifestVer = parseManifestVersion(rawManifest)
	}

	svcPath := filepath.Join(pkgDir, "AMP.Services.dll")
	svcPE, err := os.ReadFile(svcPath)
	if err != nil {
		return nil, i18n.Errorf("Failed to read %s: %v", "AMP.Services.dll", err)
	}
	winmdPath := filepath.Join(pkgDir, "AMP.Services.winmd")
	winmd, err := os.ReadFile(winmdPath)
	if err != nil {
		// 若为已知版本且指纹自检通过，winmd 缺失不影响第一层；未知版本会在 ResolveUISpec 报错
		winmd = nil
	}

	uiSpec, err := ResolveUISpec(manifestVer, svcPE, winmd)
	if err != nil {
		return nil, err
	}

	svcBase, err := findModuleBase(r.pid, "AMP.Services.dll")
	if err != nil {
		return nil, err
	}

	pr := &PreciseReader{
		r:       r,
		uiSpec:  uiSpec,
		svcBase: svcBase,
		uiMem:   &winProcMem{h: r.h},
	}

	// 可选解析 AgentSpec（失配不阻断精确 UI 模式）
	if agPE, err1 := os.ReadFile(filepath.Join(pkgDir, agentProcessName)); err1 == nil {
		if cmPE, err2 := os.ReadFile(filepath.Join(pkgDir, "CoreMedia.dll")); err2 == nil {
			if cfPE, err3 := os.ReadFile(filepath.Join(pkgDir, "CoreFoundation.dll")); err3 == nil {
				if agSpec, err4 := ResolveAgentSpec(manifestVer, agPE, cmPE, cfPE); err4 == nil {
					pr.agentSpec = agSpec
					pr.agentSpecOK = true
					if agImg, err5 := parsePE64(agentProcessName, agPE); err5 == nil && agImg.rdata != nil {
						pr.agentRdataStart = uintptr(agImg.rdata.VirtualAddress)
						pr.agentRdataEnd = uintptr(uint64(agImg.rdata.VirtualAddress) + uint64(secVirtualSpan(agImg.rdata)))
					}
				}
			}
		}
	}

	pr.store1Dir, pr.radio2Dir, pr.libDir = defaultArtworkDirs()
	var freq int64
	procQueryPerformanceFrequency.Call(uintptr(unsafe.Pointer(&freq)))
	pr.qpf = freq
	return pr, nil
}

// Valid 报告主进程 AppleMusic.exe 是否仍存活。
func (p *PreciseReader) Valid() bool {
	if p == nil {
		return false
	}
	if p.validFn != nil {
		return p.validFn()
	}
	return p.r != nil && p.r.Valid()
}

// Close 幂等关闭自身打开的 AMPLibraryAgent.exe 句柄，不关闭调用方传入的主 *Reader。
func (p *PreciseReader) Close() {
	if p == nil {
		return
	}
	p.closeAgent()
	p.playerRoot = 0
	p.clearLyricsCache()
}

func (p *PreciseReader) clearLyricsCache() {
	p.lyricsCache = lyricsCacheEntry{}
}

func (p *PreciseReader) closeAgent() {
	if p.agentHandle != 0 {
		windows.CloseHandle(p.agentHandle)
		p.agentHandle = 0
	}
	p.agentBase = 0
	p.cmBase = 0
	p.cfBase = 0
	p.agentMem = nil
	p.tbTypeID = 0
	p.tbISA = 0
	p.tbAddr = 0
	p.tbAmbiguous = false
	p.playerMgrAddr = 0
	p.aeContractFailed = false
	p.resetAETrackState()
}

func (p *PreciseReader) resetAETrackState() {
	p.aeVerified = false
	p.aeTrackAddr = 0
	p.aeTrackFrames = 0
	p.aeTrackSince = time.Time{}
}

// InvalidateTB 清除已绑定的 CMTimebase 缓存并允许下次播放拍立即重扫。
func (p *PreciseReader) InvalidateTB() {
	if p == nil {
		return
	}
	p.tbAddr = 0
	p.tbAmbiguous = false
	p.tbBackoffIdx = 0
	p.tbNextScan = time.Time{}
}

func (p *PreciseReader) now() time.Time {
	if p.nowFn != nil {
		return p.nowFn()
	}
	return time.Now()
}

func nextBackoffDelay(idx *int) time.Duration {
	i := *idx
	if i >= len(scanBackoffSchedule) {
		i = len(scanBackoffSchedule) - 1
	}
	d := scanBackoffSchedule[i]
	if *idx < len(scanBackoffSchedule)-1 {
		*idx++
	}
	return d
}

// ReadUI 读取一拍精确播放状态与曲目元数据。稳态命中缓存后零堆扫。
func (p *PreciseReader) ReadUI(now time.Time) (UISnapshot, error) {
	if p == nil || p.uiMem == nil {
		return UISnapshot{Kind: UIStateIndeterminate}, nil
	}
	wantRootVT := uint64(p.svcBase + p.uiSpec.PlayerRootVT)
	wantIPlayerVT := uint64(p.svcBase + p.uiSpec.IPlayerVT)

	// 1. 复核缓存的 Player 单例；失配时清缓存并当拍立即重扫一次
	if p.playerRoot != 0 {
		v0, ok0 := readU64From(p.uiMem, p.playerRoot)
		v10, ok10 := readU64From(p.uiMem, p.playerRoot+0x10)
		if !ok0 || !ok10 || v0 != wantRootVT || v10 != wantIPlayerVT {
			p.playerRoot = 0
			p.playerBackoffIdx = 0
			p.playerNextScan = time.Time{}
			p.clearLyricsCache()
		}
	}

	// 2. 未命中时按退避扫描私有 RW 堆定位 Player 单例
	if p.playerRoot == 0 {
		if !p.playerNextScan.IsZero() && now.Before(p.playerNextScan) {
			p.clearLyricsCache()
			return UISnapshot{Kind: UIStateIndeterminate}, nil
		}
		var found uintptr
		p.uiMem.scanRegions(func(base uintptr, data []byte) bool {
			for off := 0; off+0x18 <= len(data); off += 8 {
				if binary.LittleEndian.Uint64(data[off:]) == wantRootVT &&
					binary.LittleEndian.Uint64(data[off+0x10:]) == wantIPlayerVT {
					found = base + uintptr(off)
					return false
				}
			}
			return true
		})
		if found == 0 {
			p.playerNextScan = now.Add(nextBackoffDelay(&p.playerBackoffIdx))
			p.clearLyricsCache()
			return UISnapshot{Kind: UIStateIndeterminate}, nil
		}
		p.playerRoot = found
		p.playerBackoffIdx = 0
		p.playerNextScan = time.Time{}
	}

	// 3. 稳态直读 IPlayer -> IPlayerState / INowPlayingItem
	iPlayer := p.playerRoot + 0x10
	npiRaw, okNPI := readU64From(p.uiMem, iPlayer+p.uiSpec.OffNowPlayingItem)
	psRaw, okPS := readU64From(p.uiMem, iPlayer+p.uiSpec.OffPlayerState)
	if !okNPI || !okPS || psRaw == 0 {
		p.clearLyricsCache()
		return UISnapshot{Kind: UIStateIndeterminate}, nil
	}

	psAddr := uintptr(psRaw)
	psVT, ok := readU64From(p.uiMem, psAddr)
	if !ok || psVT != uint64(p.svcBase+p.uiSpec.IPlayerStateVT) {
		p.clearLyricsCache()
		return UISnapshot{Kind: UIStateIndeterminate}, nil
	}
	canPlayB, ok1 := readU8From(p.uiMem, psAddr+p.uiSpec.OffCanPlay)
	canPauseB, ok2 := readU8From(p.uiMem, psAddr+p.uiSpec.OffCanPause)
	canStopB, ok3 := readU8From(p.uiMem, psAddr+p.uiSpec.OffCanStop)
	if !ok1 || !ok2 || !ok3 {
		p.clearLyricsCache()
		return UISnapshot{Kind: UIStateIndeterminate}, nil
	}
	canPlay := canPlayB != 0
	canPause := canPauseB != 0
	canStop := canStopB != 0
	isPlaying := canPause || (!canPlay && canStop)

	if npiRaw == 0 {
		p.clearLyricsCache()
		return UISnapshot{
			Kind:      UIStateNoSong,
			IsPlaying: isPlaying,
			CanPlay:   canPlay,
			CanPause:  canPause,
			CanStop:   canStop,
		}, nil
	}

	// 4. 一次性读取 INowPlayingItem 固定头部块
	npiAddr := uintptr(npiRaw)
	hdrLen := p.npiReadLen()
	if hdrLen <= 8 || hdrLen > 0x1000 {
		p.clearLyricsCache()
		return UISnapshot{Kind: UIStateIndeterminate}, nil
	}
	hdr := make([]byte, hdrLen)
	if !p.uiMem.readAt(npiAddr, hdr) {
		p.clearLyricsCache()
		return UISnapshot{Kind: UIStateIndeterminate}, nil
	}
	if binary.LittleEndian.Uint64(hdr[0:8]) != uint64(p.svcBase+p.uiSpec.INowPlayingItemVT) {
		p.clearLyricsCache()
		return UISnapshot{Kind: UIStateIndeterminate}, nil
	}

	readOptHStr := func(off uintptr) string {
		if off == 0 || int(off)+8 > len(hdr) {
			return ""
		}
		ptr := uintptr(binary.LittleEndian.Uint64(hdr[off:]))
		if ptr == 0 {
			return ""
		}
		s, ok := readHStringFrom(p.uiMem, ptr)
		if !ok {
			return ""
		}
		return s
	}

	posTicks := int64(binary.LittleEndian.Uint64(hdr[p.uiSpec.OffCurrentPosition:]))
	durTicks := int64(binary.LittleEndian.Uint64(hdr[p.uiSpec.OffDuration:]))

	snap := UISnapshot{
		Kind:            UIStateHasItem,
		IsPlaying:       isPlaying,
		CanPlay:         canPlay,
		CanPause:        canPause,
		CanStop:         canStop,
		PlayQueueItemID: binary.LittleEndian.Uint64(hdr[p.uiSpec.OffPlayQueueItemID:]),
		Name:            readOptHStr(p.uiSpec.OffName),
		Subtitle:        readOptHStr(p.uiSpec.OffSubtitle),
		Artist:          readOptHStr(p.uiSpec.OffArtist),
		Album:           readOptHStr(p.uiSpec.OffAlbum),
		IsPlaceholder:   hdr[p.uiSpec.OffIsPlaceholder] != 0,
		IsRadio:         hdr[p.uiSpec.OffIsRadio] != 0,
		CanBePositioned: hdr[p.uiSpec.OffCanBePositioned] != 0,
		UIPosSec:        float64(posTicks) / 1e7,
		DurSec:          float64(durTicks) / 1e7,
		HasDirectLyrics: p.uiSpec.HasDirectLyrics(),
	}

	// 可选增强 1：Artwork.Uri（Artwork == 0 明确无封面对象保持 ArtworkFallback=false；
	// Artwork != 0 而偏移失配、URI 为空或未通过 ParseArtworkURI 时置 ArtworkFallback=true）
	if artRaw := binary.LittleEndian.Uint64(hdr[p.uiSpec.OffArtwork:]); artRaw != 0 {
		artPtr := uintptr(artRaw)
		if p.uiSpec.OffArtworkURI != 0 && p.uiSpec.OffURIHString != 0 && isValidUserAddr(artPtr) {
			artOK := true
			if p.uiSpec.ArtworkVT != 0 {
				vt, ok := readU64From(p.uiMem, artPtr)
				artOK = ok && vt == uint64(p.svcBase+p.uiSpec.ArtworkVT)
			}
			if artOK {
				if uriPtrRaw, ok := readU64From(p.uiMem, artPtr+p.uiSpec.OffArtworkURI); ok && isValidUserAddr(uintptr(uriPtrRaw)) {
					if hstrRaw, ok := readU64From(p.uiMem, uintptr(uriPtrRaw)+p.uiSpec.OffURIHString); ok && hstrRaw != 0 {
						if uri, ok := readHStringFrom(p.uiMem, uintptr(hstrRaw)); ok {
							if _, _, validURI := ParseArtworkURI(uri); validURI {
								snap.ArtworkURI = uri
							}
						}
					}
				}
			}
		}
		if snap.ArtworkURI == "" {
			snap.ArtworkFallback = true
		}
	}

	// 可选增强 2：LyricsInfo（MetricsJSON、LyricsState、LyricsSource 与防撕裂大上限 TTML）
	if lyrPtr := uintptr(binary.LittleEndian.Uint64(hdr[p.uiSpec.OffLyricsInfo:])); isValidUserAddr(lyrPtr) {
		snap.HasLyricsInfo = true
		lyrOK := false
		if p.uiSpec.LyricsInfoVT != 0 {
			vt, ok := readU64From(p.uiMem, lyrPtr)
			lyrOK = ok && vt == uint64(p.svcBase+p.uiSpec.LyricsInfoVT)
		} else if p.uiSpec.OffMetricsJSON != 0 {
			lyrOK = true
		}
		if !lyrOK {
			p.clearLyricsCache()
		} else {
			if p.uiSpec.OffMetricsJSON != 0 {
				if hstrRaw, ok := readU64From(p.uiMem, lyrPtr+p.uiSpec.OffMetricsJSON); ok && hstrRaw != 0 {
					if rawJSON, ok := readHStringFrom(p.uiMem, uintptr(hstrRaw)); ok {
						snap.MetricsParsed, snap.HasMetricsIDs, snap.AdamID, snap.LyricID, snap.Storefront = parseMetricsJSON(rawJSON)
					}
				}
			}
			if p.uiSpec.LyricsInfoVT != 0 {
				if p.uiSpec.OffLyricsState != 0 {
					if state, ok := readU32From(p.uiMem, lyrPtr+p.uiSpec.OffLyricsState); ok {
						snap.LyricsState = state
					}
				}
				if p.uiSpec.OffLyricsSource != 0 {
					if src, ok := readU32From(p.uiMem, lyrPtr+p.uiSpec.OffLyricsSource); ok {
						snap.LyricsSource = src
					}
				}
			}
			if p.uiSpec.HasDirectLyrics() && (snap.LyricsState == 2 || snap.LyricsState == 3) {
				p.readDirectLyricsTTML(iPlayer, npiAddr, lyrPtr, &snap)
			} else {
				p.clearLyricsCache()
			}
		}
	} else {
		p.clearLyricsCache()
	}

	return snap, nil
}

// readDirectLyricsTTML 读取 ILyricsInfo +OffLyricsTTML 的大上限 HSTRING，
// 带曲目身份绑定 24B 头缓存与跨进程防撕裂复读核验（设计 §3.3、§6.3）。
func (p *PreciseReader) readDirectLyricsTTML(iPlayer, npiAddr, lyrPtr uintptr, snap *UISnapshot) {
	hstrRaw, ok := readU64From(p.uiMem, lyrPtr+p.uiSpec.OffLyricsTTML)
	if !ok {
		p.clearLyricsCache()
		snap.LyricsState = 0
		snap.LyricsTTML = ""
		return
	}
	if hstrRaw == 0 {
		// 异步填充瞬态：清缓存，保持原始 LyricsState 与 LyricsTTML = ""
		p.clearLyricsCache()
		snap.LyricsTTML = ""
		return
	}
	hstrPtr := uintptr(hstrRaw)
	hdr, ok := readHStringHeader(p.uiMem, hstrPtr, maxLyricsHStringLen)
	if !ok {
		p.clearLyricsCache()
		snap.LyricsState = 0
		snap.LyricsTTML = ""
		return
	}

	key := lyricsCacheKey{
		npiAddr:    npiAddr,
		queueID:    snap.PlayQueueItemID,
		name:       snap.Name,
		subtitle:   snap.Subtitle,
		lyricsAddr: lyrPtr,
		state:      snap.LyricsState,
		hstrPtr:    hstrPtr,
		hdrFlags:   hdr.flags,
		hdrLen:     hdr.length,
		hdrDataPtr: hdr.dataPtr,
	}
	if p.lyricsCache.valid && p.lyricsCache.key == key {
		snap.LyricsTTML = p.lyricsCache.ttml
		return
	}

	text, ok := readHStringBody(p.uiMem, hdr)
	if !ok {
		p.clearLyricsCache()
		snap.LyricsState = 0
		snap.LyricsTTML = ""
		return
	}
	if !p.verifyDirectLyricsConsistent(iPlayer, npiAddr, snap.PlayQueueItemID, lyrPtr, snap.LyricsState, hstrPtr) {
		p.clearLyricsCache()
		snap.LyricsState = 0
		snap.LyricsTTML = ""
		return
	}

	p.lyricsCache = lyricsCacheEntry{
		valid: true,
		key:   key,
		ttml:  text,
	}
	snap.LyricsTTML = text
}

func (p *PreciseReader) verifyDirectLyricsConsistent(iPlayer, npiAddr uintptr, wantQueueID uint64, lyrPtr uintptr, wantState uint32, wantHStrPtr uintptr) bool {
	npi2, ok := readU64From(p.uiMem, iPlayer+p.uiSpec.OffNowPlayingItem)
	if !ok || uintptr(npi2) != npiAddr {
		return false
	}
	qid2, ok := readU64From(p.uiMem, npiAddr+p.uiSpec.OffPlayQueueItemID)
	if !ok || qid2 != wantQueueID {
		return false
	}
	lyr2, ok := readU64From(p.uiMem, npiAddr+p.uiSpec.OffLyricsInfo)
	if !ok || uintptr(lyr2) != lyrPtr {
		return false
	}
	state2, ok := readU32From(p.uiMem, lyrPtr+p.uiSpec.OffLyricsState)
	if !ok || state2 != wantState {
		return false
	}
	hstr2, ok := readU64From(p.uiMem, lyrPtr+p.uiSpec.OffLyricsTTML)
	if !ok || uintptr(hstr2) != wantHStrPtr {
		return false
	}
	return true
}

func (p *PreciseReader) npiReadLen() int {
	s := p.uiSpec
	maxEnd := uintptr(8)
	for _, end := range []uintptr{
		s.OffPlayQueueItemID + 8,
		s.OffSubtitle + 8,
		s.OffArtwork + 8,
		s.OffName + 8,
		s.OffIsPlaceholder + 1,
		s.OffIsRadio + 1,
		s.OffCurrentPosition + 8,
		s.OffDuration + 8,
		s.OffCanBePositioned + 1,
		s.OffLyricsInfo + 8,
	} {
		if end > maxEnd {
			maxEnd = end
		}
	}
	if s.OffArtist > 0 && s.OffArtist+8 > maxEnd {
		maxEnd = s.OffArtist + 8
	}
	if s.OffAlbum > 0 && s.OffAlbum+8 > maxEnd {
		maxEnd = s.OffAlbum + 8
	}
	return int(maxEnd)
}

// ReadAgentClock 读取后台 AMPLibraryAgent.exe 高精度时钟（第一档 CMTimebase，第二档 AudioEngine）。
func (p *PreciseReader) ReadAgentClock(playing bool, uiPosSec, durSec, qpcSec float64) AgentClockSample {
	if p == nil || !p.agentSpecOK {
		return AgentClockSample{Kind: AgentClockNone}
	}
	now := p.now()
	if !p.ensureAgentAttached(now) {
		return AgentClockSample{Kind: AgentClockNone}
	}

	// 动态解析并缓存 CMTimebase typeID 与 isa
	if p.tbISA == 0 {
		p.resolveRuntimeTBISA()
	}

	// 第一档：CMTimebase
	if p.tbAddr != 0 {
		if sample, ok := p.readBoundCMTimebase(qpcSec); ok {
			p.resetAETrackState()
			return sample
		}
		p.tbAddr = 0
	}
	if p.tbAddr == 0 && playing && p.tbISA != 0 {
		if p.tbNextScan.IsZero() || !now.Before(p.tbNextScan) {
			cands := p.scanCMTimebases()
			sample := selectCMTimebase(cands, uiPosSec, durSec, qpcSec)
			switch sample.Kind {
			case AgentClockCMTimebase:
				p.tbAddr = sample.TBAddr
				p.tbAmbiguous = false
				p.tbBackoffIdx = 0
				p.tbNextScan = time.Time{}
				p.resetAETrackState()
				return sample
			case AgentClockAmbiguousTB:
				p.tbAmbiguous = true
				p.tbNextScan = now.Add(nextBackoffDelay(&p.tbBackoffIdx))
				p.resetAETrackState()
				return AgentClockSample{Kind: AgentClockAmbiguousTB}
			default:
				p.tbAmbiguous = false
				p.tbNextScan = now.Add(nextBackoffDelay(&p.tbBackoffIdx))
			}
		} else if p.tbAmbiguous {
			// 歧义退避期内维持 AgentClockAmbiguousTB，不误落入 AudioEngine
			p.resetAETrackState()
			return AgentClockSample{Kind: AgentClockAmbiguousTB}
		}
	}

	// 第二档：AudioEngine（仅当无活跃 CMTimebase 且未出现歧义 TB 时启用）
	if sample, ok := p.readAudioEngine(playing, now); ok {
		return sample
	}
	return AgentClockSample{Kind: AgentClockNone}
}

func (p *PreciseReader) ensureAgentAttached(now time.Time) bool {
	// 测试直接注入 agentMem（无真实 handle）时视为已附着
	if p.agentMem != nil && p.agentHandle == 0 {
		return true
	}
	if p.agentHandle != 0 {
		var code uint32
		if err := windows.GetExitCodeProcess(p.agentHandle, &code); err == nil && code == 259 {
			return true
		}
		p.closeAgent()
	}
	if !p.agentNextAttach.IsZero() && now.Before(p.agentNextAttach) {
		return false
	}
	p.agentNextAttach = now.Add(agentAttachInterval)

	pid, err := findProcessPID(agentProcessName)
	if err != nil {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_INFORMATION|windows.PROCESS_VM_READ, false, pid)
	if err != nil {
		return false
	}
	agBase, err1 := findModuleBase(pid, agentProcessName)
	cmBase, err2 := findModuleBase(pid, "CoreMedia.dll")
	cfBase, err3 := findModuleBase(pid, "CoreFoundation.dll")
	if err1 != nil || err2 != nil || err3 != nil {
		windows.CloseHandle(h)
		return false
	}
	p.agentHandle = h
	p.agentBase = agBase
	p.cmBase = cmBase
	p.cfBase = cfBase
	p.agentMem = &winProcMem{h: h}
	p.tbTypeID = 0
	p.tbISA = 0
	p.tbAddr = 0
	p.tbBackoffIdx = 0
	p.tbNextScan = time.Time{}
	p.playerMgrAddr = 0
	p.pmBackoffIdx = 0
	p.pmNextScan = time.Time{}
	p.aeContractFailed = false
	p.resetAETrackState()
	return true
}

func (p *PreciseReader) resolveRuntimeTBISA() {
	if p.agentMem == nil || p.cmBase == 0 || p.cfBase == 0 {
		return
	}
	typeID, ok := readU64From(p.agentMem, p.cmBase+p.agentSpec.TBTypeIDSlotRVA)
	if !ok || typeID == 0 || typeID >= 1024 {
		return
	}
	// 交叉核验 __CFRuntimeClassTable[typeID] 非空（说明 CMTimebase 已完成注册）
	clsPtr, ok := readU64From(p.agentMem, p.cfBase+p.agentSpec.CFClassTableRVA+uintptr(typeID)*8)
	if !ok || !isValidUserAddr(uintptr(clsPtr)) {
		return
	}
	isaPtr := clsPtr
	if p.agentSpec.CFObjCClassTableRVA != 0 {
		objcPtr, ok := readU64From(p.agentMem, p.cfBase+p.agentSpec.CFObjCClassTableRVA+uintptr(typeID)*8)
		if !ok || !isValidUserAddr(uintptr(objcPtr)) {
			return
		}
		isaPtr = objcPtr
	}
	p.tbTypeID = typeID
	p.tbISA = uintptr(isaPtr)
}

func (p *PreciseReader) tbStructLen() int {
	s := p.agentSpec
	maxEnd := uintptr(0x10)
	for _, end := range []uintptr{s.TBOffMasterTB + 8, s.TBOffA0 + 24, s.TBOffRate + 8, s.TBOffC0 + 24} {
		if end > maxEnd {
			maxEnd = end
		}
	}
	return int(maxEnd)
}

func (p *PreciseReader) readBoundCMTimebase(qpcSec float64) (AgentClockSample, bool) {
	buf := make([]byte, p.tbStructLen())
	if !p.agentMem.readAt(p.tbAddr, buf) {
		return AgentClockSample{}, false
	}
	if binary.LittleEndian.Uint64(buf[0:8]) != uint64(p.tbISA) {
		return AgentClockSample{}, false
	}
	if p.tbTypeID != 0 {
		cfinfo := binary.LittleEndian.Uint32(buf[8:12])
		if uint64((cfinfo>>8)&0x3FF) != p.tbTypeID {
			return AgentClockSample{}, false
		}
	}
	masterTB := binary.LittleEndian.Uint64(buf[p.agentSpec.TBOffMasterTB:])
	if masterTB != 0 {
		return AgentClockSample{}, false
	}
	a0Val, a0Scale, a0Flags, ok1 := decodeCMTimeAt(buf, p.agentSpec.TBOffA0)
	c0Val, c0Scale, c0Flags, ok2 := decodeCMTimeAt(buf, p.agentSpec.TBOffC0)
	if !ok1 || !ok2 || !isValidCMTimeFlags(a0Flags) || !isValidCMTimeFlags(c0Flags) {
		return AgentClockSample{}, false
	}
	if a0Val <= 0 || a0Scale != cmTimeScaleQPC || c0Scale <= 0 {
		return AgentClockSample{}, false
	}
	rate := math.Float64frombits(binary.LittleEndian.Uint64(buf[p.agentSpec.TBOffRate:]))
	if math.IsNaN(rate) || math.IsInf(rate, 0) || rate < 0 || rate > 4.0 {
		return AgentClockSample{}, false
	}
	a0Sec := float64(a0Val) / float64(a0Scale)
	c0Sec := float64(c0Val) / float64(c0Scale)
	posSec := c0Sec
	if rate > 0 {
		posSec = c0Sec + (qpcSec-a0Sec)*rate
	}
	if math.IsNaN(posSec) || math.IsInf(posSec, 0) {
		return AgentClockSample{}, false
	}
	return AgentClockSample{
		Kind:     AgentClockCMTimebase,
		TBAddr:   p.tbAddr,
		TBRate:   rate,
		TBA0Sec:  a0Sec,
		TBC0Sec:  c0Sec,
		TBPosSec: posSec,
	}, true
}

func (p *PreciseReader) scanCMTimebases() []tbCandidate {
	needLen := p.tbStructLen()
	wantISA := uint64(p.tbISA)
	wantTID := p.tbTypeID
	var out []tbCandidate
	p.agentMem.scanRegions(func(base uintptr, data []byte) bool {
		for off := 0; off+needLen <= len(data); off += 8 {
			if binary.LittleEndian.Uint64(data[off:]) != wantISA {
				continue
			}
			if wantTID != 0 {
				cfinfo := binary.LittleEndian.Uint32(data[off+8:])
				if uint64((cfinfo>>8)&0x3FF) != wantTID {
					continue
				}
			}
			sub := data[off : off+needLen]
			a0Val, a0Scale, a0Flags, ok1 := decodeCMTimeAt(sub, p.agentSpec.TBOffA0)
			c0Val, c0Scale, c0Flags, ok2 := decodeCMTimeAt(sub, p.agentSpec.TBOffC0)
			if !ok1 || !ok2 {
				continue
			}
			out = append(out, tbCandidate{
				addr:     base + uintptr(off),
				masterTB: binary.LittleEndian.Uint64(sub[p.agentSpec.TBOffMasterTB:]),
				a0Val:    a0Val,
				a0Scale:  a0Scale,
				a0Flags:  a0Flags,
				rate:     math.Float64frombits(binary.LittleEndian.Uint64(sub[p.agentSpec.TBOffRate:])),
				c0Val:    c0Val,
				c0Scale:  c0Scale,
				c0Flags:  c0Flags,
			})
		}
		return true
	})
	return out
}

func (p *PreciseReader) readAudioEngine(playing bool, now time.Time) (AgentClockSample, bool) {
	if !p.agentSpec.AEEnabled || p.agentSpec.PlayerMgrVT == 0 || p.agentBase == 0 {
		return AgentClockSample{}, false
	}
	if !p.agentSpec.KnownVersion && p.aeContractFailed {
		return AgentClockSample{}, false
	}
	wantPMVT := uint64(p.agentBase + p.agentSpec.PlayerMgrVT)
	if p.playerMgrAddr != 0 {
		if vt, ok := readU64From(p.agentMem, p.playerMgrAddr); !ok || vt != wantPMVT {
			p.playerMgrAddr = 0
			p.pmBackoffIdx = 0
			p.pmNextScan = time.Time{}
		}
	}
	if p.playerMgrAddr == 0 {
		if !p.pmNextScan.IsZero() && now.Before(p.pmNextScan) {
			p.resetAETrackState()
			return AgentClockSample{}, false
		}
		var found uintptr
		p.agentMem.scanRegions(func(base uintptr, data []byte) bool {
			for off := 0; off+8 <= len(data); off += 8 {
				if binary.LittleEndian.Uint64(data[off:]) == wantPMVT {
					found = base + uintptr(off)
					return false
				}
			}
			return true
		})
		if found == 0 {
			p.pmNextScan = now.Add(nextBackoffDelay(&p.pmBackoffIdx))
			p.resetAETrackState()
			return AgentClockSample{}, false
		}
		p.playerMgrAddr = found
		p.pmBackoffIdx = 0
		p.pmNextScan = time.Time{}
	}

	itRaw, ok := readU64From(p.agentMem, p.playerMgrAddr+p.agentSpec.OffITPlayer)
	if !ok || !isValidUserAddr(uintptr(itRaw)) {
		p.resetAETrackState()
		return AgentClockSample{}, false
	}
	itAddr := uintptr(itRaw)
	if !p.agentSpec.KnownVersion && p.agentRdataEnd > p.agentRdataStart {
		itVT, ok := readU64From(p.agentMem, itAddr)
		if !ok || itVT < uint64(p.agentBase+p.agentRdataStart) || itVT >= uint64(p.agentBase+p.agentRdataEnd) {
			p.resetAETrackState()
			return AgentClockSample{}, false
		}
	}

	aeRaw, ok := readU64From(p.agentMem, itAddr+p.agentSpec.OffAudioEngine)
	if !ok || !isValidUserAddr(uintptr(aeRaw)) {
		p.resetAETrackState()
		return AgentClockSample{}, false
	}
	aeAddr := uintptr(aeRaw)
	sr, ok1 := readF64From(p.agentMem, aeAddr+p.agentSpec.OffAESampleRate)
	sr2, ok2 := readF64From(p.agentMem, aeAddr+p.agentSpec.OffAESampleRate2)
	frames, ok3 := readF64From(p.agentMem, aeAddr+p.agentSpec.OffAEFrames)
	if !ok1 || !ok2 || !ok3 {
		p.resetAETrackState()
		return AgentClockSample{}, false
	}
	if math.IsNaN(sr) || math.IsInf(sr, 0) || math.IsNaN(sr2) || math.IsInf(sr2, 0) ||
		math.IsNaN(frames) || math.IsInf(frames, 0) || sr != sr2 || frames < 0 {
		p.resetAETrackState()
		return AgentClockSample{}, false
	}

	sample := AgentClockSample{
		Kind:         AgentClockAudioEngine,
		AEAddr:       aeAddr,
		AESampleRate: sr,
		AEFrames:     frames,
	}
	if p.agentSpec.KnownVersion {
		if sr < 8000 || sr > 384000 {
			return AgentClockSample{}, false
		}
		return sample, true
	}
	if !isStandardAudioSampleRate(sr) {
		p.resetAETrackState()
		return AgentClockSample{}, false
	}

	// 未知版本运行时契约校验（设计 §3.2(2)）：播放期间同引擎帧计数须正向推进；
	// 引擎重建（aeAddr 变化）或帧计数回退归零重置观察基线，暂停不累计冻结超时，连续停滞满 2s 禁用至重附着。
	if p.aeTrackAddr != aeAddr {
		p.resetAETrackState()
		p.aeTrackAddr = aeAddr
	}
	if !playing {
		p.aeTrackSince = time.Time{}
		p.aeTrackFrames = frames
		if !p.aeVerified {
			return AgentClockSample{}, false
		}
		return sample, true
	}
	if p.aeTrackSince.IsZero() {
		p.aeTrackFrames = frames
		p.aeTrackSince = now
		if !p.aeVerified {
			return AgentClockSample{}, false
		}
		return sample, true
	}
	if frames > p.aeTrackFrames {
		p.aeTrackFrames = frames
		p.aeTrackSince = now
		p.aeVerified = true
		return sample, true
	}
	if frames < p.aeTrackFrames {
		// 播放期间同引擎帧计数回退（如换歌/跳转清零）：撤销既有验证并重建基线，待观测到正向推进再放行
		p.aeVerified = false
		p.aeTrackFrames = frames
		p.aeTrackSince = now
		return AgentClockSample{}, false
	}
	if now.Before(p.aeTrackSince) {
		p.aeTrackSince = now
	}
	if now.Sub(p.aeTrackSince) >= aeUnknownFreezeTimeout {
		p.aeContractFailed = true
		p.resetAETrackState()
		return AgentClockSample{}, false
	}
	if !p.aeVerified {
		return AgentClockSample{}, false
	}
	return sample, true
}

func isStandardAudioSampleRate(sr float64) bool {
	switch sr {
	case 44100, 48000, 88200, 96000, 176400, 192000:
		return true
	default:
		return false
	}
}

// ScanTTML 只扫描 AppleMusic.exe 私有读写堆中的 TTML 歌词文档（不扫 PropStore/Twin），
// 遵守单区 <= 64MB、总扫描 <= 1GB 上限。
func (p *PreciseReader) ScanTTML() ([]TTMLDoc, error) {
	if !p.Valid() || p.uiMem == nil {
		return nil, i18n.Errorf("AppleMusic.exe reader is not attached")
	}
	var docs []TTMLDoc
	idx := map[string]int{}
	p.uiMem.scanRegions(func(base uintptr, data []byte) bool {
		docs = addDocs(docs, idx, base, data)
		return true
	})
	return docs, nil
}

// ScanNowPlaying 扫描 AppleMusic.exe 私有读写堆中的「正在播放」属性存储（MS-PROPSTORE），
// 仅在可选增强 Artwork.Uri 失配时用于局部封面回退，遵守单区 <= 64MB、总扫描 <= 1GB 上限。
func (p *PreciseReader) ScanNowPlaying() ([]NowPlaying, error) {
	if !p.Valid() || p.uiMem == nil {
		return nil, i18n.Errorf("AppleMusic.exe reader is not attached")
	}
	var out []NowPlaying
	p.uiMem.scanRegions(func(base uintptr, data []byte) bool {
		for _, np := range findNowPlaying(data) {
			np.Addr += base
			out = append(out, np)
		}
		return true
	})
	return out, nil
}

// ReadArtwork 根据 amp-artwork-id URI 从本地缓存目录只读读取完整原图。
func (p *PreciseReader) ReadArtwork(uri string) (data []byte, mime string, ok bool) {
	if p == nil || uri == "" {
		return nil, "", false
	}
	s1, r2, lib := p.store1Dir, p.radio2Dir, p.libDir
	if s1 == "" && r2 == "" && lib == "" {
		s1, r2, lib = defaultArtworkDirs()
	}
	return ReadArtworkFromDirs(uri, s1, r2, lib)
}

// QPCSec 返回基于 Windows QueryPerformanceCounter / QueryPerformanceFrequency 的单调秒数。
func (p *PreciseReader) QPCSec() float64 {
	var freq int64
	if p != nil && p.qpf > 0 {
		freq = p.qpf
	} else {
		procQueryPerformanceFrequency.Call(uintptr(unsafe.Pointer(&freq)))
	}
	if freq <= 0 {
		return 0
	}
	var cnt int64
	procQueryPerformanceCounter.Call(uintptr(unsafe.Pointer(&cnt)))
	return float64(cnt) / float64(freq)
}

func queryProcessImagePath(h windows.Handle) (string, error) {
	buf := make([]uint16, windows.MAX_PATH*2)
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size); err != nil {
		return "", err
	}
	return syscall.UTF16ToString(buf[:size]), nil
}

func findProcessPID(procName string) (uint32, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(snap)
	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	for err = windows.Process32First(snap, &pe); err == nil; err = windows.Process32Next(snap, &pe) {
		if strings.EqualFold(syscall.UTF16ToString(pe.ExeFile[:]), procName) {
			return pe.ProcessID, nil
		}
	}
	return 0, i18n.Errorf("process %s is not running", procName)
}

func findModuleBase(pid uint32, modName string) (uintptr, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPMODULE|windows.TH32CS_SNAPMODULE32, pid)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(snap)
	var me windows.ModuleEntry32
	me.Size = uint32(unsafe.Sizeof(me))
	for err = windows.Module32First(snap, &me); err == nil; err = windows.Module32Next(snap, &me) {
		if strings.EqualFold(syscall.UTF16ToString(me.Module[:]), modName) {
			return me.ModBaseAddr, nil
		}
	}
	return 0, i18n.Errorf("module %s not found in process (pid=%d)", modName, pid)
}
