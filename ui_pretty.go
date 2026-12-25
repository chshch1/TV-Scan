package main

// ui_pretty.go 主题与数据层：配色、字体、清单台名映射、两栏的行数据。
// 绘制在 ui_list.go（自绘卡片 + GDI+），这里只管"数据长什么样"。

import (
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"

	"github.com/lxn/walk"
)

// ---------- 主题 ----------

var (
	colText     = walk.RGB(28, 33, 40)
	colMuted    = walk.RGB(108, 117, 128)
	colHint     = walk.RGB(158, 167, 178)
	colGreen    = walk.RGB(16, 150, 110)
	colAmber    = walk.RGB(226, 148, 30)
	colStripe   = walk.RGB(250, 251, 253)
	colHL       = walk.RGB(232, 241, 253)
	colWhite    = walk.RGB(255, 255, 255)
	colCardBg   = walk.RGB(255, 255, 255)
	colCardBord = walk.RGB(226, 231, 238)
	colCardLine = walk.RGB(238, 242, 247)
	colHeadBg   = walk.RGB(242, 246, 251)
	colBarTrack = walk.RGB(240, 243, 247)
	colBarThumb = walk.RGB(198, 207, 219)
	colBarHot   = walk.RGB(178, 189, 202)
	colBoxBg    = walk.RGB(240, 240, 240) // 圆角卡片外露出的底色，与窗口客户区一致

	// 以下画刷/字体必须全局持有：否则 GC 回收 GDI 句柄会画成黑块或闪退
	brushWhite  *walk.SolidColorBrush
	brushStripe *walk.SolidColorBrush
	brushHL     *walk.SolidColorBrush
	brushGreen  *walk.SolidColorBrush
	brushAmber  *walk.SolidColorBrush
	brushBox    *walk.SolidColorBrush

	dpiScale     = 1.0 // 客户区尺寸按 DPI 缩放用
	fntMono      *walk.Font
	fntSmall     *walk.Font
	fntTiny      *walk.Font
	fntCardTitle *walk.Font
	fntCardEmpty *walk.Font
)

func initPretty() {
	brushWhite, _ = walk.NewSolidColorBrush(colWhite)
	brushStripe, _ = walk.NewSolidColorBrush(colStripe)
	brushHL, _ = walk.NewSolidColorBrush(colHL)
	brushGreen, _ = walk.NewSolidColorBrush(colGreen)
	brushAmber, _ = walk.NewSolidColorBrush(colAmber)
	brushBox, _ = walk.NewSolidColorBrush(colBoxBg)

	mkFont := func(name string, pt int, style walk.FontStyle) *walk.Font {
		if f, err := walk.NewFont(name, pt, style); err == nil {
			return f
		}
		return nil
	}
	fntMono = mkFont("Consolas", 12, 0)
	fntSmall = mkFont("Microsoft YaHei", 12, 0)
	if fntSmall == nil {
		fntSmall = mkFont("SimSun", 10, 0)
	}
	fntTiny = mkFont("Microsoft YaHei", 11, 0)
	if fntTiny == nil {
		fntTiny = fntSmall
	}
	fntCardTitle = mkFont("Microsoft YaHei", 14, walk.FontBold)
	if fntCardTitle == nil {
		fntCardTitle = fntSmall
	}
	initListMetrics()

	fntCardEmpty = mkFont("Microsoft YaHei", 12, 0)
	if fntCardEmpty == nil {
		fntCardEmpty = fntSmall
	}
}

// ---------- 清单名片：地址 -> 台名/分组 ----------

type chanMeta struct {
	name  string
	group string
}

var (
	addrMetaMu sync.Mutex
	addrMeta   = map[string]chanMeta{} // 完整地址 -> 台名
	ipMeta     = map[string]chanMeta{} // IP -> 台名（同 IP 多端口取清单第一条）
)

func setAddrMeta(addr, name, group string) {
	if addr == "" || name == "" {
		return
	}
	addrMetaMu.Lock()
	addrMeta[addr] = chanMeta{name: name, group: group}
	if i := strings.LastIndex(addr, ":"); i > 0 {
		ip := addr[:i]
		if _, ok := ipMeta[ip]; !ok {
			ipMeta[ip] = chanMeta{name: name, group: group}
		}
	}
	addrMetaMu.Unlock()
}

func lookupIPMeta(ip string) chanMeta {
	addrMetaMu.Lock()
	m := ipMeta[ip]
	addrMetaMu.Unlock()
	return m
}

