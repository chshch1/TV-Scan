package main

// ui_list.go 方案B：两栏都改成自绘卡片（walk.CustomWidget + GDI+ 几何 + GDI 文字）。
//
// 相比 v39 的「左自绘 + 右原生 TableView」，这里右栏也不再是系统 ListView，
// 好处是完全控得住观感：圆角白卡片、细边框、表头细线、斑马纹、胶囊滚动条，
// 以及右栏能直接显示台名空白的原因（不用再猜 ListView 的行为）。
//
// 绘制分两阶段，中间 GdiFlush：GDI 铺底 → GDI+ 画全部几何 → GDI 画全部文字。
// 原因是 GDI+ 与 GDI 交替调用不 flush 会互相覆盖。

import (
	"sync"
	"syscall"

	"github.com/lxn/walk"
	"github.com/lxn/win"
)

// 这些尺寸会按 DPI 缩放（见 ui_pretty.go 的 initListMetrics），所以是变量不是常量。
var (
	cardHeadH   = 40 // 卡片标题行高
	cardPadX    = 12 // 卡片左右内边距
	cardRadius  = 8
	cardBarW    = 7 // 滚动条宽
	rowHActive  = 34
	rowHResult  = 30
	headHResult = 30 // 右栏表头行高
)

const (
	kindActive = 0
	kindResult = 1
)

type listRow struct {
	idx   int // 右栏序号，<=0 不画
	addr  string
	name  string
	group string
	dot   walk.Color // 非零则画状态圆点
	hot   bool       // 当前正在探测的 IP（整行淡蓝）
}

type listCard struct {
	*walk.CustomWidget
	kind    int
	titleFn func() string
	subFn   func() string
	rowsFn  func() []listRow
	rowH    int

	offset   int
	dragging bool
	dragY    int
	dragOff  int
	barHot   bool

	oldProc uintptr
}

var (
	cardsMu sync.Mutex
	cards   = map[win.HWND]*listCard{}
)

func newListCard(parent walk.Container, kind int, rowH int,
	titleFn, subFn func() string, rowsFn func() []listRow) (*listCard, error) {
	var c *listCard
	cw, err := walk.NewCustomWidgetPixels(parent, 0,
		func(canvas *walk.Canvas, update walk.Rectangle) error {
			if c == nil {
				return nil
			}
			return paintListCard(c, canvas, update)
		})
	if err != nil {
		return nil, err
	}
	c = &listCard{CustomWidget: cw, kind: kind, rowH: rowH,
		titleFn: titleFn, subFn: subFn, rowsFn: rowsFn}
	cw.SetPaintMode(walk.PaintBuffered)
	cw.SetInvalidatesOnResize(true)
	attachCardProc(c)
	return c, nil
}

// ---------- 鼠标（滚轮 + 滚动条拖动）：walk 的 CustomWidget 不转发滚轮，自己子类化 ----------

var cardProcAddr = syscall.NewCallback(func(hwnd win.HWND, msg uint32, wp, lp uintptr) uintptr {
	cardsMu.Lock()
	c := cards[hwnd]
	cardsMu.Unlock()
	if c == nil {
		return win.DefWindowProc(hwnd, msg, wp, lp)
	}
	if r, done := c.handleMsg(msg, wp, lp); done {
		return r
	}
	return win.CallWindowProc(c.oldProc, hwnd, msg, wp, lp)
})

func attachCardProc(c *listCard) {
	if c == nil || c.Handle() == 0 {
		return
	}
	c.oldProc = win.SetWindowLongPtr(c.Handle(), win.GWL_WNDPROC, cardProcAddr)
	cardsMu.Lock()
	cards[c.Handle()] = c
	cardsMu.Unlock()
}

func (c *listCard) handleMsg(msg uint32, wp, lp uintptr) (uintptr, bool) {
	defer func() { recover() }()
	switch msg {
	case win.WM_MOUSEWHEEL:
		d := int16(uint16(wp >> 16))
		if d > 0 {
			c.offset -= 3
		} else if d < 0 {
			c.offset += 3
		}
		c.clampOffset()
		c.Invalidate()
		return 0, true

	case win.WM_LBUTTONDOWN:
		x := int(int16(uint16(lp)))
		y := int(int16(uint16(lp >> 16)))
		if x >= c.w()-cardBarW-4 && c.needBarN(len(c.rows())) {
			c.dragging = true
			c.dragY = y
			c.dragOff = c.offset
			win.SetCapture(c.Handle())
			return 0, true
		}

	case win.WM_MOUSEMOVE:
		if c.dragging {
			if !c.barHot {
				c.barHot = true
			}
			y := int(int16(uint16(lp >> 16)))
			c.offset = c.dragOff + c.dragToOffset(y-c.dragY)
			c.clampOffset()
			c.Invalidate()
			return 0, true
		}

	case win.WM_LBUTTONUP:
		if c.dragging {
			c.dragging = false
			c.barHot = false
			win.ReleaseCapture()
			c.Invalidate()
			return 0, true
		}

	case win.WM_MOUSELEAVE:
		if c.barHot {
			c.barHot = false
			c.Invalidate()
		}
	}
	return 0, false
}

