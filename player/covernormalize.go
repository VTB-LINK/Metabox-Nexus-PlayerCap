package player

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"

	xdraw "golang.org/x/image/draw"
	// 注册 jpeg、png 与 webp（issue #299：COOL Radio 的台标大量是 webp，云听图床以 .jpeg 结尾的也是）。不注册 gif、
	// tiff、bmp：x/image/tiff 有过 DecodeConfig 即耗尽内存的漏洞（GO-2023-1572），少注册也缩小了解码器的攻击面。
	_ "golang.org/x/image/webp"

	"Metabox-Nexus-PlayerCap/i18n"
)

const (
	coverSide     = 800  // cover_base64 的统一边长（issue #101）
	coverWarnSide = 3200 // 单边超过它的解码前打一条警告；宽高都超过它的先做盒式平均（issue #299）
	coverMaxSide  = 8192 // 单边超过它的不解码、原样发出（issue #299，原为 3200）；历城音乐广播台标恰为 8192²，须能解码
	coverBoxSide  = 1600 // 盒式平均后的边长上限（见 coverBoxFactor）

	// coverMemBudget 是规范化一张封面按图片头估算的峰值内存上限（coverPeak），超过的不解码、原样发出（issue #299）。
	// 本机实测（i9-11900KF，go1.26.1；运行期堆上对象的峰值，每张单独一个进程）与估算对照，8192² 各形态：
	//   - 不做盒式平均时（当时输出 JPEG，解码与缩放缓冲两项与现在相同）：基线 4:2:0 JPEG 估 312.9 MB、测 315.7 MB；
	//     基线 4:4:4 估 413.6、测 416.8；渐进式 4:2:0 估 715.6、测 717.0；渐进式 4:4:4 估 1218.9、测 1220.5；8 位 RGB PNG
	//     估 480.7、测 482.4。
	//   - 现行流程（盒式平均、缩进画幅、编 PNG）：基线 4:2:0 JPEG（1.5 MB 与 5.4 MB 两张）估 149.7 / 153.6、测 150.1 / 154.0，
	//     进程峰值工作集 161 / 165 MB，全程 0.99 / 1.20 s（解码 0.45 / 0.56 s、盒式平均 0.18 / 0.19 s、缩放与 PNG 编码
	//     0.31 / 0.49 s）；基线 4:4:4 估 250.8、测 249.9，1.01 s；8 位 RGB PNG 估 316.2、测 315.7，0.72 s；有损 webp 估 148.5、
	//     测 150.3，1.39 s。
	// 历城台标（基线 4:2:0、3,067,363 字节）估 151.2 MB。渐进式 JPEG（4:2:0 估 551 MB、4:4:4 估 1054 MB）、16 位与 Adam7
	// 的 PNG、无损 webp 在 8192² 时超出，不解码。
	coverMemBudget = 350_000_000

	coverQuality = 90

	// maxJPEGScans 渐进式 JPEG 允许的 SOS 个数上限（见 jpegScanBudget）。libjpeg 的默认渐进脚本是彩色 10 个、
	// 灰度 6 个扫描，留 2 个余量。本机（i9-11900KF，go1.26.1）实测：1600² 灰度、1 个零 DC 扫描加 n-1 个不耗熵位的
	// AC 逐次逼近扫描（设计 §9 第 18 条 (b)），全程 n=12 约 90ms、n=16 约 103ms，每多一个扫描约 +3ms；
	// 同样的扫描加在 1600² YCbCr 4:4:4 上，n=4 约 100ms、n=12 约 122ms。
	maxJPEGScans = 12
)

// coverJPEG 选择规范化的输出：false（现行）为 PNG，保留透明、画幅外全透明；true 为先铺白底、以 Over 合成，再编码为
// JPEG（质量 90）。JPEG 这条路径保留而关闭：issue #299 先定为「透明处铺白、输出 JPEG」，项目负责人 2026-12-16 改为
// 输出 PNG（透明原样交给前端，不再填充），同时要求 JPEG 加白底的代码留着、只关闭入口。入口只有这一个常量（由
// normalizeCoverWithReason 传给 renderCover），不做成配置；TestCoverRenderJPEG 直接调用这条路径，保证它不坏。
const coverJPEG = false

