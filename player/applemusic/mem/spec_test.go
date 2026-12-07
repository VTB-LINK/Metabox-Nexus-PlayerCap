package mem

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// synthPE64 构造用于离线单测的最小 PE64 映像（.text / .rdata / .data）。
type synthPE64 struct {
	imageBase     uint64
	timeDateStamp uint32
	text          []byte // VA = 0x1000
	rdata         []byte // VA = 0x10000
	data          []byte // VA = 0x20000
	pdata         []byte // VA = 0x30000（可选）
	exports       map[string]uint32
}

const (
	synthTextVA  uint32 = 0x1000
	synthRdataVA uint32 = 0x10000
	synthDataVA  uint32 = 0x20000
	synthPdataVA uint32 = 0x30000
)

func newSynthPE64() *synthPE64 {
	return &synthPE64{
		imageBase:     0x180000000,
		timeDateStamp: 0x12345678,
		text:          make([]byte, 0, 0x4000),
		rdata:         make([]byte, 0, 0x4000),
		data:          make([]byte, 0x1000),
		exports:       map[string]uint32{},
	}
}

func (s *synthPE64) appendText(code []byte) uint32 {
	for len(s.text)%16 != 0 {
		s.text = append(s.text, 0xCC)
	}
	rva := synthTextVA + uint32(len(s.text))
	s.text = append(s.text, code...)
	return rva
}

func (s *synthPE64) appendRdata(b []byte, align int) uint32 {
	for len(s.rdata)%align != 0 {
		s.rdata = append(s.rdata, 0)
	}
	rva := synthRdataVA + uint32(len(s.rdata))
	s.rdata = append(s.rdata, b...)
	return rva
}

// addRTTIVtable 在 .rdata 写入 TypeDescriptor、RTTICompleteObjectLocator 与 vtable。
func (s *synthPE64) addRTTIVtable(typeName string, slotFnRVAs []uint32) uint32 {
	// TypeDescriptor: 16 字节头 + NUL 结尾类名
	td := make([]byte, 16)
	td = append(td, []byte(typeName)...)
	td = append(td, 0)
	tdRVA := s.appendRdata(td, 8)

	// RTTICompleteObjectLocator (24 字节)
	col := make([]byte, 24)
	colRVA := s.appendRdata(col, 8)
	colOff := colRVA - synthRdataVA
	binary.LittleEndian.PutUint32(s.rdata[colOff+0:], 1)      // signature == 1
	binary.LittleEndian.PutUint32(s.rdata[colOff+4:], 0)      // offset == 0
	binary.LittleEndian.PutUint32(s.rdata[colOff+12:], tdRVA) // pTypeDescriptor
	binary.LittleEndian.PutUint32(s.rdata[colOff+20:], colRVA)

	// vtable: [-8] = colVA, [0..] = slotFnVA
	vt := make([]byte, (1+len(slotFnRVAs))*8)
	binary.LittleEndian.PutUint64(vt[0:], s.imageBase+uint64(colRVA))
	for i, fnRVA := range slotFnRVAs {
		binary.LittleEndian.PutUint64(vt[(i+1)*8:], s.imageBase+uint64(fnRVA))
	}
	baseRVA := s.appendRdata(vt, 8)
	return baseRVA + 8
}

func (s *synthPE64) build() []byte {
	var expRVA, expSize uint32
	if len(s.exports) > 0 {
		// 写入最小导出表到 .rdata
		names := make([]string, 0, len(s.exports))
		for k := range s.exports {
			names = append(names, k)
		}
		nameRVAs := make([]uint32, len(names))
		for i, n := range names {
			nameRVAs[i] = s.appendRdata(append([]byte(n), 0), 1)
		}
		funcsBuf := make([]byte, len(names)*4)
		namesBuf := make([]byte, len(names)*4)
		ordsBuf := make([]byte, len(names)*2)
		for i, n := range names {
			binary.LittleEndian.PutUint32(funcsBuf[i*4:], s.exports[n])
			binary.LittleEndian.PutUint32(namesBuf[i*4:], nameRVAs[i])
			binary.LittleEndian.PutUint16(ordsBuf[i*2:], uint16(i))
		}
		funcsRVA := s.appendRdata(funcsBuf, 4)
		namesRVA := s.appendRdata(namesBuf, 4)
		ordsRVA := s.appendRdata(ordsBuf, 2)

		dir := make([]byte, 40)
		binary.LittleEndian.PutUint32(dir[20:], uint32(len(names))) // NumberOfFunctions
		binary.LittleEndian.PutUint32(dir[24:], uint32(len(names))) // NumberOfNames
		binary.LittleEndian.PutUint32(dir[28:], funcsRVA)
		binary.LittleEndian.PutUint32(dir[32:], namesRVA)
		binary.LittleEndian.PutUint32(dir[36:], ordsRVA)
		expRVA = s.appendRdata(dir, 4)
		expSize = 40
	}

	align512 := func(b []byte) []byte {
		if len(b) == 0 {
			return make([]byte, 0x200)
		}
		rem := len(b) % 0x200
		if rem == 0 {
			return b
		}
		return append(b, make([]byte, 0x200-rem)...)
	}
	textRaw := align512(append([]byte(nil), s.text...))
	rdataRaw := align512(append([]byte(nil), s.rdata...))
	dataRaw := align512(append([]byte(nil), s.data...))
	var pdataRaw []byte
	numSecs := uint16(3)
	sizeOfImage := synthDataVA + 0x10000
	if len(s.pdata) > 0 {
		pdataRaw = align512(append([]byte(nil), s.pdata...))
		numSecs = 4
		sizeOfImage = synthPdataVA + 0x10000
	}

	const hdrSize = 0x400
	textOff := uint32(hdrSize)
	rdataOff := textOff + uint32(len(textRaw))
	dataOff := rdataOff + uint32(len(rdataRaw))
	pdataOff := dataOff + uint32(len(dataRaw))

	out := make([]byte, hdrSize)
	out[0], out[1] = 'M', 'Z'
	const peOff = 0x80
	binary.LittleEndian.PutUint32(out[0x3C:], peOff)
	copy(out[peOff:], []byte{'P', 'E', 0, 0})

	// COFF FileHeader (20 bytes @ peOff+4)
	fh := peOff + 4
	binary.LittleEndian.PutUint16(out[fh+0:], 0x8664)          // AMD64
	binary.LittleEndian.PutUint16(out[fh+2:], numSecs)         // NumberOfSections
	binary.LittleEndian.PutUint32(out[fh+4:], s.timeDateStamp) // TimeDateStamp
	binary.LittleEndian.PutUint16(out[fh+16:], 0xF0)           // SizeOfOptionalHeader (PE32+ = 240)
	binary.LittleEndian.PutUint16(out[fh+18:], 0x2022)         // Characteristics

	// OptionalHeader64 (240 bytes @ fh+20)
	oh := fh + 20
	binary.LittleEndian.PutUint16(out[oh+0:], 0x20B) // PE32+
	binary.LittleEndian.PutUint64(out[oh+24:], s.imageBase)
	binary.LittleEndian.PutUint32(out[oh+32:], 0x1000)      // SectionAlignment
	binary.LittleEndian.PutUint32(out[oh+36:], 0x200)       // FileAlignment
	binary.LittleEndian.PutUint32(out[oh+56:], sizeOfImage) // SizeOfImage
	binary.LittleEndian.PutUint32(out[oh+60:], hdrSize)     // SizeOfHeaders
	binary.LittleEndian.PutUint32(out[oh+108:], 16)         // NumberOfRvaAndSizes
	if expRVA != 0 {
		binary.LittleEndian.PutUint32(out[oh+112:], expRVA)
		binary.LittleEndian.PutUint32(out[oh+116:], expSize)
	}

	writeSec := func(idx int, name string, va, vsize, rawOff, rawSize, chars uint32) {
		o := oh + 240 + idx*40
		copy(out[o:o+8], name)
		binary.LittleEndian.PutUint32(out[o+8:], vsize)
		binary.LittleEndian.PutUint32(out[o+12:], va)
		binary.LittleEndian.PutUint32(out[o+16:], rawSize)
		binary.LittleEndian.PutUint32(out[o+20:], rawOff)
		binary.LittleEndian.PutUint32(out[o+36:], chars)
	}
	writeSec(0, ".text", synthTextVA, uint32(len(textRaw)), textOff, uint32(len(textRaw)), 0x60000020)
	writeSec(1, ".rdata", synthRdataVA, uint32(len(rdataRaw)), rdataOff, uint32(len(rdataRaw)), 0x40000040)
	writeSec(2, ".data", synthDataVA, uint32(len(dataRaw)), dataOff, uint32(len(dataRaw)), 0xC0000040)
	if len(pdataRaw) > 0 {
		writeSec(3, ".pdata", synthPdataVA, uint32(len(pdataRaw)), pdataOff, uint32(len(pdataRaw)), 0x40000040)
	}

	out = append(out, textRaw...)
	out = append(out, rdataRaw...)
	out = append(out, dataRaw...)
	out = append(out, pdataRaw...)
	return out
}

// 构造典型 C++/WinRT getter 机器码片段
func getterU8(off uint32) []byte {
	var b []byte
	b = append(b, 0x48, 0x83, 0xEC, 0x28) // sub rsp, 0x28
	if off < 0x80 {
		b = append(b, 0x48, 0x8D, 0x41, byte(off)) // lea rax, [rcx+disp8]
	} else {
		b = append(b, 0x48, 0x8D, 0x81)
		b = binary.LittleEndian.AppendUint32(b, off) // lea rax, [rcx+disp32]
	}
	b = append(b, 0x41, 0xB8)
	b = binary.LittleEndian.AppendUint32(b, off+0x10)
	b = append(b, 0x48, 0x85, 0xC9, 0x49, 0x0F, 0x44, 0xC0) // test rcx,rcx; cmove rax,r8
	b = append(b, 0x8A, 0x00, 0x88, 0x02)                   // mov al,[rax]; mov [rdx],al
	b = append(b, 0x33, 0xC0, 0x48, 0x83, 0xC4, 0x28, 0xC3) // xor eax,eax; add rsp,0x28; ret
	return b
}

