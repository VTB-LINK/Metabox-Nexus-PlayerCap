package mem

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeValidJPEG(payloadLen int) []byte {
	b := append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, bytes.Repeat([]byte{0x42}, payloadLen)...)
	return append(b, 0xFF, 0xD9)
}

func makeValidPNG(payloadLen int) []byte {
	b := append([]byte{}, pngSig...)
	b = append(b, bytes.Repeat([]byte{0x24}, payloadLen)...)
	return append(b, 0x00, 0x00, 0x00, 0x00, 'I', 'E', 'N', 'D', 0xAE, 0x42, 0x60, 0x82)
}

func TestParseArtworkURIRoutingAndValid(t *testing.T) {
	cases := []struct {
		uri      string
		wantDB   string
		wantUUID string
	}{
		{"amp-artwork-id://1.dbid/0EFF839F-C5DD-4299-BDE1-8C2980BDA4B0_1.1", "1", "0EFF839F-C5DD-4299-BDE1-8C2980BDA4B0"},
		{"amp-artwork-id://2.dbid/abcdef01-2345-6789-abcd-ef0123456789_2.0", "2", "abcdef01-2345-6789-abcd-ef0123456789"},
		{"amp-artwork-id://0.dbid/12345678", "0", "12345678"},
		{"amp-artwork-id://12.dbid/AABBCCDD-1122-3344-5566-77889900AABB", "12", "AABBCCDD-1122-3344-5566-77889900AABB"},
	}
	for _, c := range cases {
		db, uuid, ok := ParseArtworkURI(c.uri)
		if !ok || db != c.wantDB || uuid != c.wantUUID {
			t.Errorf("ParseArtworkURI(%q) = (%q, %q, %v), want (%q, %q, true)", c.uri, db, uuid, ok, c.wantDB, c.wantUUID)
		}
	}
}

// 变异自证（实测）：去掉 ParseArtworkURI 对 UUID 字符白名单 `[0-9A-Fa-f-]` 的校验后，
// 含 `..` / 非十六进制字符的输入被放行，本用例变红。
func TestParseArtworkURIPathTraversalRejected(t *testing.T) {
	bad := []string{
		"",
		"http://1.dbid/0EFF839F-C5DD-4299-BDE1-8C2980BDA4B0_1.1",
		"amp-artwork-id://1.dbid/../../Windows/System32/cmd.exe",
		"amp-artwork-id://1.dbid/..%2f..%2fsecret",
		"amp-artwork-id://1.dbid/0EFF839F-C5DD/../../evil_1.1",
		"amp-artwork-id://1.dbid/0EFF839F\\..\\evil_1.1",
		"amp-artwork-id://1.dbid/0EFF839F..C5DD_1.1",
		"amp-artwork-id://1.dbid/0EFF839F-C5DD-4299-BDE1-8C2980BDA4B0_../../evil",
		"amp-artwork-id://1.dbid/0EFF839F-C5DD-4299-BDE1-8C2980BDA4B0_..\\evil",
		"amp-artwork-id://1.dbid/GHIJKLMN-1234-5678-90AB-CDEF12345678_1.1",
		"amp-artwork-id://1.dbid/1234567",                                                           // 长度 7 < 8
		"amp-artwork-id://1.dbid/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0", // 长度 65 > 64
		"amp-artwork-id://1.dbid/--------",                                                          // 全连字符无十六进制位
		"amp-artwork-id://abc.dbid/0EFF839F-C5DD-4299-BDE1-8C2980BDA4B0_1.1",                        // db 非数字
		"amp-artwork-id://.dbid/0EFF839F-C5DD-4299-BDE1-8C2980BDA4B0_1.1",                           // db 为空
		"amp-artwork-id://1/0EFF839F-C5DD-4299-BDE1-8C2980BDA4B0_1.1",                               // 缺少 .dbid
	}
	for _, uri := range bad {
		if db, uuid, ok := ParseArtworkURI(uri); ok {
			t.Errorf("ParseArtworkURI(%q) 应拒收，却返回 (%q, %q, true)", uri, db, uuid)
		}
	}
}

