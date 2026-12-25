package main

// gdiplus.go 用 syscall 直接调 gdiplus.dll 的 Flat API，给自绘控件做抗锯齿几何。
//
// 为什么要这么干：walk 的 Canvas 全部走 GDI（HDC + RoundRect/FillEllipse），
// GDI 的 RoundRect 没有抗锯齿，圆角边缘是锯齿状的，圆点也不圆。
// GDI+ 能把圆角卡片、胶囊滚动条、圆点画干净。Windows 自带 gdiplus.dll，
// 不需要额外运行时，也不增加 exe 体积。
//
// ⚠ 关键约束：只用「纯 INT 参数」的 GDI+ 函数。
// x64 上浮点参数走 XMM 寄存器，Go 的 syscall 只能传整数寄存器，
// 所以 GdipAddPathArc / GdipCreatePen1 这类带 REAL 参数的函数传过去是垃圾值
// （v40 首次实现时按 INT 位模式传，结果圆角路径为空，卡片白底整块画不出来）。
// 因此这里：圆角 = 4 个 FillEllipseI + 2 个 FillRectangleI 拼，裁剪用 SetClipRectI，
// 描边 = 外圈填边框色 + 内缩 1px 填底色。全部 INT，稳定。
//
// 混用规则：GDI+ 与 GDI 交替绘制必须 GdiFlush()，否则先后顺序会错乱。
// 所以绘制统一按「GDI 铺底 → flush → GDI+ 全部几何 → flush → GDI 全部文字」两阶段走。

import (
	"log"
	"sync"
	"syscall"
	"unsafe"

	"github.com/lxn/walk"
	"github.com/lxn/win"
)

var (
	gdiplusOnce  sync.Once
	gdiplusToken uintptr
	gdiplusReady bool

	modGdiplus = syscall.NewLazyDLL("gdiplus.dll")

	procStartup      = modGdiplus.NewProc("GdiplusStartup")
	procCreateFromDC = modGdiplus.NewProc("GdipCreateFromHDC")
	procDeleteGfx    = modGdiplus.NewProc("GdipDeleteGraphics")
	procSetSmoothing = modGdiplus.NewProc("GdipSetSmoothingMode")
	procSetPixelOff  = modGdiplus.NewProc("GdipSetPixelOffsetMode")
	procCreateFill   = modGdiplus.NewProc("GdipCreateSolidFill")
	procDeleteBrush  = modGdiplus.NewProc("GdipDeleteBrush")
	procFillRectI    = modGdiplus.NewProc("GdipFillRectangleI")
	procFillEllipseI = modGdiplus.NewProc("GdipFillEllipseI")
	procSetClipRectI = modGdiplus.NewProc("GdipSetClipRectI")
	procResetClip    = modGdiplus.NewProc("GdipResetClip")
)

// gdiplusStartupInput 对应 GdiplusStartupInput 结构（GdiplusInit.h）
type gdiplusStartupInput struct {
	GdiplusVersion           uint32
	DebugEventCallback       uintptr
	SuppressBackgroundThread int32
	SuppressExternalCodecs   int32
}

// gdiplusStart 进程内只启动一次。任一导出缺失或启动失败则 gdiplusReady=false，几何退回 GDI。
func gdiplusStart() {
	gdiplusOnce.Do(func() {
		if err := modGdiplus.Load(); err != nil {
			log.Printf("GDI+ 不可用（加载 gdiplus.dll 失败: %v），几何绘制退回 GDI", err)
			return
		}
		need := []*syscall.LazyProc{
			procStartup, procCreateFromDC, procDeleteGfx, procSetSmoothing, procSetPixelOff,
			procCreateFill, procDeleteBrush, procFillRectI, procFillEllipseI,
			procSetClipRectI, procResetClip,
		}
		for _, pr := range need {
			if err := pr.Find(); err != nil {
				log.Printf("GDI+ 缺少导出 %s（%v），几何绘制退回 GDI", pr.Name, err)
				return
			}
		}
		in := gdiplusStartupInput{GdiplusVersion: 1}
		var token uintptr
		st, _, _ := procStartup.Call(
			uintptr(unsafe.Pointer(&token)),
			uintptr(unsafe.Pointer(&in)),
			0,
		)
		if st != 0 {
			log.Printf("GDI+ 启动失败（status=%d），几何绘制退回 GDI", st)
			return
		}
		gdiplusToken = token
		gdiplusReady = true
	})
}

// argb 把 walk 的 COLORREF(0x00BBGGRR) 转成 GDI+ 的 ARGB(0xAARRGGBB)
func argb(a uint8, c walk.Color) uint32 {
	r := uint32(c) & 0xff
	g := (uint32(c) >> 8) & 0xff
	b := (uint32(c) >> 16) & 0xff
	return uint32(a)<<24 | r<<16 | g<<8 | b
}

// gfx 是一次绘制的 GDI+ 图形上下文；入参为 96dpi 逻辑单位，内部换算像素
type gfx struct {
	g   uintptr
	dpi int
}