func getterU64(off uint32) []byte {
	var b []byte
	b = append(b, 0x48, 0x83, 0xEC, 0x28)
	b = append(b, 0x48, 0x8D, 0x81)
	b = binary.LittleEndian.AppendUint32(b, off)
	b = append(b, 0x41, 0xB8)
	b = binary.LittleEndian.AppendUint32(b, off+0x10)
	b = append(b, 0x48, 0x85, 0xC9, 0x49, 0x0F, 0x44, 0xC0)
	b = append(b, 0x48, 0x8B, 0x00, 0x48, 0x89, 0x02)
	b = append(b, 0x33, 0xC0, 0x48, 0x83, 0xC4, 0x28, 0xC3)
	return b
}

func getterCOMPtr(off uint32) []byte {
	var b []byte
	b = append(b, 0x48, 0x89, 0x5C, 0x24, 0x10, 0x57, 0x48, 0x83, 0xEC, 0x20)
	b = append(b, 0x48, 0x8B, 0xFA, 0x48, 0xC7, 0x02, 0, 0, 0, 0)
	if off < 0x80 {
		b = append(b, 0x48, 0x8D, 0x41, byte(off))
	} else {
		b = append(b, 0x48, 0x8D, 0x81)
		b = binary.LittleEndian.AppendUint32(b, off)
	}
	b = append(b, 0xBA)
	b = binary.LittleEndian.AppendUint32(b, off+0x10)
	b = append(b, 0x48, 0x85, 0xC9, 0x48, 0x0F, 0x44, 0xC2, 0x48, 0x8B, 0x18)
	// 标准 AddRef 模板: test rbx,rbx; jz +9; mov rax,[rbx]; mov rcx,rbx; call [rax+8]
	b = append(b, 0x48, 0x85, 0xDB, 0x74, 0x09, 0x48, 0x8B, 0x03, 0x48, 0x8B, 0xCB, 0xFF, 0x50, 0x08)
	b = append(b, 0x48, 0x89, 0x1F, 0x33, 0xC0, 0x48, 0x83, 0xC4, 0x20, 0x5F, 0xC3)
	return b
}

func getterHString(off uint32) []byte {
	var b []byte
	b = append(b, 0x40, 0x53, 0x48, 0x83, 0xEC, 0x30)
	b = append(b, 0x48, 0x8B, 0xDA, 0x48, 0x8B, 0xC1, 0x48, 0xC7, 0x02, 0, 0, 0, 0)
	if off < 0x80 {
		b = append(b, 0x48, 0x83, 0xC1, byte(off))
	} else {
		b = append(b, 0x48, 0x81, 0xC1)
		b = binary.LittleEndian.AppendUint32(b, off)
	}
	b = append(b, 0xBA)
	b = binary.LittleEndian.AppendUint32(b, off+0x10)
	b = append(b, 0x48, 0x85, 0xC0, 0x48, 0x0F, 0x44, 0xCA, 0x48, 0x8B, 0x09)
	b = append(b, 0xE8, 0x00, 0x00, 0x00, 0x00, 0x90, 0x48, 0x89, 0x03, 0x33, 0xC0, 0x48, 0x83, 0xC4, 0x30, 0x5B, 0xC3)
	return b
}

type synthWinMDType struct {
	ns      string
	name    string
	methods []string
}

// buildSynthWinMD 构造合法的最小 ECMA-335 PE32 .winmd 字节（含 #Strings 与 #~ TypeDef/MethodDef）。
func buildSynthWinMD(types []synthWinMDType) []byte {
	// #Strings 堆（0 字节占位空串）
	strHeap := []byte{0}
	addStr := func(s string) uint16 {
		if s == "" {
			return 0
		}
		off := uint16(len(strHeap))
		strHeap = append(strHeap, []byte(s)...)
		strHeap = append(strHeap, 0)
		return off
	}

	// #~ 表：仅启用 TypeDef (0x02) 与 MethodDef (0x06)
	var tdRows []byte
	var mdRows []byte
	methodIdx := uint16(1)
	for _, tp := range types {
		nameIdx := addStr(tp.name)
		nsIdx := addStr(tp.ns)
		// TypeDef row: Flags(4) + Name(2) + Namespace(2) + Extends(2) + FieldList(2) + MethodList(2) = 14 bytes
		row := make([]byte, 14)
		binary.LittleEndian.PutUint16(row[4:], nameIdx)
		binary.LittleEndian.PutUint16(row[6:], nsIdx)
		binary.LittleEndian.PutUint16(row[10:], 1)         // FieldList
		binary.LittleEndian.PutUint16(row[12:], methodIdx) // MethodList
		tdRows = append(tdRows, row...)

		for _, m := range tp.methods {
			mIdx := addStr(m)
			// MethodDef row: RVA(4) + ImplFlags(2) + Flags(2) + Name(2) + Signature(2) + ParamList(2) = 14 bytes
			mrow := make([]byte, 14)
			binary.LittleEndian.PutUint16(mrow[8:], mIdx)
			binary.LittleEndian.PutUint16(mrow[12:], 1)
			mdRows = append(mdRows, mrow...)
			methodIdx++
		}
	}
	for len(strHeap)%4 != 0 {
		strHeap = append(strHeap, 0)
	}

	var tilde bytes.Buffer
	// #~ header (24 bytes)
	tilde.Write([]byte{0, 0, 0, 0, 2, 0, 0, 0}) // Reserved, Major=2, Minor=0, HeapSizes=0 (all 2-byte), Reserved
	var valid uint64 = (1 << 0x02) | (1 << 0x06)
	binary.Write(&tilde, binary.LittleEndian, valid)
	binary.Write(&tilde, binary.LittleEndian, uint64(0)) // Sorted
	binary.Write(&tilde, binary.LittleEndian, uint32(len(types)))
	binary.Write(&tilde, binary.LittleEndian, uint32(methodIdx-1))
	tilde.Write(tdRows)
	tilde.Write(mdRows)
	tildeBytes := tilde.Bytes()
	for len(tildeBytes)%4 != 0 {
		tildeBytes = append(tildeBytes, 0)
	}

	// Metadata root ("BSJB")
	var md bytes.Buffer
	md.Write([]byte{'B', 'S', 'J', 'B'})
	binary.Write(&md, binary.LittleEndian, uint16(1))
	binary.Write(&md, binary.LittleEndian, uint16(1))
	binary.Write(&md, binary.LittleEndian, uint32(0))
	verStr := []byte("v4.0.30319\x00\x00")
	binary.Write(&md, binary.LittleEndian, uint32(len(verStr)))
	md.Write(verStr)
	binary.Write(&md, binary.LittleEndian, uint16(0)) // flags
	binary.Write(&md, binary.LittleEndian, uint16(2)) // 2 streams: #~ and #Strings

	// stream header sizes:
	// "#~\x00\x00" -> 4 bytes + 8 = 12 bytes
	// "#Strings\x00\x00\x00\x00" -> 12 bytes + 8 = 20 bytes
	hdrEnd := uint32(md.Len() + 12 + 20)
	tildeOff := hdrEnd
	strOff := tildeOff + uint32(len(tildeBytes))

	binary.Write(&md, binary.LittleEndian, tildeOff)
	binary.Write(&md, binary.LittleEndian, uint32(len(tildeBytes)))
	md.Write([]byte{'#', '~', 0, 0})

	binary.Write(&md, binary.LittleEndian, strOff)
	binary.Write(&md, binary.LittleEndian, uint32(len(strHeap)))
	md.Write([]byte("#Strings\x00\x00\x00\x00"))

	md.Write(tildeBytes)
	md.Write(strHeap)
	mdBytes := md.Bytes()

	// 包装为 PE32，仅含单个 .text 节（VA=0x2000，前 72 字节放 CLR Header，后接 mdBytes）
	const (
		secVA  uint32 = 0x2000
		secOff uint32 = 0x200
	)
	clr := make([]byte, 72)
	binary.LittleEndian.PutUint32(clr[0:], 72)
	binary.LittleEndian.PutUint32(clr[8:], secVA+72)
	binary.LittleEndian.PutUint32(clr[12:], uint32(len(mdBytes)))

	secData := append(clr, mdBytes...)
	if rem := len(secData) % 0x200; rem != 0 {
		secData = append(secData, make([]byte, 0x200-rem)...)
	}

	hdr := make([]byte, secOff)
	hdr[0], hdr[1] = 'M', 'Z'
	const peOff = 0x80
	binary.LittleEndian.PutUint32(hdr[0x3C:], peOff)
	copy(hdr[peOff:], []byte{'P', 'E', 0, 0})

	fh := peOff + 4
	binary.LittleEndian.PutUint16(hdr[fh+0:], 0x014C) // I386
	binary.LittleEndian.PutUint16(hdr[fh+2:], 1)      // 1 section
	binary.LittleEndian.PutUint16(hdr[fh+16:], 0xE0)  // OptionalHeader32 = 224 bytes
	binary.LittleEndian.PutUint16(hdr[fh+18:], 0x2102)

	oh := fh + 20
	binary.LittleEndian.PutUint16(hdr[oh+0:], 0x10B) // PE32
	binary.LittleEndian.PutUint32(hdr[oh+28:], 0x10000000)
	binary.LittleEndian.PutUint32(hdr[oh+32:], 0x1000)
	binary.LittleEndian.PutUint32(hdr[oh+36:], 0x200)
	binary.LittleEndian.PutUint32(hdr[oh+56:], secVA+0x10000)
	binary.LittleEndian.PutUint32(hdr[oh+60:], secOff)
	binary.LittleEndian.PutUint32(hdr[oh+92:], 16)
	// DataDirectory[14] (COM Descriptor) at oh + 96 + 14*8 = oh + 208
	binary.LittleEndian.PutUint32(hdr[oh+208:], secVA)
	binary.LittleEndian.PutUint32(hdr[oh+212:], 72)

	sh := oh + 224
	copy(hdr[sh:sh+8], ".text")
	binary.LittleEndian.PutUint32(hdr[sh+8:], uint32(len(secData)))
	binary.LittleEndian.PutUint32(hdr[sh+12:], secVA)
	binary.LittleEndian.PutUint32(hdr[sh+16:], uint32(len(secData)))
	binary.LittleEndian.PutUint32(hdr[sh+20:], secOff)
	binary.LittleEndian.PutUint32(hdr[sh+36:], 0x60000020)

	return append(hdr, secData...)
}