func TestReadArtworkFromDirsRoutingAndValid(t *testing.T) {
	root := t.TempDir()
	store1Dir := filepath.Join(root, "Store_1", "artwork")
	radio2Dir := filepath.Join(root, "Radio_2", "artwork")
	libParent := filepath.Join(root, "Library.musiclibrary")
	libDir := filepath.Join(libParent, "artwork")
	libOrigDir := filepath.Join(libParent, "artwork_originals")
	for _, d := range []string{store1Dir, radio2Dir, libDir, libOrigDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	jpg := makeValidJPEG(256)
	png := makeValidPNG(256)
	origJpg := makeValidJPEG(512)

	u1 := "0EFF839F-C5DD-4299-BDE1-8C2980BDA4B0"
	u2 := "11223344-5566-7788-99AA-BBCCDDEEFF00"
	u0 := "AABBCCDD-EEFF-0011-2233-445566778899"
	uOrig := "DEADBEEF-CAFE-BABE-1234-567890ABCDEF"

	if err := os.WriteFile(filepath.Join(store1Dir, u1+"_sk600.jpg"), jpg, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(radio2Dir, u2+"_sk.png"), png, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(libDir, u0+".jpg"), jpg, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(libOrigDir, uOrig+"_sk1200.jpg"), origJpg, 0o644); err != nil {
		t.Fatal(err)
	}
	// 无分隔符的相似前缀文件不得被误匹配
	if err := os.WriteFile(filepath.Join(store1Dir, "12345678extra.jpg"), jpg, 0o644); err != nil {
		t.Fatal(err)
	}

	got, mime, ok := ReadArtworkFromDirs("amp-artwork-id://1.dbid/"+u1+"_1.1", store1Dir, radio2Dir, libDir)
	if !ok || mime != "image/jpeg" || !bytes.Equal(got, jpg) {
		t.Fatalf("db=1 应从 store1Dir 读出 JPEG，got ok=%v mime=%q len=%d", ok, mime, len(got))
	}

	got, mime, ok = ReadArtworkFromDirs("amp-artwork-id://2.dbid/"+u2+"_1.1", store1Dir, radio2Dir, libDir)
	if !ok || mime != "image/png" || !bytes.Equal(got, png) {
		t.Fatalf("db=2 应从 radio2Dir 读出 PNG，got ok=%v mime=%q len=%d", ok, mime, len(got))
	}

	got, mime, ok = ReadArtworkFromDirs("amp-artwork-id://0.dbid/"+u0+"_1.1", store1Dir, radio2Dir, libDir)
	if !ok || mime != "image/jpeg" || !bytes.Equal(got, jpg) {
		t.Fatalf("db=0 应从 libDir 读出 JPEG，got ok=%v mime=%q len=%d", ok, mime, len(got))
	}

	// db=1 缺失于 store1Dir 时应兜底到 libDir 同级 artwork_originals
	got, mime, ok = ReadArtworkFromDirs("amp-artwork-id://1.dbid/"+uOrig+"_1.1", store1Dir, radio2Dir, libDir)
	if !ok || mime != "image/jpeg" || !bytes.Equal(got, origJpg) {
		t.Fatalf("db=1 兜底 artwork_originals 失败，got ok=%v mime=%q len=%d", ok, mime, len(got))
	}

	// 严格前缀边界：<UUID>extra.jpg 不得匹配 <UUID>
	if _, _, ok := ReadArtworkFromDirs("amp-artwork-id://1.dbid/12345678_1.1", store1Dir, radio2Dir, libDir); ok {
		t.Fatal("缺少 _ 或 . 分隔的相似前缀文件不应被误匹配")
	}
}

func TestReadArtworkRejectsTruncatedImage(t *testing.T) {
	dir := t.TempDir()

	// 1. 截断 JPEG（缺 FF D9）
	uHalfJPG := "11111111-2222-3333-4444-555555555555"
	halfJPGPath := filepath.Join(dir, uHalfJPG+"_sk.jpg")
	halfJPG := makeValidJPEG(200)
	halfJPG = halfJPG[:len(halfJPG)-2]
	if err := os.WriteFile(halfJPGPath, halfJPG, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := ReadArtworkFromDirs("amp-artwork-id://1.dbid/"+uHalfJPG+"_1.1", dir, "", ""); ok {
		t.Fatal("截断 JPEG（缺 FFD9）应拒收")
	}

	// 落盘补齐后重试成功
	fullJPG := makeValidJPEG(200)
	if err := os.WriteFile(halfJPGPath, fullJPG, 0o644); err != nil {
		t.Fatal(err)
	}
	got, mime, ok := ReadArtworkFromDirs("amp-artwork-id://1.dbid/"+uHalfJPG+"_1.1", dir, "", "")
	if !ok || mime != "image/jpeg" || !bytes.Equal(got, fullJPG) {
		t.Fatalf("落盘补齐后应读取成功，got ok=%v mime=%q len=%d", ok, mime, len(got))
	}

	// 2. 截断 PNG（缺完整 IEND 块）
	uHalfPNG := "22222222-3333-4444-5555-666666666666"
	halfPNG := makeValidPNG(200)
	halfPNG = halfPNG[:len(halfPNG)-4]
	if err := os.WriteFile(filepath.Join(dir, uHalfPNG+"_sk.png"), halfPNG, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := ReadArtworkFromDirs("amp-artwork-id://1.dbid/"+uHalfPNG+"_1.1", dir, "", ""); ok {
		t.Fatal("截断 PNG（缺完整 IEND 块）应拒收")
	}

	// 3. 非图片内容
	uGarbage := "33333333-4444-5555-6666-777777777777"
	if err := os.WriteFile(filepath.Join(dir, uGarbage+"_sk.bin"), bytes.Repeat([]byte{0x77}, 128), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := ReadArtworkFromDirs("amp-artwork-id://1.dbid/"+uGarbage+"_1.1", dir, "", ""); ok {
		t.Fatal("非 JPEG/PNG 内容应拒收")
	}

	// 4. 超出 5MB 上限的完整 JPEG
	uOversize := "44444444-5555-6666-7777-888888888888"
	hugeJPG := makeValidJPEG(maxArtworkBytes)
	if err := os.WriteFile(filepath.Join(dir, uOversize+"_sk.jpg"), hugeJPG, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := ReadArtworkFromDirs("amp-artwork-id://1.dbid/"+uOversize+"_1.1", dir, "", ""); ok {
		t.Fatal("超过 5MB 上限的封面文件应拒收")
	}
}

func encodeTestPNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func encodeTestJPEG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

// testNoteTemplate 是 Apple Music 双八分音符图标的标准 32x32 紧包围盒轮廓，供离线合成占位图夹具使用。
var testNoteTemplate = [32]uint32{
	0x0000003f, 0x00000fff, 0x0003ffff, 0x003fffff,
	0x007fffff, 0x007fffff, 0x007fffff, 0x007fffff,
	0x007fff03, 0x007fc003, 0x00700003, 0x00700003,
	0x00700003, 0x00700003, 0x00700003, 0x00700003,
	0x00700003, 0x00700003, 0x00700003, 0x00700003,
	0x0070000f, 0x007000ff, 0x007003ff, 0x007007ff,
	0x0ff00fff, 0x3ff00fff, 0xfff007fe, 0xfff003fc,
	0xffe000e0, 0xffe00000, 0x7fc00000, 0x3f000000,
}

func fillSolidImg(size int, v uint8) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	c := color.NRGBA{R: v, G: v, B: v, A: 255}
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			img.SetNRGBA(x, y, c)
		}
	}
	return img
}

// makeNotePlaceholderImg 构造带中央标准双八分音符轮廓的单色占位图，供 IsPlaceholderCover 离线测试使用。
func makeNotePlaceholderImg(size int, bgVal, noteVal uint8, withBorder, mirrored bool) *image.NRGBA {
	img := fillSolidImg(size, bgVal)
	note := color.NRGBA{R: noteVal, G: noteVal, B: noteVal, A: 255}
	if withBorder {
		var bv uint8
		if bgVal <= 128 {
			bv = bgVal + 18
		} else {
			bv = bgVal - 18
		}
		border := color.NRGBA{R: bv, G: bv, B: bv, A: 255}
		bw := max(1, size/40) // 约 2.5%，落在 6% 内环外侧
		for y := 0; y < size; y++ {
			for x := 0; x < size; x++ {
				if x < bw || x >= size-bw || y < bw || y >= size-bw {
					img.SetNRGBA(x, y, border)
				}
			}
		}
	}
	// 按真机比例（rw≈0.26, rh≈0.33, asp≈0.79）居中绘制双八分音符轮廓
	bw := max(1, int(float64(size)*0.26))
	bh := max(1, int(float64(size)*0.33))
	x0 := (size - bw) / 2
	y0 := (size - bh) / 2
	for y := y0; y < y0+bh; y++ {
		ty := (y - y0) * 32 / bh
		if ty >= 32 {
			ty = 31
		}
		row := testNoteTemplate[ty]
		for x := x0; x < x0+bw; x++ {
			tx := (x - x0) * 32 / bw
			if tx >= 32 {
				tx = 31
			}
			if mirrored {
				tx = 31 - tx
			}
			if row&(uint32(1)<<(31-tx)) != 0 {
				img.SetNRGBA(x, y, note)
			}
		}
	}
	return img
}

// 变异自证（实测）：
//   - 将 IsPlaceholderCover 恒返回 false → 黑底/亮色底音符占位图及真机录音第 8/19 行用例变红；
//   - 去掉深色底笔画占比下限 0.01 → 纯黑全平封面误判为占位图变红；
//   - 去掉全图零色相校验 → 彩色音符封面误判为占位图变红；
//   - 去掉 maxLuma <= 96 上限 → 深黑底高反差白字黑白封面误判为占位图变红；
//   - 将 32x32 音符模板 IoU 阈值下调到 0.30 → 同包围盒实心矩形误判为占位图变红；去掉包围盒与模板轮廓校验 → 全部 6 类非音符极简封面反例变红。
func TestIsPlaceholderCover(t *testing.T) {
	// 1. 黑底灰音符占位图（无边框、带细灰边、64x64 缩略图与 256x256，PNG 与 JPEG）→ true
	darkNoBorder := encodeTestPNG(t, makeNotePlaceholderImg(256, 12, 58, false, false))
	if !IsPlaceholderCover(darkNoBorder) {
		t.Errorf("黑底无边灰音符占位图(PNG 256x256) 应判定为占位图")
	}
	darkWithBorderJPG := encodeTestJPEG(t, makeNotePlaceholderImg(256, 10, 56, true, false))
	if !IsPlaceholderCover(darkWithBorderJPG) {
		t.Errorf("黑底带细灰边音符占位图(JPEG 256x256) 应判定为占位图")
	}
	darkThumb64 := encodeTestJPEG(t, makeNotePlaceholderImg(64, 12, 58, true, false))
	if !IsPlaceholderCover(darkThumb64) {
		t.Errorf("黑底灰音符占位图(JPEG 64x64) 应判定为占位图")
	}

	// 2. 亮色底灰音符占位图（256x256 与 64x64）→ true
	lightPlaceholder := encodeTestPNG(t, makeNotePlaceholderImg(256, 240, 190, true, false))
	if !IsPlaceholderCover(lightPlaceholder) {
		t.Errorf("亮色底灰音符占位图(256x256)应判定为占位图")
	}
	lightThumb64 := encodeTestPNG(t, makeNotePlaceholderImg(64, 240, 190, false, false))
	if !IsPlaceholderCover(lightThumb64) {
		t.Errorf("亮色底灰音符占位图(64x64)应判定为占位图")
	}

	// 3. 纯黑全平封面（笔画 0%）→ false
	if IsPlaceholderCover(encodeTestPNG(t, fillSolidImg(256, 5))) {
		t.Errorf("纯黑全平封面不应误判为占位图")
	}

	// 4. 纯白全平封面（笔画 0%）→ false
	if IsPlaceholderCover(encodeTestPNG(t, fillSolidImg(256, 250))) {
		t.Errorf("纯白全平封面不应误判为占位图")
	}

	// 5. 黑白高反差文字封面（深黑底含中灰音符并叠加亮白文字，maxLuma > 96）→ false
	bwHighContrast := makeNotePlaceholderImg(256, 10, 56, false, false)
	for y := 180; y < 194; y++ {
		for x := 76; x < 180; x++ {
			bwHighContrast.SetNRGBA(x, y, color.NRGBA{R: 245, G: 245, B: 245, A: 255})
		}
	}
	if IsPlaceholderCover(encodeTestPNG(t, bwHighContrast)) {
		t.Errorf("黑白高反差文字封面(maxLuma>96)不应误判为占位图")
	}

	// 6. 黑白摄影层次封面（内环背景带存在明显灰度梯度，不平坦）→ false
	bwGradient := makeNotePlaceholderImg(256, 10, 56, false, false)
	for y := 0; y < 256; y++ {
		for x := 0; x < 256; x++ {
			v := uint8((x * 80) / 256)
			bwGradient.SetNRGBA(x, y, color.NRGBA{R: v, G: v, B: v, A: 255})
		}
	}
	if IsPlaceholderCover(encodeTestPNG(t, bwGradient)) {
		t.Errorf("带渐变层次的黑白封面不应误判为占位图")
	}

	// 7. 彩色封面（同亮度低反差暗红音符，仅含显著色相）→ false
	colorful := makeNotePlaceholderImg(256, 12, 58, false, false)
	for y := 0; y < 256; y++ {
		for x := 0; x < 256; x++ {
			if colorful.NRGBAAt(x, y).R == 58 {
				// 亮度 (299*150 + 587*15 + 114*25 + 500)/1000 = 57，与灰音符同亮度但显著偏红
				colorful.SetNRGBA(x, y, color.NRGBA{R: 150, G: 15, B: 25, A: 255})
			}
		}
	}
	if IsPlaceholderCover(encodeTestPNG(t, colorful)) {
		t.Errorf("彩色封面不应误判为占位图")
	}

	// 8. 过小尺寸（16×16）→ false
	tiny := encodeTestPNG(t, makeNotePlaceholderImg(16, 12, 58, false, false))
	if IsPlaceholderCover(tiny) {
		t.Errorf("过小尺寸(16x16)图片应返回 false")
	}

	// 9. 无法解码的伪造字节与空字节 → false
	for _, fake := range [][]byte{nil, {}, []byte("not-an-image"), makeValidJPEG(64), makeValidPNG(64)} {
		if IsPlaceholderCover(fake) {
			t.Errorf("无法解码的伪造字节(len=%d)应返回 false", len(fake))
		}
	}

	// 10. 非音符极简灰黑/灰白封面反例（须全部放行返回 false）
	// 10a. 审查精确反例：256x256 PNG，背景 (12,12,12)，中央 [112,144)x[112,144) 方块 (58,58,58)
	darkSquare := fillSolidImg(256, 12)
	for y := 112; y < 144; y++ {
		for x := 112; x < 144; x++ {
			darkSquare.SetNRGBA(x, y, color.NRGBA{R: 58, G: 58, B: 58, A: 255})
		}
	}
	if IsPlaceholderCover(encodeTestPNG(t, darkSquare)) {
		t.Errorf("极简深底中央灰方块 [112,144)x[112,144) 不应误判为占位图")
	}

	// 10b. 亮底极简中央灰方块：256x256 PNG，背景 (240,240,240)，中央灰方块 (190,190,190)
	lightSquare := fillSolidImg(256, 240)
	for y := 100; y < 156; y++ {
		for x := 100; x < 156; x++ {
			lightSquare.SetNRGBA(x, y, color.NRGBA{R: 190, G: 190, B: 190, A: 255})
		}
	}
	if IsPlaceholderCover(encodeTestPNG(t, lightSquare)) {
		t.Errorf("亮底极简中央灰方块不应误判为占位图")
	}

	// 10c. 中央灰圆形（半径 40，256x256）
	darkCircle := fillSolidImg(256, 12)
	for y := 0; y < 256; y++ {
		dy := y - 128
		for x := 0; x < 256; x++ {
			dx := x - 128
			if dx*dx+dy*dy <= 40*40 {
				darkCircle.SetNRGBA(x, y, color.NRGBA{R: 58, G: 58, B: 58, A: 255})
			}
		}
	}
	if IsPlaceholderCover(encodeTestPNG(t, darkCircle)) {
		t.Errorf("中央灰圆形封面不应误判为占位图")
	}

	// 10d. 与真机音符同包围盒同长宽比的实心灰矩形（rw≈0.26, rh≈0.33, asp≈0.79）
	sameBoxRect := fillSolidImg(256, 12)
	const rectW, rectH = 66, 84
	rx0, ry0 := (256-rectW)/2, (256-rectH)/2
	for y := ry0; y < ry0+rectH; y++ {
		for x := rx0; x < rx0+rectW; x++ {
			sameBoxRect.SetNRGBA(x, y, color.NRGBA{R: 58, G: 58, B: 58, A: 255})
		}
	}
	if IsPlaceholderCover(encodeTestPNG(t, sameBoxRect)) {
		t.Errorf("与音符同包围盒同长宽比的实心灰矩形不应误判为占位图")
	}

	// 10e. 中央极简灰色文字/横条（如字母 HI 轮廓，占中央约 10% 且同在包围盒容差内）
	minimalBars := fillSolidImg(256, 12)
	cGray := color.NRGBA{R: 58, G: 58, B: 58, A: 255}
	// 字母 H + I（位于 [95..161] x [86..170]，与音符同宽高比）
	for y := 86; y < 170; y++ {
		for x := 95; x < 107; x++ {
			minimalBars.SetNRGBA(x, y, cGray)
		}
		for x := 125; x < 137; x++ {
			minimalBars.SetNRGBA(x, y, cGray)
		}
		for x := 149; x < 161; x++ {
			minimalBars.SetNRGBA(x, y, cGray)
		}
	}
	for y := 122; y < 134; y++ {
		for x := 107; x < 125; x++ {
			minimalBars.SetNRGBA(x, y, cGray)
		}
	}
	if IsPlaceholderCover(encodeTestPNG(t, minimalBars)) {
		t.Errorf("中央极简灰色字母/横条封面不应误判为占位图")
	}

	// 10f. 水平镜像翻转的音符图（同包围盒、同占比、同长宽比，仅轮廓翻转）
	mirroredNote := makeNotePlaceholderImg(256, 12, 58, false, true)
	if IsPlaceholderCover(encodeTestPNG(t, mirroredNote)) {
		t.Errorf("水平镜像翻转的音符图不应误判为 Apple Music 占位图")
	}
}

func resizeTestImg(src image.Image, dstW, dstH int, invert bool) *image.NRGBA {
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))
	for y := 0; y < dstH; y++ {
		sy := sb.Min.Y + (2*y+1)*sh/(2*dstH)
		if sy >= sb.Max.Y {
			sy = sb.Max.Y - 1
		}
		for x := 0; x < dstW; x++ {
			sx := sb.Min.X + (2*x+1)*sw/(2*dstW)
			if sx >= sb.Max.X {
				sx = sb.Max.X - 1
			}
			r16, g16, b16, _ := src.At(sx, sy).RGBA()
			r, g, b := uint8(r16>>8), uint8(g16>>8), uint8(b16>>8)
			if invert {
				r, g, b = 255-r, 255-g, 255-b
			}
			dst.SetNRGBA(x, y, color.NRGBA{R: r, G: g, B: b, A: 255})
		}
	}
	return dst
}

