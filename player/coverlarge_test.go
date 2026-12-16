package player

// 本文件只测单边超过 3200 的封面（issue #299）：解码前的那条警告、按图片头估算的峰值内存与 350 MB 的预算、
// 宽高都超过 3200 时先做的盒式平均，以及历城音乐广播台标那种 8192×8192 基线 4:2:0 JPEG 能解码缩放到 800×800。
//
// 变异自证（均实测，逐条记在各用例注释里）。

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"math"
	"strings"
	"testing"
)

// logLines 返回日志里以 prefix 开头（模块与图标，如「[Cover] [!]」）的各行。
func logLines(out, prefix string) []string {
	var got []string
	for _, l := range strings.Split(out, "\n") {
		if i := strings.Index(l, prefix); i >= 0 {
			got = append(got, l[i:])
		}
	}
	return got
}

// 单边超过 3200 才在解码前打一条 Warn，写明播放器名、原图宽高、3200 与缩放后的尺寸（issue #302），有封面地址的写上
// 地址；每次规范化至多一条 Warn：超过 8192、估算内存超预算的不解码，只有原样退回的那一条（同样带地址）；解码前已警告过、
// 随后解码失败的，失败那条记 Detail。日志随界面语言翻译（测试在中文下跑），故只按图标前缀、尺寸、数字与地址认。
//
// 变异自证：阈值改成 `>= coverWarnSide`，两个「不警告」例红；不调用解码前的回调，五个解码前该警告的例红；
// 解码后的失败不降为 Detail（照打 Warn），「解码失败」一例红（两条 Warn）；警告与原样退回那条都不带地址，带地址的
// 六例红；回调挪到估算之前，「估算超预算」一例红（原样退回那条降为 Detail）；硬上限改回 3200，「解码失败」一例红；
// 警告里缩放后的尺寸写死为 800x800，3201x10、10x3201、8192x10、「没有地址」四例红（实测）。
func TestCoverLargeWarn(t *testing.T) {
	const url = "https://img.test/logo.jpeg"
	cases := []struct {
		name, player, url string
		src               []byte
		large, to         string // 解码前那条警告里的原图「宽x高」与缩放后的「宽x高」，空即不该有
		asIs              bool   // 原样退回（那一条 Warn 或 Detail 带地址）
		failDetail        bool   // 原样退回记为 Detail（解码前已警告过）
	}{
		{"3200x3200 不警告", "Test", url, photoJPEG(t, 3200, 3200), "", "", false, false},
		{"3200x1 不警告", "Test", url, photoJPEG(t, 3200, 1), "", "", false, false},
		{"3201x10", "Test", url, photoJPEG(t, 3201, 10), "3201x10", "800x2", false, false},
		{"10x3201", "Test", url, photoJPEG(t, 10, 3201), "10x3201", "2x800", false, false},
		{"8192x10", "Test", url, photoJPEG(t, 8192, 10), "8192x10", "800x1", false, false},
		{"没有地址", "AppleMusic", "", photoJPEG(t, 3201, 10), "3201x10", "800x2", false, false},
		{"8193x10 超上限", "Test", url, photoJPEG(t, 8193, 10), "", "", true, false},
		{"估算超预算", "Test", url, progressive420(8192, 8192), "", "", true, false},
		{"解码失败", "Test", url, withSOFSize(t, photoJPEG(t, 16, 16), 4000, 4000), "4000x4000", "800x800", true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			buf := captureCoverLog(t)
			coverDataURIWithOutcome(c.player, c.url, c.src, "image/jpeg")
			warns, details := logLines(buf.String(), "[Cover] [!]"), logLines(buf.String(), "[Cover] [+]")
			want := 0
			if c.large != "" {
				want++
			}
			if c.asIs && !c.failDetail {
				want++
			}
			if len(warns) != want {
				t.Fatalf("应有 %d 条 Warn，got %q", want, warns)
			}
			if c.large != "" {
				w := warns[0]
				if !strings.Contains(w, "["+c.player+"]") || !strings.Contains(w, c.large) || !strings.Contains(w, "3200") {
					t.Fatalf("警告应含播放器名、%s 与 3200，got %q", c.large, w)
				}
				at := ""
				if c.url != "" {
					at = ": " + c.url
				}
				if !strings.HasSuffix(w, " "+c.to+at) {
					t.Fatalf("警告应以缩放后的尺寸 %s（及地址）结尾，got %q", c.to, w)
				}
				if c.url != "" && !strings.HasSuffix(w, ": "+c.url) {
					t.Fatalf("警告应以地址结尾，got %q", w)
				}
				if c.url == "" && strings.Contains(w, "http") {
					t.Fatalf("没有地址时只写播放器名，got %q", w)
				}
			}
			var failLines []string // 以地址结尾的 Detail：只有解码前已警告过、随后失败的才有
			for _, l := range details {
				if c.url != "" && strings.HasSuffix(l, ": "+c.url) {
					failLines = append(failLines, l)
				}
			}
			if (len(failLines) > 0) != c.failDetail {
				t.Fatalf("原样退回记 Detail 应为 %v，got %q", c.failDetail, failLines)
			}
			if c.asIs {
				lines := warns
				if c.failDetail {
					lines = failLines
				}
				if len(lines) == 0 {
					t.Fatal("应有原样退回的那一条")
				}
				if l := lines[len(lines)-1]; !strings.HasSuffix(l, ": "+c.url) || !strings.Contains(l, "[Test]") {
					t.Fatalf("原样退回那条应带播放器名并以地址结尾，got %q", l)
				}
			}
		})
	}
}

