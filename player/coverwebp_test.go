package player

// 本文件只测 webp 封面的规范化（issue #299）：有损、无损、带透明各类按文件头识别，整图等比缩放到长边 800 编成 PNG
// （issue #302），透明保留；长边恰为 800 的原字节放行、MIME 改为 image/webp；扩展名与 Content-Type 与实际格式不符时
// 以文件头为准。
// 夹具见 coverfixture_test.go 文件头。
//
// 变异自证（均实测，逐条记在各用例注释里）。

// 不 import golang.org/x/image/webp：它的 init 会替生产代码注册解码器，注册被删时本文件也测不出。
import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"testing"
)

func typeName(v any) string { return fmt.Sprintf("%T", v) }

// 有损（VP8）、无损（VP8L）、有损加透明通道（VP8X + ALPH）的 1000×600 webp 都缩放为 800×480（issue #302，尺寸由
// assertResized 核对）编成 PNG，MIME 不论入参（含标成 image/jpeg 的，云听图床以 .jpeg 结尾的就是 webp）。渐变图逐点核对
// R 随 x、G 随 y 的对应关系（与 TestCoverMapsPixels 同一算式；容差无损 12、有损 20，有损的 4:2:0 色度在边缘偏差实测到
// 15），上下两行也在其内。带透明的那张：左半全透明、其后四分之一半透明红（alpha 128）、右四分之一不透明红，输出照样保留，
// 四角左侧透明、右侧不透明（有损编码下纯红实测偏到 238,14,13，颜色容差 24）。
//
// 变异自证：去掉 webp 解码器的注册，五例都原样退回而红；格式白名单去掉 webp，同样五例红。以下实测：PNG 路径也先铺白底，
// 「有损加透明通道」一例红；源矩形四周各裁去短边的 10%，不透明四例红；缩放进画布时四周各留 1 像素，五例都红；画布改回
// 800×800（输出矩形贴左上）或恢复 #299 的画幅，五例都红（尺寸不符）。
func TestCoverWebPResized(t *testing.T) {
	fit := coverFit(1000, 600)
	near := func(tol int) func(t *testing.T, out image.Image) {
		return func(t *testing.T, out image.Image) {
			t.Helper()
			const w, h = 1000, 600
			sx := func(x int) float64 { return (float64(x)+0.5)*w/float64(fit.Dx()) - 0.5 }
			sy := func(y int) float64 { return (float64(y)+0.5)*h/float64(fit.Dy()) - 0.5 }
			r := func(x int) int { return int(max(0, sx(x))*255/(w-1) + 0.5) }
			g := func(y int) int { return int(max(0, sy(y))*255/(h-1) + 0.5) }
			for _, p := range []int{0, 200, 400, 799} {
				rgbNear(t, out, p, 240, [3]int{r(p), g(240), 128}, tol)
			}
			for _, y := range []int{0, 120, 360, fit.Max.Y - 1} {
				rgbNear(t, out, 400, y, [3]int{r(400), g(y), 128}, tol)
			}
		}
	}
	cases := []struct {
		name, file, mime string
		check            func(t *testing.T, out image.Image)
	}{
		{"有损", "lossy-1000x600.webp", "image/webp", near(20)},
		{"有损标成 image/jpeg", "lossy-1000x600.webp", "image/jpeg", near(20)},
		{"无损", "lossless-1000x600.webp", "image/webp", near(12)},
		{"无损标成 image/png", "lossless-1000x600.webp", "image/png", near(12)},
		{"有损加透明通道", "lossy-alpha-1000x600.webp", "image/webp", func(t *testing.T, out image.Image) {
			// 输出 x 对应源图 x×1.25：x<400 全透明、400≤x<600 半透明红、x≥600 不透明红。
			rgbaNear(t, out, 0, 240, clear0, 0)
			rgbaNear(t, out, 300, 240, clear0, 0)
			rgbaNear(t, out, 500, 240, color.NRGBA{255, 0, 0, 128}, 24)
			rgbaNear(t, out, 799, 240, opRed, 24)
			for _, y := range []int{0, 479} { // 四角
				rgbaNear(t, out, 0, y, clear0, 0)
				rgbaNear(t, out, 799, y, opRed, 24)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { c.check(t, normalizedImage(t, readTestdata(t, c.file), c.mime)) })
	}
}

// 恰为 800×800 的 webp 不解码，原字节放行（有损、无损不透明、无损带透明都一样，透明照原样），MIME 不论入参都改为
// image/webp。长边为 800 的非正方形 webp 没有入库的夹具，放行条件由 TestCoverPassesThrough800 的 JPEG、PNG 例覆盖。
//
// 变异自证：放行时 MIME 改回沿用入参，入参不是 image/webp 的两例红；删掉长边 800 放行那一句，三例都被重编码为 PNG 而红。
func TestCoverWebP800(t *testing.T) {
	for _, c := range []struct{ name, file, mime string }{
		{"有损", "lossy-800.webp", "image/jpeg"},
		{"无损不透明", "lossless-opaque-800.webp", "image/png"},
		{"无损带透明", "lossless-alpha-800.webp", "image/webp"},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := readTestdata(t, c.file)
			out, mime, w, h, err := normalizeCover(src, c.mime)
			if err != nil || mime != "image/webp" || !bytes.Equal(out, src) || w != 800 || h != 800 {
				t.Fatalf("应原字节放行并标 image/webp，got %q %d 字节 %dx%d err=%v", mime, len(out), w, h, err)
			}
		})
	}
}

