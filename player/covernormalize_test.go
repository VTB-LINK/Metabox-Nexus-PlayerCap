package player

// 本文件只测封面规范化的结果（issue #101，设计 §9 第 1～16、20 条）：哪些原样放行、哪些整图缩进 800×800 的画幅
// 编成 PNG（issue #299 取代 #113 的居中裁切与 JPEG 输出）、哪些原样退回，透明的保留，关闭的 JPEG 加白底路径，以及
// CoverDataURI 拼出的 data URI。JPEG 扫描次数的预检另见 coverscans_test.go，webp 另见 coverwebp_test.go，超过 3200 的
// 警告、内存估算与盒式平均另见 coverlarge_test.go。
//
// 变异自证（均实测，逐条记在各用例注释里）。

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"math"
	"strings"
	"testing"

	"golang.org/x/image/bmp"
)

// mustNormalize 断言 normalizeCover 成功并返回输出与 MIME。
func mustNormalize(t *testing.T, src []byte, mime string) ([]byte, string) {
	t.Helper()
	out, outMIME, _, _, err := normalizeCover(src, mime)
	if err != nil {
		t.Fatalf("不应失败: %v", err)
	}
	return out, outMIME
}

// assertAsIs 断言原样退回：原字节、原 mime、带错误。
func assertAsIs(t *testing.T, src []byte, mime string) {
	t.Helper()
	out, outMIME, _, _, err := normalizeCover(src, mime)
	if err == nil {
		t.Fatal("应原样退回并报错，err 为 nil")
	}
	if !bytes.Equal(out, src) || outMIME != mime {
		t.Fatalf("原样退回应是原字节、原 mime %q，got %d 字节 %q", mime, len(out), outMIME)
	}
}

// assertResized 断言输出是 800×800 的 PNG、MIME 为 image/png。
func assertResized(t *testing.T, src []byte, mime string) []byte {
	t.Helper()
	out, outMIME := mustNormalize(t, src, mime)
	if outMIME != "image/png" {
		t.Fatalf("缩放后 MIME 应为 image/png，got %q", outMIME)
	}
	if format, w, h := decodeSize(t, out); format != "png" || w != coverSide || h != coverSide {
		t.Fatalf("输出应为 800×800 的 PNG，got %s %dx%d", format, w, h)
	}
	return out
}

// normalizedImage 断言规范化成功、输出为 800×800 的 PNG，并解出输出。
func normalizedImage(t *testing.T, src []byte, mime string) image.Image {
	t.Helper()
	img, _, err := image.Decode(bytes.NewReader(assertResized(t, src, mime)))
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// nrgbaAt 返回 img 在 (x, y) 处的非预乘颜色。
func nrgbaAt(img image.Image, x, y int) color.NRGBA {
	return color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
}

// rgbaNear 断言 img 在 (x, y) 处的非预乘颜色与 want 各分量相差不超过 tol；want.A 为 0 时只看 alpha（全透明处的颜色无意义）。
func rgbaNear(t *testing.T, img image.Image, x, y int, want color.NRGBA, tol int) {
	t.Helper()
	got := nrgbaAt(img, x, y)
	g := [4]int{int(got.R), int(got.G), int(got.B), int(got.A)}
	w := [4]int{int(want.R), int(want.G), int(want.B), int(want.A)}
	for i := range g {
		if want.A == 0 && i < 3 {
			continue
		}
		if d := g[i] - w[i]; d > tol || d < -tol {
			t.Fatalf("(%d,%d) 应约为 %v（容差 %d），got %v", x, y, want, tol, got)
		}
	}
}

// rgbNear 断言 img 在 (x, y) 处的颜色（预乘后取高 8 位）与 want 各分量相差不超过 tol。
func rgbNear(t *testing.T, img image.Image, x, y int, want [3]int, tol int) {
	t.Helper()
	r, g, b, _ := img.At(x, y).RGBA()
	got := [3]int{int(r >> 8), int(g >> 8), int(b >> 8)}
	for i := range got {
		if d := got[i] - want[i]; d > tol || d < -tol {
			t.Fatalf("(%d,%d) 应约为 rgb%v（容差 %d），got rgb%v", x, y, want, tol, got)
		}
	}
}

// fillNRGBA 生成 w×h 的图，每个像素的颜色由 f 给出。
func fillNRGBA(w, h int, f func(x, y int) color.NRGBA) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, f(x, y))
		}
	}
	return img
}

