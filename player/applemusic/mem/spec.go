package mem

// 本文件负责 Apple Music 精确模式的静态布局解析与校验（设计 §3.2）：
//   - ResolveUISpec：解析 AMP.Services.dll + AMP.Services.winmd 得到 UISpec；
//     已知版本（1.1792.39941.0）先核对 PE 头指纹与 .rdata/.text 边界，其余版本走
//     ECMA-335 WinMD 元数据 + MSVC RTTI + getter 机器码单字段偏移解码；任一必需项失配即报错回退。
//   - ResolveAgentSpec：解析 AMPLibraryAgent.exe + CoreMedia.dll + CoreFoundation.dll 得到 AgentSpec；
//     静态校验 CMTimebase 四偏移（+0x88/+0xA0/+0xB8/+0xC0），动态提取 typeID 全局槽、
//     CoreFoundation 类表与 PlayerManagerCMIT 虚表 RVA。
//
// 纯字节离线解析，不接触任何目标进程，供单测与 OpenPrecise 共用。

import (
	"bytes"
	"debug/pe"
	"encoding/binary"
	"encoding/xml"
	"math"
	"strings"

	"Metabox-Nexus-PlayerCap/i18n"
)

// UISpec 描述 AppleMusic.exe 内 AMP.Services.dll 的只读对象布局。
// 可选字段与增强项（OffArtist/OffAlbum、ArtworkVT/OffArtworkURI/OffURIHString、
// LyricsInfoVT/OffLyricsState/OffLyricsSource/OffLyricsTTML/OffMetricsJSON）
// 为 0 表示禁用对应可选子项。
type UISpec struct {
	PlayerRootVT       uintptr
	IPlayerVT          uintptr
	OffNowPlayingItem  uintptr
	OffPlayerState     uintptr
	IPlayerStateVT     uintptr
	OffCanPlay         uintptr
	OffCanPause        uintptr
	OffCanStop         uintptr
	INowPlayingItemVT  uintptr
	OffPlayQueueItemID uintptr
	OffSubtitle        uintptr
	OffArtist          uintptr
	OffAlbum           uintptr
	OffArtwork         uintptr
	OffName            uintptr
	OffIsPlaceholder   uintptr
	OffIsRadio         uintptr
	OffCurrentPosition uintptr
	OffDuration        uintptr
	OffCanBePositioned uintptr
	OffLyricsInfo      uintptr
	ArtworkVT          uintptr
	OffArtworkURI      uintptr
	OffURIHString      uintptr
	LyricsInfoVT       uintptr
	OffLyricsState     uintptr
	OffLyricsSource    uintptr
	OffLyricsTTML      uintptr
	OffMetricsJSON     uintptr
}

// HasDirectLyrics 报告当前 UISpec 是否已静态校验出 ILyricsInfo 静态歌词直读偏移。
func (s UISpec) HasDirectLyrics() bool {
	return s.LyricsInfoVT != 0 && s.OffLyricsState != 0 && s.OffLyricsTTML != 0
}

// AgentSpec 描述 AMPLibraryAgent.exe / CoreMedia.dll / CoreFoundation.dll 的只读时钟布局。
type AgentSpec struct {
	TBOffMasterTB       uintptr
	TBOffA0             uintptr
	TBOffRate           uintptr
	TBOffC0             uintptr
	TBTypeIDSlotRVA     uintptr
	CFClassTableRVA     uintptr
	CFObjCClassTableRVA uintptr // __CFRuntimeObjCClassTable RVA（存对象首 qword isa；为 0 时回退 CFClassTableRVA）
	PlayerMgrVT         uintptr
	AEEnabled           bool
	OffITPlayer         uintptr
	OffAudioEngine      uintptr
	OffAESampleRate     uintptr
	OffAESampleRate2    uintptr
	OffAEFrames         uintptr
	KnownVersion        bool
}

const (
	knownVersion11792         = "1.1792.39941.0"
	knownSvcSizeOfImage       = 0x1C37000
	knownSvcTimeDateStamp     = 0x6AE93EB2
	knownAgentSizeOfImage     = 0x1296000
	knownAgentTimeDateStamp   = 0x6AE93C6C
	windowsURIHStringOffset   = 0x78 // Windows.Foundation.Uri RawUri HSTRING 固定 ABI 偏移
	maxGetterFieldOffset      = 0x400
	maxGetterCodeWindowBytes  = 96
	maxGetTTMLCodeWindowBytes = 128
)

var knownUISpec11792 = UISpec{
	PlayerRootVT:       0xB409F8,
	IPlayerVT:          0xB3B788,
	OffNowPlayingItem:  0x28,
	OffPlayerState:     0xF8,
	IPlayerStateVT:     0xB3C560,
	OffCanPlay:         0x28,
	OffCanPause:        0x29,
	OffCanStop:         0x2A,
	INowPlayingItemVT:  0xB3BCB8,
	OffPlayQueueItemID: 0x98,
	OffSubtitle:        0xB0,
	OffArtist:          0xB8,
	OffAlbum:           0xC0,
	OffArtwork:         0xD0,
	OffName:            0x110,
	OffIsPlaceholder:   0x138,
	OffIsRadio:         0x139,
	OffCurrentPosition: 0x158,
	OffDuration:        0x160,
	OffCanBePositioned: 0x180,
	OffLyricsInfo:      0x1E8,
	ArtworkVT:          0xB11450,
	OffArtworkURI:      0x38,
	OffURIHString:      windowsURIHStringOffset,
	LyricsInfoVT:       0xB3BBA0,
	OffLyricsState:     0x30,
	OffLyricsSource:    0x34,
	OffLyricsTTML:      0x38,
	OffMetricsJSON:     0x48,
}

const maxIntU64 = uint64(int(^uint(0) >> 1))

// sliceRangeU64 以 uint64 校验 [off, off+size) 无溢出且落在 buf 与 int 上限内后再切片。
func sliceRangeU64(buf []byte, off, size uint64) ([]byte, bool) {
	if off > maxIntU64 || size > maxIntU64 {
		return nil, false
	}
	end := off + size
	if end < off || end > uint64(len(buf)) || end > maxIntU64 {
		return nil, false
	}
	return buf[int(off):int(end)], true
}

// sectionRawBytes 返回 PE 节区在原始文件字节中的安全切片；Offset+Size 溢出或越界时返回 (nil, false)。
func sectionRawBytes(raw []byte, s *pe.Section) ([]byte, bool) {
	if s == nil {
		return nil, false
	}
	return sliceRangeU64(raw, uint64(s.Offset), uint64(s.Size))
}

func addU32Checked(a, b uint32) (uint32, bool) {
	sum := uint64(a) + uint64(b)
	if sum > math.MaxUint32 {
		return 0, false
	}
	return uint32(sum), true
}

func addRVAOffsetChecked(base uint32, delta int64) (uint32, bool) {
	v := int64(base) + delta
	if v < 0 || v > math.MaxUint32 {
		return 0, false
	}
	return uint32(v), true
}

// pe64Img 封装 64 位 PE 字节的只读边界安全访问。
type pe64Img struct {
	raw       []byte
	f         *pe.File
	oh        *pe.OptionalHeader64
	imageBase uint64
	text      *pe.Section
	rdata     *pe.Section
	data      *pe.Section
	pdata     *pe.Section
}

func parsePE64(name string, raw []byte) (*pe64Img, error) {
	f, err := pe.NewFile(bytes.NewReader(raw))
	if err != nil {
		return nil, i18n.Errorf("invalid %s PE image: %v", name, err)
	}
	oh, ok := f.OptionalHeader.(*pe.OptionalHeader64)
	if !ok {
		return nil, i18n.Errorf("%s is not a 64-bit PE image", name)
	}
	img := &pe64Img{raw: raw, f: f, oh: oh, imageBase: oh.ImageBase}
	for _, s := range f.Sections {
		switch s.Name {
		case ".text":
			img.text = s
		case ".rdata":
			img.rdata = s
		case ".data":
			img.data = s
		case ".pdata":
			img.pdata = s
		}
	}
	if img.text == nil || img.rdata == nil {
		return nil, i18n.Errorf("%s is missing required sections (.text/.rdata)", name)
	}
	for _, s := range []*pe.Section{img.text, img.rdata, img.data, img.pdata} {
		if s == nil {
			continue
		}
		if _, ok := sectionRawBytes(raw, s); !ok {
			return nil, i18n.Errorf("%s has invalid section %s bounds", name, s.Name)
		}
		if uint64(s.VirtualAddress)+uint64(secVirtualSpan(s)) > math.MaxUint32 {
			return nil, i18n.Errorf("%s has invalid section %s bounds", name, s.Name)
		}
	}
	return img, nil
}

func secVirtualSpan(s *pe.Section) uint32 {
	if s.VirtualSize > s.Size {
		return s.VirtualSize
	}
	return s.Size
}

func inSection(s *pe.Section, rva uint32) bool {
	if s == nil {
		return false
	}
	start := uint64(s.VirtualAddress)
	end := start + uint64(secVirtualSpan(s))
	v := uint64(rva)
	return v >= start && v < end
}

func peRVAToOff(sections []*pe.Section, rawLen int, rva uint32) (uint64, bool) {
	for _, s := range sections {
		if !inSection(s, rva) {
			continue
		}
		rel := uint64(rva) - uint64(s.VirtualAddress)
		if rel >= uint64(s.Size) {
			return 0, false
		}
		off := uint64(s.Offset) + rel
		if off >= uint64(rawLen) || off > maxIntU64 {
			return 0, false
		}
		return off, true
	}
	return 0, false
}

func (p *pe64Img) offToRVA(off uint64) (uint32, bool) {
	for _, s := range p.f.Sections {
		start := uint64(s.Offset)
		end := start + uint64(s.Size)
		if off >= start && off < end {
			rva := uint64(s.VirtualAddress) + (off - start)
			if rva > math.MaxUint32 {
				return 0, false
			}
			return uint32(rva), true
		}
	}
	return 0, false
}