// normalizeCover 是 CoverDataURI 的纯函数部分（不打日志）：已是 800×800 的 JPEG / PNG / webp 原字节放行、MIME 按格式
// 改正；其余整图等比缩进 800×800 的画幅、居中，四周透明，编成 PNG。处理不了的返回原字节、原 mime 与说明原因的错误。
// w、h 是源图尺寸（读不出头时为 0）。
func normalizeCover(b []byte, mime string) (out []byte, outMIME string, w, h int, err error) {
	out, outMIME, w, h, _, err = normalizeCoverWithReason(b, mime, nil)
	return out, outMIME, w, h, err
}

// normalizeCoverWithReason 是 normalizeCover 的单一真源实现，在失败时同时返回不含敏感文本的稳定短枚举 reason。
// onLarge 非空时，单边超过 coverWarnSide 的图在真去解码之前回调一次（供调用方打警告）；不解码的不回调。
func normalizeCoverWithReason(b []byte, mime string, onLarge func(w, h int)) (out []byte, outMIME string, w, h int, reason string, err error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil {
		return b, mime, 0, 0, "decode_config_err", i18n.Errorf("cannot read the image header: %v", err)
	}
	w, h = cfg.Width, cfg.Height
	switch format { // 格式按文件头认，不看扩展名与 Content-Type（抽样里有以 .jpeg 结尾、标 image/jpeg 的 webp）
	case "jpeg", "png", "webp":
		outMIME = "image/" + format
	default: // 本包只注册了这三种；这一支防将来有依赖注册了别的格式
		return b, mime, w, h, "unsupported_format", i18n.Errorf("unsupported image format %q", format)
	}
	if w == coverSide && h == coverSide {
		return b, outMIME, w, h, "", nil // 放行不解码：只改标签不改字节，透明照原样
	}
	if w < 1 || h < 1 || w > coverMaxSide || h > coverMaxSide {
		return b, mime, w, h, "dimension_out_of_range", i18n.Errorf("image size %dx%d is outside 1-%d", w, h, coverMaxSide)
	}

	if format == "jpeg" {
		// 4 分量 JPEG 被 Go 按固定公式转色、不做色彩管理，重编码后偏色；原样交给浏览器。在解码前拦下，
		// 也省掉渐进式 CMYK 解码时的大块内存。
		if cfg.ColorModel == color.CMYKModel {
			return b, mime, w, h, "cmyk_jpeg", i18n.Errorf("CMYK JPEG is not re-encoded")
		}
		if err := jpegScanBudget(b); err != nil {
			return b, mime, w, h, "scan_budget_exceeded", err
		}
	}
	if need := coverPeak(coverSrcOf(b, format, w, h), len(b), w, h); need > coverMemBudget {
		return b, mime, w, h, "memory_budget_exceeded", i18n.Errorf("image %dx%d would need an estimated %d MB to decode and resize (limit %d MB)",
			w, h, need/1_000_000, coverMemBudget/1_000_000)
	}
	if onLarge != nil && (w > coverWarnSide || h > coverWarnSide) {
		onLarge(w, h)
	}
	img, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		return b, mime, w, h, "decode_err", i18n.Errorf("image decode failed: %v", err)
	}
	if _, ok := img.(*image.CMYK); ok { // 上面已按头部拦下，这里兜底
		return b, mime, w, h, "cmyk_jpeg", i18n.Errorf("CMYK JPEG is not re-encoded")
	}
	// 整图缩进画幅（issue #299，取代 #113 的居中裁切）：不裁切，长边贴满 800。宽高都超过 3200 的先盒式平均，长边缩到
	// 1600 以内，BiLinear 的临时缓冲（画幅内宽 × 源高 × 32 字节）随之从 8192² 时的 210 MB 降到 35 MB。
	sr := img.Bounds()
	if k := coverBoxFactor(w, h); k > 1 {
		if small := coverShrink(img, sr, k); small != nil {
			img, sr = small, small.Bounds()
		}
	}
	if out, outMIME, err = renderCover(img, sr, coverFit(w, h), coverJPEG); err != nil {
		return b, mime, w, h, "encode_err", err
	}
	return out, outMIME, w, h, "", nil
}

// coverFit 返回 w×h 的图等比缩进 800×800 画幅后所占的矩形：长边贴满 800，短边按比例四舍五入（至少 1 像素），
// 居中；两侧空白之差为奇数时多出的 1 像素在右（下）。正方形占满画幅。
func coverFit(w, h int) image.Rectangle {
	dw, dh := coverSide, coverSide
	if w > h {
		dh = max(1, (h*coverSide+w/2)/w)
	} else if h > w {
		dw = max(1, (w*coverSide+h/2)/h)
	}
	x0, y0 := (coverSide-dw)/2, (coverSide-dh)/2
	return image.Rect(x0, y0, x0+dw, y0+dh)
}