// ---------- 度量 ----------

func (c *listCard) dpi() int {
	d := c.DPI()
	if d <= 0 {
		d = 96
	}
	return d
}

// clientSize 控件客户区尺寸，换算成 96dpi 逻辑单位
func (c *listCard) clientSize() (int, int) {
	p := c.ClientBoundsPixels()
	d := c.dpi()
	return p.Width * 96 / d, p.Height * 96 / d
}

// w 逻辑宽
func (c *listCard) w() int {
	return c.BoundsPixels().Width * 96 / c.dpi()
}

func (c *listCard) h() int {
	return c.BoundsPixels().Height * 96 / c.dpi()
}

// bodyTop 列表区顶部：卡片标题行 + 表头行
func (c *listCard) bodyTop() int {
	if c.kind == kindResult {
		return cardHeadH + headHResult
	}
	return cardHeadH
}

func (c *listCard) rows() []listRow {
	if c.rowsFn == nil {
		return nil
	}
	return c.rowsFn()
}

// visRows 一屏能放几行
func (c *listCard) visRows() int {
	vh := c.h() - c.bodyTop() - 2
	if vh < c.rowH {
		return 0
	}
	return vh / c.rowH
}

func (c *listCard) needBarN(n int) bool {
	return c.lineCount(n) > c.visRows()
}

func (c *listCard) clampOffset() {
	n := c.lineCount(len(c.rows())) - c.visRows()
	if c.offset > n {
		c.offset = n
	}
	if c.offset < 0 {
		c.offset = 0
	}
}

// dragToOffset 拖动像素 -> 滚动行数
func (c *listCard) dragToOffset(dy int) int {
	vh := c.h() - c.bodyTop() - 2
	if vh <= 0 {
		return 0
	}
	thumb := c.thumbHN(len(c.rows()), vh)
	track := vh - thumb
	if track <= 0 {
		return 0
	}
	total := c.lineCount(len(c.rows())) - c.visRows()
	return dy * total / track
}

func (c *listCard) thumbHN(n, vh int) int {
	n = c.lineCount(n)
	if n <= 0 {
		return vh
	}
	h := vh * c.visRows() / n
	if h < 26 {
		h = 26
	}
	if h > vh {
		h = vh
	}
	return h
}

// ---------- 绘制 ----------