func TestIsPlaceholderCoverRealRecordingSamples(t *testing.T) {
	const recPath = `C:\Users\oldking139\Documents\Repos\VTB-LIVE\playercap-recordings\ws\20-applemusic-panel\applemusic_ws.jsonl`
	rawFile, err := os.ReadFile(recPath)
	if err != nil {
		if os.IsNotExist(err) {
			t.Skipf("本机未找到真机录音文件 %s，跳过真机样本校验", recPath)
		}
		t.Fatalf("读取录音文件失败: %v", err)
	}
	lines := bytes.Split(bytes.TrimRight(rawFile, "\r\n"), []byte("\n"))

	decodeCoverAtLine := func(lineNo int) []byte {
		t.Helper()
		if lineNo <= 0 || lineNo > len(lines) {
			t.Fatalf("录音文件仅 %d 行，无法读取第 %d 行", len(lines), lineNo)
		}
		var row struct {
			Data struct {
				Type string `json:"type"`
				Data struct {
					CoverBase64 string `json:"cover_base64"`
				} `json:"data"`
			} `json:"data"`
		}
		if err := json.Unmarshal(bytes.TrimSpace(lines[lineNo-1]), &row); err != nil {
			t.Fatalf("解析第 %d 行 JSON 失败: %v", lineNo, err)
		}
		uri := row.Data.Data.CoverBase64
		_, b64, ok := strings.Cut(uri, ";base64,")
		if !ok || b64 == "" {
			t.Fatalf("第 %d 行缺少有效的 cover_base64 data URI (type=%q)", lineNo, row.Data.Type)
		}
		imgBytes, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			t.Fatalf("解码第 %d 行 cover_base64 失败: %v", lineNo, err)
		}
		return imgBytes
	}

	line8 := decodeCoverAtLine(8)
	if !IsPlaceholderCover(line8) {
		t.Errorf("真机录音第 8 行（占位图）应判定为 IsPlaceholderCover == true")
	}
	img8, _, err := image.Decode(bytes.NewReader(line8))
	if err != nil {
		t.Fatalf("解码第 8 行图像失败: %v", err)
	}
	if !IsPlaceholderCover(encodeTestJPEG(t, resizeTestImg(img8, 128, 128, false))) {
		t.Errorf("真机录音第 8 行缩放到 128x128 仍应判定为 IsPlaceholderCover == true")
	}
	if !IsPlaceholderCover(encodeTestPNG(t, resizeTestImg(img8, 256, 256, true))) {
		t.Errorf("真机录音第 8 行反相成亮底 256x256 仍应判定为 IsPlaceholderCover == true")
	}
	if !IsPlaceholderCover(decodeCoverAtLine(19)) {
		t.Errorf("真机录音第 19 行（占位图）应判定为 IsPlaceholderCover == true")
	}
	if IsPlaceholderCover(decodeCoverAtLine(10)) {
		t.Errorf("真机录音第 10 行（真实封面）应判定为 IsPlaceholderCover == false")
	}
}