func buildFullSynthUI(t *testing.T, mutate func(p *synthPE64, types *[]synthWinMDType)) ([]byte, []byte) {
	t.Helper()
	p := newSynthPE64()
	stub := p.appendText([]byte{0x33, 0xC0, 0xC3})

	// 构造各目标 getter（测试时故意使用不同于 1.1792.39941.0 的新偏移，证明确实是动态解码出来的）
	fnNPI := p.appendText(getterCOMPtr(0x30))
	// 给 get_PlayerState 包一层 E9 rel32 thunk，验证跟跳一次能力
	fnPSReal := p.appendText(getterCOMPtr(0xE0))
	thunk := make([]byte, 5)
	thunk[0] = 0xE9
	thunkRVA := p.appendText(thunk)
	binary.LittleEndian.PutUint32(p.text[thunkRVA-synthTextVA+1:], uint32(int32(fnPSReal)-int32(thunkRVA+5)))

	fnCanPlay := p.appendText(getterU8(0x20))
	fnCanPause := p.appendText(getterU8(0x21))
	fnCanStop := p.appendText(getterU8(0x22))

	fnSub := p.appendText(getterHString(0xA0))
	fnArt := p.appendText(getterHString(0xA8))
	fnAlb := p.appendText(getterHString(0xB0))
	fnArtwork := p.appendText(getterCOMPtr(0xC0))
	fnName := p.appendText(getterHString(0x100))
	fnPh := p.appendText(getterU8(0x120))
	fnRad := p.appendText(getterU8(0x121))
	fnPos := p.appendText(getterU64(0x140))
	fnDur := p.appendText(getterU64(0x148))
	fnCanPos := p.appendText(getterU8(0x160))
	fnPQID := p.appendText(getterU64(0x90))
	fnLyr := p.appendText(getterCOMPtr(0x1D0))

	fnArtURI := p.appendText(getterCOMPtr(0x40))
	fnMetrics := p.appendText(getterHString(0x50))

	// 6 个 IUnknown/IInspectable 占位槽 + 方法槽
	mkSlots := func(fns ...uint32) []uint32 {
		s := make([]uint32, 6, 6+len(fns))
		for i := 0; i < 6; i++ {
			s[i] = stub
		}
		return append(s, fns...)
	}

	p.addRTTIVtable(".?AU?$heap_implements@UPlayer@implementation@Services@AMP@winrt@@@impl@winrt@@", mkSlots(stub))
	p.addRTTIVtable(".?AU?$produce@UPlayer@implementation@Services@AMP@winrt@@UIPlayer@345@@impl@winrt@@", mkSlots(fnNPI, thunkRVA))
	p.addRTTIVtable(".?AU?$produce@UPlayerState@implementation@CommonModels@Services@AMP@winrt@@UIPlayerState@3456@@impl@winrt@@", mkSlots(fnCanPlay, fnCanPause, fnCanStop))
	p.addRTTIVtable(".?AU?$produce@UNowPlayingItem@implementation@CommonModels@Services@AMP@winrt@@UINowPlayingItem@3456@@impl@winrt@@",
		mkSlots(fnSub, fnArt, fnAlb, fnArtwork, fnName, fnPh, fnRad, fnPos, fnDur, fnCanPos, fnPQID, fnLyr))
	p.addRTTIVtable(".?AU?$produce@UArtwork@implementation@CommonModels@Services@AMP@winrt@@UIArtwork@3456@@impl@winrt@@", mkSlots(fnArtURI))
	p.addRTTIVtable(".?AU?$produce@ULyricsInfo@implementation@CommonModels@Services@AMP@winrt@@UILyricsInfo@3456@@impl@winrt@@", mkSlots(fnMetrics))

	types := []synthWinMDType{
		{"AMP.Services", "IPlayer", []string{"get_NowPlayingItem", "get_PlayerState"}},
		{"AMP.Services.CommonModels", "IPlayerState", []string{"get_CanPlay", "get_CanPause", "get_CanStop"}},
		{"AMP.Services.CommonModels", "INowPlayingItem", []string{
			"get_Subtitle", "get_Artist", "get_Album", "get_Artwork", "get_Name",
			"get_IsPlaceholder", "get_IsRadio", "get_CurrentPosition", "get_Duration",
			"get_CanBePositioned", "get_PlayQueueItemID", "get_LyricsInfo",
		}},
		{"AMP.Services.CommonModels", "IArtwork", []string{"get_Uri"}},
		{"AMP.Services.CommonModels", "ILyricsInfo", []string{"get_MetricsJSON"}},
	}

	if mutate != nil {
		mutate(p, &types)
	}
	return p.build(), buildSynthWinMD(types)
}

func TestResolveUISpecSyntheticDynamic(t *testing.T) {
	svcPE, winmd := buildFullSynthUI(t, nil)
	spec, err := ResolveUISpec("1.9999.0.0", svcPE, winmd)
	if err != nil {
		t.Fatalf("未知版本动态推导应成功，got err=%v", err)
	}
	if spec.OffNowPlayingItem != 0x30 || spec.OffPlayerState != 0xE0 ||
		spec.OffCanPlay != 0x20 || spec.OffCanPause != 0x21 || spec.OffCanStop != 0x22 ||
		spec.OffSubtitle != 0xA0 || spec.OffArtist != 0xA8 || spec.OffAlbum != 0xB0 ||
		spec.OffArtwork != 0xC0 || spec.OffName != 0x100 || spec.OffIsPlaceholder != 0x120 ||
		spec.OffIsRadio != 0x121 || spec.OffCurrentPosition != 0x140 || spec.OffDuration != 0x148 ||
		spec.OffCanBePositioned != 0x160 || spec.OffPlayQueueItemID != 0x90 || spec.OffLyricsInfo != 0x1D0 ||
		spec.ArtworkVT == 0 || spec.OffArtworkURI != 0x40 || spec.OffURIHString != 0x78 ||
		spec.LyricsInfoVT == 0 || spec.OffMetricsJSON != 0x50 {
		t.Fatalf("动态推导偏移不符: %+v", spec)
	}
}

func TestResolveUISpecOptionalEnhancementsDegradeGracefully(t *testing.T) {
	svcPE, winmd := buildFullSynthUI(t, func(p *synthPE64, types *[]synthWinMDType) {
		// 删掉可选的 IArtwork 与 ILyricsInfo
		*types = (*types)[:3]
	})
	spec, err := ResolveUISpec("1.9999.0.0", svcPE, winmd)
	if err != nil {
		t.Fatalf("可选增强项缺失不应阻断 ResolveUISpec，got err=%v", err)
	}
	if spec.ArtworkVT != 0 || spec.OffArtworkURI != 0 || spec.OffURIHString != 0 ||
		spec.LyricsInfoVT != 0 || spec.OffMetricsJSON != 0 {
		t.Fatalf("可选增强项缺失时应全部置 0 禁用，got art=(%#x,%#x,%#x) lyr=(%#x,%#x)",
			spec.ArtworkVT, spec.OffArtworkURI, spec.OffURIHString, spec.LyricsInfoVT, spec.OffMetricsJSON)
	}
}

func TestResolveUISpecArtistAlbumOptional(t *testing.T) {
	badBranch := []byte{
		0x48, 0x83, 0xEC, 0x28,
		0x48, 0x8D, 0x41, 0x20,
		0x85, 0xC0,
		0x75, 0x04, // jne +4（非 AddRef 模板的条件分支，解码器必拒收）
		0x8A, 0x00, 0x88, 0x02,
		0x33, 0xC0, 0x48, 0x83, 0xC4, 0x28, 0xC3,
	}

	// 1. get_Artist 与 get_Album 含条件分支无法解码时，ResolveUISpec 仍成功且两偏移置 0
	svcPE, winmd := buildFullSynthUI(t, func(p *synthPE64, _ *[]synthWinMDType) {
		fnBad := p.appendText(badBranch)
		for _, off := range []uint32{0xA8, 0xB0} {
			idx := bytes.Index(p.text, getterHString(off))
			if idx < 0 {
				t.Fatalf("找不到 getterHString(%#x)", off)
			}
			p.text[idx] = 0xE9
			rel := int32(fnBad) - int32(synthTextVA+uint32(idx)+5)
			binary.LittleEndian.PutUint32(p.text[idx+1:], uint32(rel))
		}
	})
	spec, err := ResolveUISpec("1.9999.0.0", svcPE, winmd)
	if err != nil {
		t.Fatalf("get_Artist/get_Album 无法解码不应阻断 ResolveUISpec，got err=%v", err)
	}
	if spec.OffArtist != 0 || spec.OffAlbum != 0 {
		t.Fatalf("get_Artist/get_Album 失配时应置 0，got OffArtist=%#x OffAlbum=%#x", spec.OffArtist, spec.OffAlbum)
	}
	if spec.OffSubtitle != 0xA0 || spec.OffName != 0x100 || spec.OffArtwork != 0xC0 || spec.OffLyricsInfo != 0x1D0 {
		t.Fatalf("其余必需字段应照常解码成功，got %+v", spec)
	}

	// 2. WinMD 中未声明 get_Artist / get_Album 时同样降级为 0 不报错
	svcPE2, winmd2 := buildFullSynthUI(t, func(_ *synthPE64, types *[]synthWinMDType) {
		var kept []string
		for _, m := range (*types)[2].methods {
			if m == "get_Artist" || m == "get_Album" {
				// 保持后续槽位号不变，改名为未使用的占位方法
				kept = append(kept, "get_Unused_"+m)
				continue
			}
			kept = append(kept, m)
		}
		(*types)[2].methods = kept
	})
	spec2, err := ResolveUISpec("1.9999.0.0", svcPE2, winmd2)
	if err != nil {
		t.Fatalf("WinMD 缺少可选 get_Artist/get_Album 不应报错，got err=%v", err)
	}
	if spec2.OffArtist != 0 || spec2.OffAlbum != 0 {
		t.Fatalf("缺失 get_Artist/get_Album 应置 0，got OffArtist=%#x OffAlbum=%#x", spec2.OffArtist, spec2.OffAlbum)
	}
}