func paintListCard(c *listCard, canvas *walk.Canvas, update walk.Rectangle) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = nil
		}
	}()

	// 注意：canvas.Bounds() 走 GetDeviceCaps(HORZRES)，拿到的是屏幕分辨率而不是控件尺寸
	// （这正是 v39 左栏台名右对齐画到窗口外、看起来"台名全空"的原因）。
	// 控件尺寸必须问控件自己：ClientBoundsPixels() 再折算回 96dpi 逻辑单位。
	w, h := c.clientSize()
	if w < 60 || h < 40 {
		return nil
	}

	c.clampOffset()
	rows := c.rows()
	vis := c.visRows()
	bodyTop := c.bodyTop()
	vh := h - bodyTop - 2

	// ① GDI 铺底（圆角外露出的就是这层）。用父窗口同一支系统色画刷，
	// 颜色与父窗口严格一致，避免卡片四周露出一圈色差方块
	bgBrush := paneBg
	if bgBrush == nil {
		bgBrush = brushBox
	}
	if bgBrush != nil {
		canvas.FillRectangle(bgBrush, walk.Rectangle{X: -2, Y: -2, Width: w + 4, Height: h + 4})
	}
	gfxFlush()

	// ② GDI+ 几何
	g := newGfx(canvas)
	if g != nil {
		cw, ch := w-1, h-1
		// 先裁到卡片矩形，圆角椭圆出圈的部分才会被切掉
		g.clip(0, 0, cw, ch)
		// 白卡片 + 1px 圆角边框（外圈填边框色、内缩 1px 填白）
		g.drawRound(0, 0, cw, ch, cardRadius, colCardBord, colCardBg)
		// 标题分隔线
		g.fillRect(cardPadX-2, bodyTop-1, w-(cardPadX-2)*2, 1, 255, colCardLine)

		// 右栏表头：浅底 + 底边线
		if c.kind == kindResult {
			g.fillRect(cardPadX-4, cardHeadH, w-(cardPadX-4)*2, headHResult-1, 255, colHeadBg)
			g.fillRect(cardPadX-4, cardHeadH+headHResult-1, w-(cardPadX-4)*2, 1, 255, colCardLine)
		}

		// 行背景
		nc, cw := c.colNOf(w), c.colWOf(w)
		for i := 0; i < vis; i++ {
			y := bodyTop + i*c.rowH
			if c.kind == kindActive {
				k := c.offset + i
				if k >= len(rows) {
					break
				}
				r := rows[k]
				if r.hot {
					// 当前正在探测的 IP：整行淡蓝胶囊
					g.fillRound(cardPadX-8, y+1, w-(cardPadX-8)*2-6, c.rowH-2, 5, 255, colHL)
				} else if i%2 == 1 {
					g.fillRect(cardPadX-8, y, w-(cardPadX-8)*2-6, c.rowH, 255, colStripe)
				}
				continue
			}
			if i%2 == 1 {
				for j := 0; j < nc; j++ {
					g.fillRect(cardPadX-4+j*(cw+colGap), y, cw, c.rowH, 255, colStripe)
				}
			}
		}

		// 状态圆点（左栏）
		if c.kind == kindActive {
			for i := 0; i < vis; i++ {
				k := c.offset + i
				if k >= len(rows) {
					break
				}
				r := rows[k]
				if r.dot == 0 {
					continue
				}
				y := bodyTop + i*c.rowH
				g.fillEllipse(cardPadX-1, y+(c.rowH-8)/2, 8, 8, 255, r.dot)
			}
		}

		// 胶囊滚动条
		if c.needBarN(len(rows)) && vh > 0 {
			trackX := w - cardBarW - 3
			g.fillRound(trackX, bodyTop+2, cardBarW, vh-2, cardBarW/2, 255, colBarTrack)
			thumb := c.thumbHN(len(rows), vh-2)
			maxOff := c.lineCount(len(rows)) - vis
			pos := 0
			if maxOff > 0 {
				pos = c.offset * (vh - 2 - thumb) / maxOff
			}
			col := colBarThumb
			if c.barHot {
				col = colBarHot
			}
			g.fillRound(trackX, bodyTop+2+pos, cardBarW, thumb, cardBarW/2, 255, col)
		}
		g.unclip()
		g.release()
	} else {
		paintCardGDI(c, canvas, w, h, bodyTop, vis, rows)
	}
	gfxFlush()

	// ③ GDI 文字
	c.drawTexts(canvas, w, h, bodyTop, vis, rows)
	return nil
}

var (
	gdiBrushMu sync.Mutex
	gdiBrushes = map[walk.Color]*walk.SolidColorBrush{}
)

// gdiBrush 按颜色缓存画刷（全局持有，防 GC 回收句柄）
func gdiBrush(col walk.Color) *walk.SolidColorBrush {
	gdiBrushMu.Lock()
	defer gdiBrushMu.Unlock()
	if b, ok := gdiBrushes[col]; ok {
		return b
	}
	b, err := walk.NewSolidColorBrush(col)
	if err != nil {
		return nil
	}
	gdiBrushes[col] = b
	return b
}