var (
	clear0   = color.NRGBA{}
	opRed    = color.NRGBA{255, 0, 0, 255}
	opBlue   = color.NRGBA{0, 0, 255, 255}
	opGreen  = color.NRGBA{0, 255, 0, 255}
	opYellow = color.NRGBA{255, 255, 0, 255}
	white    = [3]int{255, 255, 255}
	red      = [3]int{255, 0, 0}
	blue     = [3]int{0, 0, 255}
)

// 已是 800×800 的 JPEG / PNG 原字节放行，MIME 按格式改正（第 1～3 条），带透明的也一样，透明照原样（issue #299）。
// 熵编码段截断的 800² JPEG 照样放行，证明放行不解码（与今天相同：FetchCoverBase64 已按 Content-Length 拒收不完整的
// 下载）。webp 的放行见 TestCoverWebP800。
//
// 变异自证：删掉 normalizeCover 里 800×800 放行那一句，九例都红（截断的那例解码失败而报错，其余被重编码）；
// 放行时 MIME 改回沿用入参，三例「标 image/jpg」与「标 image/jpeg」红。
func TestCoverPassesThrough800(t *testing.T) {
	// PNG 用最快压缩编：与规范化时的默认压缩字节不同，被重编码就看得出来（同一张图解码再以默认压缩编出的字节与原图相同）。
	fast := func(img image.Image) []byte {
		var buf bytes.Buffer
		if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&buf, img); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	jpg, png800 := photoJPEG(t, 800, 800), fast(photoImage(800, 800, 40))
	half := fast(fillNRGBA(800, 800, func(x, y int) color.NRGBA {
		if x < 400 {
			return clear0
		}
		return opBlue
	}))
	cases := []struct {
		name, mime, want string
		src              []byte
	}{
		{"JPEG", "image/jpeg", "image/jpeg", jpg},
		{"JPEG 标 image/jpg", "image/jpg", "image/jpeg", jpg},
		{"PNG 标 image/jpg（网易云 CDN 的 Content-Type）", "image/jpg", "image/png", png800},
		{"JPEG 熵编码段截断", "image/jpeg", "image/jpeg", jpg[:len(jpg)/3]},
		{"灰度 PNG", "image/png", "image/png", zeroPNG(t, 800, 800, 8, 0)},
		{"调色板 PNG", "image/png", "image/png", zeroPNG(t, 800, 800, 8, 3, pngChunk("PLTE", []byte{9, 9, 9}))},
		{"RGBA PNG 左半透明", "image/png", "image/png", half},
		{"RGBA PNG 左半透明标 image/jpeg", "image/jpeg", "image/png", half},
		{"灰度加 tRNS 全透明", "image/png", "image/png", zeroPNG(t, 800, 800, 8, 0, pngChunk("tRNS", []byte{0, 0}))},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, mime, w, h, err := normalizeCover(c.src, c.mime)
			if err != nil {
				t.Fatalf("应放行，got err %v", err)
			}
			if !bytes.Equal(out, c.src) || mime != c.want || w != 800 || h != 800 {
				t.Fatalf("应原字节放行、MIME %q，got %d 字节 %q %dx%d", c.want, len(out), mime, w, h)
			}
		})
	}
}

// 非 800×800 的都缩进 800×800 的画幅编成 PNG：缩小、放大、只差一边、PNG 源（第 4～6、8 条）；单边超过 3200、
// 不超过 8192 的也缩放（issue #299），宽或高恰为 8192 的照样解码。
//
// 变异自证：放行条件改成「宽或高是 800」，800×600、600×800、801×800、800×799、800×801、800×1200、1200×800 七例红；改成「宽是 800 且高不小于 800」，
// 800×801、800×1200 两例红（主会话补的反例）；尺寸上限改成 `>= coverMaxSide`，8192×10、10×8192 两例红；上限改回 3200，
// 3201 与 8192 的五例红；输出入口改回 JPEG（coverJPEG 为真），全部红。
func TestCoverResizesTo800(t *testing.T) {
	skipUnderRace(t)
	sizes := [][2]int{{1200, 1200}, {1080, 1080}, {640, 640}, {300, 300}, {120, 120}, {1, 1},
		{800, 600}, {600, 800}, {801, 800}, {800, 799}, {800, 801}, {800, 1200}, {1200, 800}, {1600, 1600}, {1600, 1}, {3200, 3200}, {3200, 1},
		{3201, 10}, {10, 3201}, {3201, 3201}, {8192, 10}, {10, 8192}}
	for _, s := range sizes {
		w, h := s[0], s[1]
		t.Run(fmt.Sprintf("JPEG %dx%d", w, h), func(t *testing.T) {
			assertResized(t, photoJPEG(t, w, h), "image/jpeg")
		})
	}
	for _, s := range [][2]int{{1414, 1414}, {640, 640}, {1600, 1600}, {3200, 3200}} {
		t.Run(fmt.Sprintf("PNG %dx%d", s[0], s[1]), func(t *testing.T) {
			assertResized(t, photoPNG(t, s[0], s[1]), "image/png")
		})
	}
}