// readSectionTail 返回从 rva 到所在节原始文件末尾的安全切片（绝不跨节或溢出）。
func (p *pe64Img) readSectionTail(rva uint32) []byte {
	for _, s := range p.f.Sections {
		if !inSection(s, rva) {
			continue
		}
		rel := uint64(rva) - uint64(s.VirtualAddress)
		if rel >= uint64(s.Size) {
			return nil
		}
		rawStart := uint64(s.Offset)
		rawEnd := rawStart + uint64(s.Size)
		if rawStart > uint64(len(p.raw)) {
			return nil
		}
		if rawEnd > uint64(len(p.raw)) {
			rawEnd = uint64(len(p.raw))
		}
		start := rawStart + rel
		if start >= rawEnd {
			return nil
		}
		b, ok := sliceRangeU64(p.raw, start, rawEnd-start)
		if !ok {
			return nil
		}
		return b
	}
	return nil
}

func (p *pe64Img) readBytesU64(rva uint32, n uint64) []byte {
	if n == 0 || n > maxIntU64 {
		return nil
	}
	tail := p.readSectionTail(rva)
	if uint64(len(tail)) < n {
		return nil
	}
	return tail[:int(n)]
}

func (p *pe64Img) readBytes(rva uint32, n int) []byte {
	if n <= 0 {
		return nil
	}
	return p.readBytesU64(rva, uint64(n))
}

// readSectionBytesUpTo 从 rva 读取最多 maxLen 字节，严格截断在所在节的原始文件边界内（绝不跨节）。
func (p *pe64Img) readSectionBytesUpTo(rva uint32, maxLen int) []byte {
	if maxLen <= 0 {
		return nil
	}
	tail := p.readSectionTail(rva)
	if len(tail) == 0 {
		return nil
	}
	if len(tail) > maxLen {
		return tail[:maxLen]
	}
	return tail
}

func (p *pe64Img) readU32(rva uint32) (uint32, bool) {
	b := p.readBytes(rva, 4)
	if b == nil {
		return 0, false
	}
	return binary.LittleEndian.Uint32(b), true
}

func (p *pe64Img) readU64(rva uint32) (uint64, bool) {
	b := p.readBytes(rva, 8)
	if b == nil {
		return 0, false
	}
	return binary.LittleEndian.Uint64(b), true
}

func (p *pe64Img) readSlotFnRVA(vtRVA uint32, slot int) (uint32, bool) {
	if slot < 0 {
		return 0, false
	}
	slotRVA := uint64(vtRVA) + uint64(slot)*8
	if slotRVA > math.MaxUint32 {
		return 0, false
	}
	va, ok := p.readU64(uint32(slotRVA))
	if !ok || va < p.imageBase {
		return 0, false
	}
	diff := va - p.imageBase
	if diff > math.MaxUint32 {
		return 0, false
	}
	fnRVA := uint32(diff)
	if !inSection(p.text, fnRVA) {
		return 0, false
	}
	return fnRVA, true
}

func (p *pe64Img) funcBounds(rva uint32) (uint32, uint32, bool) {
	pb, ok := sectionRawBytes(p.raw, p.pdata)
	if !ok {
		return 0, 0, false
	}
	lo, hi := 0, len(pb)/12-1
	for lo <= hi {
		mid := lo + (hi-lo)/2
		b := binary.LittleEndian.Uint32(pb[mid*12 : mid*12+4])
		e := binary.LittleEndian.Uint32(pb[mid*12+4 : mid*12+8])
		if rva < b {
			hi = mid - 1
		} else if rva >= e {
			lo = mid + 1
		} else {
			return b, e, true
		}
	}
	return 0, 0, false
}

func (p *pe64Img) exportRVA(name string) (uint32, bool) {
	ed := p.oh.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_EXPORT]
	if ed.VirtualAddress == 0 {
		return 0, false
	}
	dir := p.readBytes(ed.VirtualAddress, 40)
	if dir == nil {
		return 0, false
	}
	numFuncs := binary.LittleEndian.Uint32(dir[20:24])
	numNames := binary.LittleEndian.Uint32(dir[24:28])
	addrFuncs := binary.LittleEndian.Uint32(dir[28:32])
	addrNames := binary.LittleEndian.Uint32(dir[32:36])
	addrOrds := binary.LittleEndian.Uint32(dir[36:40])
	if numNames == 0 {
		return 0, false
	}
	// 以节区及文件实际可读字节数为上限校验表长，防止畸形 NumberOfNames 导致越界或超长循环
	namesTbl := p.readBytesU64(addrNames, uint64(numNames)*4)
	ordsTbl := p.readBytesU64(addrOrds, uint64(numNames)*2)
	if namesTbl == nil || ordsTbl == nil {
		return 0, false
	}
	for i := uint32(0); i < numNames; i++ {
		nr := binary.LittleEndian.Uint32(namesTbl[int(i)*4 : int(i)*4+4])
		nameTail := p.readSectionTail(nr)
		if len(nameTail) == 0 {
			continue
		}
		end := bytes.IndexByte(nameTail, 0)
		if end < 0 || string(nameTail[:end]) != name {
			continue
		}
		ord := binary.LittleEndian.Uint16(ordsTbl[int(i)*2 : int(i)*2+2])
		if numFuncs > 0 && uint32(ord) >= numFuncs {
			return 0, false
		}
		fnSlotRVA, ok := addU32Checked(addrFuncs, uint32(ord)*4)
		if !ok {
			return 0, false
		}
		return p.readU32(fnSlotRVA)
	}
	return 0, false
}

// findRTTIVtables 通过 MSVC x64 RTTI（TypeDescriptor → RTTICompleteObjectLocator → vtable）
// 返回 objOff == 0 且首槽落在 .text 内的所有去重 vtable RVA。
func (p *pe64Img) findRTTIVtables(exactTypeName string) []uint32 {
	rdataBytes, ok := sectionRawBytes(p.raw, p.rdata)
	if !ok {
		return nil
	}
	needle := append([]byte(exactTypeName), 0)

	var tdRVAs []uint32
	for pos := 0; ; {
		idx := bytes.Index(p.raw[pos:], needle)
		if idx < 0 {
			break
		}
		absOff := uint64(pos + idx)
		pos += idx + 1
		if absOff < 16 {
			continue
		}
		if rva, ok := p.offToRVA(absOff - 16); ok {
			tdRVAs = append(tdRVAs, rva)
		}
	}
	if len(tdRVAs) == 0 {
		return nil
	}

	var colRVAs []uint32
	for _, tdRVA := range tdRVAs {
		var tdBuf [4]byte
		binary.LittleEndian.PutUint32(tdBuf[:], tdRVA)
		for pos := 0; ; {
			idx := bytes.Index(rdataBytes[pos:], tdBuf[:])
			if idx < 0 {
				break
			}
			fOff := pos + idx
			pos += idx + 4
			if fOff < 12 || fOff+12 > len(rdataBytes) {
				continue
			}
			colOff := fOff - 12
			colRVAU64 := uint64(p.rdata.VirtualAddress) + uint64(colOff)
			if colRVAU64 > math.MaxUint32 {
				continue
			}
			sig := binary.LittleEndian.Uint32(rdataBytes[colOff : colOff+4])
			objOff := binary.LittleEndian.Uint32(rdataBytes[colOff+4 : colOff+8])
			pSelf := binary.LittleEndian.Uint32(rdataBytes[colOff+20 : colOff+24])
			colRVA := uint32(colRVAU64)
			if sig == 1 && objOff == 0 && pSelf == colRVA {
				colRVAs = append(colRVAs, colRVA)
			}
		}
	}

	seen := map[uint32]bool{}
	var vts []uint32
	for _, colRVA := range colRVAs {
		colVA := p.imageBase + uint64(colRVA)
		if colVA < p.imageBase {
			continue
		}
		var vaBuf [8]byte
		binary.LittleEndian.PutUint64(vaBuf[:], colVA)
		for pos := 0; ; {
			idx := bytes.Index(rdataBytes[pos:], vaBuf[:])
			if idx < 0 {
				break
			}
			ptrOff := pos + idx
			pos += idx + 8
			if ptrOff%8 != 0 {
				continue
			}
			vtRVAU64 := uint64(p.rdata.VirtualAddress) + uint64(ptrOff) + 8
			if vtRVAU64 > math.MaxUint32 {
				continue
			}
			vtRVA := uint32(vtRVAU64)
			if !seen[vtRVA] {
				if _, ok := p.readSlotFnRVA(vtRVA, 0); ok {
					seen[vtRVA] = true
					vts = append(vts, vtRVA)
				}
			}
		}
	}
	return vts
}

// ResolveUISpec 从 AMP.Services.dll 与 AMP.Services.winmd 解析并校验 UISpec。
func ResolveUISpec(manifestVer string, svcPE []byte, winmd []byte) (UISpec, error) {
	img, err := parsePE64("AMP.Services.dll", svcPE)
	if err != nil {
		return UISpec{}, err
	}

	// 第一层：已知版本精确指纹匹配 + .rdata/.text 静态边界核验
	if manifestVer == knownVersion11792 &&
		img.oh.SizeOfImage == knownSvcSizeOfImage &&
		img.f.TimeDateStamp == knownSvcTimeDateStamp {
		if validateKnownUISpecBounds(img, knownUISpec11792) {
			return knownUISpec11792, nil
		}
	}

	// 第二层：未知版本（或已知版本指纹不符时）走 WinMD + RTTI + getter 机器码动态推导
	return resolveUISpecDynamic(img, winmd)
}