// 估算超过 350 MB 的不解码，原样退回，失败原因为 memory_budget_exceeded，错误里写明是估算的内存与上限：渐进式 JPEG
// 的系数数组（每块 256 字节）、16 位与 Adam7 的 PNG、webp 的无损与透明通道都按头部算进去。只有头的夹具若真去
// 解码，要按头部尺寸分配数百 MB；断言分配量小于 8 MB，证明在解码前拦下。
//
// 变异自证：删掉估算那一步（预算放大 100 倍），九例都进入解码、分配量过门槛而红（渐进式 4:4:4 一例分配约 1.2 GB）；
// 渐进式不计系数数组，三个渐进式例红；PNG 的 Adam7 不加倍，Adam7 一例红；webp 的无损按 4 字节/像素算，无损一例红；
// 预算放大一倍，渐进式 4:2:0、渐进式灰度、Adam7、无损 webp、只有 VP8X 五例红（另四例估算超过 700 MB，仍拦下）。
func TestCoverMemoryBudget(t *testing.T) {
	for _, c := range []struct {
		name string
		src  []byte
	}{
		{"渐进式 4:2:0 8192²", progressive420(8192, 8192)},
		{"渐进式 4:4:4 8192²", progressiveYCC444(8192, 8192)},
		{"渐进式灰度 8192²", progressiveGray(8192, 8192, 1, 0)},
		{"16 位 RGBA PNG 8192²", pngHead(8192, 8192, 16, 6, 0)},
		{"16 位灰度加透明 PNG 8192²", pngHead(8192, 8192, 16, 4, 0)},
		{"8 位 RGBA Adam7 PNG 8192²", pngHead(8192, 8192, 8, 6, 1)},
		{"无损 webp 8192²", webpFile(webpChunk("VP8L", vp8lHead(8192, 8192)))},
		{"有损加压缩透明通道 webp 8192²", webpFile(webpChunk("VP8X", vp8xHead(8192, 8192, true)), webpChunk("ALPH", []byte{1}), webpChunk("VP8 ", vp8Frame(8192, 8192)))},
		{"只有 VP8X 的 webp 8192²", webpFile(webpChunk("VP8X", vp8xHead(8192, 8192, false)))},
	} {
		t.Run(c.name, func(t *testing.T) {
			if cfg, _, err := image.DecodeConfig(bytes.NewReader(c.src)); err != nil || cfg.Width != 8192 || cfg.Height != 8192 {
				t.Fatalf("前置：头部应读得出 8192²，got %v %v", cfg, err)
			}
			var reason string
			var err error
			n := allocBytes(func() { _, _, _, _, reason, err = normalizeCoverWithReason(c.src, "image/png", nil) })
			if reason != "memory_budget_exceeded" || err == nil || !strings.Contains(err.Error(), "350") {
				t.Fatalf("应按估算的内存拦下，got reason %q err %v", reason, err)
			}
			assertAsIs(t, c.src, "image/png")
			if n > 8<<20 {
				t.Fatalf("不应进入解码，got 分配 %d 字节", n)
			}
		})
	}
}

// 历城音乐广播台标的形态（8192×8192 基线 4:2:0，见 issue #299 抽样）在预算内，解码并经盒式平均缩到 800×800 的 PNG。
// 分配量：源图 100.7 MB、盒式平均的中间图 1365² 7.5 MB、缩放缓冲 34.9 MB、画布与 PNG 编码数 MB，合计约 148 MB；
// 不做盒式平均时缩放缓冲为 210 MB、合计约 315 MB。断言分配量小于 200 MB。
//
// 变异自证：规范化时不做盒式平均（估算照旧），分配量约 315 MB 而红；硬上限改成 `>= coverMaxSide` 或改回 3200，原样退回而红；
// 盒式平均之后的源矩形不更新，红。
func TestCoverLichengShape(t *testing.T) {
	skipUnderRace(t)
	src := baseline420(8192, 8192)
	var out []byte
	var err error
	n := allocBytes(func() { out, _, _, _, err = normalizeCover(src, "image/jpeg") })
	if err != nil {
		t.Fatalf("应解码缩放，got %v", err)
	}
	if format, w, h := decodeSize(t, out); format != "png" || w != coverSide || h != coverSide {
		t.Fatalf("输出应为 800×800 的 PNG，got %s %dx%d", format, w, h)
	}
	if n > 200e6 {
		t.Fatalf("分配量应约 148 MB（盒式平均之后），got %d", n)
	}
}