// 单边超过 8192（issue #299，原为 3200）、宽或高为 0 的不解码，原样退回（第 8 条），失败原因为 dimension_out_of_range。
//
// 变异自证：上限改成 `> coverMaxSide+1`，四个 8193 的例子红；下限改成 `w < 0 || h < 0`，宽或高为 0 的
// 两例进入解码并返回成功而红。
func TestCoverSizeLimits(t *testing.T) {
	jpg := photoJPEG(t, 64, 64)
	cases := []struct {
		name string
		src  []byte
	}{
		{"8193x10", photoJPEG(t, 8193, 10)},
		{"10x8193", photoJPEG(t, 10, 8193)},
		{"SOF 8193x8193", withSOFSize(t, jpg, 8193, 8193)},
		{"IHDR 8193x8192 PNG", withIHDRSize(photoPNG(t, 1, 1), 8193, 8192)},
		{"SOF 宽为 0", withSOFSize(t, jpg, 0, 64)},
		{"SOF 高为 0", withSOFSize(t, jpg, 64, 0)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assertAsIs(t, c.src, "image/jpeg")
			if _, _, _, _, reason, _ := normalizeCoverWithReason(c.src, "image/jpeg", nil); reason != "dimension_out_of_range" {
				t.Fatalf("失败原因应为 dimension_out_of_range，got %q", reason)
			}
		})
	}
}

// coverFit 是缩进画幅的矩形（issue #299，取代 #113 的居中裁切）：长边贴满 800，短边按比例四舍五入、至少 1 像素，
// 居中，两侧空白之差为奇数时多出的 1 像素在右（下）；正方形占满。
//
// 变异自证（均实测）：短边向下取整（不四舍五入），3×1、1×3、1600×1201 三例红；去掉「至少 1 像素」，8192×4 与 4×8192
// 两例红（得到空矩形）；不居中（贴左上），除正方形与 801×800、800×801（空白不到 2 像素）外各例红；宽高判断反了（按短边
// 贴满），除正方形外各例红。
func TestCoverFit(t *testing.T) {
	for _, c := range []struct {
		w, h int
		want image.Rectangle
	}{
		{800, 800, image.Rect(0, 0, 800, 800)},
		{1600, 1600, image.Rect(0, 0, 800, 800)},
		{1, 1, image.Rect(0, 0, 800, 800)},
		{1078, 875, image.Rect(0, 75, 800, 724)}, // 875×800/1078 = 649.4 → 649，上 75、下 76
		{875, 1078, image.Rect(75, 0, 724, 800)},
		{2000, 100, image.Rect(0, 380, 800, 420)}, // 40
		{100, 2000, image.Rect(380, 0, 420, 800)},
		{801, 800, image.Rect(0, 0, 800, 799)}, // 799.0 → 799
		{800, 801, image.Rect(0, 0, 799, 800)},
		{3, 2, image.Rect(0, 133, 800, 666)}, // 533.3 → 533，上 133、下 134
		{3, 1, image.Rect(0, 266, 800, 533)}, // 266.7 → 267
		{1, 3, image.Rect(266, 0, 533, 800)},
		{1600, 1201, image.Rect(0, 99, 800, 700)}, // 600.5 → 601
		{1000, 600, image.Rect(0, 160, 800, 640)},
		{8192, 10, image.Rect(0, 399, 800, 400)}, // 0.98 → 1
		{10, 8192, image.Rect(399, 0, 400, 800)},
		{8192, 4, image.Rect(0, 399, 800, 400)}, // 0.39 → 0，取 1
		{4, 8192, image.Rect(399, 0, 400, 800)},
	} {
		t.Run(fmt.Sprintf("%dx%d", c.w, c.h), func(t *testing.T) {
			if got := coverFit(c.w, c.h); got != c.want {
				t.Fatalf("coverFit(%d, %d) = %v，期望 %v", c.w, c.h, got, c.want)
			}
		})
	}
}