func TestResolveUISpecRejectsInvalidInputs(t *testing.T) {
	// 1. 截断 PE
	if _, err := ResolveUISpec("1.9999.0.0", []byte("MZ\x00\x00"), []byte("bad")); err == nil {
		t.Fatal("截断 PE 应返回 error")
	}

	// 2. 必需方法缺失（删去 get_CanStop）
	svcPE, winmd := buildFullSynthUI(t, func(p *synthPE64, types *[]synthWinMDType) {
		(*types)[1].methods = []string{"get_CanPlay", "get_CanPause"}
	})
	if _, err := ResolveUISpec("1.9999.0.0", svcPE, winmd); err == nil {
		t.Fatal("缺少必需方法 get_CanStop 应返回 error")
	}

	// 3. getter 含非法条件跳转（jne）
	badBranch := []byte{
		0x48, 0x83, 0xEC, 0x28,
		0x48, 0x8D, 0x41, 0x20,
		0x85, 0xC0,
		0x75, 0x04, // jne +4（非 AddRef 模板的条件分支）
		0x8A, 0x00, 0x88, 0x02,
		0x33, 0xC0, 0x48, 0x83, 0xC4, 0x28, 0xC3,
	}
	svcPE, winmd = buildFullSynthUI(t, func(p *synthPE64, types *[]synthWinMDType) {
		// 覆盖 IPlayerState slot[6] (get_CanPlay)
		fnBad := p.appendText(badBranch)
		// 重新添加带坏函数的唯一 IPlayerState 会导致不唯一或直接就地改写第一个 getterU8(0x20)
		idx := bytes.Index(p.text, getterU8(0x20))
		if idx < 0 {
			t.Fatal("找不到 getterU8(0x20)")
		}
		// 替换为 jmp fnBad
		p.text[idx] = 0xE9
		rel := int32(fnBad) - int32(synthTextVA+uint32(idx)+5)
		binary.LittleEndian.PutUint32(p.text[idx+1:], uint32(rel))
	})
	if _, err := ResolveUISpec("1.9999.0.0", svcPE, winmd); err == nil {
		t.Fatal("含条件跳转的必需 getter 应返回 error")
	}

	// 4. getter 偏移越界（0x500 > 0x400）
	svcPE, winmd = buildFullSynthUI(t, func(p *synthPE64, types *[]synthWinMDType) {
		fnOut := p.appendText(getterU8(0x500))
		idx := bytes.Index(p.text, getterU8(0x20))
		p.text[idx] = 0xE9
		rel := int32(fnOut) - int32(synthTextVA+uint32(idx)+5)
		binary.LittleEndian.PutUint32(p.text[idx+1:], uint32(rel))
	})
	if _, err := ResolveUISpec("1.9999.0.0", svcPE, winmd); err == nil {
		t.Fatal("偏移 > 0x400 的必需 getter 应返回 error")
	}

	// 4b. getter 含两个不同字段偏移（模板不唯一）
	multiOff := []byte{
		0x48, 0x83, 0xEC, 0x28,
		0x48, 0x8D, 0x41, 0x20,
		0x48, 0x8D, 0x41, 0x28,
		0x8A, 0x00, 0x88, 0x02,
		0x33, 0xC0, 0x48, 0x83, 0xC4, 0x28, 0xC3,
	}
	svcPE, winmd = buildFullSynthUI(t, func(p *synthPE64, types *[]synthWinMDType) {
		fnMulti := p.appendText(multiOff)
		idx := bytes.Index(p.text, getterU8(0x20))
		p.text[idx] = 0xE9
		rel := int32(fnMulti) - int32(synthTextVA+uint32(idx)+5)
		binary.LittleEndian.PutUint32(p.text[idx+1:], uint32(rel))
	})
	if _, err := ResolveUISpec("1.9999.0.0", svcPE, winmd); err == nil {
		t.Fatal("含两个不同字段偏移的 getter 应返回 error")
	}

	// 5. 同版本号 1.1792.39941.0 但 PE 布局不匹配且无合法 winmd → 不盲信已知表，必返回 error
	badPE := newSynthPE64().build()
	if _, err := ResolveUISpec("1.1792.39941.0", badPE, nil); err == nil {
		t.Fatal("PE 与已知版本不符且无法动态推导时应返回 error")
	}
}

// patchPESectionRawBounds 将 PE 节区表中指定节的 PointerToRawData 与 SizeOfRawData 改写为指定值。
func patchPESectionRawBounds(t *testing.T, peBytes []byte, secName string, rawOff, rawSize uint32) []byte {
	t.Helper()
	cp := append([]byte(nil), peBytes...)
	peOff := int(binary.LittleEndian.Uint32(cp[0x3C:0x40]))
	fh := peOff + 4
	numSecs := int(binary.LittleEndian.Uint16(cp[fh+2 : fh+4]))
	optSize := int(binary.LittleEndian.Uint16(cp[fh+16 : fh+18]))
	secTable := fh + 20 + optSize
	for i := 0; i < numSecs; i++ {
		o := secTable + i*40
		name := string(bytes.TrimRight(cp[o:o+8], "\x00"))
		if name == secName {
			binary.LittleEndian.PutUint32(cp[o+16:o+20], rawSize)
			binary.LittleEndian.PutUint32(cp[o+20:o+24], rawOff)
			return cp
		}
	}
	t.Fatalf("合成 PE 中未找到节 %s", secName)
	return nil
}

func TestResolveUISpecMalformedSectionOverflowNoPanic(t *testing.T) {
	// 构造含合法 .pdata 的完整合成 UI PE 与 WinMD
	svcPE, winmd := buildFullSynthUI(t, func(p *synthPE64, _ *[]synthWinMDType) {
		pdata := make([]byte, 12)
		binary.LittleEndian.PutUint32(pdata[0:4], synthTextVA)
		binary.LittleEndian.PutUint32(pdata[4:8], synthTextVA+0x100)
		p.pdata = pdata
	})
	// 先确认未篡改版本可正常解析
	if _, err := ResolveUISpec("1.9999.0.0", svcPE, winmd); err != nil {
		t.Fatalf("含 .pdata 的合法合成 PE 应正常解析，got err=%v", err)
	}

	// 1. 篡改 .rdata 的 PointerToRawData=0xFFFFFFF0, SizeOfRawData=0x40（uint32 相加回绕为 0x30）
	badRdataPE := patchPESectionRawBounds(t, svcPE, ".rdata", 0xFFFFFFF0, 0x40)
	if _, err := ResolveUISpec("1.9999.0.0", badRdataPE, winmd); err == nil {
		t.Fatal(".rdata 节区原始偏移+长度 uint32 溢出时 ResolveUISpec 应返回 error")
	}

	// 2. 篡改 .pdata 的 PointerToRawData=0xFFFFFFF0, SizeOfRawData=0x40（uint32 相加回绕为 0x30）
	badPdataPE := patchPESectionRawBounds(t, svcPE, ".pdata", 0xFFFFFFF0, 0x40)
	if _, err := ResolveUISpec("1.9999.0.0", badPdataPE, winmd); err == nil {
		t.Fatal(".pdata 节区原始偏移+长度 uint32 溢出时 ResolveUISpec 应返回 error")
	}

	// 3. 即使绕过 parsePE64 直接向 pe64Img 注入溢出节区头，findRTTIVtables 与 funcBounds 也不得 panic
	img, err := parsePE64("AMP.Services.dll", svcPE)
	if err != nil {
		t.Fatalf("parsePE64 合法 PE 失败: %v", err)
	}
	img.rdata.Offset = 0xFFFFFFF0
	img.rdata.Size = 0x40
	if vts := img.findRTTIVtables(".?AU?$heap_implements@UPlayer@implementation@Services@AMP@winrt@@@impl@winrt@@"); len(vts) != 0 {
		t.Fatalf("溢出 .rdata 应安全返回空结果，got %v", vts)
	}
	img.pdata.Offset = 0xFFFFFFF0
	img.pdata.Size = 0x40
	if _, _, ok := img.funcBounds(synthTextVA); ok {
		t.Fatal("溢出 .pdata 应安全返回 false")
	}

	// 4. 畸形 WinMD：CLR metadata size 导致 mdOff+mdSize uint32 回绕
	badWinMD1 := append([]byte(nil), winmd...)
	// 合成 winmd 中 .text 在 0x200，CLR 头就在 0x200，mdSize 位于 0x200+12
	binary.LittleEndian.PutUint32(badWinMD1[0x200+12:0x200+16], 0xFFFFFF00)
	if _, err := ResolveUISpec("1.9999.0.0", svcPE, badWinMD1); err == nil {
		t.Fatal("WinMD metadata mdOff+mdSize uint32 溢出应返回 error")
	}

	// 5. 畸形 WinMD：stream entry 的 offset+size uint32 溢出
	badWinMD2 := append([]byte(nil), winmd...)
	bsjbIdx := bytes.Index(badWinMD2, []byte("BSJB"))
	if bsjbIdx < 0 {
		t.Fatal("合成 winmd 缺少 BSJB")
	}
	verLen := int(binary.LittleEndian.Uint32(badWinMD2[bsjbIdx+12 : bsjbIdx+16]))
	streamPos := bsjbIdx + ((16 + verLen + 3) &^ 3) + 4
	binary.LittleEndian.PutUint32(badWinMD2[streamPos:streamPos+4], 0xFFFFFFF0)
	binary.LittleEndian.PutUint32(badWinMD2[streamPos+4:streamPos+8], 0x40)
	if _, err := ResolveUISpec("1.9999.0.0", svcPE, badWinMD2); err == nil {
		t.Fatal("WinMD 流头 offset+size 溢出应返回 error")
	}

	// 6. 畸形导出表：export dir RVA 接近 0xFFFFFFFF 或 NumberOfNames 极大均不得 panic 或长耗时循环
	agPE, cmPE, cfPE := buildSynthAgentPEs()
	badCM := append([]byte(nil), cmPE...)
	cmPeOff := int(binary.LittleEndian.Uint32(badCM[0x3C:0x40]))
	cmOh := cmPeOff + 4 + 20
	binary.LittleEndian.PutUint32(badCM[cmOh+112:cmOh+116], 0xFFFFFFF8)
	if _, err := ResolveAgentSpec("1.9999.0.0", agPE, badCM, cfPE); err == nil {
		t.Fatal("导出表 RVA 溢出应返回 error")
	}

	// 7. 畸形导出表：NumberOfNames = 0xFFFFFFFF 应因超过节区/文件上限立即返回 error，不进入长循环
	badCMNames := append([]byte(nil), cmPE...)
	cmImg, err := parsePE64("CoreMedia.dll", cmPE)
	if err != nil {
		t.Fatalf("parsePE64 合法 CoreMedia.dll 失败: %v", err)
	}
	expDirRVA := cmImg.oh.DataDirectory[0].VirtualAddress
	expDirOff, ok := peRVAToOff(cmImg.f.Sections, len(badCMNames), expDirRVA)
	if !ok {
		t.Fatal("合法 CoreMedia.dll 缺少导出表")
	}
	binary.LittleEndian.PutUint32(badCMNames[expDirOff+24:expDirOff+28], 0xFFFFFFFF)
	if _, err := ResolveAgentSpec("1.9999.0.0", agPE, badCMNames, cfPE); err == nil {
		t.Fatal("导出表 NumberOfNames 越界应立即返回 error")
	}

	// 8. 篡改 .text 节区原始边界 uint32 溢出
	badTextPE := patchPESectionRawBounds(t, svcPE, ".text", 0xFFFFFFF0, 0x40)
	if _, err := ResolveUISpec("1.9999.0.0", badTextPE, winmd); err == nil {
		t.Fatal(".text 节区原始偏移+长度 uint32 溢出时 ResolveUISpec 应返回 error")
	}
}