// coverSrcOf 按头部推出的解码分配量与是否走快速路径，全部手算（各取 1000×600 的头）：
//   - JPEG：图像平面每块 64 字节，渐进式另加系数数组每块 256 字节；块数 = MCU 数 × 各分量 h×v 之和，MCU 按 Y 的
//     采样因子取整（单分量时 image/jpeg 按 1×1 算，与头里写的无关）。灰度解出 Gray，不走快速路径。分量 id 为 R、G、B
//     或 Adobe 段色彩变换为 0 的，image/jpeg 再转成 RGBA，另加 4 字节/像素；变换为 1（YCbCr）的不加。
//   - PNG：按解出的类型计每像素字节（灰度 1、16 位灰度 2、调色板 1、RGBA 与 NRGBA 4、16 位 8），灰度与 RGB 带 tRNS 时
//     解出 NRGBA（64 位）；Adam7 加倍（各遍的临时图）。位深小于 8 的灰度与调色板仍是 1 字节。
//   - webp：有损按宽高各取整到 16 的 4:2:0 计 1.5 字节/像素；透明通道未压缩 1 字节/像素、无损压缩 7 字节/像素；
//     无损 6 字节/像素；没有图像块的按 7 字节/像素。块数据长度为奇数时有补齐字节。
//
// 变异自证：单分量按头里的采样因子算，「灰度头写 2×2」红；渐进式不加系数数组，三个渐进式例红；忽略 tRNS，「灰度加
// tRNS」「16 位灰度加 tRNS」两例红（RGB 与调色板带 tRNS 的每像素字节不变）；按位深算每像素字节（depth/8），「4 位灰度」
// 「16 位灰度」「4 位调色板加 tRNS」三例红；Adam7 不加倍，Adam7 例红；webp 块长不按奇数补齐，「VP8 前有奇数长的块」与
// 两个透明通道例（ALPH 数据长 1）共三例红；ALPH 不看压缩方式，压缩那例红；RGB 不加 RGBA（#299 验收补的修复之前的
// 写法），「分量为 R、G、B」「Adobe 段变换为 0」两例红；Adobe 段不看变换值，「变换为 1」例红；Adobe 段只找到 SOF 之后
// 第一个 FF DA 为止（代码审查第 1 轮之前的写法），「注释段里有假扫描标记」「Adobe 段在第一个扫描之后」两例红。
func TestCoverSrcEstimate(t *testing.T) {
	const w, h = 1000, 600
	// 没有 JFIF 段时 image/jpeg 的 DecodeConfig 读到 SOS 才返回，故帧头后接一个扫描头。
	jp := func(sof byte, comps ...jpegComp) []byte {
		return append(jpegHead(sof, w, h, comps), jpegSOS([]byte{1}, 0, 0, 0)...)
	}
	yc := func(y byte) []jpegComp { return []jpegComp{{1, y}, {2, 0x11}, {3, 0x11}} }
	rgb := []jpegComp{{'R', 0x11}, {'G', 0x11}, {'B', 0x11}}
	plte := pngChunk("PLTE", []byte{0, 0, 0, 9, 9, 9})
	trns := func(n int) []byte { return pngChunk("tRNS", make([]byte, n)) }
	vp8 := webpChunk("VP8 ", vp8Frame(w, h))
	cases := []struct {
		name, format string
		src          []byte
		want         coverSrc
	}{
		{"JPEG 灰度", "jpeg", jp(0xC0, jpegComp{1, 0x11}), coverSrc{600_000, false}},
		{"JPEG 灰度头写 2×2", "jpeg", jp(0xC0, jpegComp{1, 0x22}), coverSrc{600_000, false}},
		{"JPEG 渐进式灰度", "jpeg", jp(0xC2, jpegComp{1, 0x11}), coverSrc{3_000_000, false}},
		{"JPEG 4:2:0", "jpeg", jp(0xC0, yc(0x22)...), coverSrc{919_296, true}},
		{"JPEG 渐进式 4:2:0", "jpeg", jp(0xC2, yc(0x22)...), coverSrc{4_596_480, true}},
		{"JPEG 4:4:4", "jpeg", jp(0xC0, yc(0x11)...), coverSrc{1_800_000, true}},
		{"JPEG 渐进式 4:4:4", "jpeg", jp(0xC2, yc(0x11)...), coverSrc{9_000_000, true}},
		{"JPEG 4:2:2", "jpeg", jp(0xC0, yc(0x21)...), coverSrc{1_209_600, true}},
		{"JPEG 4:4:0", "jpeg", jp(0xC0, yc(0x12)...), coverSrc{1_216_000, true}},
		{"JPEG 4:1:1", "jpeg", jp(0xC0, yc(0x41)...), coverSrc{921_600, true}},
		{"JPEG 分量为 R、G、B", "jpeg", jp(0xC0, rgb...), coverSrc{4_200_000, true}},
		{"JPEG Adobe 段变换为 0", "jpeg", withAdobe(jp(0xC0, yc(0x11)...), 0), coverSrc{4_200_000, true}},
		{"JPEG Adobe 段变换为 1", "jpeg", withAdobe(jp(0xC0, yc(0x11)...), 1), coverSrc{1_800_000, true}},
		{"JPEG 注释段里有假扫描标记，其后是 Adobe 段", "jpeg", fakeSOSThenAdobe(jpegHead(0xC0, w, h, yc(0x11)), jpegSOS([]byte{1}, 0, 0, 0)), coverSrc{4_200_000, true}},
		{"JPEG Adobe 段在第一个扫描之后", "jpeg", append(jp(0xC0, yc(0x11)...), adobeSeg(0)...), coverSrc{4_200_000, true}},
		{"PNG 灰度", "png", pngHead(w, h, 8, 0, 0), coverSrc{600_000, false}},
		{"PNG 4 位灰度", "png", pngHead(w, h, 4, 0, 0), coverSrc{600_000, false}},
		{"PNG 灰度加 tRNS", "png", pngHead(w, h, 8, 0, 0, trns(2)), coverSrc{2_400_000, true}},
		{"PNG 16 位灰度", "png", pngHead(w, h, 16, 0, 0), coverSrc{1_200_000, false}},
		{"PNG 16 位灰度加 tRNS", "png", pngHead(w, h, 16, 0, 0, trns(2)), coverSrc{4_800_000, false}},
		{"PNG RGB", "png", pngHead(w, h, 8, 2, 0), coverSrc{2_400_000, true}},
		{"PNG RGB 加 tRNS", "png", pngHead(w, h, 8, 2, 0, trns(6)), coverSrc{2_400_000, true}},
		{"PNG 16 位 RGB", "png", pngHead(w, h, 16, 2, 0), coverSrc{4_800_000, false}},
		{"PNG 调色板", "png", pngHead(w, h, 8, 3, 0, plte), coverSrc{600_000, false}},
		{"PNG 4 位调色板加 tRNS", "png", pngHead(w, h, 4, 3, 0, plte, trns(1)), coverSrc{600_000, false}},
		{"PNG 灰度加透明", "png", pngHead(w, h, 8, 4, 0), coverSrc{2_400_000, true}},
		{"PNG 16 位灰度加透明", "png", pngHead(w, h, 16, 4, 0), coverSrc{4_800_000, false}},
		{"PNG RGBA", "png", pngHead(w, h, 8, 6, 0), coverSrc{2_400_000, true}},
		{"PNG 16 位 RGBA", "png", pngHead(w, h, 16, 6, 0), coverSrc{4_800_000, false}},
		{"PNG RGBA Adam7", "png", pngHead(w, h, 8, 6, 1), coverSrc{4_800_000, true}},
		{"webp 有损", "webp", webpFile(vp8), coverSrc{919_296, true}},
		{"webp 扩展格式有损", "webp", webpFile(webpChunk("VP8X", vp8xHead(w, h, false)), vp8), coverSrc{919_296, true}},
		{"webp VP8 前有奇数长的块", "webp", webpFile(webpChunk("VP8X", vp8xHead(w, h, false)), webpChunk("ICCP", []byte{1, 2, 3}), vp8), coverSrc{919_296, true}},
		{"webp 有损加未压缩透明通道", "webp", webpFile(webpChunk("VP8X", vp8xHead(w, h, true)), webpChunk("ALPH", []byte{0}), vp8), coverSrc{1_519_296, false}},
		{"webp 有损加压缩透明通道", "webp", webpFile(webpChunk("VP8X", vp8xHead(w, h, true)), webpChunk("ALPH", []byte{1}), vp8), coverSrc{5_119_296, false}},
		{"webp 无损", "webp", webpFile(webpChunk("VP8L", vp8lHead(w, h))), coverSrc{3_600_000, true}},
		{"webp 扩展格式无损", "webp", webpFile(webpChunk("VP8X", vp8xHead(w, h, true)), webpChunk("VP8L", vp8lHead(w, h))), coverSrc{3_600_000, true}},
		{"webp 没有图像块", "webp", webpFile(webpChunk("VP8X", vp8xHead(w, h, false)), webpChunk("ANIM", make([]byte, 6))), coverSrc{4_200_000, false}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if cfg, format, err := image.DecodeConfig(bytes.NewReader(c.src)); err != nil || format != c.format || cfg.Width != w || cfg.Height != h {
				t.Fatalf("前置：头部应读得出 %s %dx%d，got %q %v %v", c.format, w, h, format, cfg, err)
			}
			if got := coverSrcOf(c.src, c.format, w, h); got != c.want {
				t.Fatalf("got %+v，期望 %+v", got, c.want)
			}
		})
	}
}