// bordered 生成 w×h 的不透明图：左 10% 红、右 10% 蓝，其余部分上 10% 绿、下 10% 黄、中间灰。缩进画幅后四条边的颜色
// 都还在，证明没有裁切。
func bordered(w, h int) *image.NRGBA {
	bw, bh := max(1, w/10), max(1, h/10)
	return fillNRGBA(w, h, func(x, y int) color.NRGBA {
		switch {
		case x < bw:
			return opRed
		case x >= w-bw:
			return opBlue
		case y < bh:
			return opGreen
		case y >= h-bh:
			return opYellow
		}
		return color.NRGBA{128, 128, 128, 255}
	})
}

// 非正方形缩进画幅（issue #299）：横、竖、极端长条（2000×100、100×2000）、只差一行一列（801×800、800×801）。输出
// 800×800 的 PNG：画幅外全透明，画幅内不透明、边缘不被缩放核拖成半透明；四条边的颜色都在（不裁切）；画幅居中、
// 长边贴满。
//
// 变异自证（均实测）：改回居中裁切（源矩形取居中正方形、铺满整张画布），横、竖、长条各例的左右（上下）两色缺失、
// 画幅外不透明而红，七例全红；输出入口改回 JPEG，全部红；PNG 路径也先铺白（不保留透明），画幅外不透明而红，七例全红；
// 画幅不居中（贴左上），空白多于 1 像素的五例的居中检查红。
func TestCoverLetterbox(t *testing.T) {
	for _, c := range [][2]int{{1078, 875}, {875, 1078}, {2000, 100}, {100, 2000}, {801, 800}, {800, 801}, {1600, 1200}} {
		w, h := c[0], c[1]
		t.Run(fmt.Sprintf("%dx%d", w, h), func(t *testing.T) {
			out := normalizedImage(t, encodePNG(t, bordered(w, h)), "image/png")
			fit := coverFit(w, h)
			if w >= h && (fit.Dx() != coverSide || fit.Min.X != 0) || h >= w && (fit.Dy() != coverSide || fit.Min.Y != 0) {
				t.Fatalf("长边应贴满 800，fit %v", fit)
			}
			if dx, dy := coverSide-fit.Max.X-fit.Min.X, coverSide-fit.Max.Y-fit.Min.Y; dx < 0 || dx > 1 || dy < 0 || dy > 1 {
				t.Fatalf("画幅应居中（两侧空白相差不超过 1 像素、右下不少于左上），fit %v", fit)
			}
			// 画幅外：四周各取几点，全透明。
			for _, p := range []image.Point{{0, 0}, {799, 799}, {fit.Min.X - 1, fit.Min.Y + fit.Dy()/2}, {fit.Max.X, fit.Min.Y + fit.Dy()/2},
				{fit.Min.X + fit.Dx()/2, fit.Min.Y - 1}, {fit.Min.X + fit.Dx()/2, fit.Max.Y}} {
				if p.In(image.Rect(0, 0, coverSide, coverSide)) && !p.In(fit) {
					rgbaNear(t, out, p.X, p.Y, clear0, 0)
				}
			}
			// 画幅内的四边：颜色都在，且不透明。
			mx, my := fit.Min.X+fit.Dx()/2, fit.Min.Y+fit.Dy()/2
			rgbaNear(t, out, fit.Min.X, my, opRed, 40)
			rgbaNear(t, out, fit.Max.X-1, my, opBlue, 40)
			if fit.Dy() >= 20 {
				rgbaNear(t, out, mx, fit.Min.Y, opGreen, 40)
				rgbaNear(t, out, mx, fit.Max.Y-1, opYellow, 40)
			}
			for _, p := range []image.Point{fit.Min, {fit.Max.X - 1, fit.Min.Y}, {fit.Min.X, fit.Max.Y - 1}, fit.Max.Sub(image.Pt(1, 1))} {
				if a := nrgbaAt(out, p.X, p.Y).A; a != 255 {
					t.Fatalf("画幅角上 %v 应不透明，got alpha %d", p, a)
				}
			}
		})
	}
}

// rampImage 生成 w×h 的渐变图：R 随 x 从 0 线性升到 255，G 随 y 从 0 线性升到 255，B 恒为 128。
func rampImage(w, h int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{uint8(x * 255 / max(w-1, 1)), uint8(y * 255 / max(h-1, 1)), 128, 255})
		}
	}
	return img
}