// newGfx 从 canvas 的 HDC 建 Graphics。GDI+ 不可用时返回 nil，调用方须判空走 GDI 兜底。
func newGfx(c *walk.Canvas) *gfx {
	if c == nil {
		return nil
	}
	gdiplusStart()
	if !gdiplusReady {
		return nil
	}
	var g uintptr
	st, _, _ := procCreateFromDC.Call(uintptr(c.HDC()), uintptr(unsafe.Pointer(&g)))
	if st != 0 || g == 0 {
		return nil
	}
	procSetSmoothing.Call(g, 4) // SmoothingModeAntiAlias
	procSetPixelOff.Call(g, 2)  // PixelOffsetModeHighQuality，填充边缘更干净
	d := c.DPI()
	if d <= 0 {
		d = 96
	}
	return &gfx{g: g, dpi: d}
}

func (g *gfx) release() {
	if g == nil || g.g == 0 {
		return
	}
	procDeleteGfx.Call(g.g)
	g.g = 0
}

// px 逻辑单位 -> 像素，四舍五入避免高 DPI 下整体偏移
func (g *gfx) px(v int) int32 {
	return int32((v*g.dpi*2 + 96) / 192)
}

// clip 把后续绘制裁到矩形内（CombineModeIntersect=1），防圆角椭圆溢出到卡片外
func (g *gfx) clip(x, y, w, h int) {
	if g == nil {
		return
	}
	procSetClipRectI.Call(g.g,
		uintptr(g.px(x)), uintptr(g.px(y)), uintptr(g.px(w)), uintptr(g.px(h)), 1)
}

func (g *gfx) unclip() {
	if g == nil {
		return
	}
	procResetClip.Call(g.g)
}

func (g *gfx) brush(a uint8, col walk.Color) uintptr {
	var br uintptr
	if st, _, _ := procCreateFill.Call(uintptr(argb(a, col)), uintptr(unsafe.Pointer(&br))); st != 0 {
		return 0
	}
	return br
}

func (g *gfx) fillRect(x, y, w, h int, a uint8, col walk.Color) {
	if g == nil || w <= 0 || h <= 0 {
		return
	}
	br := g.brush(a, col)
	if br == 0 {
		return
	}
	defer procDeleteBrush.Call(br)
	procFillRectI.Call(g.g, br,
		uintptr(g.px(x)), uintptr(g.px(y)), uintptr(g.px(w)), uintptr(g.px(h)))
}

func (g *gfx) fillEllipse(x, y, w, h int, a uint8, col walk.Color) {
	if g == nil || w <= 0 || h <= 0 {
		return
	}
	br := g.brush(a, col)
	if br == 0 {
		return
	}
	defer procDeleteBrush.Call(br)
	procFillEllipseI.Call(g.g, br,
		uintptr(g.px(x)), uintptr(g.px(y)), uintptr(g.px(w)), uintptr(g.px(h)))
}

// fillRound 圆角矩形：中间十字 + 四角整椭圆，靠 clip 把椭圆出圈部分裁掉。
// 全 INT 参数，不依赖任何带 REAL 的 GDI+ 函数。
func (g *gfx) fillRound(x, y, w, h, r int, a uint8, col walk.Color) {
	if g == nil || w <= 0 || h <= 0 {
		return
	}
	if r*2 > w {
		r = w / 2
	}
	if r*2 > h {
		r = h / 2
	}
	if r <= 0 {
		g.fillRect(x, y, w, h, a, col)
		return
	}
	br := g.brush(a, col)
	if br == 0 {
		return
	}
	defer procDeleteBrush.Call(br)

	pr := g.px(r)
	d := pr * 2
	X, Y := g.px(x), g.px(y)
	W, H := g.px(w), g.px(h)

	// 中十字
	procFillRectI.Call(g.g, br, uintptr(X+pr), uintptr(Y), uintptr(W-2*pr), uintptr(H))
	procFillRectI.Call(g.g, br, uintptr(X), uintptr(Y+pr), uintptr(W), uintptr(H-2*pr))
	// 四角椭圆（出圈部分由 clip 裁掉）
	procFillEllipseI.Call(g.g, br, uintptr(X), uintptr(Y), uintptr(d), uintptr(d))
	procFillEllipseI.Call(g.g, br, uintptr(X+W-d), uintptr(Y), uintptr(d), uintptr(d))
	procFillEllipseI.Call(g.g, br, uintptr(X), uintptr(Y+H-d), uintptr(d), uintptr(d))
	procFillEllipseI.Call(g.g, br, uintptr(X+W-d), uintptr(Y+H-d), uintptr(d), uintptr(d))
}

// drawRound 圆角矩形描边：外圈填边框色 + 内缩 1px 填底色，等效 1px 圆角边框
func (g *gfx) drawRound(x, y, w, h, r int, border walk.Color, fill walk.Color) {
	if g == nil || w <= 2 || h <= 2 {
		return
	}
	g.fillRound(x, y, w, h, r, 255, border)
	g.fillRound(x+1, y+1, w-2, h-2, r-1, 255, fill)
}

// gfxFlush 在切回 GDI 画文字之前调用，保证 GDI+ 先落地
func gfxFlush() {
	if gdiplusReady {
		win.GdiFlush()
	}
}