// coverSrcOf 与解码器的实际行为对照：各形态真解码一次，快速路径的判断要与解出的类型（YCbCr、RGBA、NRGBA）一致；
// 按头部估的解码分配量不得少于实际分配（runtime 计的累计分配，含解码器自身的缓冲，给 256 KB 余量），也不得多出一倍以上。
//
// 变异自证：PNG 的 tRNS 不改变解出类型（灰度加 tRNS 仍判为 Gray），「灰度加 tRNS」一例红；webp 无损按 4 字节/像素算，
// 两个用了调色板变换的无损 800² 例的分配量红；渐进式不计系数数组，两个渐进式例的分配量红；Adam7 不加倍，Adam7 例红；
// ALPH 不看压缩方式，「webp 有损加透明」例红；RGB 不加 RGBA，「分量为 R、G、B」「Adobe 段变换为 0」两例的分配量红
// （实际 4,220,624 字节、估 1,800,000）；不认 R、G、B 分量 id，「分量为 R、G、B」例红；Adobe 段只找到 SOF 之后第一个
// FF DA 为止，「注释段里有假扫描标记」例的分配量红。
func TestCoverSrcMatchesDecoder(t *testing.T) {
	gray := image.NewGray(image.Rect(0, 0, 1000, 600))
	cases := []struct {
		name, format string
		src          []byte
	}{
		{"JPEG 灰度", "jpeg", encodeJPEG(t, gray, 90)},
		{"JPEG 4:2:0（image/jpeg 编码）", "jpeg", photoJPEG(t, 1000, 600)},
		{"JPEG 4:2:0 基线", "jpeg", baseline420(1000, 600)},
		{"JPEG 4:4:4 基线", "jpeg", repeatedBaseline(1000, 600, 1)},
		{"JPEG 渐进式 4:2:0", "jpeg", progressive420(1000, 600)},
		{"JPEG 渐进式 4:4:4", "jpeg", progressiveYCC444(1000, 600)},
		{"JPEG 分量为 R、G、B", "jpeg", baselineScans(1000, 600, []jpegComp{{'R', 0x11}, {'G', 0x11}, {'B', 0x11}}, []byte{'R', 'G', 'B'})},
		{"JPEG Adobe 段变换为 0", "jpeg", withAdobe(repeatedBaseline(1000, 600, 1), 0)},
		{"JPEG 注释段里有假扫描标记，其后是 Adobe 段", "jpeg", func() []byte {
			full, head := repeatedBaseline(1000, 600, 1), jpegHead(0xC0, 1000, 600, yccComps)
			return fakeSOSThenAdobe(full[:len(head):len(head)], full[len(head):])
		}()},
		{"PNG 灰度", "png", zeroPNG(t, 1000, 600, 8, 0)},
		{"PNG 灰度加 tRNS", "png", zeroPNG(t, 1000, 600, 8, 0, pngChunk("tRNS", []byte{0, 0}))},
		{"PNG 16 位灰度", "png", zeroPNG(t, 1000, 600, 16, 0)},
		{"PNG RGB", "png", zeroPNG(t, 1000, 600, 8, 2)},
		{"PNG RGB 加 tRNS", "png", zeroPNG(t, 1000, 600, 8, 2, pngChunk("tRNS", make([]byte, 6)))},
		{"PNG 16 位 RGB", "png", zeroPNG(t, 1000, 600, 16, 2)},
		{"PNG 调色板", "png", zeroPNG(t, 1000, 600, 8, 3, pngChunk("PLTE", []byte{1, 2, 3}))},
		{"PNG 灰度加透明", "png", zeroPNG(t, 1000, 600, 8, 4)},
		{"PNG RGBA", "png", zeroPNG(t, 1000, 600, 8, 6)},
		{"PNG 16 位 RGBA", "png", zeroPNG(t, 1000, 600, 16, 6)},
		{"PNG RGBA Adam7", "png", adam7PNG(t, image.NewNRGBA(image.Rect(0, 0, 1000, 600)))},
		{"webp 有损", "webp", readTestdata(t, "lossy-1000x600.webp")},
		{"webp 无损", "webp", readTestdata(t, "lossless-1000x600.webp")},
		{"webp 有损加透明", "webp", readTestdata(t, "lossy-alpha-1000x600.webp")},
		{"webp 无损带透明 800²（调色板变换）", "webp", readTestdata(t, "lossless-alpha-800.webp")},
		{"webp 无损不透明 800²（调色板变换）", "webp", readTestdata(t, "lossless-opaque-800.webp")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, format, err := image.DecodeConfig(bytes.NewReader(c.src))
			if err != nil || format != c.format {
				t.Fatalf("前置：%q %v", format, err)
			}
			est := coverSrcOf(c.src, format, cfg.Width, cfg.Height)
			var img image.Image
			n := allocBytes(func() { img, _, err = image.Decode(bytes.NewReader(c.src)) })
			if err != nil {
				t.Fatal(err)
			}
			var fast bool
			switch img.(type) {
			case *image.YCbCr, *image.RGBA, *image.NRGBA:
				fast = true
			}
			if est.fast != fast {
				t.Fatalf("解出 %s：快速路径 %v，按头部估为 %v", typeName(img), fast, est.fast)
			}
			if est.decode+256<<10 < int64(n) || est.decode > 2*int64(n)+256<<10 {
				t.Fatalf("解码实际分配 %d 字节，按头部估为 %d", n, est.decode)
			}
			t.Logf("%s：实际分配 %d，估 %d", typeName(img), n, est.decode)
		})
	}
}