func validateKnownUISpecBounds(img *pe64Img, s UISpec) bool {
	vts := []struct {
		rva   uintptr
		slots []int
	}{
		{s.PlayerRootVT, []int{0, 6}},
		{s.IPlayerVT, []int{0, 6, 7}},
		{s.IPlayerStateVT, []int{0, 6, 7, 8}},
		{s.INowPlayingItemVT, []int{0, 6, 7, 8, 11, 19, 24, 25, 30, 31, 35, 45, 46}},
		{s.ArtworkVT, []int{0, 16}},
		{s.LyricsInfoVT, []int{0, 6, 7, 11, 14}},
	}
	for _, vt := range vts {
		if vt.rva == 0 {
			continue
		}
		if uint64(vt.rva) > math.MaxUint32 {
			return false
		}
		rva := uint32(vt.rva)
		if !inSection(img.rdata, rva) {
			return false
		}
		for _, sl := range vt.slots {
			if _, ok := img.readSlotFnRVA(rva, sl); !ok {
				return false
			}
		}
	}
	return true
}

func resolveUISpecDynamic(img *pe64Img, winmd []byte) (UISpec, error) {
	ifaces, err := parseWinMDMethods(winmd)
	if err != nil {
		return UISpec{}, i18n.Errorf("invalid AMP.Services.winmd metadata: %v", err)
	}

	findUniqueVT := func(label, td string) (uintptr, error) {
		vts := img.findRTTIVtables(td)
		if len(vts) != 1 {
			return 0, i18n.Errorf("RTTI vtable for %s is missing or ambiguous (matches=%d)", label, len(vts))
		}
		return uintptr(vts[0]), nil
	}

	var spec UISpec
	if spec.PlayerRootVT, err = findUniqueVT("Player", ".?AU?$heap_implements@UPlayer@implementation@Services@AMP@winrt@@@impl@winrt@@"); err != nil {
		return UISpec{}, err
	}
	if spec.IPlayerVT, err = findUniqueVT("IPlayer", ".?AU?$produce@UPlayer@implementation@Services@AMP@winrt@@UIPlayer@345@@impl@winrt@@"); err != nil {
		return UISpec{}, err
	}
	if spec.IPlayerStateVT, err = findUniqueVT("IPlayerState", ".?AU?$produce@UPlayerState@implementation@CommonModels@Services@AMP@winrt@@UIPlayerState@3456@@impl@winrt@@"); err != nil {
		return UISpec{}, err
	}
	if spec.INowPlayingItemVT, err = findUniqueVT("INowPlayingItem", ".?AU?$produce@UNowPlayingItem@implementation@CommonModels@Services@AMP@winrt@@UINowPlayingItem@3456@@impl@winrt@@"); err != nil {
		return UISpec{}, err
	}

	resolveRequired := func(ifaceName string, vt uintptr, method string) (uintptr, error) {
		slot, ok := ifaces[ifaceName][method]
		if !ok {
			return 0, i18n.Errorf("required interface method %s.%s not found in winmd", ifaceName, method)
		}
		fnRVA, ok := img.readSlotFnRVA(uint32(vt), slot)
		if !ok {
			return 0, i18n.Errorf("failed to decode field offset for %s.%s (slot %d)", ifaceName, method, slot)
		}
		off, ok := decodeGetterFieldOffset(img, fnRVA)
		if !ok {
			return 0, i18n.Errorf("failed to decode field offset for %s.%s (slot %d)", ifaceName, method, slot)
		}
		return off, nil
	}

	// IPlayer 必需字段
	if spec.OffNowPlayingItem, err = resolveRequired("AMP.Services.IPlayer", spec.IPlayerVT, "get_NowPlayingItem"); err != nil {
		return UISpec{}, err
	}
	if spec.OffPlayerState, err = resolveRequired("AMP.Services.IPlayer", spec.IPlayerVT, "get_PlayerState"); err != nil {
		return UISpec{}, err
	}

	// IPlayerState 必需字段
	const nsPS = "AMP.Services.CommonModels.IPlayerState"
	if spec.OffCanPlay, err = resolveRequired(nsPS, spec.IPlayerStateVT, "get_CanPlay"); err != nil {
		return UISpec{}, err
	}
	if spec.OffCanPause, err = resolveRequired(nsPS, spec.IPlayerStateVT, "get_CanPause"); err != nil {
		return UISpec{}, err
	}
	if spec.OffCanStop, err = resolveRequired(nsPS, spec.IPlayerStateVT, "get_CanStop"); err != nil {
		return UISpec{}, err
	}

	resolveOptional := func(ifaceName string, vt uintptr, method string) uintptr {
		off, err := resolveRequired(ifaceName, vt, method)
		if err != nil {
			return 0
		}
		return off
	}

	// INowPlayingItem 必需字段
	const nsNPI = "AMP.Services.CommonModels.INowPlayingItem"
	npiFields := []struct {
		method string
		dst    *uintptr
	}{
		{"get_PlayQueueItemID", &spec.OffPlayQueueItemID},
		{"get_Subtitle", &spec.OffSubtitle},
		{"get_Artwork", &spec.OffArtwork},
		{"get_Name", &spec.OffName},
		{"get_IsPlaceholder", &spec.OffIsPlaceholder},
		{"get_IsRadio", &spec.OffIsRadio},
		{"get_CurrentPosition", &spec.OffCurrentPosition},
		{"get_Duration", &spec.OffDuration},
		{"get_CanBePositioned", &spec.OffCanBePositioned},
		{"get_LyricsInfo", &spec.OffLyricsInfo},
	}
	for _, f := range npiFields {
		if *f.dst, err = resolveRequired(nsNPI, spec.INowPlayingItemVT, f.method); err != nil {
			return UISpec{}, err
		}
	}

	// INowPlayingItem 可选字段（1.1792.39941.0 上恒空，真实来源为 Subtitle；未知版本失配置 0 不阻断）
	spec.OffArtist = resolveOptional(nsNPI, spec.INowPlayingItemVT, "get_Artist")
	spec.OffAlbum = resolveOptional(nsNPI, spec.INowPlayingItemVT, "get_Album")

	// 可选增强项 1：Artwork.Uri（失配时禁用而不阻断）
	if artVTs := img.findRTTIVtables(".?AU?$produce@UArtwork@implementation@CommonModels@Services@AMP@winrt@@UIArtwork@3456@@impl@winrt@@"); len(artVTs) == 1 {
		if slot, ok := ifaces["AMP.Services.CommonModels.IArtwork"]["get_Uri"]; ok {
			if fnRVA, ok := img.readSlotFnRVA(artVTs[0], slot); ok {
				if off, ok := decodeGetterFieldOffset(img, fnRVA); ok {
					spec.ArtworkVT = uintptr(artVTs[0])
					spec.OffArtworkURI = off
					spec.OffURIHString = windowsURIHStringOffset
				}
			}
		}
	}

	// 可选增强项 2：LyricsInfo（MetricsJSON / LyricsState / LyricsSource / GetTTML；任一失配仅置 0 禁用而不阻断）
	if lyrVTs := img.findRTTIVtables(".?AU?$produce@ULyricsInfo@implementation@CommonModels@Services@AMP@winrt@@UILyricsInfo@3456@@impl@winrt@@"); len(lyrVTs) == 1 {
		const nsLyr = "AMP.Services.CommonModels.ILyricsInfo"
		lyrVT := uintptr(lyrVTs[0])
		offMetrics := resolveOptional(nsLyr, lyrVT, "get_MetricsJSON")
		offState := resolveOptional(nsLyr, lyrVT, "get_LyricsState")
		offSource := resolveOptional(nsLyr, lyrVT, "get_LyricsSource")
		var offTTML uintptr
		if offState != 0 {
			if slot, ok := ifaces[nsLyr]["GetTTML"]; ok {
				if fnRVA, ok := img.readSlotFnRVA(lyrVTs[0], slot); ok {
					if off, ok := decodeGetTTMLFieldOffset(img, fnRVA, offState); ok {
						offTTML = off
					}
				}
			}
		}
		if offMetrics != 0 || offState != 0 || offSource != 0 || offTTML != 0 {
			spec.LyricsInfoVT = lyrVT
			spec.OffMetricsJSON = offMetrics
			spec.OffLyricsState = offState
			spec.OffLyricsSource = offSource
			spec.OffLyricsTTML = offTTML
		}
	}

	return spec, nil
}