// paintCardGDI GDI+ 不可用时的退化绘制：没有圆角与抗锯齿，其余结构一致
func paintCardGDI(c *listCard, canvas *walk.Canvas, w, h, bodyTop, vis int, rows []listRow) {
	if br := gdiBrush(colCardBg); br != nil {
		canvas.FillRectangle(br, walk.Rectangle{X: 0, Y: 0, Width: w - 1, Height: h - 1})
	}
	if br := gdiBrush(colCardLine); br != nil {
		canvas.FillRectangle(br, walk.Rectangle{X: cardPadX - 2, Y: bodyTop - 1, Width: w - (cardPadX-2)*2, Height: 1})
	}
	if c.kind == kindResult {
		if br := gdiBrush(colHeadBg); br != nil {
			canvas.FillRectangle(br, walk.Rectangle{X: cardPadX - 4, Y: cardHeadH, Width: w - (cardPadX-4)*2, Height: headHResult - 1})
		}
	}
	rowW := w - (cardPadX-8)*2 - 6
	for i := 0; i < vis; i++ {
		k := c.offset + i
		if k >= len(rows) {
			break
		}
		y := bodyTop + i*c.rowH
		r := rows[k]
		switch {
		case c.kind == kindActive && r.hot:
			if br := gdiBrush(colHL); br != nil {
				canvas.FillRectangle(br, walk.Rectangle{X: cardPadX - 8, Y: y, Width: rowW, Height: c.rowH})
			}
		case i%2 == 1:
			if br := gdiBrush(colStripe); br != nil {
				canvas.FillRectangle(br, walk.Rectangle{X: cardPadX - 8, Y: y, Width: rowW, Height: c.rowH})
			}
		}
		if c.kind == kindActive && r.dot != 0 {
			if br := gdiBrush(r.dot); br != nil {
				canvas.FillEllipse(br, walk.Rectangle{X: cardPadX - 1, Y: y + (c.rowH-8)/2, Width: 8, Height: 8})
			}
		}
	}
	if c.needBarN(len(rows)) {
		vh := h - bodyTop - 2
		tx := w - cardBarW - 3
		if br := gdiBrush(colBarTrack); br != nil {
			canvas.FillRectangle(br, walk.Rectangle{X: tx, Y: bodyTop + 2, Width: cardBarW, Height: vh - 2})
		}
		thumb := c.thumbHN(len(rows), vh-2)
		maxOff := c.lineCount(len(rows)) - vis
		pos := 0
		if maxOff > 0 {
			pos = c.offset * (vh - 2 - thumb) / maxOff
		}
		if br := gdiBrush(colBarThumb); br != nil {
			canvas.FillRectangle(br, walk.Rectangle{X: tx, Y: bodyTop + 2 + pos, Width: cardBarW, Height: thumb})
		}
	}
}

func (c *listCard) drawTexts(canvas *walk.Canvas, w, h, bodyTop, vis int, rows []listRow) {
	const fl = walk.TextSingleLine | walk.TextVCenter

	// 标题
	title := ""
	if c.titleFn != nil {
		title = c.titleFn()
	}
	if fntCardTitle != nil && title != "" {
		tw := w - cardPadX*2 - 90
		if tw < 30 {
			tw = 30
		}
		canvas.DrawText(title, fntCardTitle, colText,
			walk.Rectangle{X: cardPadX, Y: 0, Width: tw, Height: cardHeadH},
			fl|walk.TextLeft|walk.TextEndEllipsis)
	}
	if fntSmall != nil {
		sub := ""
		if c.subFn != nil {
			sub = c.subFn()
		}
		if sub != "" {
			canvas.DrawText(sub, fntSmall, colMuted,
				walk.Rectangle{X: w - cardPadX - 150, Y: 0, Width: 150, Height: cardHeadH},
				fl|walk.TextRight)
		}
	}

	// 右栏表头：两栏各画一份
	if c.kind == kindResult && fntTiny != nil {
		ncol, cw := c.colNOf(w), c.colWOf(w)
		idxW, addrW, nameW, groupW := colSplit(cw)
		for j := 0; j < ncol; j++ {
			x := cardPadX - 4 + j*(cw+colGap)
			canvas.DrawText("#", fntTiny, colMuted,
				walk.Rectangle{X: x, Y: cardHeadH, Width: idxW, Height: headHResult}, fl|walk.TextCenter)
			canvas.DrawText("地址", fntTiny, colMuted,
				walk.Rectangle{X: x + idxW, Y: cardHeadH, Width: addrW, Height: headHResult}, fl|walk.TextLeft)
			canvas.DrawText("台名", fntTiny, colMuted,
				walk.Rectangle{X: x + idxW + addrW, Y: cardHeadH, Width: nameW, Height: headHResult}, fl|walk.TextLeft)
			if groupW > 0 {
				canvas.DrawText("分组", fntTiny, colMuted,
					walk.Rectangle{X: x + idxW + addrW + nameW, Y: cardHeadH, Width: groupW, Height: headHResult},
					fl|walk.TextRight)
			}
		}
	}

	if len(rows) == 0 {
		if fntCardEmpty != nil {
			txt := "等待开始扫描…"
			if c.kind == kindResult {
				txt = "暂无命中，开始扫描后这里逐条出现结果"
			}
			canvas.DrawText(txt, fntCardEmpty, colHint,
				walk.Rectangle{X: cardPadX, Y: bodyTop + 8, Width: w - cardPadX*2, Height: 60},
				walk.TextSingleLine|walk.TextTop|walk.TextLeft)
		}
		return
	}

	if c.kind == kindActive {
		// 地址优先：先给地址留够「239.253.92.10:6053」的宽度，剩下的给台名
		tx := cardPadX + 13
		nameW := w - tx - int(240*dpiScale+0.5) - cardPadX - 2
		if nameW < 70 {
			nameW = 0
		}
		addrW := w - tx - nameW - cardPadX - 2
		if addrW < 40 {
			addrW = 40
		}
		for i := 0; i < vis; i++ {
			k := c.offset + i
			if k >= len(rows) {
				break
			}
			y := bodyTop + i*c.rowH
			r := rows[k]
			if fntMono != nil {
				canvas.DrawText(r.addr, fntMono, colText,
					walk.Rectangle{X: tx, Y: y, Width: addrW, Height: c.rowH}, fl|walk.TextLeft)
			}
			if fntSmall != nil && nameW > 0 && r.name != "" {
				canvas.DrawText(r.name, fntSmall, colMuted,
					walk.Rectangle{X: w - nameW - cardPadX, Y: y, Width: nameW, Height: c.rowH},
					fl|walk.TextRight)
			}
		}
		return
	}

	// 右栏数据行：两栏并排，第 i 行第 j 栏对应数据下标 (offset+i)*2+j
	ncol, cw := c.colNOf(w), c.colWOf(w)
	idxW, addrW, nameW, groupW := colSplit(cw)
	for j := 0; j < ncol; j++ {
		x := cardPadX - 4 + j*(cw+colGap)
		for i := 0; i < vis; i++ {
			k := c.offset + i
			if ncol == resultCols {
				k = (c.offset+i)*resultCols + j
			}
			if k >= len(rows) {
				break
			}
			y := bodyTop + i*c.rowH
			r := rows[k]
			if fntTiny != nil {
				canvas.DrawText(itoa(r.idx), fntTiny, colHint,
					walk.Rectangle{X: x, Y: y, Width: idxW, Height: c.rowH}, fl|walk.TextCenter)
			}
			if fntMono != nil {
				canvas.DrawText(r.addr, fntMono, colText,
					walk.Rectangle{X: x + idxW, Y: y, Width: addrW, Height: c.rowH}, fl|walk.TextLeft)
			}
			if fntSmall != nil {
				nm, nc := r.name, colText
				if nm == "" {
					nm, nc = "未识别", colHint
				}
				canvas.DrawText(nm, fntSmall, nc,
					walk.Rectangle{X: x + idxW + addrW, Y: y, Width: nameW, Height: c.rowH},
					fl|walk.TextLeft|walk.TextEndEllipsis)
				if groupW > 0 {
					gp := r.group
					if gp == "" {
						gp = "—"
					}
					canvas.DrawText(gp, fntSmall, colMuted,
						walk.Rectangle{X: x + idxW + addrW + nameW, Y: y, Width: groupW, Height: c.rowH},
						fl|walk.TextRight|walk.TextEndEllipsis)
				}
			}
		}
	}
}