// coverPeak 的手算值与 8192² 各形态对 350 MB 预算的判定。缩放缓冲为「输出宽 × 源高 × 32」，画布与 PNG 编码合计按
// 两张 800² 画布（5,120,000）计，是上界（issue #302 起画布即输出矩形，非正方形的小于 800²）。历城台标（基线 4:2:0、3,067,363 字节）：输入 3,067,363 + 源图 100,663,296 + 中间图
// 1365²×4 = 7,452,900 + 缩放缓冲 800×1365×32 = 34,944,000 + 5,120,000 = 151,247,559。
//
// 变异自证：盒式平均不看快速路径（一律按缩小后算），「8192² 不走快速路径」与「有损加未压缩透明通道 webp」的判定两例红；
// 盒式平均之后的缓冲仍按原高算，历城、3201²、8192×4000、4000×8192 与基线 4:4:4、8 位 RGB PNG 的判定六例红；缓冲宽
// 取 800 而不取输出宽，「10×8192」「4000×8192」两例红；输入字节不计，历城与「8192² 不走快速路径」两例红；盒式平均的
// 条件改看长边（短边不超过 3200 的也做），「8192×10」「10×8192」两例红。
func TestCoverPeak(t *testing.T) {
	const li, canvas = 100_663_296, 5_120_000 // 8192² 基线 4:2:0 的源图；画布与 PNG 编码
	for _, c := range []struct {
		name  string
		src   coverSrc
		inLen int
		w, h  int
		want  int64
	}{
		{"历城台标", coverSrc{li, true}, 3_067_363, 8192, 8192, 151_247_559},
		{"8192² 不走快速路径", coverSrc{li, false}, 3_067_363, 8192, 8192, 3_067_363 + li + 209_715_200 + canvas},
		{"3200² 不做盒式平均", coverSrc{1000, true}, 0, 3200, 3200, 1000 + 81_920_000 + canvas},
		{"3201² 三倍盒式平均", coverSrc{1000, true}, 0, 3201, 3201, 1000 + 1067*1067*4 + 800*1067*32 + canvas},
		{"8192×10 短边不超过 3200 不做", coverSrc{1000, true}, 0, 8192, 10, 1000 + 800*10*32 + canvas},
		{"10×8192 缓冲宽为输出宽 1", coverSrc{1000, true}, 0, 10, 8192, 1000 + 1*8192*32 + canvas},
		{"8192×4000", coverSrc{1000, true}, 0, 8192, 4000, 1000 + 1365*666*4 + 800*666*32 + canvas},
		{"4000×8192", coverSrc{1000, true}, 0, 4000, 8192, 1000 + 666*1365*4 + 391*1365*32 + canvas},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := coverPeak(c.src, c.inLen, c.w, c.h); got != c.want {
				t.Fatalf("got %d，期望 %d", got, c.want)
			}
		})
	}
	const s = 8192
	for _, c := range []struct {
		name   string
		format string
		src    []byte
		within bool
	}{
		{"基线 4:2:0（历城）", "jpeg", jpegHead(0xC0, s, s, []jpegComp{{1, 0x22}, {2, 0x11}, {3, 0x11}}), true},
		{"基线 4:4:4", "jpeg", jpegHead(0xC0, s, s, yccComps), true},
		{"基线灰度（不走快速路径）", "jpeg", jpegHead(0xC0, s, s, grayComp), true},
		{"渐进式 4:2:0", "jpeg", jpegHead(0xC2, s, s, []jpegComp{{1, 0x22}, {2, 0x11}, {3, 0x11}}), false},
		{"8 位 RGB PNG", "png", pngHead(s, s, 8, 2, 0), true},
		{"16 位灰度 PNG（估 349.05 MB）", "png", pngHead(s, s, 16, 0, 0), true},
		{"8 位 RGBA Adam7 PNG", "png", pngHead(s, s, 8, 6, 1), false},
		{"有损 webp", "webp", webpFile(webpChunk("VP8 ", vp8Frame(s, s))), true},
		{"有损加未压缩透明通道 webp", "webp", webpFile(webpChunk("VP8X", vp8xHead(s, s, true)), webpChunk("ALPH", []byte{0}), webpChunk("VP8 ", vp8Frame(s, s))), false},
		{"无损 webp", "webp", webpFile(webpChunk("VP8L", vp8lHead(s, s))), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			need := coverPeak(coverSrcOf(c.src, c.format, s, s), len(c.src), s, s)
			if (need <= coverMemBudget) != c.within {
				t.Fatalf("估算 %d 字节，应在预算内：%v", need, c.within)
			}
		})
	}
}