// 读得出头、解不出的 webp 原样退回：截断的有损图（帧头完整、数据只剩一半）；只有 VP8X、没有图像块的（动图的形状，
// image 解码器不支持）。原字节、原 mime。
//
// 变异自证：解码失败那一支改成照常往下走，「有损截断」一例在缩放处 panic 而红（panic 中止了其后一例）。
func TestCoverWebPUndecodableAsIs(t *testing.T) {
	lossy := readTestdata(t, "lossy-1000x600.webp")
	for _, c := range []struct {
		name string
		src  []byte
	}{
		{"有损截断", lossy[:len(lossy)/2]},
		{"只有 VP8X", webpFile(webpChunk("VP8X", vp8xHead(320, 240, false)), webpChunk("ANIM", make([]byte, 6)))},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, format, err := image.DecodeConfig(bytes.NewReader(c.src)); err != nil || format != "webp" {
				t.Fatalf("前置：头部应读得出 webp，got %q %v", format, err)
			}
			assertAsIs(t, c.src, "image/webp")
		})
	}
}

// VP8X 画布写 1×1、图像块是 1000×600 的 webp：头部读出的是画布尺寸，尺寸上限与内存估算都按它算；真去解码时
// x/image/webp 先核对图像块尺寸与画布一致（VP8 与 VP8L 两支都核对），不一致即报格式错误、不分配像素，于是原样退回。
// 这条兜住「小画布、大位流」绕过预算，靠的是依赖的行为，本例把它钉住：升级 x/image 后若不再核对，本例红。
//
// 变异自证：-overlay 不能替换模块缓存里的文件，改为把 x/image 复制一份、删去 webp/decode.go 里两处尺寸核对，以 -modfile
// 指向一份 replace 到该副本的 go.mod 跑本例，两例都被解码、缩放成 PNG 而红（「应原样退回并报错，err 为 nil」）。
func TestCoverWebPCanvasMismatchAsIs(t *testing.T) {
	for _, c := range []struct{ name, file string }{
		{"有损", "lossy-1000x600.webp"},
		{"无损", "lossless-1000x600.webp"},
	} {
		t.Run(c.name, func(t *testing.T) {
			chunk := readTestdata(t, c.file)[12:] // RIFF 头之后的图像块
			src := webpFile(webpChunk("VP8X", vp8xHead(1, 1, false)), chunk)
			if cfg, format, err := image.DecodeConfig(bytes.NewReader(src)); err != nil || format != "webp" || cfg.Width != 1 || cfg.Height != 1 {
				t.Fatalf("前置：头部应读出 1×1 的 webp，got %q %v %v", format, cfg, err)
			}
			if n := allocBytes(func() { assertAsIs(t, src, "image/webp") }); n > 1<<20 {
				t.Fatalf("应在分配像素之前退回，got 分配 %d 字节", n)
			}
		})
	}
}

// 夹具自检：各 webp 解出的类型与尺寸是文件头注释里写的那样（有损为 YCbCr、无损为 NRGBA、有损加透明为 NYCbCrA）。
func TestCoverWebPFixtures(t *testing.T) {
	for _, c := range []struct {
		file string
		w, h int
		want string
	}{
		{"lossy-1000x600.webp", 1000, 600, "*image.YCbCr"},
		{"lossless-1000x600.webp", 1000, 600, "*image.NRGBA"},
		{"lossy-alpha-1000x600.webp", 1000, 600, "*image.NYCbCrA"},
		{"lossy-800.webp", 800, 800, "*image.YCbCr"},
		{"lossless-alpha-800.webp", 800, 800, "*image.NRGBA"},
		{"lossless-opaque-800.webp", 800, 800, "*image.NRGBA"},
	} {
		img, format, err := image.Decode(bytes.NewReader(readTestdata(t, c.file)))
		if err != nil || format != "webp" {
			t.Fatalf("%s: %q %v", c.file, format, err)
		}
		if got := typeName(img); got != c.want || img.Bounds().Dx() != c.w || img.Bounds().Dy() != c.h {
			t.Fatalf("%s: 应为 %s %dx%d，got %s %v", c.file, c.want, c.w, c.h, got, img.Bounds())
		}
	}
}