func buildSynthAgentPEs() (agentPE, cmPE, cfPE []byte) {
	// 1. AMPLibraryAgent.exe
	ag := newSynthPE64()
	stub := ag.appendText([]byte{0x33, 0xC0, 0xC3})
	ag.addRTTIVtable(".?AVPlayerManagerCMIT@@", []uint32{stub, stub})
	agentPE = ag.build()

	// 2. CoreMedia.dll: CMTimebaseGetTime + CMTimebaseGetTypeID
	cm := newSynthPE64()
	// CMTimebaseGetTime 访问 [rdi+0x88], [rdi+0xA0], [rdi+0xB8], [rdi+0xC0]
	var gt []byte
	gt = append(gt, 0x48, 0x8B, 0x8F, 0x88, 0x00, 0x00, 0x00)       // mov rcx, [rdi+0x88]
	gt = append(gt, 0x4C, 0x8D, 0x87, 0xA0, 0x00, 0x00, 0x00)       // lea r8,  [rdi+0xA0]
	gt = append(gt, 0xF2, 0x0F, 0x10, 0xB7, 0xB8, 0x00, 0x00, 0x00) // movsd xmm6, [rdi+0xB8]
	gt = append(gt, 0x0F, 0x10, 0x87, 0xC0, 0x00, 0x00, 0x00)       // movups xmm0, [rdi+0xC0]
	gt = append(gt, 0xC3)
	cm.exports["CMTimebaseGetTime"] = cm.appendText(gt)

	// CMTimebaseGetTypeID: lock cmpxchg [rip+state], ecx; mov [rip+slot], rax; ret
	// slot RVA = synthDataVA + 0x40
	typeIDCode := make([]byte, 0, 32)
	typeIDCode = append(typeIDCode, 0xF0, 0x0F, 0xB1, 0x0D, 0, 0, 0, 0) // lock cmpxchg
	typeIDCode = append(typeIDCode, 0x48, 0x89, 0x05, 0, 0, 0, 0)       // mov [rip+disp32], rax
	typeIDCode = append(typeIDCode, 0xC3)
	tidRVA := cm.appendText(typeIDCode)
	baseOff := tidRVA - synthTextVA
	// 填 state (synthDataVA + 0x3C) 与 slot (synthDataVA + 0x40)
	binary.LittleEndian.PutUint32(cm.text[baseOff+4:], uint32(int32(synthDataVA+0x3C)-int32(tidRVA+8)))
	binary.LittleEndian.PutUint32(cm.text[baseOff+11:], uint32(int32(synthDataVA+0x40)-int32(tidRVA+15)))
	cm.exports["CMTimebaseGetTypeID"] = tidRVA
	cmPE = cm.build()

	// 3. CoreFoundation.dll: _CFRuntimeGetClassWithTypeID (E9 thunk -> lea rax, [rip+classTable]; mov rax,[rax+rcx*8]; ret)
	//    + CFGetTypeID (E9 thunk -> ... lea rcx, [rip+objcTable]; cmp rdx,[rcx+rax*8]; ret)
	cf := newSynthPE64()
	clsBody := make([]byte, 12)
	clsBody[0], clsBody[1], clsBody[2] = 0x48, 0x8D, 0x05 // lea rax, [rip+disp32]
	clsBody[7], clsBody[8], clsBody[9], clsBody[10], clsBody[11] = 0x48, 0x8B, 0x04, 0xC8, 0xC3
	clsBodyRVA := cf.appendText(clsBody)
	binary.LittleEndian.PutUint32(cf.text[clsBodyRVA-synthTextVA+3:], uint32(int32(synthDataVA+0x100)-int32(clsBodyRVA+7)))

	clsThunk := make([]byte, 5)
	clsThunk[0] = 0xE9
	clsThunkRVA := cf.appendText(clsThunk)
	binary.LittleEndian.PutUint32(cf.text[clsThunkRVA-synthTextVA+1:], uint32(int32(clsBodyRVA)-int32(clsThunkRVA+5)))
	cf.exports["_CFRuntimeGetClassWithTypeID"] = clsThunkRVA

	objcBody := make([]byte, 12)
	objcBody[0], objcBody[1], objcBody[2] = 0x48, 0x8D, 0x0D // lea rcx, [rip+disp32]
	objcBody[7], objcBody[8], objcBody[9], objcBody[10], objcBody[11] = 0x48, 0x3B, 0x14, 0xC1, 0xC3
	objcBodyRVA := cf.appendText(objcBody)
	binary.LittleEndian.PutUint32(cf.text[objcBodyRVA-synthTextVA+3:], uint32(int32(synthDataVA+0x200)-int32(objcBodyRVA+7)))
	cf.exports["CFGetTypeID"] = objcBodyRVA
	cfPE = cf.build()
	return
}

func TestResolveAgentSpecSynthetic(t *testing.T) {
	agPE, cmPE, cfPE := buildSynthAgentPEs()
	spec, err := ResolveAgentSpec("1.9999.0.0", agPE, cmPE, cfPE)
	if err != nil {
		t.Fatalf("ResolveAgentSpec 合成 PE 应成功，got err=%v", err)
	}
	if spec.TBOffMasterTB != 0x88 || spec.TBOffA0 != 0xA0 || spec.TBOffRate != 0xB8 || spec.TBOffC0 != 0xC0 ||
		spec.TBTypeIDSlotRVA != uintptr(synthDataVA+0x40) ||
		spec.CFClassTableRVA != uintptr(synthDataVA+0x100) ||
		spec.CFObjCClassTableRVA != uintptr(synthDataVA+0x200) ||
		spec.PlayerMgrVT == 0 || !spec.AEEnabled || spec.KnownVersion {
		t.Fatalf("ResolveAgentSpec 解析不符: %+v", spec)
	}

	// 反例：CoreMedia 缺 CMTimebaseGetTime 必报错
	emptyPE := newSynthPE64().build()
	if _, err := ResolveAgentSpec("1.9999.0.0", agPE, emptyPE, cfPE); err == nil {
		t.Fatal("缺少 CMTimebaseGetTime 应返回 error")
	}
	if _, err := ResolveAgentSpec("1.9999.0.0", agPE, cmPE, emptyPE); err == nil {
		t.Fatal("缺少 _CFRuntimeGetClassWithTypeID 应返回 error")
	}
	if _, err := ResolveAgentSpec("1.9999.0.0", emptyPE, cmPE, cfPE); err == nil {
		t.Fatal("缺少 PlayerManagerCMIT RTTI 应返回 error")
	}
}