// 盒式平均的倍数：宽或高不超过 3200 的不做，都超过的取 ⌈长边 / 1600⌉；平均后长边在 1067～1600 之间，宽高都不小于
// 它们在输出里的边长（不放大）。
//
// 变异自证：阈值改成 `< coverWarnSide`（3200 也做），3200²、8192×3200 两例红；条件改看长边，8192×10、10×8192、8192×3200
// 三例红；改成向下取整，3201²、4801²、6401²、8192²、8192×3201、3201×8192 六例红；倍数按短边算，8192×3201、3201×8192 两例红。
func TestCoverBoxFactor(t *testing.T) {
	for _, c := range [][3]int{{1, 1, 1}, {1600, 1600, 1}, {3200, 3200, 1}, {3201, 3201, 3}, {4800, 4800, 3}, {4801, 4801, 4},
		{6400, 6400, 4}, {6401, 6401, 5}, {8192, 8192, 6}, {8192, 10, 1}, {10, 8192, 1}, {8192, 3200, 1}, {8192, 3201, 6}, {3201, 8192, 6}} {
		w, h, want := c[0], c[1], c[2]
		t.Run(fmt.Sprintf("%dx%d", w, h), func(t *testing.T) {
			k := coverBoxFactor(w, h)
			if k != want {
				t.Fatalf("coverBoxFactor(%d, %d) = %d，期望 %d", w, h, k, want)
			}
			if fit := coverFit(w, h); k > 1 && (max(w, h)/k < 1067 || max(w, h)/k > coverBoxSide || w/k < fit.Dx() || h/k < fit.Dy()) {
				t.Fatalf("%dx%d 缩小后为 %dx%d，长边应在 1067～1600、不小于输出 %v", w, h, w/k, h/k, fit)
			}
		})
	}
}