// 输出像素与源图的对应关系：渐变图里 R 只随 x、G 只随 y 变化，画幅内第 i 列取自源图的 (i−fit.Min.X+0.5)×w/fit.Dx()−0.5，
// 逐点比对 R 与 G（容差 10 含重采样误差）。覆盖横、竖、极端长宽比、宽高差为奇数、放大、缩小、只差一边。
//
// 变异自证（均实测）：改回居中裁切，长宽比明显不为 1 的八例红；缩放的目标矩形取整张画布（拉伸），同样八例红（1001×1000、
// 801×800、800×801 差得太少，两种变异下都不红）。
func TestCoverLetterboxMapsPixels(t *testing.T) {
	skipUnderRace(t)
	near := func(a uint8, want float64) bool { return math.Abs(float64(a)-want) <= 10 }
	for _, c := range [][2]int{{1078, 875}, {875, 1078}, {1600, 100}, {100, 1600}, {1001, 1000}, {600, 400}, {400, 600}, {1500, 1200}, {801, 800}, {800, 801}, {2000, 100}} {
		w, h := c[0], c[1]
		t.Run(fmt.Sprintf("%dx%d", w, h), func(t *testing.T) {
			out := normalizedImage(t, encodePNG(t, rampImage(w, h)), "image/png")
			fit := coverFit(w, h)
			for _, f := range []float64{0, 0.25, 0.5, 0.75, 1} {
				x := fit.Min.X + int(f*float64(fit.Dx()-1))
				y := fit.Min.Y + int(f*float64(fit.Dy()-1))
				sx := (float64(x-fit.Min.X)+0.5)*float64(w)/float64(fit.Dx()) - 0.5
				sy := (float64(y-fit.Min.Y)+0.5)*float64(h)/float64(fit.Dy()) - 0.5
				wantR := math.Max(0, math.Min(sx, float64(w-1))) * 255 / math.Max(float64(w-1), 1)
				wantG := math.Max(0, math.Min(sy, float64(h-1))) * 255 / math.Max(float64(h-1), 1)
				if p := nrgbaAt(out, x, fit.Min.Y+fit.Dy()/2); !near(p.R, wantR) {
					t.Errorf("画幅内第 %d 列 R=%d，期望约 %.0f（取自源图 x≈%.1f）", x, p.R, wantR, sx)
				}
				if p := nrgbaAt(out, fit.Min.X+fit.Dx()/2, y); !near(p.G, wantG) {
					t.Errorf("画幅内第 %d 行 G=%d，期望约 %.0f（取自源图 y≈%.1f）", y, p.G, wantG, sy)
				}
			}
		})
	}
}

// 解码炸弹：PNG 的 IHDR 改为 30000²（CRC 重算），JPEG 的 SOF 改为 65000²，都在第 5 步拦下、不解码（第 9 条）。
//
// 变异自证：删掉尺寸上限（只留宽高不小于 1），两例仍绿：按头部估算的内存（约 3.6GB、6.3GB）超过预算，照样在解码前拦下
// （issue #299 起的第二道）；#101 时只有尺寸上限一道，删掉即红：解码按头部尺寸分配像素，PNG 一例分配约 3.6GB、JPEG 一例
// 约 6.3GB。两道都删的变异分配量过大，未跑。
func TestCoverHeaderBombNotDecoded(t *testing.T) {
	cases := []struct {
		name string
		src  []byte
	}{
		{"PNG 30000²", withIHDRSize(photoPNG(t, 1, 1), 30000, 30000)},
		{"JPEG 65000²", withSOFSize(t, photoJPEG(t, 16, 16), 65000, 65000)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if cfg, _, err := image.DecodeConfig(bytes.NewReader(c.src)); err != nil || cfg.Width < 30000 {
				t.Fatalf("前置：头部应读得出超大尺寸，got %v %v", cfg, err)
			}
			n := allocBytes(func() { assertAsIs(t, c.src, "image/jpeg") })
			if n > 1<<20 {
				t.Fatalf("不应进入解码，got 分配 %d 字节", n)
			}
		})
	}
}

// 头部完整而数据截断的非 800 JPEG、PNG：解码失败，原样退回（第 10 条）。
//
// 变异自证：解码失败那一支改成照常往下走，src 为 nil、Scale 处 panic 而红。
func TestCoverTruncatedNot800(t *testing.T) {
	jpg, png := photoJPEG(t, 1200, 1200), photoPNG(t, 640, 640)
	assertAsIs(t, jpg[:len(jpg)*2/3], "image/jpeg")
	assertAsIs(t, png[:len(png)/2], "image/png")
}