// renderCover 把 img 的 sr 部分缩放进 800×800 画布的 fit 矩形并编码。asJPEG 为假（现行，见 coverJPEG）时画布其余部分
// 全透明，编为 PNG、保留透明；为真时先把整张画布铺成不透明的白、以 Over 合成（半透明处按白底混合），再编为 JPEG：
// jpeg.Encode 读 RGBA 预乘后的像素、忽略 alpha，不铺白的话透明处成黑色。
func renderCover(img image.Image, sr, fit image.Rectangle, asJPEG bool) ([]byte, string, error) {
	dst := image.NewRGBA(image.Rect(0, 0, coverSide, coverSide))
	if asJPEG {
		xdraw.Draw(dst, dst.Bounds(), image.White, image.Point{}, xdraw.Src)
	}
	xdraw.BiLinear.Scale(dst, fit, img, sr, xdraw.Over, nil)
	var buf bytes.Buffer
	if asJPEG {
		if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: coverQuality}); err != nil {
			return nil, "", i18n.Errorf("JPEG encode failed: %v", err)
		}
		return buf.Bytes(), "image/jpeg", nil
	}
	if err := png.Encode(&buf, dst); err != nil {
		return nil, "", i18n.Errorf("PNG encode failed: %v", err)
	}
	return buf.Bytes(), "image/png", nil
}

// jpegScanBudget 在解码前限住 image/jpeg 的扫描次数：它对每个 SOS 都照做不误、没有上限，尺寸与字节上限
// 拦不住重复上万次扫描的文件（设计 §5.3）。两种帧的每扫描成本差一个量级，分开限：
//   - 渐进式（SOF2）：扫描只累积系数，IDCT 在最后做一次；SOS 个数不超过 maxJPEGScans。
//   - 顺序式（SOF0/SOF1）：每个扫描都重做反量化、IDCT 与写像素（1600² 4:4:4 每多一遍约 +45ms，实测）。规范里
//     每个分量恰在一个扫描里出现，所以各 SOS 的分量数之和不超过帧的分量数；超了即有分量被重复扫描。
//
// 只数 SOF 之后的 FF DA：解码器处理的每个 SOS 都以 FF DA 出现在那里，按字节数只会多数、不会漏数；SOF 之前
// 的 APP 段（EXIF 缩略图自带 SOS）不算。
func jpegScanBudget(b []byte) error {
	sof := jpegSOF(b)
	if sof < 0 || sof+10 > len(b) {
		return i18n.Errorf("cannot locate the JPEG frame header")
	}
	progressive, frameComps := b[sof+1] == 0xC2, int(b[sof+9])
	scans, scanComps := 0, 0
	for rest := b[sof:]; ; {
		i := bytes.Index(rest, []byte{0xFF, 0xDA})
		if i < 0 {
			break
		}
		ns := 4 // 读不到分量数（文件在这里截断）就按上限算
		if i+4 < len(rest) {
			ns = int(rest[i+4])
		}
		scans, scanComps = scans+1, scanComps+ns
		rest = rest[i+2:]
	}
	if progressive && scans > maxJPEGScans {
		return i18n.Errorf("progressive JPEG has %d scans (limit %d)", scans, maxJPEGScans)
	}
	if !progressive && scanComps > frameComps {
		return i18n.Errorf("sequential JPEG scans cover %d components but the frame has %d", scanComps, frameComps)
	}
	return nil
}

// jpegSOF 照 image/jpeg 解码主循环的走法（段间多余字节、填充的 FF、FF00 与 RST 照样跳过，其余按长度跳段）
// 找到帧头 SOF0/SOF1/SOF2，返回其 FF 的下标；找不到返回 -1。只在 DecodeConfig 已成功之后调用：解码器走到 SOF
// 这一段时没有出错，按同样的走法到达的是同一个 SOF。
func jpegSOF(b []byte) int {
	for i := 2; i+3 < len(b); {
		if b[i] != 0xFF {
			i++
			continue
		}
		p := i
		m := b[i+1]
		i += 2
		if m == 0 {
			continue
		}
		for m == 0xFF && i < len(b) {
			p, m = i-1, b[i]
			i++
		}
		if 0xD0 <= m && m <= 0xD7 {
			continue
		}
		if m == 0xD9 || i+2 > len(b) {
			return -1
		}
		if m == 0xC0 || m == 0xC1 || m == 0xC2 {
			return p
		}
		i += int(b[i])<<8 | int(b[i+1])
	}
	return -1
}