func lookupAddrMeta(addr string) chanMeta {
	addrMetaMu.Lock()
	m := addrMeta[addr]
	addrMetaMu.Unlock()
	return m
}

// ---------- 左栏数据：正在扫的 IP ----------

type activeRow struct {
	ip   string
	addr string
	name string
	hit  bool
}

// activeRowList 取在扫 IP 快照（IP 升序），标出哪些已有命中、当前正在探测哪个 IP。
func activeRowList() ([]activeRow, string) {
	activeMu.Lock()
	ips := make([]string, 0, len(activeIPs))
	ports := make(map[string]int, len(activeIPs))
	for k, v := range activeIPs {
		ips = append(ips, k)
		ports[k] = v
	}
	activeMu.Unlock()

	if len(ips) == 0 {
		return nil, ""
	}
	sort.Slice(ips, func(i, j int) bool {
		a, b := net.ParseIP(ips[i]).To4(), net.ParseIP(ips[j]).To4()
		if a == nil || b == nil {
			return ips[i] < ips[j]
		}
		return ipToInt(a) < ipToInt(b)
	})

	resMu.Lock()
	hit := make(map[string]bool, len(ips))
	for _, ip := range ips {
		if len(resultsByIP[ip]) > 0 {
			hit[ip] = true
		}
	}
	resMu.Unlock()

	out := make([]activeRow, 0, len(ips))
	for _, ip := range ips {
		addr := fmt.Sprintf("%s:%d", ip, ports[ip])
		nm := lookupIPMeta(ip).name
		if nm == "" {
			nm = lookupAddrMeta(addr).name
		}
		out = append(out, activeRow{ip: ip, addr: addr, name: nm, hit: hit[ip]})
	}

	cur := ""
	if v := curAddr.Load(); v != nil {
		cur, _ = v.(string)
	}
	curIP := cur
	if i := strings.LastIndex(cur, ":"); i > 0 {
		curIP = cur[:i]
	}
	return out, curIP
}

func activeCount() int {
	activeMu.Lock()
	n := len(activeIPs)
	activeMu.Unlock()
	return n
}

// activeListRows 把在扫 IP 转成卡片行
func activeListRows() []listRow {
	a, curIP := activeRowList()
	out := make([]listRow, 0, len(a))
	for _, r := range a {
		dot := colAmber
		if r.hit {
			dot = colGreen
		}
		out = append(out, listRow{
			addr: r.addr, name: r.name, dot: dot, hot: r.ip == curIP,
		})
	}
	return out
}

// ---------- 右栏数据：命中结果 ----------

var (
	resultRowsMu    sync.Mutex
	resultRowsCache []listRow
	resultNamedCnt  int
)

// setResultRows 缓存右栏行数据（UI 线程写，绘制线程读）
func setResultRows(rows []listRow, named int) {
	resultRowsMu.Lock()
	resultRowsCache = rows
	resultNamedCnt = named
	resultRowsMu.Unlock()
}

func resultRowsSnapshot() []listRow {
	resultRowsMu.Lock()
	r := resultRowsCache
	resultRowsMu.Unlock()
	return r
}

// resultSubText 右栏卡片右上角小字：总条数与已识别台名数
func resultSubText() string {
	resultRowsMu.Lock()
	n, named := len(resultRowsCache), resultNamedCnt
	resultRowsMu.Unlock()
	if n == 0 {
		return ""
	}
	return itoa(n) + " 条 · 台名 " + itoa(named)
}

func buildResultRows() []listRow {
	addrs := snapshotAddrs()
	out := make([]listRow, 0, len(addrs))
	for i, a := range addrs {
		m := lookupAddrMeta(a)
		if m.name == "" {
			if j := strings.LastIndex(a, ":"); j > 0 {
				m = lookupIPMeta(a[:j])
			}
		}
		out = append(out, listRow{idx: i + 1, addr: a, name: m.name, group: m.group})
	}
	return out
}

// initListMetrics 把自绘列表的行高/内边距按当前 DPI 放大，否则高分屏下字变大、行高与列宽还是 96DPI 的像素值。
func initListMetrics() {
	if mw != nil {
		if d := mw.DPI(); d > 0 {
			dpiScale = float64(d) / 96.0
		}
	}
	sc := func(v int) int { return int(float64(v)*dpiScale + 0.5) }
	cardHeadH, cardPadX, cardBarW, cardRadius = sc(cardHeadH), sc(cardPadX), sc(cardBarW), sc(cardRadius)
	rowHActive, rowHResult, headHResult, colGap = sc(rowHActive), sc(rowHResult), sc(headHResult), sc(colGap)
}