// CMYK JPEG（基线样本、去掉 APP14 的同一文件、手工拼的 1600² 渐进式 4 分量头）原样退回，且不进入解码
// （第 11 条）。
//
// 变异自证：删掉第 5a 步（按头部的颜色模型拦下），基线两例解码后在第 7 步兜底、仍原样退回，但分配量超过
// 门槛而红（实测解码分配约 167KB 与 104KB，未解码三例都约 18KB）；渐进式一例解码分配约 51MB、同样红。
func TestCoverCMYKNotDecoded(t *testing.T) {
	cmyk := readTestdata(t, "video-001.cmyk.jpeg")
	cases := []struct {
		name  string
		src   []byte
		limit uint64
	}{
		{"基线（带 APP14）", cmyk, 64 << 10},
		{"基线（去掉 APP14）", stripAPP14(t, cmyk), 64 << 10},
		{"渐进式 1600²", progressiveCMYKHead(1600, 1600), 1 << 20},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if cfg, _, err := image.DecodeConfig(bytes.NewReader(c.src)); err != nil || cfg.ColorModel != color.CMYKModel {
				t.Fatalf("前置：头部应报 CMYK，got %v", err)
			}
			n := allocBytes(func() { assertAsIs(t, c.src, "image/jpeg") })
			if n > c.limit {
				t.Fatalf("不应进入解码，got 分配 %d 字节（门槛 %d）", n, c.limit)
			}
		})
	}
}

// 格式不在白名单（GIF、BMP：本测试 import image/gif 与 x/image/bmp 注册了它们，生产代码只注册 jpeg、png、webp）、
// 读不出头（webp 的帧头被截断、非图片字节、只有 SOI、空切片）：原样退回，MIME 不变（第 12、13 条；applemusic 现有
// 会话测试的假封面字节依赖这一条）。
//
// 变异自证：去掉格式白名单的 default 分支，GIF、BMP 被解码并缩放成 PNG 而红。
func TestCoverUnsupportedAsIs(t *testing.T) {
	var g, bm bytes.Buffer
	pal := image.NewPaletted(image.Rect(0, 0, 100, 100), color.Palette{color.Black, color.White})
	if err := gif.Encode(&g, pal, nil); err != nil {
		t.Fatal(err)
	}
	if err := bmp.Encode(&bm, photoImage(100, 100, 40)); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, mime string
		src        []byte
	}{
		{"GIF", "image/gif", g.Bytes()},
		{"BMP", "image/bmp", bm.Bytes()},
		{"webp 帧头截断", "image/webp", []byte("RIFF\x24\x00\x00\x00WEBPVP8 \x18\x00\x00\x00")},
		{"非图片字节", "image/jpeg", []byte("图片字节")},
		{"只有 SOI", "image/jpeg", []byte{0xFF, 0xD8}},
		{"空切片", "image/jpeg", []byte{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { assertAsIs(t, c.src, c.mime) })
	}
}

// logo 生成 400×300 的图：中间 200×100 不透明红，其余为 bg。
func logo(bg color.NRGBA) *image.NRGBA {
	return fillNRGBA(400, 300, func(x, y int) color.NRGBA {
		if x >= 100 && x < 300 && y >= 100 && y < 200 {
			return opRed
		}
		return bg
	})
}