func TestResolveAgentSpecBrokenCFThunkRejected(t *testing.T) {
	agPE, cmPE, _ := buildSynthAgentPEs()

	appendObjCBody := func(cf *synthPE64) {
		objcBody := make([]byte, 12)
		objcBody[0], objcBody[1], objcBody[2] = 0x48, 0x8D, 0x0D // lea rcx, [rip+disp32]
		objcBody[7], objcBody[8], objcBody[9], objcBody[10], objcBody[11] = 0x48, 0x3B, 0x14, 0xC1, 0xC3
		objcBodyRVA := cf.appendText(objcBody)
		binary.LittleEndian.PutUint32(cf.text[objcBodyRVA-synthTextVA+3:], uint32(int32(synthDataVA+0x200)-int32(objcBodyRVA+7)))
		cf.exports["CFGetTypeID"] = objcBodyRVA
	}

	// 1. _CFRuntimeGetClassWithTypeID 的 E9 jmp 目标越出 .text 节区（紧邻合法 CFGetTypeID，不得串读相邻函数）
	t.Run("JmpOutOfTextSection", func(t *testing.T) {
		cf := newSynthPE64()
		clsThunk := make([]byte, 5)
		clsThunk[0] = 0xE9
		clsThunkRVA := cf.appendText(clsThunk)
		// 故意跳转到 .data 节区（越出 .text）
		binary.LittleEndian.PutUint32(cf.text[clsThunkRVA-synthTextVA+1:], uint32(int32(synthDataVA+0x10)-int32(clsThunkRVA+5)))
		cf.exports["_CFRuntimeGetClassWithTypeID"] = clsThunkRVA
		appendObjCBody(cf)

		if _, err := ResolveAgentSpec("1.9999.0.0", agPE, cmPE, cf.build()); err == nil {
			t.Fatal("_CFRuntimeGetClassWithTypeID 的 E9 越出 .text 时 ResolveAgentSpec 必须返回 error")
		}
	})

	// 2. E9 跳转到 .text 内合法目标，但目标体内不含 lea reg, [rip+disp32] 表引用
	t.Run("ThunkTargetMissingLea", func(t *testing.T) {
		cf := newSynthPE64()
		noLeaBody := []byte{0x33, 0xC0, 0xC3} // xor eax, eax; ret
		bodyRVA := cf.appendText(noLeaBody)
		clsThunk := make([]byte, 5)
		clsThunk[0] = 0xE9
		clsThunkRVA := cf.appendText(clsThunk)
		binary.LittleEndian.PutUint32(cf.text[clsThunkRVA-synthTextVA+1:], uint32(int32(bodyRVA)-int32(clsThunkRVA+5)))
		cf.exports["_CFRuntimeGetClassWithTypeID"] = clsThunkRVA
		appendObjCBody(cf)

		if _, err := ResolveAgentSpec("1.9999.0.0", agPE, cmPE, cf.build()); err == nil {
			t.Fatal("跳转目标体不含 lea [rip+disp32] 时 ResolveAgentSpec 必须返回 error")
		}
	})

	// 3. 目标体不含 lea 且无 ret（仅 INT3 填充后紧邻 CFGetTypeID），不得跨 INT3 串读相邻函数
	t.Run("ThunkTargetMissingLeaWithoutRetBeforePadding", func(t *testing.T) {
		cf := newSynthPE64()
		noRetBody := []byte{0x48, 0x89, 0xC8, 0x0F, 0x0B} // mov rax, rcx; ud2
		bodyRVA := cf.appendText(noRetBody)
		// 紧随 bodyRVA 写入 CFGetTypeID（中间由 appendText 填充 11 字节 0xCC）
		appendObjCBody(cf)
		clsThunk := make([]byte, 5)
		clsThunk[0] = 0xE9
		clsThunkRVA := cf.appendText(clsThunk)
		binary.LittleEndian.PutUint32(cf.text[clsThunkRVA-synthTextVA+1:], uint32(int32(bodyRVA)-int32(clsThunkRVA+5)))
		cf.exports["_CFRuntimeGetClassWithTypeID"] = clsThunkRVA

		if _, err := ResolveAgentSpec("1.9999.0.0", agPE, cmPE, cf.build()); err == nil {
			t.Fatal("无 lea 目标体后紧跟 INT3 与相邻函数时 ResolveAgentSpec 必须返回 error")
		}
	})

	// 4. 目标体 lea [rip+disp32] 指向 .rdata 而非 .data 节区
	t.Run("ThunkTargetLeaOutsideDataSection", func(t *testing.T) {
		cf := newSynthPE64()
		badLea := make([]byte, 12)
		badLea[0], badLea[1], badLea[2] = 0x48, 0x8D, 0x05 // lea rax, [rip+disp32]
		badLea[7], badLea[8], badLea[9], badLea[10], badLea[11] = 0x48, 0x8B, 0x04, 0xC8, 0xC3
		bodyRVA := cf.appendText(badLea)
		binary.LittleEndian.PutUint32(cf.text[bodyRVA-synthTextVA+3:], uint32(int32(synthRdataVA+0x10)-int32(bodyRVA+7)))
		clsThunk := make([]byte, 5)
		clsThunk[0] = 0xE9
		clsThunkRVA := cf.appendText(clsThunk)
		binary.LittleEndian.PutUint32(cf.text[clsThunkRVA-synthTextVA+1:], uint32(int32(bodyRVA)-int32(clsThunkRVA+5)))
		cf.exports["_CFRuntimeGetClassWithTypeID"] = clsThunkRVA
		appendObjCBody(cf)

		if _, err := ResolveAgentSpec("1.9999.0.0", agPE, cmPE, cf.build()); err == nil {
			t.Fatal("lea 目标不在 .data 节区时 ResolveAgentSpec 必须返回 error")
		}
	})
}

func TestResolveSpecsOnInstalledAppleMusic(t *testing.T) {
	const knownPkg = `C:\Program Files\WindowsApps\AppleInc.AppleMusicWin_1.1792.39941.0_x64__nzyj5cx40ttqa`
	svcPath := filepath.Join(knownPkg, "AMP.Services.dll")
	if _, err := os.Stat(svcPath); err != nil {
		t.Skipf("本机未找到 1.1792.39941.0 安装目录，跳过静态二进制核验: %v", err)
	}

	svcPE, err := os.ReadFile(svcPath)
	if err != nil {
		t.Fatalf("读取 AMP.Services.dll 失败: %v", err)
	}
	winmd, err := os.ReadFile(filepath.Join(knownPkg, "AMP.Services.winmd"))
	if err != nil {
		t.Fatalf("读取 AMP.Services.winmd 失败: %v", err)
	}

	knownSpec, err := ResolveUISpec("1.1792.39941.0", svcPE, winmd)
	if err != nil {
		t.Fatalf("已知版本 ResolveUISpec 失败: %v", err)
	}
	// 强制走未知版本动态推导路径，必须 100% 匹配已知基准值！
	dynSpec, err := ResolveUISpec("0.0.0.0-force-dynamic", svcPE, winmd)
	if err != nil {
		t.Fatalf("动态路径 ResolveUISpec 失败: %v", err)
	}
	if dynSpec != knownSpec {
		t.Fatalf("动态推导 UISpec 与已知 1.1792.39941.0 基准不一致：\n  dyn  = %+v\n  known= %+v", dynSpec, knownSpec)
	}

	agPE, err := os.ReadFile(filepath.Join(knownPkg, "AMPLibraryAgent.exe"))
	if err != nil {
		t.Fatalf("读取 AMPLibraryAgent.exe 失败: %v", err)
	}
	cmPE, err := os.ReadFile(filepath.Join(knownPkg, "CoreMedia.dll"))
	if err != nil {
		t.Fatalf("读取 CoreMedia.dll 失败: %v", err)
	}
	cfPE, err := os.ReadFile(filepath.Join(knownPkg, "CoreFoundation.dll"))
	if err != nil {
		t.Fatalf("读取 CoreFoundation.dll 失败: %v", err)
	}

	agSpec, err := ResolveAgentSpec("1.1792.39941.0", agPE, cmPE, cfPE)
	if err != nil {
		t.Fatalf("ResolveAgentSpec 失败: %v", err)
	}
	if agSpec.TBOffMasterTB != 0x88 || agSpec.TBOffA0 != 0xA0 || agSpec.TBOffRate != 0xB8 || agSpec.TBOffC0 != 0xC0 ||
		agSpec.TBTypeIDSlotRVA != 0x1603D40 || agSpec.CFClassTableRVA != 0x205410 || agSpec.CFObjCClassTableRVA != 0x2074B0 ||
		agSpec.PlayerMgrVT != 0xE391B8 || !agSpec.AEEnabled || !agSpec.KnownVersion {
		t.Fatalf("真实二进制 ResolveAgentSpec 不符预期: %+v", agSpec)
	}

	agUnk, err := ResolveAgentSpec("0.0.0.0-force-unknown", agPE, cmPE, cfPE)
	if err != nil {
		t.Fatalf("未知版本 ResolveAgentSpec 失败: %v", err)
	}
	if agUnk.KnownVersion || agUnk.PlayerMgrVT != 0xE391B8 || agUnk.TBTypeIDSlotRVA != 0x1603D40 {
		t.Fatalf("未知版本 ResolveAgentSpec 不符预期: %+v", agUnk)
	}
}

func getterU32(off uint32) []byte {
	var b []byte
	b = append(b, 0x48, 0x83, 0xEC, 0x28) // sub rsp, 0x28
	if off < 0x80 {
		b = append(b, 0x48, 0x8D, 0x41, byte(off)) // lea rax, [rcx+disp8]
	} else {
		b = append(b, 0x48, 0x8D, 0x81)
		b = binary.LittleEndian.AppendUint32(b, off) // lea rax, [rcx+disp32]
	}
	b = append(b, 0x41, 0xB8)
	b = binary.LittleEndian.AppendUint32(b, off+0x10)
	b = append(b, 0x48, 0x85, 0xC9, 0x49, 0x0F, 0x44, 0xC0) // test rcx,rcx; cmove rax,r8
	b = append(b, 0x8B, 0x00, 0x89, 0x02)                   // mov eax,[rax]; mov [rdx],eax
	b = append(b, 0x33, 0xC0, 0x48, 0x83, 0xC4, 0x28, 0xC3) // xor eax,eax; add rsp,0x28; ret
	return b
}