// coverSrc 是按图片头推出的解码结果。decode 是解码期间的分配（字节）：源图，加上渐进式 JPEG 的系数数组、
// Adam7 各遍的临时图、webp 透明通道的中间图；fast 为解出的类型是 YCbCr、RGBA 或 NRGBA（coverShrink 能处理）。
type coverSrc struct {
	decode int64
	fast   bool
}

// coverSrcOf 按图片头推出 coverSrc，各格式的算法照 image/jpeg、image/png、x/image/webp 的分配（go1.26.1、x/image v0.44.0），
// 只在 DecodeConfig 已成功之后调用。读不懂的头按最坏算。
func coverSrcOf(b []byte, format string, w, h int) coverSrc {
	px := int64(w) * int64(h)
	switch format {
	case "jpeg":
		return jpegSrc(b, w, h)
	case "png":
		return pngSrc(b, px)
	case "webp":
		return webpSrc(b, w, h)
	}
	return coverSrc{decode: 15 * px}
}

// jpegSrc：图像平面与系数数组都按 MCU 取整分配，MCU 由 Y 分量的采样因子定（单分量时 image/jpeg 一律按 1×1）。
// 图像平面每块 64 字节；渐进式另为每块分配一个 [64]int32 的系数块（256 字节），解码结束才转成像素。单分量解出
// Gray，三分量解出 YCbCr，被当作 RGB 的（jpegRGB）再转成 RGBA、每像素另加 4 字节（CMYK 在此之前已拦下）。读不出帧头
// 的按渐进式 4:4:4 算（每像素 3 + 12 字节）。
func jpegSrc(b []byte, w, h int) coverSrc {
	sof := jpegSOF(b)
	if sof < 0 || sof+10 > len(b) || (b[sof+9] != 1 && b[sof+9] != 3) || sof+10+3*int(b[sof+9]) > len(b) {
		return coverSrc{decode: 15 * int64(w) * int64(h)}
	}
	n := int(b[sof+9])
	hv := func(i int) (int, int) {
		if n == 1 {
			return 1, 1
		}
		c := b[sof+11+3*i]
		return int(c >> 4), int(c & 0x0f)
	}
	h0, v0 := hv(0)
	blocks := 0 // 每个 MCU 的块数
	for i := 0; i < n; i++ {
		hi, vi := hv(i)
		blocks += hi * vi
	}
	all := int64((w+8*h0-1)/(8*h0)) * int64((h+8*v0-1)/(8*v0)) * int64(blocks)
	d := all * 64
	if b[sof+1] == 0xC2 {
		d += all * 256
	}
	if n == 3 && jpegRGB(b, sof) {
		d += 4 * int64(w) * int64(h) // image/jpeg 的 convertToRGB 另分配一张 RGBA
	}
	return coverSrc{decode: d, fast: n == 3}
}

// jpegRGB 报告三分量 JPEG 会不会被 image/jpeg 当作 RGB（其 isRGB）：分量 id 依次为 R、G、B，或文件里有色彩变换为 0
// 的 Adobe 段（APP14）。image/jpeg 在各扫描之间照样处理 APP14，所以找遍整个文件，不按段走、不在第一个扫描处停：
// 段内容里形似 Adobe 段的字节会让它多算，不会少算。同理不看 JFIF 段（image/jpeg 见到 JFIF 就不当 RGB）。调用方已核对
// 帧头的三个分量都在 b 内。
func jpegRGB(b []byte, sof int) bool {
	if b[sof+10] == 'R' && b[sof+13] == 'G' && b[sof+16] == 'B' {
		return true
	}
	for rest := b; ; rest = rest[2:] {
		i := bytes.Index(rest, []byte{0xFF, 0xEE})
		if i < 0 || i+16 > len(rest) {
			return false
		}
		rest = rest[i:]
		if string(rest[4:9]) == "Adobe" && rest[15] == 0 {
			return true
		}
	}
}