// 透明保留（issue #299，原为黑底，一度改为白底）：输出是 PNG，不铺底色。全透明的画幅内仍全透明，半透明红（alpha 128）
// 的 alpha 与颜色不变，不透明的颜色不变；台标形状（四周透明、中间不透明红）画幅四角与画幅外透明、中间为不透明红。
// 透明像素的颜色分量不论是黑是白都不影响结果。
//
// 变异自证：PNG 路径也先铺白底，五例都红（不透明一例红在画幅外不透明）；JPEG 入口打开（coverJPEG 为真），五例都红；
// 改回居中裁切，「半透明红」「不透明」两例红。
func TestCoverKeepsAlpha(t *testing.T) {
	fit := coverFit(400, 300) // (0,100)-(800,700)
	cases := []struct {
		name  string
		img   *image.NRGBA
		check func(t *testing.T, out image.Image)
	}{
		{"全透明（透明处为黑）", fillNRGBA(400, 300, func(x, y int) color.NRGBA { return color.NRGBA{0, 0, 0, 0} }), func(t *testing.T, out image.Image) {
			for _, p := range []image.Point{{0, 0}, {799, 799}, {400, 400}, fit.Min, fit.Max.Sub(image.Pt(1, 1))} {
				rgbaNear(t, out, p.X, p.Y, clear0, 0)
			}
		}},
		{"半透明红", fillNRGBA(400, 300, func(x, y int) color.NRGBA { return color.NRGBA{255, 0, 0, 128} }), func(t *testing.T, out image.Image) {
			rgbaNear(t, out, 400, 400, color.NRGBA{255, 0, 0, 128}, 2)
			rgbaNear(t, out, fit.Min.X, fit.Min.Y, color.NRGBA{255, 0, 0, 128}, 2)
			rgbaNear(t, out, 0, 0, clear0, 0)
		}},
		{"不透明（左红右蓝）", fillNRGBA(400, 300, func(x, y int) color.NRGBA {
			if x < 200 {
				return opRed
			}
			return color.NRGBA{0, 0, 255, 254} // 一个像素通道不满 255，PNG 才写成 RGBA、解出 NRGBA
		}), func(t *testing.T, out image.Image) {
			rgbaNear(t, out, 0, 400, opRed, 2)
			rgbaNear(t, out, 799, 400, color.NRGBA{0, 0, 255, 254}, 2)
			rgbaNear(t, out, 400, 0, clear0, 0)
		}},
		{"台标（四周透明白）", logo(color.NRGBA{255, 255, 255, 0}), func(t *testing.T, out image.Image) {
			for _, p := range []image.Point{{0, 0}, fit.Min, {fit.Max.X - 1, fit.Min.Y}, {fit.Min.X, fit.Max.Y - 1}, fit.Max.Sub(image.Pt(1, 1))} {
				rgbaNear(t, out, p.X, p.Y, clear0, 0)
			}
			rgbaNear(t, out, 400, 400, opRed, 2)
		}},
		{"台标（四周透明黑）", logo(color.NRGBA{0, 0, 0, 0}), func(t *testing.T, out image.Image) {
			rgbaNear(t, out, fit.Min.X, fit.Min.Y, clear0, 0)
			rgbaNear(t, out, 400, 400, opRed, 2)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { c.check(t, normalizedImage(t, encodePNG(t, c.img), "image/png")) })
	}
}

// 关闭的 JPEG 加白底路径（coverJPEG 为假时 normalizeCover 不走它）直接调用 renderCover，保证它不坏：输出解出 800×800
// 的 JPEG；整张画布先铺白，画幅外与透明处为白，半透明红按白底混成约 rgb(255,127,127)，不透明处颜色不变；画幅照样
// 缩进、居中（台标形状的图画幅外为白、中间为红）。透明像素的颜色分量不影响结果。
//
// 变异自证：JPEG 路径不铺白，画幅外与透明处成黑色，四例都红（不透明一例红在画幅外）；缩放的合成方式改成 xdraw.Src，
// 画幅内透明处成黑色，全透明、半透明、台标三例红，不透明一例不红。
func TestCoverRenderJPEG(t *testing.T) {
	if coverJPEG {
		t.Fatal("现行输出应为 PNG：coverJPEG 应为假")
	}
	fit := coverFit(400, 300)
	cases := []struct {
		name  string
		img   *image.NRGBA
		check func(t *testing.T, out image.Image)
	}{
		{"全透明（透明处为黑）", fillNRGBA(400, 300, func(x, y int) color.NRGBA { return color.NRGBA{0, 0, 0, 0} }), func(t *testing.T, out image.Image) {
			for _, p := range [][2]int{{0, 0}, {799, 799}, {400, 400}, {fit.Min.X, fit.Min.Y}} {
				rgbNear(t, out, p[0], p[1], white, 6)
			}
		}},
		{"半透明红", fillNRGBA(400, 300, func(x, y int) color.NRGBA { return color.NRGBA{255, 0, 0, 128} }), func(t *testing.T, out image.Image) {
			rgbNear(t, out, 400, 400, [3]int{255, 127, 127}, 8)
			rgbNear(t, out, 0, 0, white, 6)
		}},
		{"不透明（左红右蓝）", fillNRGBA(400, 300, func(x, y int) color.NRGBA {
			if x < 200 {
				return opRed
			}
			return opBlue
		}), func(t *testing.T, out image.Image) {
			rgbNear(t, out, 10, 400, red, 8)
			rgbNear(t, out, 790, 400, blue, 8)
			rgbNear(t, out, 400, 10, white, 6) // 画幅外
		}},
		{"台标（四周透明黑）", logo(color.NRGBA{0, 0, 0, 0}), func(t *testing.T, out image.Image) {
			for _, p := range [][2]int{{0, 0}, {fit.Min.X, fit.Min.Y}, {fit.Max.X - 1, fit.Max.Y - 1}} {
				rgbNear(t, out, p[0], p[1], white, 6)
			}
			rgbNear(t, out, 400, 400, red, 8)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, mime, err := renderCover(c.img, c.img.Bounds(), fit, true)
			if err != nil || mime != "image/jpeg" {
				t.Fatalf("应编成 JPEG，got %q %v", mime, err)
			}
			img, format, err := image.Decode(bytes.NewReader(out))
			if err != nil || format != "jpeg" || img.Bounds() != image.Rect(0, 0, coverSide, coverSide) {
				t.Fatalf("应解出 800×800 的 JPEG，got %s %v %v", format, img.Bounds(), err)
			}
			c.check(t, img)
		})
	}
}

// 同一输入两次调用输出逐字节相同（第 16 条）：server/dedup.go 按 cover_base64 全文去重。
//
// 变异自证：PNG 的压缩级别改成每次调用轮换（用包级计数器），第二次输出不同而红。
func TestCoverDeterministic(t *testing.T) {
	for _, src := range [][]byte{photoJPEG(t, 1200, 1200), photoPNG(t, 300, 500)} {
		a, _ := mustNormalize(t, src, "image/jpeg")
		b, _ := mustNormalize(t, src, "image/jpeg")
		if !bytes.Equal(a, b) {
			t.Fatal("同一输入两次输出应逐字节相同")
		}
	}
}

// 16 位 RGBA PNG、Adam7 隔行 PNG、渐进式 YCbCr 4:4:4 JPEG（1600² 与 1200²）：缩放成功、输出 800×800
// （第 20 条；分配量见 BenchmarkNormalizeCover）。
//
// 变异自证：jpegScanBudget 把渐进式判成顺序式（`== 0xC2` 改成 `== 0xC0`），两个渐进式 4:4:4 的 4 个扫描共 6 个
// 分量、超过帧的 3 个而被原样退回，两例红；尺寸上限改成 `>= coverMaxSide`（当时为 1600），三个 1600² 的红。
func TestCoverUnusualSources(t *testing.T) {
	skipUnderRace(t)
	cases := []struct {
		name string
		src  []byte
	}{
		{"16 位 RGBA PNG 1600²", encodePNG(t, nrgba64Photo(1600, 1600))},
		{"Adam7 隔行 PNG 1600²", adam7PNG(t, (*image.NRGBA)(photoImage(1600, 1600, 40)))},
		{"渐进式 4:4:4 1600²", progressiveYCC444(1600, 1600)},
		{"渐进式 4:4:4 1200²", progressiveYCC444(1200, 1200)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { assertResized(t, c.src, "image/jpeg") })
	}
}

// CoverDataURI：空字节返回空串（第 14 条）；原样退回的拼原 mime；放行的拼改正后的 MIME；缩放的拼 PNG。
//
// 变异自证：删掉 `len(b) == 0` 的提前返回，空字节得到 "data:image/jpeg;base64," 而红；原样退回时改用
// normalizeCover 之外写死的 image/jpeg，image/png 的那例红。
func TestCoverDataURI(t *testing.T) {
	if got := CoverDataURI("Test", nil, "image/jpeg"); got != "" {
		t.Fatalf("nil 应返回空串，got %q", got)
	}
	if got := CoverDataURI("Test", []byte{}, "image/jpeg"); got != "" {
		t.Fatalf("空切片应返回空串，got %q", got)
	}
	fake := []byte("图片字节")
	if got, want := CoverDataURI("Test", fake, "image/png"), "data:image/png;base64,"+base64.StdEncoding.EncodeToString(fake); got != want {
		t.Fatalf("原样退回应拼原 mime，got %q want %q", got, want)
	}
	png800 := photoPNG(t, 800, 800)
	if got, want := CoverDataURI("Test", png800, "image/jpg"), "data:image/png;base64,"+base64.StdEncoding.EncodeToString(png800); got != want {
		t.Fatal("800² PNG 应原字节放行并拼 image/png")
	}
	got := CoverDataURI("Test", photoJPEG(t, 1200, 1200), "image/jpeg")
	b64, ok := strings.CutPrefix(got, "data:image/png;base64,")
	if !ok {
		t.Fatalf("缩放后应拼 image/png，got 前缀 %q", got[:min(len(got), 30)])
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatal(err)
	}
	if format, w, h := decodeSize(t, raw); format != "png" || w != coverSide || h != coverSide {
		t.Fatalf("应为 800×800 的 PNG，got %s %dx%d", format, w, h)
	}
}