// buildGetTTMLImpl 构造标准 LyricsInfo::GetTTML 实现体（对应 1.1792.39941.0 @ 0x484AAC）：
//
//	cmp dword ptr [rcx + stateDisp], cmpImm
//	jne falseBranch
//	mov rcx, [rcx + ttmlDisp]
//	call dupHStr
//	mov [rbx], rax
//	jmp join
//	falseBranch: mov qword ptr [rdx], 0
//	join: mov rax, rbx; add rsp, 0x30; pop rbx; ret
func buildGetTTMLImpl(p *synthPE64, stateDisp, ttmlDisp uint32, cmpImm byte, jneOp byte, extraBranch bool) uint32 {
	dupStub := p.appendText([]byte{0x48, 0x8B, 0xC1, 0xC3}) // mov rax, rcx; ret

	var body []byte
	body = append(body, 0x40, 0x53, 0x48, 0x83, 0xEC, 0x30) // push rbx; sub rsp, 0x30
	if stateDisp < 0x80 {
		body = append(body, 0x83, 0x79, byte(stateDisp), cmpImm) // cmp dword [rcx+disp8], imm8
	} else {
		body = append(body, 0x83, 0xB9)
		body = binary.LittleEndian.AppendUint32(body, stateDisp)
		body = append(body, cmpImm)
	}
	body = append(body, 0x48, 0x8B, 0xDA)             // mov rbx, rdx
	body = append(body, 0x48, 0x89, 0x54, 0x24, 0x28) // mov [rsp+0x28], rdx
	jneIdx := len(body)
	body = append(body, jneOp, 0x00) // jne/je rel8 (待回填)

	if extraBranch {
		// 注入未知额外条件分支，测试解码器拒收非标准分支结构
		body = append(body, 0x85, 0xC0, 0x74, 0x02, 0x90, 0x90)
	}
	if ttmlDisp < 0x80 {
		body = append(body, 0x48, 0x8B, 0x49, byte(ttmlDisp)) // mov rcx, [rcx+disp8]
	} else {
		body = append(body, 0x48, 0x8B, 0x89)
		body = binary.LittleEndian.AppendUint32(body, ttmlDisp) // mov rcx, [rcx+disp32]
	}
	callIdx := len(body)
	body = append(body, 0xE8, 0, 0, 0, 0) // call dupStub (待回填)
	body = append(body, 0x48, 0x89, 0x03) // mov [rbx], rax
	jmpIdx := len(body)
	body = append(body, 0xEB, 0x07) // jmp +7 (跳过 mov qword [rdx], 0)

	falseOff := len(body)
	body[jneIdx+1] = byte(falseOff - (jneIdx + 2))
	body = append(body, 0x48, 0xC7, 0x02, 0, 0, 0, 0) // mov qword [rdx], 0
	joinOff := len(body)
	body[jmpIdx+1] = byte(joinOff - (jmpIdx + 2))
	body = append(body, 0x48, 0x8B, 0xC3, 0x48, 0x83, 0xC4, 0x30, 0x5B, 0xC3) // mov rax,rbx; add rsp,0x30; pop rbx; ret

	implRVA := p.appendText(body)
	callPos := implRVA + uint32(callIdx)
	rel := int32(dupStub) - int32(callPos+5)
	binary.LittleEndian.PutUint32(p.text[callPos-synthTextVA+1:], uint32(rel))
	return implRVA
}

// buildGetTTMLWrapper 构造外层 produce::GetTTML ABI 包装或 adjustor thunk。
// style:
//   - "lea_rax_call": 匹配真实 AMP.Services.dll 0x2D522C（lea rax,[rcx-adj] + neg/sbb/and + call rel32）
//   - "sub_rcx_jmp":  sub rcx, adj; jmp rel32
//   - "lea_rcx_jmp":  lea rcx, [rcx-adj]; jmp rel32
func buildGetTTMLWrapper(p *synthPE64, style string, adj byte, implRVA uint32) uint32 {
	var wrap []byte
	var relIdx int
	switch style {
	case "lea_rax_call":
		wrap = append(wrap, 0x40, 0x53, 0x48, 0x83, 0xEC, 0x30)                   // push rbx; sub rsp, 0x30
		wrap = append(wrap, 0x48, 0x8B, 0xDA)                                     // mov rbx, rdx
		wrap = append(wrap, 0x48, 0xC7, 0x02, 0, 0, 0, 0)                         // mov qword [rdx], 0
		wrap = append(wrap, 0x48, 0x8D, 0x41, byte(-int8(adj)))                   // lea rax, [rcx - adj]
		wrap = append(wrap, 0x48, 0xF7, 0xD9, 0x48, 0x1B, 0xC9, 0x48, 0x23, 0xC8) // neg rcx; sbb rcx,rcx; and rcx,rax
		wrap = append(wrap, 0x48, 0x8D, 0x54, 0x24, 0x20)                         // lea rdx, [rsp+0x20]
		relIdx = len(wrap)
		wrap = append(wrap, 0xE8, 0, 0, 0, 0) // call implRVA
		wrap = append(wrap, 0x48, 0x8B, 0x08, 0x48, 0x89, 0x0B, 0x33, 0xC0, 0x48, 0x83, 0xC4, 0x30, 0x5B, 0xC3)
	case "sub_rcx_jmp":
		wrap = append(wrap, 0x48, 0x83, 0xE9, adj) // sub rcx, adj
		relIdx = len(wrap)
		wrap = append(wrap, 0xE9, 0, 0, 0, 0) // jmp implRVA
	case "lea_rcx_jmp":
		wrap = append(wrap, 0x48, 0x8D, 0x49, byte(-int8(adj))) // lea rcx, [rcx - adj]
		relIdx = len(wrap)
		wrap = append(wrap, 0xE9, 0, 0, 0, 0) // jmp implRVA
	default:
		panic("unknown wrapper style: " + style)
	}
	wrapRVA := p.appendText(wrap)
	relPos := wrapRVA + uint32(relIdx)
	rel := int32(implRVA) - int32(relPos+5)
	binary.LittleEndian.PutUint32(p.text[relPos-synthTextVA+1:], uint32(rel))
	return wrapRVA
}

func buildSynthUIWithDirectLyrics(t *testing.T, stateOff, srcOff, metricsOff uint32, buildTTML func(p *synthPE64) uint32) ([]byte, []byte) {
	t.Helper()
	p := newSynthPE64()
	stub := p.appendText([]byte{0x33, 0xC0, 0xC3})

	fnNPI := p.appendText(getterCOMPtr(0x28))
	fnPS := p.appendText(getterCOMPtr(0xF8))
	fnCanPlay := p.appendText(getterU8(0x28))
	fnCanPause := p.appendText(getterU8(0x29))
	fnCanStop := p.appendText(getterU8(0x2A))

	fnSub := p.appendText(getterHString(0xB0))
	fnArt := p.appendText(getterHString(0xB8))
	fnAlb := p.appendText(getterHString(0xC0))
	fnArtwork := p.appendText(getterCOMPtr(0xD0))
	fnName := p.appendText(getterHString(0x110))
	fnPh := p.appendText(getterU8(0x138))
	fnRad := p.appendText(getterU8(0x139))
	fnPos := p.appendText(getterU64(0x158))
	fnDur := p.appendText(getterU64(0x160))
	fnCanPos := p.appendText(getterU8(0x180))
	fnPQID := p.appendText(getterU64(0x98))
	fnLyr := p.appendText(getterCOMPtr(0x1E8))

	fnArtURI := p.appendText(getterCOMPtr(0x38))
	fnLyrState := p.appendText(getterU32(stateOff))
	fnLyrSrc := p.appendText(getterU32(srcOff))
	fnMetrics := p.appendText(getterHString(metricsOff))
	fnGetTTML := buildTTML(p)

	mkSlots := func(fns ...uint32) []uint32 {
		s := make([]uint32, 6, 6+len(fns))
		for i := 0; i < 6; i++ {
			s[i] = stub
		}
		return append(s, fns...)
	}

	p.addRTTIVtable(".?AU?$heap_implements@UPlayer@implementation@Services@AMP@winrt@@@impl@winrt@@", mkSlots(stub))
	p.addRTTIVtable(".?AU?$produce@UPlayer@implementation@Services@AMP@winrt@@UIPlayer@345@@impl@winrt@@", mkSlots(fnNPI, fnPS))
	p.addRTTIVtable(".?AU?$produce@UPlayerState@implementation@CommonModels@Services@AMP@winrt@@UIPlayerState@3456@@impl@winrt@@", mkSlots(fnCanPlay, fnCanPause, fnCanStop))
	p.addRTTIVtable(".?AU?$produce@UNowPlayingItem@implementation@CommonModels@Services@AMP@winrt@@UINowPlayingItem@3456@@impl@winrt@@",
		mkSlots(fnSub, fnArt, fnAlb, fnArtwork, fnName, fnPh, fnRad, fnPos, fnDur, fnCanPos, fnPQID, fnLyr))
	p.addRTTIVtable(".?AU?$produce@UArtwork@implementation@CommonModels@Services@AMP@winrt@@UIArtwork@3456@@impl@winrt@@", mkSlots(fnArtURI))
	// ILyricsInfo 槽位：6=get_LyricsState, 7=get_LyricsSource, 8..10=stub, 11=get_MetricsJSON, 12..13=stub, 14=GetTTML
	p.addRTTIVtable(".?AU?$produce@ULyricsInfo@implementation@CommonModels@Services@AMP@winrt@@UILyricsInfo@3456@@impl@winrt@@",
		mkSlots(fnLyrState, fnLyrSrc, stub, stub, stub, fnMetrics, stub, stub, fnGetTTML))

	types := []synthWinMDType{
		{"AMP.Services", "IPlayer", []string{"get_NowPlayingItem", "get_PlayerState"}},
		{"AMP.Services.CommonModels", "IPlayerState", []string{"get_CanPlay", "get_CanPause", "get_CanStop"}},
		{"AMP.Services.CommonModels", "INowPlayingItem", []string{
			"get_Subtitle", "get_Artist", "get_Album", "get_Artwork", "get_Name",
			"get_IsPlaceholder", "get_IsRadio", "get_CurrentPosition", "get_Duration",
			"get_CanBePositioned", "get_PlayQueueItemID", "get_LyricsInfo",
		}},
		{"AMP.Services.CommonModels", "IArtwork", []string{"get_Uri"}},
		{"AMP.Services.CommonModels", "ILyricsInfo", []string{
			"get_LyricsState", "get_LyricsSource", "m8", "m9", "m10",
			"get_MetricsJSON", "m12", "m13", "GetTTML",
		}},
	}
	return p.build(), buildSynthWinMD(types)
}