// parseWinMDMethods 解析标准 ECMA-335 CLI 元数据（#Strings 与 #~ TypeDef/MethodDef），
// 返回 map[FullTypeName]map[MethodName]vtableSlot（slot = 6 + idx）。
func parseWinMDMethods(raw []byte) (map[string]map[string]int, error) {
	f, err := pe.NewFile(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	var cliDir pe.DataDirectory
	switch oh := f.OptionalHeader.(type) {
	case *pe.OptionalHeader32:
		cliDir = oh.DataDirectory[14]
	case *pe.OptionalHeader64:
		cliDir = oh.DataDirectory[14]
	default:
		return nil, i18n.Errorf("invalid %s PE image: %v", "winmd", "unknown optional header")
	}
	if cliDir.VirtualAddress == 0 {
		return nil, i18n.Errorf("invalid %s PE image: %v", "winmd", "missing CLR header")
	}
	cliOff, ok := peRVAToOff(f.Sections, len(raw), cliDir.VirtualAddress)
	if !ok {
		return nil, i18n.Errorf("invalid %s PE image: %v", "winmd", "truncated CLR header")
	}
	cliHdr, ok := sliceRangeU64(raw, cliOff, 16)
	if !ok {
		return nil, i18n.Errorf("invalid %s PE image: %v", "winmd", "truncated CLR header")
	}
	mdRVA := binary.LittleEndian.Uint32(cliHdr[8:12])
	mdSize := binary.LittleEndian.Uint32(cliHdr[12:16])
	mdOff, ok := peRVAToOff(f.Sections, len(raw), mdRVA)
	if !ok || mdSize < 20 {
		return nil, i18n.Errorf("invalid %s PE image: %v", "winmd", "truncated metadata root")
	}
	md, ok := sliceRangeU64(raw, mdOff, uint64(mdSize))
	if !ok {
		return nil, i18n.Errorf("invalid %s PE image: %v", "winmd", "truncated metadata root")
	}
	if string(md[:4]) != "BSJB" {
		return nil, i18n.Errorf("invalid %s PE image: %v", "winmd", "bad BSJB signature")
	}
	verLen := uint64(binary.LittleEndian.Uint32(md[12:16]))
	posU64 := (16 + verLen + 3) &^ uint64(3)
	hdrTail, ok := sliceRangeU64(md, posU64, 4)
	if !ok {
		return nil, i18n.Errorf("invalid %s PE image: %v", "winmd", "truncated stream headers")
	}
	numStreams := int(binary.LittleEndian.Uint16(hdrTail[2:4]))
	pos := int(posU64) + 4

	var strHeap, tblStream []byte
	for i := 0; i < numStreams; i++ {
		entry, ok := sliceRangeU64(md, uint64(pos), 8)
		if !ok {
			return nil, i18n.Errorf("invalid %s PE image: %v", "winmd", "truncated stream entry")
		}
		sOff := uint64(binary.LittleEndian.Uint32(entry[0:4]))
		sSize := uint64(binary.LittleEndian.Uint32(entry[4:8]))
		pos += 8
		nameStart := pos
		for pos < len(md) && md[pos] != 0 {
			pos++
		}
		if pos >= len(md) {
			return nil, i18n.Errorf("invalid %s PE image: %v", "winmd", "out-of-bounds stream")
		}
		streamBytes, ok := sliceRangeU64(md, sOff, sSize)
		if !ok {
			return nil, i18n.Errorf("invalid %s PE image: %v", "winmd", "out-of-bounds stream")
		}
		sname := string(md[nameStart:pos])
		pos++
		pos = int((uint64(pos) + 3) &^ uint64(3))
		switch sname {
		case "#Strings":
			strHeap = streamBytes
		case "#~", "#-":
			tblStream = streamBytes
		}
	}
	if len(strHeap) == 0 || len(tblStream) < 24 {
		return nil, i18n.Errorf("invalid %s PE image: %v", "winmd", "missing #Strings or #~ stream")
	}

	heapSizes := tblStream[6]
	strIdxSz := uint32(2)
	if heapSizes&1 != 0 {
		strIdxSz = 4
	}
	guidIdxSz := uint32(2)
	if heapSizes&2 != 0 {
		guidIdxSz = 4
	}
	blobIdxSz := uint32(2)
	if heapSizes&4 != 0 {
		blobIdxSz = 4
	}
	validMask := binary.LittleEndian.Uint64(tblStream[8:16])

	tp := uint64(24)
	var rowCounts [64]uint32
	for i := 0; i < 64; i++ {
		if validMask&(1<<i) != 0 {
			rcBytes, ok := sliceRangeU64(tblStream, tp, 4)
			if !ok {
				return nil, i18n.Errorf("invalid %s PE image: %v", "winmd", "truncated table row counts")
			}
			rowCounts[i] = binary.LittleEndian.Uint32(rcBytes)
			tp += 4
		}
	}

	codedSz := func(tagBits uint, tables ...int) uint32 {
		var maxRows uint32
		for _, tb := range tables {
			if rowCounts[tb] > maxRows {
				maxRows = rowCounts[tb]
			}
		}
		if maxRows < (1 << (16 - tagBits)) {
			return 2
		}
		return 4
	}
	tblIdxSz := func(tb int) uint32 {
		if rowCounts[tb] < 65536 {
			return 2
		}
		return 4
	}
	readIdx := func(b []byte, sz uint32) uint32 {
		if sz == 2 {
			return uint32(binary.LittleEndian.Uint16(b))
		}
		return binary.LittleEndian.Uint32(b)
	}
	readStr := func(idx uint32) string {
		if uint64(idx) >= uint64(len(strHeap)) {
			return ""
		}
		tail := strHeap[int(idx):]
		end := bytes.IndexByte(tail, 0)
		if end < 0 {
			return ""
		}
		return string(tail[:end])
	}

	extSz := codedSz(2, 0x02, 0x01, 0x1B)
	fldSz := tblIdxSz(0x04)
	mthSz := tblIdxSz(0x06)
	rowSizes := map[int]uint32{
		0x00: 2 + strIdxSz + guidIdxSz*3,                        // Module
		0x01: codedSz(2, 0x00, 0x1A, 0x23, 0x01) + strIdxSz*2,   // TypeRef
		0x02: 4 + strIdxSz*2 + extSz + fldSz + mthSz,            // TypeDef
		0x03: tblIdxSz(0x04),                                    // FieldPtr
		0x04: 2 + strIdxSz + blobIdxSz,                          // Field
		0x05: tblIdxSz(0x06),                                    // MethodPtr
		0x06: 4 + 2 + 2 + strIdxSz + blobIdxSz + tblIdxSz(0x08), // MethodDef
	}

	var tdOff, mdTblOff uint64
	for i := 0; i <= 0x06; i++ {
		if validMask&(1<<i) == 0 {
			continue
		}
		if i == 0x02 {
			tdOff = tp
		}
		if i == 0x06 {
			mdTblOff = tp
		}
		span := uint64(rowCounts[i]) * uint64(rowSizes[i])
		if _, ok := sliceRangeU64(tblStream, tp, span); !ok {
			return nil, i18n.Errorf("invalid %s PE image: %v", "winmd", "truncated metadata table")
		}
		tp += span
	}
	if validMask&(1<<0x02) == 0 || validMask&(1<<0x06) == 0 {
		return nil, i18n.Errorf("invalid %s PE image: %v", "winmd", "missing TypeDef or MethodDef")
	}

	tdSz := uint64(rowSizes[0x02])
	mdSz := uint64(rowSizes[0x06])
	tdCount := uint64(rowCounts[0x02])
	methodCount := uint64(rowCounts[0x06])
	mthFieldOff := 4 + strIdxSz*2 + extSz + fldSz
	out := make(map[string]map[string]int)
	for i := uint64(0); i < tdCount; i++ {
		row, ok := sliceRangeU64(tblStream, tdOff+i*tdSz, tdSz)
		if !ok {
			return nil, i18n.Errorf("invalid %s PE image: %v", "winmd", "truncated metadata table")
		}
		name := readStr(readIdx(row[4:], strIdxSz))
		ns := readStr(readIdx(row[4+strIdxSz:], strIdxSz))
		full := name
		if ns != "" {
			full = ns + "." + name
		}
		mStart := uint64(readIdx(row[mthFieldOff:], mthSz))
		mEnd := methodCount + 1
		if i+1 < tdCount {
			nextRow, ok := sliceRangeU64(tblStream, tdOff+(i+1)*tdSz, tdSz)
			if !ok {
				return nil, i18n.Errorf("invalid %s PE image: %v", "winmd", "truncated metadata table")
			}
			mEnd = uint64(readIdx(nextRow[mthFieldOff:], mthSz))
		}
		if mStart == 0 || mStart > mEnd || mEnd > methodCount+1 {
			continue
		}
		methods := make(map[string]int, int(mEnd-mStart))
		for m := mStart; m < mEnd; m++ {
			mrow, ok := sliceRangeU64(tblStream, mdTblOff+(m-1)*mdSz, mdSz)
			if !ok {
				return nil, i18n.Errorf("invalid %s PE image: %v", "winmd", "truncated metadata table")
			}
			mname := readStr(readIdx(mrow[8:], strIdxSz))
			slot := 6 + int(m-mStart)
			if _, exists := methods[mname]; !exists {
				methods[mname] = slot
			}
		}
		out[full] = methods
	}
	return out, nil
}

// decodeGetterFieldOffset 严格解码 C++/WinRT 属性 getter 的单字段偏移。
// 允许跟跳一次 E9 rel32 或标准 rcx adjustor thunk；拒绝含条件分支（标准 COM AddRef
// 空指针守卫模板除外）、缺偏移、多不同偏移、偏移 <= 0 或 > 0x400。
func decodeGetterFieldOffset(img *pe64Img, fnRVA uint32) (uintptr, bool) {
	curRVA := fnRVA
	var adj int64

	// 最多跟跳一次 thunk（E9 rel32 或标准 rcx adjustor）
	if head := img.readSectionBytesUpTo(curRVA, 20); len(head) >= 5 {
		var nextRVA uint32
		var ok bool
		switch {
		case head[0] == 0xE9:
			rel := int32(binary.LittleEndian.Uint32(head[1:5]))
			nextRVA, ok = addRVAOffsetChecked(curRVA, 5+int64(rel))
		case len(head) >= 9 && head[0] == 0x48 && head[1] == 0x83 && head[2] == 0xE9 && head[4] == 0xE9:
			adj -= int64(head[3])
			rel := int32(binary.LittleEndian.Uint32(head[5:9]))
			nextRVA, ok = addRVAOffsetChecked(curRVA, 9+int64(rel))
		case len(head) >= 12 && head[0] == 0x48 && head[1] == 0x81 && head[2] == 0xE9 && head[7] == 0xE9:
			adj -= int64(int32(binary.LittleEndian.Uint32(head[3:7])))
			rel := int32(binary.LittleEndian.Uint32(head[8:12]))
			nextRVA, ok = addRVAOffsetChecked(curRVA, 12+int64(rel))
		case len(head) >= 18 && head[0] == 0x48 && head[1] == 0x8D && head[2] == 0x41 &&
			head[4] == 0x48 && head[5] == 0xF7 && head[6] == 0xD9 &&
			head[7] == 0x48 && head[8] == 0x1B && head[9] == 0xC9 &&
			head[10] == 0x48 && head[11] == 0x23 && head[12] == 0xC8 && head[13] == 0xE9:
			adj += int64(int8(head[3]))
			rel := int32(binary.LittleEndian.Uint32(head[14:18]))
			nextRVA, ok = addRVAOffsetChecked(curRVA, 18+int64(rel))
		default:
			nextRVA, ok = curRVA, true
		}
		if !ok {
			return 0, false
		}
		curRVA = nextRVA
	}
	if !inSection(img.text, curRVA) {
		return 0, false
	}

	winLen := maxGetterCodeWindowBytes
	if _, endRVA, ok := img.funcBounds(curRVA); ok && endRVA > curRVA && int(endRVA-curRVA) < winLen {
		winLen = int(endRVA - curRVA)
	}
	code := img.readSectionBytesUpTo(curRVA, winLen)
	if len(code) == 0 {
		return 0, false
	}

	// 标准 COM AddRef 14 字节模式：test rbx,rbx; jz +9; mov rax,[rbx]; mov rcx,rbx; call [rax+8]
	addRefPattern := []byte{0x48, 0x85, 0xDB, 0x74, 0x09, 0x48, 0x8B, 0x03, 0x48, 0x8B, 0xCB, 0xFF, 0x50, 0x08}

	var foundOff int64
	hasOff := false
	recordOff := func(d int64) bool {
		if d == 0 {
			return true
		}
		if hasOff && foundOff != d {
			return false // 模板出现多个不同字段偏移，拒收
		}
		foundOff = d
		hasOff = true
		return true
	}

	calls := 0
	sawRet := false
	for i := 0; i < len(code); {
		if bytes.HasPrefix(code[i:], addRefPattern) {
			i += len(addRefPattern)
			continue
		}
		b0 := code[i]

		// ret：合法结束
		if b0 == 0xC3 {
			sawRet = true
			break
		}
		// 单字节 push / pop / nop
		if (b0 >= 0x50 && b0 <= 0x5F) || b0 == 0x90 {
			i++
			continue
		}
		// 条件短跳 70..7F：一律拒收（标准 AddRef 已在上方匹配）
		if b0 >= 0x70 && b0 <= 0x7F {
			return 0, false
		}
		// 无条件短跳 EB rel8：仅允许 C++ EH epilog 跳过 1..8 字节（如 eb 04 跳过 mov eax,[rsp+0x30]）
		if b0 == 0xEB {
			if i+2 > len(code) {
				return 0, false
			}
			rel := int8(code[i+1])
			if rel <= 0 || rel > 8 || i+2+int(rel) > len(code) {
				return 0, false
			}
			i += 2 + int(rel)
			continue
		}
		// E8 rel32（HSTRING duplicate 调用，至多一次）
		if b0 == 0xE8 {
			if i+5 > len(code) || calls >= 1 {
				return 0, false
			}
			calls++
			i += 5
			continue
		}
		// B8..BF imm32: mov r32, imm32
		if b0 >= 0xB8 && b0 <= 0xBF {
			if i+5 > len(code) {
				return 0, false
			}
			i += 5
			continue
		}
		// 33 modrm: xor r32, r32 (reg-reg)
		if b0 == 0x33 {
			next, mod, _, _, _, ok := decodeModRM(code, i+1)
			if !ok || mod != 3 {
				return 0, false
			}
			i = next
			continue
		}
		// 80 modrm imm8 (如 cmp byte [rax], 0)
		if b0 == 0x80 {
			next, _, _, _, _, ok := decodeModRM(code, i+1)
			if !ok || next+1 > len(code) {
				return 0, false
			}
			i = next + 1
			continue
		}
		// 88 / 89 / 8A / 8B: 8/32 位 mov
		if b0 == 0x88 || b0 == 0x89 || b0 == 0x8A || b0 == 0x8B {
			next, mod, _, rm, disp, ok := decodeModRM(code, i+1)
			if !ok {
				return 0, false
			}
			if (b0 == 0x8A || b0 == 0x8B) && (mod == 1 || mod == 2) && rm == 1 {
				if !recordOff(disp) {
					return 0, false
				}
			}
			i = next
			continue
		}
		// 0F 扩展指令
		if b0 == 0x0F {
			if i+2 > len(code) {
				return 0, false
			}
			b1 := code[i+1]
			// 0F 80..8F: 条件近跳，一律拒收
			if b1 >= 0x80 && b1 <= 0x8F {
				return 0, false
			}
			switch b1 {
			case 0x95, 0x94: // setne / sete
				next, _, _, _, _, ok := decodeModRM(code, i+2)
				if !ok {
					return 0, false
				}
				i = next
				continue
			case 0xB6: // movzx r32, r/m8
				next, mod, _, rm, disp, ok := decodeModRM(code, i+2)
				if !ok {
					return 0, false
				}
				if (mod == 1 || mod == 2) && rm == 1 {
					if !recordOff(disp) {
						return 0, false
					}
				}
				i = next
				continue
			default:
				return 0, false
			}
		}
		// F2 0F 10: movsd xmm, m64
		if b0 == 0xF2 && i+3 <= len(code) && code[i+1] == 0x0F && code[i+2] == 0x10 {
			next, mod, _, rm, disp, ok := decodeModRM(code, i+3)
			if !ok {
				return 0, false
			}
			if (mod == 1 || mod == 2) && rm == 1 {
				if !recordOff(disp) {
					return 0, false
				}
			}
			i = next
			continue
		}
		// REX 前缀 40..4F
		if b0 >= 0x40 && b0 <= 0x4F {
			if i+2 > len(code) {
				return 0, false
			}
			rexB := (b0 & 0x01) != 0
			b1 := code[i+1]
			switch {
			case b1 >= 0x50 && b1 <= 0x5F: // REX push/pop
				i += 2
				continue
			case b1 >= 0xB8 && b1 <= 0xBF: // mov r8d..r15d, imm32 (or rex.W mov r64, imm64)
				immLen := 4
				if (b0 & 0x08) != 0 {
					immLen = 8
				}
				if i+2+immLen > len(code) {
					return 0, false
				}
				i += 2 + immLen
				continue
			case b1 == 0x83: // add/sub r64, imm8
				next, mod, reg, rm, _, ok := decodeModRM(code, i+2)
				if !ok || next+1 > len(code) {
					return 0, false
				}
				imm8 := int64(int8(code[next]))
				// add rcx, imm8 (mod=3, reg=0, rm=1, !rexB)
				if mod == 3 && reg == 0 && rm == 1 && !rexB {
					if !recordOff(imm8) {
						return 0, false
					}
				}
				i = next + 1
				continue
			case b1 == 0x81: // add/sub r64, imm32
				next, mod, reg, rm, _, ok := decodeModRM(code, i+2)
				if !ok || next+4 > len(code) {
					return 0, false
				}
				imm32 := int64(int32(binary.LittleEndian.Uint32(code[next : next+4])))
				if mod == 3 && reg == 0 && rm == 1 && !rexB {
					if !recordOff(imm32) {
						return 0, false
					}
				}
				i = next + 4
				continue
			case b1 == 0x8D || b1 == 0x8B || b1 == 0x89 || b1 == 0x85: // lea / mov / test
				next, mod, _, rm, disp, ok := decodeModRM(code, i+2)
				if !ok {
					return 0, false
				}
				if (b1 == 0x8D || b1 == 0x8B) && (mod == 1 || mod == 2) && rm == 1 && !rexB {
					if !recordOff(disp) {
						return 0, false
					}
				}
				i = next
				continue
			case b1 == 0xC7: // mov qword [r/m], imm32
				next, _, _, _, _, ok := decodeModRM(code, i+2)
				if !ok || next+4 > len(code) {
					return 0, false
				}
				i = next + 4
				continue
			case b1 == 0x0F && i+3 <= len(code):
				b2 := code[i+2]
				if b2 == 0x44 { // cmove
					next, mod, _, _, _, ok := decodeModRM(code, i+3)
					if !ok || mod != 3 {
						return 0, false
					}
					i = next
					continue
				}
				if b2 == 0xB6 { // movzx
					next, mod, _, rm, disp, ok := decodeModRM(code, i+3)
					if !ok {
						return 0, false
					}
					if (mod == 1 || mod == 2) && rm == 1 && !rexB {
						if !recordOff(disp) {
							return 0, false
						}
					}
					i = next
					continue
				}
				return 0, false
			default:
				return 0, false
			}
		}
		return 0, false
	}

	if !sawRet || !hasOff {
		return 0, false
	}
	finalOff := foundOff + adj
	if finalOff <= 0 || finalOff > maxGetterFieldOffset {
		return 0, false
	}
	return uintptr(finalOff), true
}

// decodeGetTTMLFieldOffset 静态解码 ILyricsInfo::GetTTML（slot[14]）的 HSTRING 成员偏移：
//  1. 解包外层 C++/WinRT adjustor thunk / ABI 包装（sub rcx,imm / lea rcx,[rcx-adj] /
//     lea rax,[rcx-adj]+neg/sbb/and + call/jmp rel32）得到 (implRVA, adj)；
//  2. 在实现体内严格匹配标准分支模板：cmp dword ptr [rcx+stateDisp], 3（交叉核验
//     stateDisp - adj == wantStateOff）→ jne falseBranch → mov/lea reg, [rcx+ttmlDisp] →
//     至多一次 HSTRING 复制调用 → 无额外条件分支的假分支与 ret；
//  3. 返回 ttmlDisp - adj（校验 0 < off <= 0x400 且 != wantStateOff）。任一不匹配仅返回 (0, false)。
func decodeGetTTMLFieldOffset(img *pe64Img, fnRVA uint32, wantStateOff uintptr) (uintptr, bool) {
	if wantStateOff == 0 || wantStateOff > maxGetterFieldOffset || !inSection(img.text, fnRVA) {
		return 0, false
	}
	implRVA, adj, ok := resolveGetTTMLTarget(img, fnRVA)
	if !ok {
		return 0, false
	}
	return decodeGetTTMLImpl(img, implRVA, adj, wantStateOff)
}

func readFuncCodeWindow(img *pe64Img, rva uint32, maxLen int) []byte {
	winLen := maxLen
	if _, endRVA, ok := img.funcBounds(rva); ok && endRVA > rva && int(endRVA-rva) < winLen {
		winLen = int(endRVA - rva)
	}
	return img.readSectionBytesUpTo(rva, winLen)
}

// skipPrologOrStackInsn 跳过不改变 rcx 的标准序言/尾声指令：
// 单字节 push/pop/nop、REX push/pop 以及 add/sub rsp, imm8/imm32，且严格不越过 limit。
func skipPrologOrStackInsn(code []byte, i, limit int) (int, bool) {
	if i >= limit {
		return i, false
	}
	b0 := code[i]
	if (b0 >= 0x50 && b0 <= 0x5F) || b0 == 0x90 {
		return i + 1, true
	}
	if b0 < 0x40 || b0 > 0x4F || i+2 > limit {
		return i, false
	}
	rexB := (b0 & 0x01) != 0
	b1 := code[i+1]
	if b1 >= 0x50 && b1 <= 0x5F {
		return i + 2, true
	}
	if b1 == 0x83 || b1 == 0x81 {
		next, mod, reg, rm, _, ok := decodeModRM(code, i+2)
		immLen := 1
		if b1 == 0x81 {
			immLen = 4
		}
		if ok && mod == 3 && (reg == 0 || reg == 5) && rm == 4 && !rexB && next+immLen <= limit {
			return next + immLen, true
		}
	}
	return i, false
}

func resolveGetTTMLTarget(img *pe64Img, fnRVA uint32) (uint32, int64, bool) {
	curRVA, ok := followJmpThunk(img, fnRVA, 1)
	if !ok {
		return 0, 0, false
	}
	code := readFuncCodeWindow(img, curRVA, maxGetTTMLCodeWindowBytes)
	if len(code) == 0 {
		return 0, 0, false
	}

	// C++/WinRT 空指针安全 adjustor 后缀：neg rcx; sbb rcx,rcx; and rcx,rax
	nullSafeMask := []byte{0x48, 0xF7, 0xD9, 0x48, 0x1B, 0xC9, 0x48, 0x23, 0xC8}

	var adj int64
	hasAdj := false
	for i := 0; i < len(code); {
		b0 := code[i]
		// 首个直接 call / jmp rel32 指向实现体
		if b0 == 0xE8 || b0 == 0xE9 {
			if i+5 > len(code) {
				return 0, 0, false
			}
			rel := int32(binary.LittleEndian.Uint32(code[i+1 : i+5]))
			tgt, ok := addRVAOffsetChecked(curRVA, int64(i)+5+int64(rel))
			if !ok || !inSection(img.text, tgt) || adj < 0 || adj > maxGetterFieldOffset {
				return 0, 0, false
			}
			return tgt, adj, true
		}
		if next, ok := skipPrologOrStackInsn(code, i, len(code)); ok {
			i = next
			continue
		}
		// xor r32, r32（不改写 ecx）
		if b0 == 0x33 {
			next, mod, reg, _, _, ok := decodeModRM(code, i+1)
			if !ok || mod != 3 || reg == 1 {
				return 0, 0, false
			}
			i = next
			continue
		}
		// REX 前缀 40..4F
		if b0 >= 0x40 && b0 <= 0x4F && i+2 <= len(code) {
			rexR := (b0 & 0x04) != 0
			rexB := (b0 & 0x01) != 0
			b1 := code[i+1]
			switch b1 {
			case 0x83, 0x81: // sub rcx, imm8/imm32
				next, mod, reg, rm, _, ok := decodeModRM(code, i+2)
				immLen := 1
				if b1 == 0x81 {
					immLen = 4
				}
				if !ok || next+immLen > len(code) || b0 != 0x48 || mod != 3 || reg != 5 || rm != 1 || hasAdj {
					return 0, 0, false
				}
				var imm int64
				if b1 == 0x83 {
					imm = int64(int8(code[next]))
				} else {
					imm = int64(int32(binary.LittleEndian.Uint32(code[next : next+4])))
				}
				if imm <= 0 {
					return 0, 0, false
				}
				adj = imm
				hasAdj = true
				i = next + immLen
				continue
			case 0x8D: // lea
				next, mod, reg, rm, disp, ok := decodeModRM(code, i+2)
				if !ok {
					return 0, 0, false
				}
				// lea rcx, [rcx - adj]
				if b0 == 0x48 && (mod == 1 || mod == 2) && reg == 1 && rm == 1 {
					if hasAdj || disp >= 0 {
						return 0, 0, false
					}
					adj = -disp
					hasAdj = true
					i = next
					continue
				}
				// lea rax, [rcx - adj] + (neg/sbb/and 或 mov rcx, rax)
				if b0 == 0x48 && (mod == 1 || mod == 2) && reg == 0 && rm == 1 && disp < 0 {
					if hasAdj {
						return 0, 0, false
					}
					if bytes.HasPrefix(code[next:], nullSafeMask) {
						adj = -disp
						hasAdj = true
						i = next + len(nullSafeMask)
						continue
					}
					if next+3 <= len(code) &&
						((code[next] == 0x48 && code[next+1] == 0x8B && code[next+2] == 0xC8) ||
							(code[next] == 0x48 && code[next+1] == 0x89 && code[next+2] == 0xC1)) {
						adj = -disp
						hasAdj = true
						i = next + 3
						continue
					}
					return 0, 0, false
				}
				if reg == 1 && !rexR {
					return 0, 0, false
				}
				i = next
				continue
			case 0x8B: // mov reg, r/m（不得改写 rcx）
				next, _, reg, _, _, ok := decodeModRM(code, i+2)
				if !ok || (reg == 1 && !rexR) {
					return 0, 0, false
				}
				i = next
				continue
			case 0x89: // mov r/m, reg（不得改写 rcx）
				next, mod, _, rm, _, ok := decodeModRM(code, i+2)
				if !ok || (mod == 3 && rm == 1 && !rexB) {
					return 0, 0, false
				}
				i = next
				continue
			case 0xC7: // mov qword [r/m], imm32（如清零出参 *out = 0）
				next, mod, _, _, _, ok := decodeModRM(code, i+2)
				if !ok || mod == 3 || next+4 > len(code) {
					return 0, 0, false
				}
				i = next + 4
				continue
			}
		}
		return 0, 0, false
	}
	return 0, 0, false
}

func decodeGetTTMLImpl(img *pe64Img, implRVA uint32, adj int64, wantStateOff uintptr) (uintptr, bool) {
	code := readFuncCodeWindow(img, implRVA, maxGetTTMLCodeWindowBytes)
	if len(code) == 0 {
		return 0, false
	}

	// skipSafeMov 跳过不改写 EFLAGS/rcx 且不读 [rcx+disp] 的 REX mov 指令。
	skipSafeMov := func(pos, limit int) (int, bool) {
		if pos+2 > limit || code[pos] < 0x40 || code[pos] > 0x4F {
			return pos, false
		}
		rexR := (code[pos] & 0x04) != 0
		rexB := (code[pos] & 0x01) != 0
		switch code[pos+1] {
		case 0x8B:
			next, mod, reg, rm, _, ok := decodeModRM(code, pos+2)
			if ok && next <= limit && !(reg == 1 && !rexR) && !((mod == 1 || mod == 2) && rm == 1 && !rexB) {
				return next, true
			}
		case 0x89:
			next, mod, _, rm, _, ok := decodeModRM(code, pos+2)
			if ok && next <= limit && !(mod == 3 && rm == 1 && !rexB) {
				return next, true
			}
		}
		return pos, false
	}

	// 段落 1：匹配 cmp dword ptr [rcx + stateDisp], 3 并交叉核验 stateDisp - adj == wantStateOff
	i := 0
	foundStateCmp := false
	for i < len(code) {
		b0 := code[i]
		if b0 == 0x83 || b0 == 0x81 {
			next, mod, reg, rm, disp, ok := decodeModRM(code, i+1)
			if !ok || reg != 7 || (mod != 1 && mod != 2) || rm != 1 {
				return 0, false
			}
			var cmpImm int64
			if b0 == 0x83 {
				if next+1 > len(code) {
					return 0, false
				}
				cmpImm = int64(int8(code[next]))
				i = next + 1
			} else {
				if next+4 > len(code) {
					return 0, false
				}
				cmpImm = int64(int32(binary.LittleEndian.Uint32(code[next : next+4])))
				i = next + 4
			}
			if cmpImm != 3 || disp-adj != int64(wantStateOff) {
				return 0, false
			}
			foundStateCmp = true
			break
		}
		if next, ok := skipPrologOrStackInsn(code, i, len(code)); ok {
			i = next
			continue
		}
		if next, ok := skipSafeMov(i, len(code)); ok {
			i = next
			continue
		}
		return 0, false
	}
	if !foundStateCmp {
		return 0, false
	}

	// 段落 2：匹配 cmp 之后的唯一 jne（75 rel8 或 0F 85 rel32），期间仅允许不改 EFLAGS/rcx 的 mov/nop
	falseTarget := -1
	for i < len(code) {
		b0 := code[i]
		if b0 == 0x75 {
			if i+2 > len(code) {
				return 0, false
			}
			rel := int(int8(code[i+1]))
			if rel <= 0 || i+2+rel >= len(code) {
				return 0, false
			}
			falseTarget = i + 2 + rel
			i += 2
			break
		}
		if b0 == 0x0F && i+6 <= len(code) && code[i+1] == 0x85 {
			rel := int(int32(binary.LittleEndian.Uint32(code[i+2 : i+6])))
			if rel <= 0 || i+6+rel >= len(code) {
				return 0, false
			}
			falseTarget = i + 6 + rel
			i += 6
			break
		}
		if b0 == 0x90 {
			i++
			continue
		}
		if next, ok := skipSafeMov(i, len(code)); ok {
			i = next
			continue
		}
		return 0, false
	}
	if falseTarget < 0 {
		return 0, false
	}

	// 段落 3：真分支 [i, falseTarget) 内提取唯一 [rcx + ttmlDisp]，严禁额外条件分支
	var ttmlDisp int64
	hasTTML := false
	rcxClobbered := false
	calls := 0
	joinTarget := -1
	trueEndedWithRet := false
	for i < falseTarget {
		b0 := code[i]
		if b0 == 0xC3 {
			if i+1 != falseTarget {
				return 0, false
			}
			trueEndedWithRet = true
			i++
			break
		}
		if b0 == 0xEB {
			if i+2 != falseTarget {
				return 0, false
			}
			rel := int(int8(code[i+1]))
			if rel <= 0 || falseTarget+rel >= len(code) {
				return 0, false
			}
			joinTarget = falseTarget + rel
			i += 2
			break
		}
		if b0 == 0xE8 {
			if i+5 > falseTarget || !hasTTML || calls >= 1 {
				return 0, false
			}
			calls++
			i += 5
			continue
		}
		if next, ok := skipPrologOrStackInsn(code, i, falseTarget); ok {
			i = next
			continue
		}
		if b0 == 0x33 {
			next, mod, reg, _, _, ok := decodeModRM(code, i+1)
			if !ok || mod != 3 || next > falseTarget {
				return 0, false
			}
			if reg == 1 {
				rcxClobbered = true
			}
			i = next
			continue
		}
		if b0 >= 0x40 && b0 <= 0x4F && i+2 <= falseTarget {
			rexW := (b0 & 0x08) != 0
			rexR := (b0 & 0x04) != 0
			rexB := (b0 & 0x01) != 0
			switch code[i+1] {
			case 0x8B, 0x8D:
				next, mod, reg, rm, disp, ok := decodeModRM(code, i+2)
				if !ok || next > falseTarget {
					return 0, false
				}
				if (mod == 1 || mod == 2) && rm == 1 && !rexB {
					if !rexW || rcxClobbered || (hasTTML && ttmlDisp != disp) {
						return 0, false
					}
					ttmlDisp = disp
					hasTTML = true
				}
				if reg == 1 && !rexR {
					rcxClobbered = true
				}
				i = next
				continue
			case 0x89:
				next, mod, _, rm, _, ok := decodeModRM(code, i+2)
				if !ok || next > falseTarget {
					return 0, false
				}
				if mod == 3 && rm == 1 && !rexB {
					rcxClobbered = true
				}
				i = next
				continue
			}
		}
		return 0, false
	}
	if !hasTTML || (!trueEndedWithRet && joinTarget <= falseTarget) {
		return 0, false
	}

	// 段落 4：假分支与合并尾声必须无分支、无 call，并以 ret 正常结束
	i = falseTarget
	sawRet := false
	for i < len(code) {
		inFalseBranch := !trueEndedWithRet && i < joinTarget
		limit := len(code)
		if inFalseBranch {
			limit = joinTarget
		}
		b0 := code[i]
		if b0 == 0xC3 {
			if inFalseBranch {
				return 0, false
			}
			sawRet = true
			break
		}
		if next, ok := skipPrologOrStackInsn(code, i, limit); ok {
			i = next
			continue
		}
		if b0 == 0x33 {
			next, mod, _, _, _, ok := decodeModRM(code, i+1)
			if !ok || mod != 3 || next > limit {
				return 0, false
			}
			i = next
			continue
		}
		if b0 >= 0x40 && b0 <= 0x4F && i+2 <= limit {
			switch code[i+1] {
			case 0x8B, 0x89:
				next, _, _, _, _, ok := decodeModRM(code, i+2)
				if !ok || next > limit {
					return 0, false
				}
				i = next
				continue
			case 0xC7:
				next, mod, _, _, _, ok := decodeModRM(code, i+2)
				if !ok || mod == 3 || next+4 > limit {
					return 0, false
				}
				i = next + 4
				continue
			}
		}
		return 0, false
	}
	if !sawRet {
		return 0, false
	}

	finalOff := ttmlDisp - adj
	if finalOff <= 0 || finalOff > maxGetterFieldOffset || finalOff == int64(wantStateOff) {
		return 0, false
	}
	return uintptr(finalOff), true
}

// decodeModRM 解码 x86-64 ModRM + 可选 SIB + 可选 disp，返回指令参数之后的字节下标。
func decodeModRM(code []byte, pos int) (next int, mod, reg, rm byte, disp int64, ok bool) {
	if pos >= len(code) {
		return 0, 0, 0, 0, 0, false
	}
	m := code[pos]
	mod = (m >> 6) & 3
	reg = (m >> 3) & 7
	rm = m & 7
	p := pos + 1
	if mod == 3 {
		return p, mod, reg, rm, 0, true
	}
	hasDisp32 := false
	if rm == 4 { // SIB byte
		if p >= len(code) {
			return 0, 0, 0, 0, 0, false
		}
		sibBase := code[p] & 7
		p++
		if mod == 0 && sibBase == 5 {
			hasDisp32 = true
		}
	} else if mod == 0 && rm == 5 { // [rip + disp32]
		hasDisp32 = true
	}
	switch mod {
	case 1:
		if p+1 > len(code) {
			return 0, 0, 0, 0, 0, false
		}
		disp = int64(int8(code[p]))
		p++
	case 2:
		hasDisp32 = true
	}
	if hasDisp32 {
		if p+4 > len(code) {
			return 0, 0, 0, 0, 0, false
		}
		disp = int64(int32(binary.LittleEndian.Uint32(code[p : p+4])))
		p += 4
	}
	return p, mod, reg, rm, disp, true
}

// ResolveAgentSpec 解析 AMPLibraryAgent.exe、CoreMedia.dll 与 CoreFoundation.dll 得到 AgentSpec。
func ResolveAgentSpec(manifestVer string, agentPE, coreMediaPE, coreFoundPE []byte) (AgentSpec, error) {
	agImg, err := parsePE64("AMPLibraryAgent.exe", agentPE)
	if err != nil {
		return AgentSpec{}, err
	}
	cmImg, err := parsePE64("CoreMedia.dll", coreMediaPE)
	if err != nil {
		return AgentSpec{}, err
	}
	cfImg, err := parsePE64("CoreFoundation.dll", coreFoundPE)
	if err != nil {
		return AgentSpec{}, err
	}

	// 1. CoreMedia.dll: 静态校验 CMTimebaseGetTime 内结构偏移（0x88, 0xA0, 0xB8, 0xC0）
	gtRVA, ok := cmImg.exportRVA("CMTimebaseGetTime")
	if !ok {
		return AgentSpec{}, i18n.Errorf("required export %s not found in %s", "CMTimebaseGetTime", "CoreMedia.dll")
	}
	if !verifyCMTimebaseOffsets(cmImg, gtRVA) {
		return AgentSpec{}, i18n.Errorf("CMTimebase layout verification failed in CoreMedia.dll")
	}

	// 2. CoreMedia.dll: 解码 CMTimebaseGetTypeID 提取 typeID 缓存全局槽 RVA
	tidRVA, ok := cmImg.exportRVA("CMTimebaseGetTypeID")
	if !ok {
		return AgentSpec{}, i18n.Errorf("required export %s not found in %s", "CMTimebaseGetTypeID", "CoreMedia.dll")
	}
	tbTypeIDSlotRVA, ok := resolveTBTypeIDSlotRVA(cmImg, tidRVA)
	if !ok {
		return AgentSpec{}, i18n.Errorf("failed to resolve CMTimebase typeID slot in CoreMedia.dll")
	}

	// 3. CoreFoundation.dll: 解码 _CFRuntimeGetClassWithTypeID（及可选 CFGetTypeID）提取类表 RVA
	cfGetClsRVA, ok := cfImg.exportRVA("_CFRuntimeGetClassWithTypeID")
	if !ok {
		return AgentSpec{}, i18n.Errorf("required export %s not found in %s", "_CFRuntimeGetClassWithTypeID", "CoreFoundation.dll")
	}
	cfClassTableRVA, ok := resolveCFClassTableRVA(cfImg, cfGetClsRVA)
	if !ok {
		return AgentSpec{}, i18n.Errorf("failed to resolve CoreFoundation class table")
	}
	var cfObjCTableRVA uintptr
	if cfGetTIDRVA, ok := cfImg.exportRVA("CFGetTypeID"); ok {
		if rva, ok := resolveCFObjCClassTableRVA(cfImg, cfGetTIDRVA, cfClassTableRVA); ok {
			cfObjCTableRVA = rva
		}
	}

	// 4. AMPLibraryAgent.exe: MSVC RTTI 定位 PlayerManagerCMIT 虚表 RVA
	pmVTs := agImg.findRTTIVtables(".?AVPlayerManagerCMIT@@")
	if len(pmVTs) != 1 {
		return AgentSpec{}, i18n.Errorf("RTTI vtable for %s is missing or ambiguous (matches=%d)", "PlayerManagerCMIT", len(pmVTs))
	}

	known := manifestVer == knownVersion11792 &&
		agImg.oh.SizeOfImage == knownAgentSizeOfImage &&
		agImg.f.TimeDateStamp == knownAgentTimeDateStamp

	return AgentSpec{
		TBOffMasterTB:       0x88,
		TBOffA0:             0xA0,
		TBOffRate:           0xB8,
		TBOffC0:             0xC0,
		TBTypeIDSlotRVA:     tbTypeIDSlotRVA,
		CFClassTableRVA:     cfClassTableRVA,
		CFObjCClassTableRVA: cfObjCTableRVA,
		PlayerMgrVT:         uintptr(pmVTs[0]),
		AEEnabled:           true,
		OffITPlayer:         0x70,
		OffAudioEngine:      0x1E8,
		OffAESampleRate:     0x10,
		OffAESampleRate2:    0x38,
		OffAEFrames:         0x228,
		KnownVersion:        known,
	}, nil
}

// verifyCMTimebaseOffsets 在 CMTimebaseGetTime 及其最多两层直接 E8 callee 内核验
// CMTimebase 四偏移（masterTimebase=+0x88, a0=+0xA0, rate=+0xB8, c0=+0xC0）。
func verifyCMTimebaseOffsets(cm *pe64Img, rootRVA uint32) bool {
	type item struct {
		rva   uint32
		depth int
	}
	want := map[uint32]bool{0x88: false, 0xA0: false, 0xB8: false, 0xC0: false}
	queue := []item{{rva: rootRVA, depth: 0}}
	visited := map[uint32]bool{rootRVA: true}
	const maxFuncs = 12

	for len(queue) > 0 && len(visited) <= maxFuncs {
		cur := queue[0]
		queue = queue[1:]
		code := cm.readSectionBytesUpTo(cur.rva, 384)
		if len(code) == 0 {
			continue
		}
		// 截断至连续 4 个 INT3 填充，防越入相邻函数
		if pad := bytes.Index(code, []byte{0xCC, 0xCC, 0xCC, 0xCC}); pad >= 0 {
			code = code[:pad]
		}
		for i := 0; i < len(code); i++ {
			// 匹配 [reg + disp32] 的常见加载/取址指令
			if i+7 <= len(code) {
				b0, b1, b2 := code[i], code[i+1], code[i+2]
				// 48/4C 8B/8D modrm(mod=2, rm!=4) disp32
				if (b0 == 0x48 || b0 == 0x4C) && (b1 == 0x8B || b1 == 0x8D) && (b2&0xC0) == 0x80 && (b2&7) != 4 {
					d := binary.LittleEndian.Uint32(code[i+3 : i+7])
					if _, tracked := want[d]; tracked {
						want[d] = true
					}
				}
				// 0F 10 modrm(mod=2, rm!=4) disp32 (movups)
				if b0 == 0x0F && b1 == 0x10 && (b2&0xC0) == 0x80 && (b2&7) != 4 {
					d := binary.LittleEndian.Uint32(code[i+3 : i+7])
					if _, tracked := want[d]; tracked {
						want[d] = true
					}
				}
			}
			if i+8 <= len(code) {
				// F2 0F 10 modrm(mod=2, rm!=4) disp32 (movsd)
				if code[i] == 0xF2 && code[i+1] == 0x0F && code[i+2] == 0x10 && (code[i+3]&0xC0) == 0x80 && (code[i+3]&7) != 4 {
					d := binary.LittleEndian.Uint32(code[i+4 : i+8])
					if _, tracked := want[d]; tracked {
						want[d] = true
					}
				}
			}
			// 收集直接 E8 rel32 调用（最多跟进 2 层且同模块内）
			if cur.depth < 2 && code[i] == 0xE8 && i+5 <= len(code) {
				rel := int32(binary.LittleEndian.Uint32(code[i+1 : i+5]))
				if tgt, ok := addRVAOffsetChecked(cur.rva, int64(i)+5+int64(rel)); ok && inSection(cm.text, tgt) && !visited[tgt] && len(visited) < maxFuncs {
					visited[tgt] = true
					queue = append(queue, item{rva: tgt, depth: cur.depth + 1})
				}
			}
		}
	}
	return want[0x88] && want[0xA0] && want[0xB8] && want[0xC0]
}

// resolveTBTypeIDSlotRVA 解码 CMTimebaseGetTypeID 中的 mov [rip+disp32], rax 指令，
// 返回 64 位 typeID 全局缓存槽 RVA（必须落在 CoreMedia.dll 的 .data 段内）。
func resolveTBTypeIDSlotRVA(cm *pe64Img, fnRVA uint32) (uintptr, bool) {
	if cm.data == nil {
		return 0, false
	}
	fnRVA, ok := followJmpThunk(cm, fnRVA, 2)
	if !ok {
		return 0, false
	}
	code := cm.readSectionBytesUpTo(fnRVA, 128)
	if len(code) == 0 {
		return 0, false
	}
	if pad := bytes.Index(code, []byte{0xCC, 0xCC, 0xCC, 0xCC}); pad >= 0 {
		code = code[:pad]
	}

	var storeTargets, loadTargets []uint32
	for i := 0; i+7 <= len(code); i++ {
		// 48 89 05 disp32 : mov [rip+disp32], rax
		if code[i] == 0x48 && code[i+1] == 0x89 && code[i+2] == 0x05 {
			disp := int32(binary.LittleEndian.Uint32(code[i+3 : i+7]))
			if tgt, ok := addRVAOffsetChecked(fnRVA, int64(i)+7+int64(disp)); ok && inSection(cm.data, tgt) && tgt%8 == 0 {
				storeTargets = append(storeTargets, tgt)
			}
		}
		// 48 8B 05 disp32 : mov rax, [rip+disp32]
		if code[i] == 0x48 && code[i+1] == 0x8B && code[i+2] == 0x05 {
			disp := int32(binary.LittleEndian.Uint32(code[i+3 : i+7]))
			if tgt, ok := addRVAOffsetChecked(fnRVA, int64(i)+7+int64(disp)); ok && inSection(cm.data, tgt) && tgt%8 == 0 {
				loadTargets = append(loadTargets, tgt)
			}
		}
	}
	if len(storeTargets) == 1 {
		return uintptr(storeTargets[0]), true
	}
	if len(storeTargets) == 0 && len(loadTargets) == 1 {
		return uintptr(loadTargets[0]), true
	}
	return 0, false
}

// followJmpThunk 跟随至多 maxHops 次无条件 E9 rel32 跳转；
// 入口或任一跳转目标越出 .text 节区（或 RVA 溢出）时返回 (0, false)，防止回落入口串读相邻函数。
func followJmpThunk(img *pe64Img, rva uint32, maxHops int) (uint32, bool) {
	if !inSection(img.text, rva) {
		return 0, false
	}
	cur := rva
	for hop := 0; hop < maxHops; hop++ {
		b := img.readBytes(cur, 5)
		if len(b) < 5 || b[0] != 0xE9 {
			return cur, true
		}
		rel := int32(binary.LittleEndian.Uint32(b[1:5]))
		next, ok := addRVAOffsetChecked(cur, 5+int64(rel))
		if !ok || !inSection(img.text, next) {
			return 0, false
		}
		cur = next
	}
	if b := img.readBytes(cur, 1); len(b) == 1 && b[0] == 0xE9 {
		return 0, false
	}
	return cur, true
}

// resolveCFClassTableRVA 从 _CFRuntimeGetClassWithTypeID 跟跳目标解码 __CFRuntimeClassTable RVA。
func resolveCFClassTableRVA(cf *pe64Img, fnRVA uint32) (uintptr, bool) {
	if cf.data == nil {
		return 0, false
	}
	target, ok := followJmpThunk(cf, fnRVA, 2)
	if !ok {
		return 0, false
	}
	code := cf.readSectionBytesUpTo(target, 48)
	if len(code) == 0 {
		return 0, false
	}
	if pad := bytes.Index(code, []byte{0xCC, 0xCC, 0xCC, 0xCC}); pad >= 0 {
		code = code[:pad]
	}
	for i := 0; i+7 <= len(code); i++ {
		if (code[i] == 0x48 || code[i] == 0x4C) && code[i+1] == 0x8D && (code[i+2]&0xC7) == 0x05 {
			disp := int32(binary.LittleEndian.Uint32(code[i+3 : i+7]))
			if rva, ok := addRVAOffsetChecked(target, int64(i)+7+int64(disp)); ok && inSection(cf.data, rva) && rva%8 == 0 {
				return uintptr(rva), true
			}
		}
		if code[i] == 0xC3 {
			break
		}
	}
	return 0, false
}

// resolveCFObjCClassTableRVA 从 CFGetTypeID 跟跳目标解码 __CFRuntimeObjCClassTable RVA
// （CoreFoundation 实际将 __CFRuntimeObjCClassTable[typeID] 写入对象首 qword isa）。
func resolveCFObjCClassTableRVA(cf *pe64Img, fnRVA uint32, classTableRVA uintptr) (uintptr, bool) {
	if cf.data == nil {
		return 0, false
	}
	target, ok := followJmpThunk(cf, fnRVA, 2)
	if !ok {
		return 0, false
	}
	code := cf.readSectionBytesUpTo(target, 96)
	if len(code) == 0 {
		return 0, false
	}
	if pad := bytes.Index(code, []byte{0xCC, 0xCC, 0xCC, 0xCC}); pad >= 0 {
		code = code[:pad]
	}
	for i := 0; i+11 <= len(code); i++ {
		// lea r64, [rip+disp32] 后紧跟 cmp r64, [base + idx*8] (48/4C 3B)
		if (code[i] == 0x48 || code[i] == 0x4C) && code[i+1] == 0x8D && (code[i+2]&0xC7) == 0x05 &&
			(code[i+7] == 0x48 || code[i+7] == 0x4C) && code[i+8] == 0x3B {
			disp := int32(binary.LittleEndian.Uint32(code[i+3 : i+7]))
			if rva, ok := addRVAOffsetChecked(target, int64(i)+7+int64(disp)); ok && inSection(cf.data, rva) && rva%8 == 0 && uintptr(rva) != classTableRVA {
				return uintptr(rva), true
			}
		}
	}
	return 0, false
}

// parseManifestVersion 从 AppxManifest.xml 提取 <Identity Version="..."> 的版本号。
func parseManifestVersion(xmlData []byte) string {
	dec := xml.NewDecoder(bytes.NewReader(xmlData))
	for {
		tok, err := dec.Token()
		if err != nil {
			return ""
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local != "Identity" {
			continue
		}
		for _, attr := range se.Attr {
			if attr.Name.Local == "Version" {
				return strings.TrimSpace(attr.Value)
			}
		}
	}
}
