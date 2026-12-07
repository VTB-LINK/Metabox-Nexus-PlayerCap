package mem

// 本文件实现 Apple Music 本地原图封面缓存的 URI 安全解析与只读读取（设计 §6.2）：
//   - ParseArtworkURI：解析 amp-artwork-id://<db>.dbid/<UUID>_...，对 <UUID> 执行严格白名单
//     校验（仅允许 [0-9A-Fa-f-] 且长度 [8, 64]），彻底拦截路径穿越；
//   - ReadArtworkFromDirs：按 db 路由到 Store_1 / Radio_2 / Library（含同级 artwork_originals）
//     只读读取，严格限制 <= 5MB（io.LimitReader）并校验完整 JPEG/PNG 首尾标记，拒收半写截断文件。

import (
	"bytes"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math/bits"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const maxArtworkBytes = 5 << 20 // 5MB 读取硬上限

var pngIENDChunk = []byte{0x00, 0x00, 0x00, 0x00, 'I', 'E', 'N', 'D', 0xAE, 0x42, 0x60, 0x82}

// ParseArtworkURI 解析 amp-artwork-id://<db>.dbid/<UUID>[_<suffix>] 并严格校验 db 与 UUID。
func ParseArtworkURI(uri string) (db, uuid string, ok bool) {
	const prefix = "amp-artwork-id://"
	if !strings.HasPrefix(uri, prefix) {
		return "", "", false
	}
	rest := uri[len(prefix):]
	// 严格只允许两段：<db>.dbid 与 <filePart>，拦截任意嵌套斜杠、反斜杠或路径穿越
	if strings.Contains(rest, `\`) || strings.Contains(rest, "..") {
		return "", "", false
	}
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 || slash == len(rest)-1 || strings.IndexByte(rest[slash+1:], '/') >= 0 {
		return "", "", false
	}

	dbPart := rest[:slash]
	const dbSuffix = ".dbid"
	if !strings.HasSuffix(dbPart, dbSuffix) {
		return "", "", false
	}
	db = dbPart[:len(dbPart)-len(dbSuffix)]
	if len(db) == 0 || len(db) > 16 {
		return "", "", false
	}
	for i := 0; i < len(db); i++ {
		if db[i] < '0' || db[i] > '9' {
			return "", "", false
		}
	}

	filePart := rest[slash+1:]
	uuid = filePart
	if under := strings.IndexByte(filePart, '_'); under >= 0 {
		uuid = filePart[:under]
	}
	if !isValidArtworkUUID(uuid) {
		return "", "", false
	}
	return db, uuid, true
}

func isValidArtworkUUID(uuid string) bool {
	if len(uuid) < 8 || len(uuid) > 64 {
		return false
	}
	hasHex := false
	for i := 0; i < len(uuid); i++ {
		c := uuid[i]
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
			hasHex = true
		case c == '-':
		default:
			return false
		}
	}
	return hasHex
}

// ReadArtworkFromDirs 根据 URI 的 db 路由到本地缓存目录只读查找完整原图文件。
func ReadArtworkFromDirs(uri string, store1Dir, radio2Dir, libDir string) ([]byte, string, bool) {
	db, uuid, ok := ParseArtworkURI(uri)
	if !ok {
		return nil, "", false
	}

	var libOrigDir string
	if libDir != "" {
		libOrigDir = filepath.Join(filepath.Dir(filepath.Clean(libDir)), "artwork_originals")
	}

	var dirs []string
	switch db {
	case "1":
		dirs = []string{store1Dir, libDir, libOrigDir}
	case "2":
		dirs = []string{radio2Dir, libDir, libOrigDir}
	default:
		dirs = []string{libDir, libOrigDir}
	}

	lowerUUID := strings.ToLower(uuid)
	skPrefix := lowerUUID + "_sk"
	underPrefix := lowerUUID + "_"
	dotPrefix := lowerUUID + "."

	seenDir := map[string]bool{}
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		cleanDir := filepath.Clean(dir)
		if seenDir[cleanDir] {
			continue
		}
		seenDir[cleanDir] = true

		entries, err := os.ReadDir(cleanDir)
		if err != nil {
			continue
		}
		var skHits, otherHits []string
		for _, e := range entries {
			if e.IsDir() || !e.Type().IsRegular() {
				continue
			}
			name := e.Name()
			if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
				continue
			}
			ln := strings.ToLower(name)
			switch {
			case strings.HasPrefix(ln, skPrefix):
				skHits = append(skHits, name)
			case strings.HasPrefix(ln, underPrefix) || strings.HasPrefix(ln, dotPrefix):
				otherHits = append(otherHits, name)
			}
		}
		sort.Strings(skHits)
		sort.Strings(otherHits)
		candidates := append(skHits, otherHits...)
		for _, name := range candidates {
			if data, mime, ok := readValidatedArtworkFile(filepath.Join(cleanDir, name)); ok {
				return data, mime, true
			}
		}
	}
	return nil, "", false
}

func readValidatedArtworkFile(path string) ([]byte, string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, "", false
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, "", false
	}

	data, err := io.ReadAll(io.LimitReader(f, maxArtworkBytes+1))
	if err != nil || len(data) == 0 || len(data) > maxArtworkBytes {
		return nil, "", false
	}
	mime := artworkImageMIME(data)
	if mime == "" {
		return nil, "", false
	}
	return data, mime, true
}

// artworkImageMIME 严格校验完整 JPEG（首 FF D8 FF、尾 FF D9）或完整 PNG（签名 + 12 字节 IEND 尾块）。
func artworkImageMIME(b []byte) string {
	switch {
	case len(b) > len(jpegSOI)+len(jpegEOI) && bytes.HasPrefix(b, jpegSOI) && bytes.HasSuffix(b, jpegEOI):
		return "image/jpeg"
	case len(b) >= len(pngSig)+len(pngIENDChunk) && bytes.HasPrefix(b, pngSig) && bytes.HasSuffix(b, pngIENDChunk):
		return "image/png"
	default:
		return ""
	}
}

// defaultArtworkDirs 按设计 §6.2 解析本机 Store_1 / Radio_2 / Library 封面目录。
func defaultArtworkDirs() (store1Dir, radio2Dir, libDir string) {
	if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
		pattern := filepath.Join(localAppData, "Packages", "AppleInc.AppleMusicWin_*", "LocalCache", "Local", "Apple", "AMPLibraryAgent")
		if matches, err := filepath.Glob(pattern); err == nil && len(matches) > 0 {
			sort.Strings(matches)
			base := matches[0]
			store1Dir = filepath.Join(base, "Store_1", "artwork")
			radio2Dir = filepath.Join(base, "Radio_2", "artwork")
		}
	}
	if userProfile := os.Getenv("USERPROFILE"); userProfile != "" {
		libDir = filepath.Join(userProfile, "Music", "Apple Music", "Apple Music Library.musiclibrary", "artwork")
	}
	return store1Dir, radio2Dir, libDir
}

// appleMusicNoteTemplate 是 Apple Music Windows 占位图中央双八分音符（♫）图标的 32×32 紧包围盒
// 二值轮廓模板（bit 31 为最左列，bit 0 为最右列，提取自真机录音样本）。
var appleMusicNoteTemplate = [32]uint32{
	0x0000003f, 0x00000fff, 0x0003ffff, 0x003fffff,
	0x007fffff, 0x007fffff, 0x007fffff, 0x007fffff,
	0x007fff03, 0x007fc003, 0x00700003, 0x00700003,
	0x00700003, 0x00700003, 0x00700003, 0x00700003,
	0x00700003, 0x00700003, 0x00700003, 0x00700003,
	0x0070000f, 0x007000ff, 0x007003ff, 0x007007ff,
	0x0ff00fff, 0x3ff00fff, 0xfff007fe, 0xfff003fc,
	0xffe000e0, 0xffe00000, 0x7fc00000, 0x3f000000,
}

// IsPlaceholderCover 检测图片字节是否为 Apple Music 未加载出真封面时填充的纯色底音符占位图
// （深黑底/亮白底单色平背景 + 中央低反差双八分音符轮廓模板匹配）。须在独立后台封面 goroutine 中调用。
func IsPlaceholderCover(b []byte) bool {
	if len(b) == 0 || len(b) > maxArtworkBytes {
		return false
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil || cfg.Width < 32 || cfg.Height < 32 || cfg.Width > 4096 || cfg.Height > 4096 {
		return false
	}
	img, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		return false
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w < 32 || h < 32 || w > 4096 || h > 4096 {
		return false
	}

	const gridN = 64
	minX, minY := bounds.Min.X, bounds.Min.Y
	minLuma := 255
	maxLuma := 0
	ringLumas := make([]int, 0, gridN*gridN/2)
	centerLumas := make([]int, 0, gridN*gridN/3)

	for gy := 0; gy < gridN; gy++ {
		y := minY + (2*gy+1)*h/(2*gridN)
		if y >= bounds.Max.Y {
			y = bounds.Max.Y - 1
		}
		ny := float64(y-minY) / float64(h)
		inCenterY := ny >= 0.22 && ny <= 0.78
		inRingY := ny >= 0.06 && ny <= 0.94
		for gx := 0; gx < gridN; gx++ {
			x := minX + (2*gx+1)*w/(2*gridN)
			if x >= bounds.Max.X {
				x = bounds.Max.X - 1
			}
			r16, g16, b16, _ := img.At(x, y).RGBA()
			r, g, bv := int(r16>>8), int(g16>>8), int(b16>>8)
			if absInt(r-g) > 8 || absInt(g-bv) > 8 || absInt(r-bv) > 8 {
				return false
			}
			luma := (299*r + 587*g + 114*bv + 500) / 1000
			if luma < minLuma {
				minLuma = luma
			}
			if luma > maxLuma {
				maxLuma = luma
			}
			nx := float64(x-minX) / float64(w)
			if inCenterY && nx >= 0.22 && nx <= 0.78 {
				centerLumas = append(centerLumas, luma)
			} else if inRingY && nx >= 0.06 && nx <= 0.94 {
				ringLumas = append(ringLumas, luma)
			}
		}
	}
	if len(ringLumas) == 0 || len(centerLumas) == 0 {
		return false
	}

	sort.Ints(ringLumas)
	bg := ringLumas[len(ringLumas)/2]
	flatCount := 0
	for _, l := range ringLumas {
		if absInt(l-bg) <= 6 {
			flatCount++
		}
	}
	if flatCount*100 < len(ringLumas)*98 {
		return false
	}

	var darkMode bool
	var strokeCount int
	switch {
	case bg <= 20 && maxLuma <= 96:
		darkMode = true
		for _, l := range centerLumas {
			if d := l - bg; d >= 20 && d <= 80 {
				strokeCount++
			}
		}
	case bg >= 215 && minLuma >= 140:
		darkMode = false
		for _, l := range centerLumas {
			if d := bg - l; d >= 20 && d <= 90 {
				strokeCount++
			}
		}
	default:
		return false
	}
	ratio := float64(strokeCount) / float64(len(centerLumas))
	if ratio < 0.01 || ratio > 0.30 {
		return false
	}

	isStroke := func(luma int) bool {
		if darkMode {
			d := luma - bg
			return d >= 20 && d <= 80
		}
		d := bg - luma
		return d >= 20 && d <= 90
	}

	// 精扫中央区域求紧包围盒，同时拦截细条彩色或高反差文字
	cMinX := minX + int(float64(w)*0.22)
	cMaxX := minX + int(float64(w)*0.78)
	if cMaxX >= bounds.Max.X {
		cMaxX = bounds.Max.X - 1
	}
	cMinY := minY + int(float64(h)*0.22)
	cMaxY := minY + int(float64(h)*0.78)
	if cMaxY >= bounds.Max.Y {
		cMaxY = bounds.Max.Y - 1
	}
	step := max(1, min(w, h)/256)
	fgMinX, fgMaxX := bounds.Max.X, bounds.Min.X-1
	fgMinY, fgMaxY := bounds.Max.Y, bounds.Min.Y-1
	for y := cMinY; y <= cMaxY; y += step {
		for x := cMinX; x <= cMaxX; x += step {
			r16, g16, b16, _ := img.At(x, y).RGBA()
			r, g, bv := int(r16>>8), int(g16>>8), int(b16>>8)
			if absInt(r-g) > 8 || absInt(g-bv) > 8 || absInt(r-bv) > 8 {
				return false
			}
			luma := (299*r + 587*g + 114*bv + 500) / 1000
			if (darkMode && luma > 96) || (!darkMode && luma < 140) {
				return false
			}
			if isStroke(luma) {
				if x < fgMinX {
					fgMinX = x
				}
				if x > fgMaxX {
					fgMaxX = x
				}
				if y < fgMinY {
					fgMinY = y
				}
				if y > fgMaxY {
					fgMaxY = y
				}
			}
		}
	}
	if fgMaxX < fgMinX || fgMaxY < fgMinY {
		return false
	}

	bw := fgMaxX - fgMinX + 1
	bh := fgMaxY - fgMinY + 1
	if bw < 8 || bh < 8 {
		return false
	}
	rw := float64(bw) / float64(w)
	rh := float64(bh) / float64(h)
	if rw < 0.15 || rw > 0.50 || rh < 0.18 || rh > 0.56 {
		return false
	}
	asp := float64(bw) / float64(bh)
	if asp < 0.60 || asp > 0.98 {
		return false
	}
	cx := float64(fgMinX+fgMaxX-2*minX) / (2 * float64(w))
	cy := float64(fgMinY+fgMaxY-2*minY) / (2 * float64(h))
	if cx < 0.38 || cx > 0.62 || cy < 0.38 || cy > 0.62 {
		return false
	}

	var inter, union int
	for ty := 0; ty < 32; ty++ {
		y := fgMinY + (2*ty+1)*bh/64
		if y > fgMaxY {
			y = fgMaxY
		}
		var rowMask uint32
		for tx := 0; tx < 32; tx++ {
			x := fgMinX + (2*tx+1)*bw/64
			if x > fgMaxX {
				x = fgMaxX
			}
			r16, g16, b16, _ := img.At(x, y).RGBA()
			r, g, bv := int(r16>>8), int(g16>>8), int(b16>>8)
			luma := (299*r + 587*g + 114*bv + 500) / 1000
			if isStroke(luma) {
				rowMask |= uint32(1) << (31 - tx)
			}
		}
		tmpl := appleMusicNoteTemplate[ty]
		inter += bits.OnesCount32(rowMask & tmpl)
		union += bits.OnesCount32(rowMask | tmpl)
	}
	if union == 0 {
		return false
	}
	return float64(inter)/float64(union) >= 0.72
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