// 变异自证（已实测）：
//   - 去掉 decodeGetTTMLImpl 中的 stateDisp - adj == OffLyricsState 交叉核验：
//     子测试 StateDispMismatchFallsBack 误解出 OffLyricsTTML=0x38 且 HasDirectLyrics=true，本用例变红。
func TestResolveUISpecDirectLyricsAndFallback(t *testing.T) {
	// 1. 合成 PE/WinMD：标准 get_LyricsState(+0x30)、get_LyricsSource(+0x34) 与多种 GetTTML adjustor thunk
	for _, tc := range []struct {
		name     string
		style    string
		adj      byte
		stateOff uint32
		ttmlOff  uint32
	}{
		{"LeaRaxCall_Standard11792Layout", "lea_rax_call", 0x10, 0x30, 0x38},
		{"SubRcxJmp_AltOffsets", "sub_rcx_jmp", 0x18, 0x40, 0x58},
		{"LeaRcxJmp_Disp32Offsets", "lea_rcx_jmp", 0x10, 0x90, 0xB8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svcPE, winmd := buildSynthUIWithDirectLyrics(t, tc.stateOff, 0x34, 0x48, func(p *synthPE64) uint32 {
				impl := buildGetTTMLImpl(p, tc.stateOff+uint32(tc.adj), tc.ttmlOff+uint32(tc.adj), 3, 0x75, false)
				return buildGetTTMLWrapper(p, tc.style, tc.adj, impl)
			})
			spec, err := ResolveUISpec("1.9999.0.0", svcPE, winmd)
			if err != nil {
				t.Fatalf("ResolveUISpec 应成功，got err=%v", err)
			}
			if spec.OffLyricsState != uintptr(tc.stateOff) ||
				spec.OffLyricsSource != 0x34 ||
				spec.OffLyricsTTML != uintptr(tc.ttmlOff) ||
				spec.OffMetricsJSON != 0x48 ||
				!spec.HasDirectLyrics() {
				t.Fatalf("直读歌词偏移解算不符: got state=%#x src=%#x ttml=%#x metrics=%#x hasDirect=%v",
					spec.OffLyricsState, spec.OffLyricsSource, spec.OffLyricsTTML, spec.OffMetricsJSON, spec.HasDirectLyrics())
			}
		})
	}

	// 2. 本机存在 1.1792.39941.0 AMP.Services.dll 时，动态推导与 knownUISpec11792 的歌词字段完全一致
	t.Run("InstalledAMPServicesMatchesKnownSpec", func(t *testing.T) {
		const knownPkg = `C:\Program Files\WindowsApps\AppleInc.AppleMusicWin_1.1792.39941.0_x64__nzyj5cx40ttqa`
		svcPath := filepath.Join(knownPkg, "AMP.Services.dll")
		if _, err := os.Stat(svcPath); err != nil {
			t.Skipf("本机未找到 1.1792.39941.0 AMP.Services.dll，跳过真实二进制核验: %v", err)
		}
		svcPE, err := os.ReadFile(svcPath)
		if err != nil {
			t.Fatalf("读取 AMP.Services.dll 失败: %v", err)
		}
		winmd, err := os.ReadFile(filepath.Join(knownPkg, "AMP.Services.winmd"))
		if err != nil {
			t.Fatalf("读取 AMP.Services.winmd 失败: %v", err)
		}
		knownSpec, err := ResolveUISpec(knownVersion11792, svcPE, winmd)
		if err != nil {
			t.Fatalf("已知版本 ResolveUISpec 失败: %v", err)
		}
		dynSpec, err := ResolveUISpec("0.0.0.0-force-dynamic", svcPE, winmd)
		if err != nil {
			t.Fatalf("动态路径 ResolveUISpec 失败: %v", err)
		}
		if knownSpec.OffLyricsState != 0x30 || knownSpec.OffLyricsSource != 0x34 || knownSpec.OffLyricsTTML != 0x38 || !knownSpec.HasDirectLyrics() {
			t.Fatalf("knownUISpec11792 歌词偏移不符预期: %+v", knownSpec)
		}
		if dynSpec.OffLyricsState != knownSpec.OffLyricsState ||
			dynSpec.OffLyricsSource != knownSpec.OffLyricsSource ||
			dynSpec.OffLyricsTTML != knownSpec.OffLyricsTTML ||
			!dynSpec.HasDirectLyrics() {
			t.Fatalf("动态推导歌词偏移与 knownUISpec11792 不一致: dyn=(%#x,%#x,%#x) known=(%#x,%#x,%#x)",
				dynSpec.OffLyricsState, dynSpec.OffLyricsSource, dynSpec.OffLyricsTTML,
				knownSpec.OffLyricsState, knownSpec.OffLyricsSource, knownSpec.OffLyricsTTML)
		}
	})

	// 3a. 反例：GetTTML 内部 stateDisp - adj != OffLyricsState → 不阻断 ResolveUISpec，仅降级 OffLyricsTTML=0, HasDirectLyrics=false
	t.Run("StateDispMismatchFallsBack", func(t *testing.T) {
		svcPE, winmd := buildSynthUIWithDirectLyrics(t, 0x30, 0x34, 0x48, func(p *synthPE64) uint32 {
			// stateDisp=0x44, adj=0x10 => 0x44 - 0x10 = 0x34 != OffLyricsState(0x30)
			impl := buildGetTTMLImpl(p, 0x44, 0x48, 3, 0x75, false)
			return buildGetTTMLWrapper(p, "lea_rax_call", 0x10, impl)
		})
		spec, err := ResolveUISpec("1.9999.0.0", svcPE, winmd)
		if err != nil {
			t.Fatalf("GetTTML stateDisp 失配不应阻断 ResolveUISpec，got err=%v", err)
		}
		if spec.OffLyricsState != 0x30 || spec.OffLyricsSource != 0x34 || spec.OffMetricsJSON != 0x48 {
			t.Fatalf("其余 ILyricsInfo 字段应照常解出，got %+v", spec)
		}
		if spec.OffLyricsTTML != 0 || spec.HasDirectLyrics() {
			t.Fatalf("stateDisp - adj != OffLyricsState 时应降级 OffLyricsTTML=0 且 HasDirectLyrics=false，got ttml=%#x hasDirect=%v",
				spec.OffLyricsTTML, spec.HasDirectLyrics())
		}
	})

	// 3b. 反例：GetTTML 改写为未知分支结构（je 反转分支 / 额外条件跳转 / cmp 立即数 != 3）→ 仅降级不报错
	for _, tc := range []struct {
		name        string
		cmpImm      byte
		jneOp       byte
		extraBranch bool
	}{
		{"InvertedBranchJe", 3, 0x74, false},
		{"ExtraConditionalBranchInTruePath", 3, 0x75, true},
		{"WrongStateImmediate", 2, 0x75, false},
	} {
		t.Run("UnknownBranch_"+tc.name, func(t *testing.T) {
			svcPE, winmd := buildSynthUIWithDirectLyrics(t, 0x30, 0x34, 0x48, func(p *synthPE64) uint32 {
				impl := buildGetTTMLImpl(p, 0x40, 0x48, tc.cmpImm, tc.jneOp, tc.extraBranch)
				return buildGetTTMLWrapper(p, "lea_rax_call", 0x10, impl)
			})
			spec, err := ResolveUISpec("1.9999.0.0", svcPE, winmd)
			if err != nil {
				t.Fatalf("未知 GetTTML 分支结构不应阻断 ResolveUISpec，got err=%v", err)
			}
			if spec.OffLyricsTTML != 0 || spec.HasDirectLyrics() {
				t.Fatalf("未知 GetTTML 分支结构应降级 OffLyricsTTML=0 且 HasDirectLyrics=false，got ttml=%#x hasDirect=%v",
					spec.OffLyricsTTML, spec.HasDirectLyrics())
			}
		})
	}

	// 3c. 反例：ttmlDisp - adj 越界 (> 0x400) → 降级不报错
	t.Run("TTMLOffsetOutOfRangeFallsBack", func(t *testing.T) {
		svcPE, winmd := buildSynthUIWithDirectLyrics(t, 0x30, 0x34, 0x48, func(p *synthPE64) uint32 {
			impl := buildGetTTMLImpl(p, 0x40, 0x460, 3, 0x75, false) // 0x460 - 0x10 = 0x450 > 0x400
			return buildGetTTMLWrapper(p, "lea_rax_call", 0x10, impl)
		})
		spec, err := ResolveUISpec("1.9999.0.0", svcPE, winmd)
		if err != nil {
			t.Fatalf("越界 GetTTML 偏移不应阻断 ResolveUISpec，got err=%v", err)
		}
		if spec.OffLyricsTTML != 0 || spec.HasDirectLyrics() {
			t.Fatalf("越界 GetTTML 偏移应降级 OffLyricsTTML=0 且 HasDirectLyrics=false，got ttml=%#x hasDirect=%v",
				spec.OffLyricsTTML, spec.HasDirectLyrics())
		}
	})

	// 3d. 反例：真分支字段加载缺少 REX.W（40 8B 49 48 即 32 位 mov ecx, [rcx+0x48]）→ 降级不报错
	t.Run("TTML32BitLoadWithoutRexWFallsBack", func(t *testing.T) {
		svcPE, winmd := buildSynthUIWithDirectLyrics(t, 0x30, 0x34, 0x48, func(p *synthPE64) uint32 {
			impl := buildGetTTMLImpl(p, 0x40, 0x48, 3, 0x75, false)
			implSlice := p.text[impl-synthTextVA:]
			idx := bytes.Index(implSlice, []byte{0x48, 0x8B, 0x49, 0x48})
			if idx < 0 {
				t.Fatal("未找到合成实现体中的 48 8B 49 48 指令")
			}
			implSlice[idx] = 0x40 // 去掉 REX.W，变为 32 位 mov ecx, dword ptr [rcx+0x48]
			return buildGetTTMLWrapper(p, "lea_rax_call", 0x10, impl)
		})
		spec, err := ResolveUISpec("1.9999.0.0", svcPE, winmd)
		if err != nil {
			t.Fatalf("32 位字段加载不应阻断 ResolveUISpec，got err=%v", err)
		}
		if spec.OffLyricsTTML != 0 || spec.HasDirectLyrics() {
			t.Fatalf("缺少 REX.W 的 32 位字段加载应降级 OffLyricsTTML=0 且 HasDirectLyrics=false，got ttml=%#x hasDirect=%v",
				spec.OffLyricsTTML, spec.HasDirectLyrics())
		}
	})
}