// pngSrc：按解出的类型计每像素字节。image/png 的对应：灰度（位深不超过 8）→ Gray 1 字节，16 位灰度 → Gray16 2 字节，
// 调色板 → Paletted 1 字节，RGB → RGBA 4 字节，16 位 RGB → RGBA64 8 字节，灰度加透明与 RGBA → NRGBA 4 字节（16 位为
// NRGBA64 8 字节）；灰度与 RGB 带 tRNS 时解出 NRGBA / NRGBA64。Adam7 隔行另为各遍分配临时图，合计与整图相当，加倍。
func pngSrc(b []byte, px int64) coverSrc {
	if len(b) < 29 {
		return coverSrc{decode: 16 * px}
	}
	depth, ctype, interlaced := b[24], b[25], b[28] == 1
	trns := pngHasTRNS(b)
	bpp := int64(4)
	if ctype == 3 || (ctype == 0 && !trns) {
		bpp = 1
	}
	if depth == 16 {
		bpp *= 2
	}
	d := bpp * px
	if interlaced {
		d *= 2
	}
	return coverSrc{decode: d, fast: bpp == 4}
}

// pngHasTRNS 报告 IDAT 之前有没有 tRNS 块（image/png 的 DecodeConfig 对非调色板图读到 IHDR 就返回，看不到它）。
func pngHasTRNS(b []byte) bool {
	for i := 8; i+8 <= len(b); {
		switch string(b[i+4 : i+8]) {
		case "tRNS":
			return true
		case "IDAT":
			return false
		}
		i += 12 + int(binary.BigEndian.Uint32(b[i:]))
	}
	return false
}

// webpSrc 按 RIFF 里的块判断：有损（VP8 块）解出 4:2:0 的 YCbCr，宽高各按 16 取整，每像素 1.5 字节；前有 ALPH 块的
// 解出 NYCbCrA，另加透明通道：未压缩的每像素 1 字节，无损压缩的先经 vp8l 解出 NRGBA 再抽出来，按 7 字节计。
// 无损（VP8L 块）解出 NRGBA，调色板变换先解出压缩宽度的图再展开，按 6 字节计。没有图像块的（如动图，image 解码器
// 不支持）按 7 字节计。
func webpSrc(b []byte, w, h int) coverSrc {
	px := int64(w) * int64(h)
	alpha := int64(-1)
	for i := 12; i+8 <= len(b); {
		n := int(binary.LittleEndian.Uint32(b[i+4:]))
		switch string(b[i : i+4]) {
		case "ALPH":
			alpha = px
			if i+8 < len(b) && b[i+8]&0x03 == 1 {
				alpha = 7 * px
			}
		case "VP8 ":
			ycc := int64((w+15)/16*16) * int64((h+15)/16*16) * 3 / 2
			if alpha < 0 {
				return coverSrc{decode: ycc, fast: true}
			}
			return coverSrc{decode: ycc + alpha}
		case "VP8L":
			return coverSrc{decode: 6 * px, fast: true}
		}
		i += 8 + n + n&1
	}
	return coverSrc{decode: 7 * px}
}

// coverBoxFactor 返回 w×h 的图先做盒式平均的倍数：宽或高不超过 coverWarnSide 的为 1（不做：BiLinear 的临时缓冲
// 随短边增长，短边不超过 3200 时至多 82 MB），都超过的取 ⌈长边 / coverBoxSide⌉，平均后长边在 1067～1600 之间、
// 短边不小于它在画幅里的边长（不放大）。
func coverBoxFactor(w, h int) int {
	if min(w, h) <= coverWarnSide {
		return 1
	}
	return (max(w, h) + coverBoxSide - 1) / coverBoxSide
}

// coverPeak 估算规范化一张 w×h 封面的峰值内存（字节）：输入字节、解码期间的分配、盒式平均的中间图（RGBA）、
// BiLinear 的临时缓冲（画幅内宽 × 源高个 [4]float64，x/image/draw 的 scale.go）、800² 的画布与 PNG 编码（编码器的
// 缓冲与输出，按一张画布计）。源高做了盒式平均的取平均后的高；解出的类型不是 YCbCr、RGBA、NRGBA 的不做盒式平均
// （coverShrink 返回 nil）。各项按同时存活相加：解码器的系数数组在 Decode 返回后已不可达，但 GC 未必回收了
// （实测峰值与相加相符，见 coverMemBudget）。
func coverPeak(src coverSrc, inLen, w, h int) int64 {
	sh, mid := int64(h), int64(0)
	if k := coverBoxFactor(w, h); k > 1 && src.fast {
		sh = int64(h / k)
		mid = int64(w/k) * sh * 4
	}
	return int64(inLen) + src.decode + mid + int64(coverFit(w, h).Dx())*sh*32 + 2*coverSide*coverSide*4
}