// boxOracle 用 At 取色、在预乘的 16 位 RGBA 上做 k×k 平均，作对照（与 coverShrink 的写法无关）。
func boxOracle(img image.Image, x0, y0, k int) [4]int {
	var s [4]int
	for y := y0; y < y0+k; y++ {
		for x := x0; x < x0+k; x++ {
			r, g, b, a := img.At(x, y).RGBA()
			s[0], s[1], s[2], s[3] = s[0]+int(r>>8), s[1]+int(g>>8), s[2]+int(b>>8), s[3]+int(a>>8)
		}
	}
	for i := range s {
		s[i] = (s[i] + k*k/2) / (k * k)
	}
	return s
}

// coverShrink 逐块对照 boxOracle：YCbCr 的 4:4:4、4:2:2、4:2:0（容差 3：先平均再转色与先转色再平均的取整差别；
// 取值避开转色时的截断）、RGBA（容差 0）、NRGBA（容差 1：预乘的取整）；宽高不同的矩形；宽或高不是倍数的，多出的
// 两端均分裁去；矩形的 Min 非零。NRGBA 必须先预乘再平均：一块里两个不透明红、两个全透明绿，平均是半透明的红
// （预乘后 G 为 0），不预乘会混进绿色。Gray 等其余类型返回 nil。
//
// 变异自证：NRGBA 不预乘（颜色直接平均），「半透明混合」与 NRGBA 例红；YCbCr 的色度按 YOffset 取，4:2:2 一例越界 panic
// 而红；起点不居中（取左上），「8×7」与「8×8」三例红；忘了加 Min，「Min 非零」例越界 panic 而红；平均不四舍五入（截断），
// RGBA、9×6、8×7、8×8（RGBA）、Min 非零五例红；输出高按宽算（当作正方形），「9×6」一例越界 panic 而红。
func TestCoverShrink(t *testing.T) {
	ycc := func(r image.YCbCrSubsampleRatio, w, h int) *image.YCbCr {
		img := image.NewYCbCr(image.Rect(0, 0, w, h), r)
		for i := range img.Y {
			img.Y[i] = uint8(60 + i*37%131)
		}
		for i := range img.Cb {
			img.Cb[i], img.Cr[i] = uint8(100+i*13%57), uint8(156-i*7%57)
		}
		return img
	}
	rgba := image.NewRGBA(image.Rect(0, 0, 9, 9))
	for i := range rgba.Pix {
		rgba.Pix[i] = uint8(i * 29 % 256)
	}
	for i := 3; i < len(rgba.Pix); i += 4 { // 预乘：颜色分量不超过 alpha
		rgba.Pix[i] = 255
	}
	nrgba := fillNRGBA(9, 9, func(x, y int) color.NRGBA {
		return color.NRGBA{uint8(x * 28), uint8(y * 28), uint8((x + y) * 14), uint8(40 + (x*y*13)%215)}
	})
	mix := fillNRGBA(2, 2, func(x, y int) color.NRGBA {
		if x == 0 {
			return color.NRGBA{255, 0, 0, 255}
		}
		return color.NRGBA{0, 255, 0, 0}
	})
	sub := photoImage(20, 20, 40).SubImage(image.Rect(5, 7, 14, 16))
	cases := []struct {
		name        string
		img         image.Image
		k           int
		x0, y0, tol int // 源图里第一块的左上角（相对 Bounds().Min）
	}{
		{"YCbCr 4:4:4", ycc(image.YCbCrSubsampleRatio444, 9, 9), 3, 0, 0, 3},
		{"YCbCr 4:2:2", ycc(image.YCbCrSubsampleRatio422, 9, 9), 3, 0, 0, 3},
		{"YCbCr 4:2:0", ycc(image.YCbCrSubsampleRatio420, 9, 9), 3, 0, 0, 3},
		{"RGBA", rgba, 3, 0, 0, 0},
		{"NRGBA", nrgba, 3, 0, 0, 1},
		{"半透明混合", mix, 2, 0, 0, 1},
		{"宽高不同 9×6（RGBA）", rgba.SubImage(image.Rect(0, 0, 9, 6)), 3, 0, 0, 0},
		{"宽高不同 6×9（YCbCr 4:2:0）", ycc(image.YCbCrSubsampleRatio420, 6, 9), 3, 0, 0, 3},
		{"8×7 倍数 3（RGBA）", rgba.SubImage(image.Rect(0, 0, 8, 7)), 3, 1, 0, 0},
		{"8×8 倍数 3（RGBA）", rgba.SubImage(image.Rect(0, 0, 8, 8)), 3, 1, 1, 0},
		{"8×8 倍数 3（YCbCr 4:2:0）", ycc(image.YCbCrSubsampleRatio420, 8, 8), 3, 1, 1, 3},
		{"Min 非零", sub, 3, 0, 0, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := c.img.Bounds()
			out := coverShrink(c.img, b, c.k)
			mw, mh := b.Dx()/c.k, b.Dy()/c.k
			if out == nil || out.Bounds() != image.Rect(0, 0, mw, mh) {
				t.Fatalf("应缩成 %d×%d，got %v", mw, mh, out)
			}
			for oy := 0; oy < mh; oy++ {
				for ox := 0; ox < mw; ox++ {
					want := boxOracle(c.img, b.Min.X+c.x0+ox*c.k, b.Min.Y+c.y0+oy*c.k, c.k)
					p := out.RGBAAt(ox, oy)
					got := [4]int{int(p.R), int(p.G), int(p.B), int(p.A)}
					for i := range got {
						if d := got[i] - want[i]; d > c.tol || d < -c.tol {
							t.Fatalf("(%d,%d) got %v，对照 %v", ox, oy, got, want)
						}
					}
				}
			}
		})
	}
	if got := coverShrink(image.NewGray(image.Rect(0, 0, 6, 6)), image.Rect(0, 0, 6, 6), 3); got != nil {
		t.Fatalf("Gray 应返回 nil，got %v", got.Bounds())
	}
	if p := coverShrink(mix, mix.Bounds(), 2).RGBAAt(0, 0); p.G > 2 || p.R < 126 || p.R > 129 || p.A < 126 || p.A > 129 {
		t.Fatalf("两红两透明绿应平均为半透明红（预乘），got %v", p)
	}
}