const resultCols = 3 // 命中结果并排栏数

var colGap = 18 // 栏之间的间隙

// lineCount 列表按"行"计的条数：右栏两栏并排时一行放两条
func (c *listCard) lineCount(n int) int {
	if c.kind == kindResult && c.colN() == resultCols {
		return (n + resultCols - 1) / resultCols
	}
	return n
}

// colWOf 右栏单栏宽度（放不下两栏时返回整栏宽度）
func (c *listCard) colWOf(w int) int {
	inner := w - (cardPadX-4)*2 - cardBarW - 4
	if c.kind != kindResult {
		return inner
	}
	if cw := (inner - colGap*(resultCols-1)) / resultCols; cw >= 200 {
		return cw
	}
	return inner
}

// colNOf 右栏栏数：宽度够就两栏并排，否则退回单栏
func (c *listCard) colNOf(w int) int {
	if c.kind == kindResult && c.colWOf(w) < w-(cardPadX-4)*2-cardBarW-4 {
		return resultCols
	}
	return 1
}

func (c *listCard) colW() int { return c.colWOf(c.w()) }
func (c *listCard) colN() int { return c.colNOf(c.w()) }

// colSplit 单栏内部列宽：序号 | 地址 | 台名(弹性) | 分组
func colSplit(cw int) (idxW, addrW, nameW, groupW int) {
	idxW = 34
	addrW = cw * 42 / 100
	if addrW > 205 {
		addrW = 205
	}
	if addrW < 110 {
		addrW = 110
	}
	groupW = 124
	if cw < 400 {
		groupW = 0
	}
	nameW = cw - idxW - addrW - groupW
	if nameW < 60 {
		nameW = 60
	}
	return
}

func fmtMore(n int) string {
	return "还有 " + itoa(n) + " 个未显示（滚轮可滚动）"
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