// coverShrink 把 img 中的矩形 sr 按 k×k 盒式平均缩成 (sr.Dx()/k)×(sr.Dy()/k) 的 RGBA（预乘）：宽或高不是 k 的倍数时
// 多出的不足 k 个像素两端均分裁去（8192 时至多 2 像素，不到画幅里的半个像素）。只处理解码器常出的 YCbCr、RGBA、
// NRGBA，其余类型返回 nil，由调用方直接缩放（其内存在 coverPeak 里按不做平均计）。YCbCr 先平均三个分量再转色；
// NRGBA 先预乘再平均，透明像素的颜色不渗进来。
func coverShrink(img image.Image, sr image.Rectangle, k int) *image.RGBA {
	switch img.(type) {
	case *image.YCbCr, *image.RGBA, *image.NRGBA:
	default:
		return nil
	}
	m, mh := sr.Dx()/k, sr.Dy()/k // m：输出宽
	x0, y0 := sr.Min.X+(sr.Dx()-m*k)/2, sr.Min.Y+(sr.Dy()-mh*k)/2
	dst := image.NewRGBA(image.Rect(0, 0, m, mh))
	acc := make([]uint32, 4*m) // 当前一行输出各像素的四个分量之和
	n := uint32(k * k)
	var cx []int // YCbCr：各列的色度下标相对本行首列的偏移，只随 x 变（取决于采样比）
	if s, ok := img.(*image.YCbCr); ok {
		cx = make([]int, m*k)
		for i := range cx {
			cx[i] = s.COffset(x0+i, y0) - s.COffset(x0, y0)
		}
	}
	for oy := 0; oy < mh; oy++ {
		clear(acc)
		for y := y0 + oy*k; y < y0+oy*k+k; y++ {
			i := 0 // 本行第几个源像素
			switch s := img.(type) {
			case *image.YCbCr:
				yr, c0 := s.Y[s.YOffset(x0, y):], s.COffset(x0, y)
				for ox := 0; ox < m; ox++ {
					a := acc[4*ox : 4*ox+3]
					for e := i + k; i < e; i++ {
						a[0] += uint32(yr[i])
						a[1] += uint32(s.Cb[c0+cx[i]])
						a[2] += uint32(s.Cr[c0+cx[i]])
					}
				}
			case *image.RGBA:
				p := s.Pix[s.PixOffset(x0, y):]
				for ox := 0; ox < m; ox++ {
					a := acc[4*ox : 4*ox+4]
					for e := i + k; i < e; i++ {
						q := p[4*i : 4*i+4]
						a[0] += uint32(q[0])
						a[1] += uint32(q[1])
						a[2] += uint32(q[2])
						a[3] += uint32(q[3])
					}
				}
			case *image.NRGBA:
				p := s.Pix[s.PixOffset(x0, y):]
				for ox := 0; ox < m; ox++ {
					a := acc[4*ox : 4*ox+4]
					for e := i + k; i < e; i++ {
						q := p[4*i : 4*i+4]
						al := uint32(q[3])
						a[0] += uint32(q[0]) * al
						a[1] += uint32(q[1]) * al
						a[2] += uint32(q[2]) * al
						a[3] += al
					}
				}
			}
		}
		for ox := 0; ox < m; ox++ {
			a, d := acc[4*ox:4*ox+4], dst.Pix[dst.PixOffset(ox, oy):]
			switch img.(type) {
			case *image.YCbCr:
				d[0], d[1], d[2] = color.YCbCrToRGB(uint8((a[0]+n/2)/n), uint8((a[1]+n/2)/n), uint8((a[2]+n/2)/n))
				d[3] = 255
			case *image.NRGBA:
				for c := 0; c < 3; c++ {
					d[c] = uint8((a[c] + 255*n/2) / (255 * n))
				}
				d[3] = uint8((a[3] + n/2) / n)
			default:
				for c := 0; c < 4; c++ {
					d[c] = uint8((a[c] + n/2) / n)
				}
			}
		}
	}
	return dst
}