// 宽高都超过 3200 的经盒式平均再缩放，输出像素与源图的对应同 TestCoverMapsPixels（容差 10），覆盖三种快速路径：
// JPEG 解出 YCbCr、RGB 的 PNG 解出 RGBA、带透明通道的 PNG 解出 NRGBA（一个像素 alpha 为 254）；灰度 JPEG 不走快速
// 路径，直接缩放。3400×3206 按长边取 3 倍，平均成 1133×1068（宽多出的 1 像素裁去），输出为 800×754。分配量证明走了
// 哪条路：快速路径小于「解码分配 + 60 MB」，不做盒式平均时缩放缓冲 800×3206×32 = 82 MB，必然超过。
//
// 变异自证：规范化时不做盒式平均，三个快速路径例的分配量红；盒式平均之后的源矩形仍用原图的矩形（坐标错位），三例的
// 像素对应红；画布改回 800×800（输出矩形贴左上），四例红（尺寸不符）；恢复 #299 的画幅，前置的输出矩形检查红（实测）。
func TestCoverShrinkMapsPixels(t *testing.T) {
	skipUnderRace(t)
	const w, h = 3400, 3206
	ramp := rampImage(w, h)
	alphaRamp := rampImage(w, h)
	alphaRamp.Pix[3] = 254
	grayRamp := image.NewGray(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			grayRamp.Pix[y*w+x] = uint8(x * 255 / (w - 1))
		}
	}
	fit := coverFit(w, h)
	if fit != image.Rect(0, 0, 800, 754) {
		t.Fatalf("前置：输出应为 800×754，got %v", fit)
	}
	sx := func(x int) float64 { return math.Max(0, (float64(x)+0.5)*w/float64(fit.Dx())-0.5) }
	sy := func(y int) float64 { return math.Max(0, (float64(y)+0.5)*h/float64(fit.Dy())-0.5) }
	for _, c := range []struct {
		name   string
		src    []byte
		format string
		gray   bool
	}{
		{"JPEG（YCbCr）", encodeJPEG(t, ramp, 92), "jpeg", false},
		{"PNG RGB（RGBA）", encodePNG(t, (*image.RGBA)(ramp)), "png", false},
		{"PNG RGBA（NRGBA）", encodePNG(t, alphaRamp), "png", false},
		{"灰度 JPEG（不走快速路径）", encodeJPEG(t, grayRamp, 92), "jpeg", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			est := coverSrcOf(c.src, c.format, w, h)
			var out []byte
			n := allocBytes(func() { out = assertResized(t, c.src, "image/png") })
			if !c.gray && n > uint64(est.decode)+60e6 {
				t.Fatalf("应先做盒式平均：分配 %d，解码估 %d", n, est.decode)
			}
			dec, _, err := image.Decode(bytes.NewReader(out))
			if err != nil {
				t.Fatal(err)
			}
			near := func(a uint8, want float64) bool { return math.Abs(float64(a)-want) <= 10 }
			for _, p := range []int{0, 1, 200, 399, 400, 599, 798, 799} {
				if r := nrgbaAt(dec, p, 400).R; !near(r, sx(p)*255/(w-1)) {
					t.Errorf("输出第 %d 列 R=%d，期望约 %.0f", p, r, sx(p)*255/(w-1))
				}
			}
			if c.gray {
				return
			}
			for _, y := range []int{0, 1, 200, 400, 600, fit.Max.Y - 2, fit.Max.Y - 1} {
				if g := nrgbaAt(dec, 400, y).G; !near(g, sy(y)*255/(h-1)) {
					t.Errorf("输出第 %d 行 G=%d，期望约 %.0f", y, g, sy(y)*255/(h-1))
				}
			}
		})
	}
}
