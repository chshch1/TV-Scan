package main

// ui_fit.go 默认窗口高度：让「正在扫描」默认完整显示 25 行，
// 屏幕装不下时按可用高度反推行高（不低于 36px）。标签列宽在 main.go 里固定为 80。

import (
	"log"
	"unsafe"

	"github.com/lxn/walk"
	"github.com/lxn/win"
)

// fitDefaultHeight 让「正在扫描」默认完整显示 25 行：
// 先按当前行高算总高度，屏幕放不下就把行高压到能放下 25 行（不低于 36px）。
func fitDefaultHeight() {
	if mw == nil || activeView == nil {
		return
	}
	const rows = 25
	const frameH = 46 // 标题栏 + 边框（高 DPI 下略大，宁可多留）

	top := 250
	if progressRow != nil {
		if b := progressRow.BoundsPixels(); b.Height > 0 && b.Y > 0 {
			top = b.Y + b.Height
		}
	}

	work := int(win.GetSystemMetrics(win.SM_CYSCREEN))
	if work <= 0 {
		work = 1080
	}
	maxH := work - 40 - 8 // 让开任务栏
	if maxH < 640 {
		maxH = 640
	}

	rh := activeView.rowH
	// +30：比刚好放下 25 行再多留一点，最后一行下面不至于贴边
	need := func(rh int) int { return top + cardHeadH + rows*rh + 18 + frameH + 30 }

	if need(rh) > maxH {
		// 屏幕装不下 25 行：把行高压到刚好放下，但不低于 36px（再小就不好读）
		avail := maxH - top - cardHeadH - 18 - frameH
		if r := avail / rows; r >= 36 && r < rh {
			rh = r
			activeView.rowH = rh
			activeView.offset = 0
			activeView.Invalidate()
			log.Printf("行高按屏幕高度调整：%d px（为在 %d px 高的屏幕内完整显示 %d 行）", rh, work, rows)
		}
	}

	want := need(rh)
	if want > maxH {
		want = maxH
	}
	cur := mw.BoundsPixels()
	if cur.Height != want && want > 0 {
		mw.SetSizePixels(walk.Size{Width: cur.Width, Height: want})
	}
	centerWindow()
}

// centerWindow 把主窗口摆到桌面工作区正中（先不管任务栏，取工作区矩形）。
func centerWindow() {
	if mw == nil {
		return
	}
	b := mw.BoundsPixels()
	if b.Width <= 0 || b.Height <= 0 {
		return
	}
	var wa win.RECT
	const spiGetWorkArea = 0x0030 // SPI_GETWORKAREA
	if win.SystemParametersInfo(spiGetWorkArea, 0, unsafe.Pointer(&wa), 0) {
		wWork := int(wa.Right - wa.Left)
		hWork := int(wa.Bottom - wa.Top)
		if wWork > 0 && hWork > 0 {
			x := int(wa.Left) + (wWork-b.Width)/2
			y := int(wa.Top) + (hWork-b.Height)/2
			if x < int(wa.Left) {
				x = int(wa.Left)
			}
			if y < int(wa.Top) {
				y = int(wa.Top)
			}
			mw.SetBoundsPixels(walk.Rectangle{X: x, Y: y, Width: b.Width, Height: b.Height})
			return
		}
	}
	sw := int(win.GetSystemMetrics(win.SM_CXSCREEN))
	sh := int(win.GetSystemMetrics(win.SM_CYSCREEN))
	mw.SetBoundsPixels(walk.Rectangle{X: (sw - b.Width) / 2, Y: (sh - b.Height) / 2, Width: b.Width, Height: b.Height})
}
