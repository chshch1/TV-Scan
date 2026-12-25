package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
	"golang.org/x/net/ipv4"
)

var (
	logFile *os.File
	logPath string
)

// 默认扫描范围
const (
	defaultStartIP  = "239.253.92.1"
	defaultEndIP    = "239.253.94.100"
	defaultPortSegs = "3001-3050,6001-6650,8001-8150"
	defaultWorkers  = "600"
	defaultIPConc   = "25"
	defaultDelayMs  = "500"
	// presetURL 已整理好的频道地址清单，扫描前先拉取，逐 IP 只验它列出的那个端口
	// presetPrefix + 框里显示的路径 = 完整清单地址；框里只显示路径，前缀隐藏
	presetPrefix = "https://gcore.jsdelivr.net/gh/"
	presetPath   = "chshch1/Csc-TV@main/udp"
	presetURL    = presetPrefix + presetPath
)

// scanPreset 一组调好的扫描参数，由界面上的「场景」下拉框一次填入
type scanPreset struct {
	name    string
	workers int
	ipConc  int
	delayMs int
}

// scanPresets 三档场景，顺序与界面下拉框一致
// IP并发控制在 15~40：总并发 ÷ IP并发 ≈ 20 个端口/波，单个 IP 约 1 分半就能爬完 2130 个端口，
// 晚端口的 IP（媒体口在 8000 以上）不会一直拖到最后。
var scanPresets = []scanPreset{
	{"保守试跑", 300, 15, 800},
	{"推荐日常", 600, 25, 500},
	{"激进速扫", 800, 40, 300},
}

// presetNames 返回下拉框显示用的场景名
func presetNames() []string {
	names := make([]string, 0, len(scanPresets))
	for _, p := range scanPresets {
		names = append(names, p.name)
	}
	return names
}

// applyPreset 把选定场景的三个参数填入输入框（扫描仍以输入框里的值为准）
func applyPreset(idx int) {
	if idx < 0 || idx >= len(scanPresets) {
		return
	}
	p := scanPresets[idx]
	workersEdit.SetText(strconv.Itoa(p.workers))
	ipConcEdit.SetText(strconv.Itoa(p.ipConc))
	delayEdit.SetText(strconv.Itoa(p.delayMs))
	log.Printf("场景切换为「%s」：总并发 %d，IP并发 %d，组播延迟 %d ms", p.name, p.workers, p.ipConc, p.delayMs)
}

type ifaceEntry struct {
	name string
	ifi  *net.Interface
}

var (
	mw            *walk.MainWindow
	ifaceBox      *walk.ComboBox
	presetBox     *walk.ComboBox
	startIPEdit   *walk.LineEdit
	endIPEdit     *walk.LineEdit
	portSegEdit   *walk.LineEdit
	workersEdit   *walk.LineEdit
	ipConcEdit    *walk.LineEdit
	delayEdit     *walk.LineEdit
	startBtn      *walk.PushButton
	pauseBtn      *walk.PushButton
	stopBtn       *walk.PushButton
	saveBtn       *walk.PushButton
	logBtn        *walk.PushButton
	mediaOnlyBox  *walk.CheckBox
	recheckBox    *walk.CheckBox
	plistBox      *walk.CheckBox
	progressBar   *walk.ProgressBar
	progressLbl   *walk.Label
	totalLbl      *walk.Label
	portLbl       *walk.Label
	currentLbl    *walk.Label
	activeView    *listCard // 左栏：自绘卡片（在扫 IP）
	resultView    *listCard // 右栏：自绘卡片（命中结果表，表头 + 斑马纹 + 滚动条）
	panesRow      *walk.Composite
	progressRow   *walk.Composite
	paramsRow     *walk.Composite
	presetEdit    *walk.LineEdit
	checksRow     *walk.Composite
	btnRow        *walk.Composite
	rightTitleLbl *walk.Label
	appIconView   *walk.ImageView
	titleLbl      *walk.Label
	subLbl        *walk.Label
	statusLbl     *walk.Label
	paneBg        walk.Brush // 必须长期持有，否则 brush 被回收后背景会画成黑块
	cardBg        walk.Brush // 参数卡片浅底
	leftPane      *walk.Composite
	rightPane     *walk.Composite

	interfaces []ifaceEntry

	scanning    int32
	stopFlag    int32
	pauseFlag   int32
	probeFail   int64 // 探测失败次数（socket 创建 / 加入组播组失败）
	portDone    int64 // 已实际发起的端口探测次数
	ipProbeSum  int64 // 已完成 IP 各自的探测次数之和（用于估算剩余时间）
	failLog     int32 // 已逐条记录的失败条数，用于限制日志刷屏
	phase       int32 // 0=第一遍扫描 1=复查未命中
	reDone      int64 // 复查已完成的 IP 数
	reTotal     int64 // 需要复查的 IP 总数
	curAddr     atomic.Value
	resMu       sync.Mutex
	resultsByIP = map[string][]string{} // 命中的 IP → 该 IP 的媒体口地址

	activeMu  sync.Mutex
	activeIPs = map[string]int{} // 正在扫描的 IP → 当前推进到的端口
)

// setActiveIP 记录/更新一个正在扫描的 IP
func setActiveIP(ip string, port int) {
	activeMu.Lock()
	activeIPs[ip] = port
	activeMu.Unlock()
}

// clearActiveIP 一个 IP 扫完（命中或扫满）后从在扫列表移除
func clearActiveIP(ip string) {
	activeMu.Lock()
	delete(activeIPs, ip)
	activeMu.Unlock()
}

// snapshotActive 返回在扫 IP 文本（IP 升序，附当前端口）与个数
func snapshotActive() (string, int) {
	activeMu.Lock()
	ips := make([]string, 0, len(activeIPs))
	ports := make(map[string]int, len(activeIPs))
	for k, v := range activeIPs {
		ips = append(ips, k)
		ports[k] = v
	}
	activeMu.Unlock()

	if len(ips) == 0 {
		return "", 0
	}
	sort.Slice(ips, func(i, j int) bool {
		a, b := net.ParseIP(ips[i]).To4(), net.ParseIP(ips[j]).To4()
		if a == nil || b == nil {
			return ips[i] < ips[j]
		}
		return ipToInt(a) < ipToInt(b)
	})
	var sb strings.Builder
	for _, ip := range ips {
		fmt.Fprintf(&sb, "%s:%d\r\n", ip, ports[ip])
	}
	return sb.String(), len(ips)
}

// rebuildResultsText 按 IP 升序取所有命中地址，均分成 cols 列排布：
// 最左列居左、最右列居右、中间列居中，整行填满，看起来像两端对齐的表格。
// cell 是每列的字符宽度（由窗口宽度算出来），等宽字体下空格补齐即是列。
func rebuildResultsText(cols, cell int) string {
	addrs := snapshotAddrs()
	if cols < 1 {
		cols = 1
	}
	if cell < 20 {
		cell = 20
	}
	n := len(addrs)
	var sb strings.Builder
	for i, a := range addrs {
		if i > 0 && i%cols == 0 {
			sb.WriteString("\r\n")
		}
		j := i % cols
		pad := cell - len(a)
		if pad < 0 {
			pad = 0
		}
		switch {
		case j == 0:
			// 最左列：居左；整行就这一条时直接收尾，不补多余空格
			if i == n-1 {
				sb.WriteString(a)
			} else {
				fmt.Fprintf(&sb, "%-*s", cell, a)
			}
		case j == cols-1:
			// 最右列：前置空格顶到该列右边界
			sb.WriteString(strings.Repeat(" ", pad))
			sb.WriteString(a)
		default:
			// 中间列：左右空格各一半
			l := pad / 2
			sb.WriteString(strings.Repeat(" ", l))
			sb.WriteString(a)
			sb.WriteString(strings.Repeat(" ", pad-l))
		}
	}
	return sb.String()
}

// resultLayout 按窗口宽度算出结果区的列数与每列字符宽度，让 N 列平分右栏宽度。
// 列数限制 3~5；每列至少要放下 19 位地址加 2 个空格。
func resultLayout() (int, int) {
	avail := 0
	if mw != nil {
		avail = mw.ClientBounds().Width - 290 - 36 - 24
	}
	if avail < 200 {
		avail = 200
	}
	dpi := 96
	if mw != nil {
		if d := mw.DPI(); d > 0 {
			dpi = d
		}
	}
	charW := 8 * dpi / 96 // Consolas 10pt 一个字符约 8 像素
	if charW < 5 {
		charW = 5
	}

	const minCellChars = 21
	cols := avail / (minCellChars * charW)
	if cols < 3 {
		cols = 3
	}
	if cols > 5 {
		cols = 5
	}
	cell := avail / (cols * charW)
	if cell < minCellChars {
		cell = minCellChars
	}
	return cols, cell
}

// refreshResults 用当前命中结果重建右栏数据（必须在 UI 线程调用）
func refreshResults() {
	if resultView == nil {
		return
	}
	rows := buildResultRows()
	named := 0
	for _, r := range rows {
		if r.name != "" {
			named++
		}
	}
	setResultRows(rows, named)
	resultView.Invalidate()
}

// snapshotAddrs 按 IP 升序拍平所有命中地址，供保存使用
func snapshotAddrs() []string {
	resMu.Lock()
	ips := make([]string, 0, len(resultsByIP))
	for k := range resultsByIP {
		ips = append(ips, k)
	}
	sort.Slice(ips, func(i, j int) bool {
		return ipToInt(net.ParseIP(ips[i])) < ipToInt(net.ParseIP(ips[j]))
	})
	out := make([]string, 0, len(resultsByIP))
	for _, ip := range ips {
		out = append(out, resultsByIP[ip]...)
	}
	resMu.Unlock()
	return out
}

// noteProbeFail 记录一次探测失败：计数用于界面与日志汇总，逐条日志最多记 20 条
func noteProbeFail(addr, what string, err error) {
	atomic.AddInt64(&probeFail, 1)
	if atomic.AddInt32(&failLog, 1) <= 20 {
		log.Printf("端口 %s 探测失败（%s）: %v（后续同类失败只计数，不再逐条记录）", addr, what, err)
	}
}

func init() {
	logPath = resolveLogPath()
	oldSize := int64(0)
	if fi, err := os.Stat(logPath); err == nil {
		oldSize = fi.Size()
	}
	rotated := ""
	if oldSize >= logRotateBytes {
		rotated = rotateLogIfNeeded(logPath, oldSize)
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
	if err != nil {
		log.Fatalf("无法创建日志文件: %v", err)
	}
	logFile = f
	log.SetOutput(f)
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	log.Printf("===== 扫描工具启动，日志文件 %s =====", logPath)
	if rotated != "" {
		log.Printf("旧日志 %.1f MB 已归档为 %s，本次另起新文件", float64(oldSize)/(1<<20), filepath.Base(rotated))
	} else if oldSize >= logRotateBytes {
		log.Printf("旧日志已 %.1f MB，但归档失败（可能正被记事本等程序占用），本次继续追加", float64(oldSize)/(1<<20))
	}
}

// logRotateBytes 日志超过这个体积时，启动阶段改名归档，避免长期追加成几十 MB 的混合日志
const logRotateBytes = 10 << 20

// rotateLogIfNeeded 把超过阈值的日志改名成 app-20261224-203254.log 归档。
// 改名失败（文件被占用）时退回复制后清空原文件；再失败就返回空，由调用方提示继续追加。
func rotateLogIfNeeded(path string, size int64) string {
	if size < logRotateBytes {
		return ""
	}
	ext := filepath.Ext(path)
	base := strings.TrimSuffix(path, ext)
	dst := base + "-" + time.Now().Format("20060102-150405") + ext

	if err := os.Rename(path, dst); err == nil {
		return dst
	}
	// 改名失败：复制一份，再清空原文件，效果等同归档
	in, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return ""
	}
	_, cerr := io.Copy(out, in)
	if err := out.Close(); cerr != nil || err != nil {
		os.Remove(dst)
		return ""
	}
	if err := os.Truncate(path, 0); err != nil {
		os.Remove(dst)
		return ""
	}
	return dst
}

// logFileName 运行日志的文件名（与 exe 同目录）
const logFileName = "扫描日志.log"

// resolveLogPath 优先写到 exe 同目录，不可写时退回当前工作目录
func resolveLogPath() string {
	if exe, err := os.Executable(); err == nil {
		p := filepath.Join(filepath.Dir(exe), logFileName)
		if f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666); err == nil {
			f.Close()
			return p
		}
	}
	return logFileName
}

func main() {
	// 窗口版没有控制台，崩溃时什么都看不到。这里兜一层，把 panic 写进日志，
	// 下次"一闪就退"就能对着日志栈定位。
	defer func() {
		if r := recover(); r != nil {
			buf := make([]byte, 1<<16)
			n := runtime.Stack(buf, false)
			log.Printf("!!! 程序异常退出: %v\n%s", r, string(buf[:n]))
			if logFile != nil {
				logFile.Sync()
			}
		}
	}()

	interfaces = getAvailableInterfaces()
	if len(interfaces) == 0 {
		log.Printf("未找到可用的网络接口")
	}

	names := make([]string, 0, len(interfaces))
	for _, e := range interfaces {
		names = append(names, e.name)
	}

	err := MainWindow{
		AssignTo:   &mw,
		Title:      "组播扫描工具",
		MinSize:    Size{Width: 1240, Height: 600},
		Size:       Size{Width: 1400, Height: 780},
		Background: SystemColorBrush{Color: walk.SysColorBtnFace},
		Layout:     VBox{},
		Children: []Widget{
			// 顶部品牌行：应用图标 + 名称 + 版本 + 右侧状态
			Composite{
				Background: SystemColorBrush{Color: walk.SysColorBtnFace},
				Layout:     HBox{Spacing: 8},
				Children: []Widget{
					ImageView{
						AssignTo: &appIconView,
						MinSize:  Size{Width: 26, Height: 30},
						MaxSize:  Size{Width: 30, Height: 34},
					},
					Label{
						AssignTo: &titleLbl,
						Text:     "组播扫描工具",
						Font:     Font{Family: "Microsoft YaHei", PointSize: 15, Bold: true},
					},
					Label{
						AssignTo: &subLbl,
						Text:     "IPTV 组播盲扫 · 媒体口识别 · 清单校验",
						Font:     Font{Family: "Microsoft YaHei", PointSize: 9},
					},
					HSpacer{},
					Label{
						AssignTo: &statusLbl,
						Text:     "就绪",
						Font:     Font{Family: "Microsoft YaHei", PointSize: 11},
					},
				},
			},
			// 参数区：8 列 Grid = 每行 4 组「标签 | 控件」。标签列（偶数列）定宽 100 不拉伸，
			// 控件列（奇数列）各拿 1 份权重，于是同一行的 4 个框严格等宽、上下两行也逐列对齐。
			Composite{
				Background: SystemColorBrush{Color: walk.SysColorBtnFace},
				AssignTo:   &paramsRow,
				Layout:     Grid{Columns: 8, Spacing: 2},
				Children:   paramCells(names),
			},
			// 按钮 + 勾选同一行：按钮去掉符号只留文字，三个勾选紧跟按钮右侧
			Composite{
				Background: SystemColorBrush{Color: walk.SysColorBtnFace},
				AssignTo:   &btnRow,
				Layout:     HBox{Spacing: 10},
				Children: []Widget{
					PushButton{
						AssignTo:  &startBtn,
						Text:      "开始",
						MinSize:   Size{Width: 92, Height: 32},
						Font:      Font{Family: "Microsoft YaHei", PointSize: 11},
						OnClicked: func() { onStart() },
					},
					PushButton{
						AssignTo:  &pauseBtn,
						Text:      "暂停",
						Enabled:   false,
						MinSize:   Size{Width: 92, Height: 32},
						Font:      Font{Family: "Microsoft YaHei", PointSize: 11},
						OnClicked: func() { togglePause() },
					},
					PushButton{
						AssignTo:  &stopBtn,
						Text:      "结束",
						Enabled:   false,
						MinSize:   Size{Width: 92, Height: 32},
						Font:      Font{Family: "Microsoft YaHei", PointSize: 11},
						OnClicked: func() { onStop() },
					},
					PushButton{
						AssignTo:  &saveBtn,
						Text:      "保存",
						MinSize:   Size{Width: 92, Height: 32},
						Font:      Font{Family: "Microsoft YaHei", PointSize: 11},
						OnClicked: func() { saveResults() },
					},
					PushButton{
						AssignTo:  &logBtn,
						Text:      "日志",
						MinSize:   Size{Width: 92, Height: 32},
						Font:      Font{Family: "Microsoft YaHei", PointSize: 11},
						OnClicked: func() { openLog() },
					},
					HSpacer{MinSize: Size{Width: 14}, MaxSize: Size{Width: 14}},
					CheckBox{
						AssignTo: &mediaOnlyBox,
						Text:     "只保留媒体流",
						Font:     Font{Family: "Microsoft YaHei", PointSize: 11},
						Checked:  true,
					},
					CheckBox{
						AssignTo: &recheckBox,
						Text:     "复查未命中",
						Font:     Font{Family: "Microsoft YaHei", PointSize: 11},
						Checked:  true,
					},
					CheckBox{
						AssignTo: &plistBox,
						Text:     "预置列表优先",
						Font:     Font{Family: "Microsoft YaHei", PointSize: 11},
						Checked:  true,
					},
					HSpacer{},
					Label{
						Text:          "扫描方案:",
						Font:          paramLabelFont,
						MinSize:       Size{Width: paramLabelW},
						MaxSize:       Size{Width: paramLabelW},
						TextAlignment: AlignNear,
					},
					ComboBox{
						AssignTo:     &presetBox,
						Model:        presetNames(),
						CurrentIndex: 1,
						Font:         paramLabelFont,
						MinSize:      Size{Width: 200},
						MaxSize:      Size{Width: 200},
						OnCurrentIndexChanged: func() {
							if workersEdit == nil || ipConcEdit == nil || delayEdit == nil {
								return
							}
							applyPreset(presetBox.CurrentIndex())
						},
					},
				},
			},
			// 预置列表提示 / 总数·进度 / 端口·剩余 合并成一行，字号统一 11pt
			Composite{
				Background: SystemColorBrush{Color: walk.SysColorBtnFace},
				AssignTo:   &checksRow,
				Layout:     HBox{Spacing: 16},
				Children: []Widget{
					Label{AssignTo: &totalLbl, Text: "总数: 0 IP", Font: Font{Family: "Microsoft YaHei", PointSize: 11}},
					Label{AssignTo: &progressLbl, Text: "进度: 0/0 IP", Font: Font{Family: "Microsoft YaHei", PointSize: 11}},
					HSpacer{},
					Label{AssignTo: &portLbl, Text: "端口: 0 / 0　　剩余: -", Font: Font{Family: "Microsoft YaHei", PointSize: 11}},
				},
			},
			// 进度条独占一行、拉满宽度
			Composite{
				Background: SystemColorBrush{Color: walk.SysColorBtnFace},
				AssignTo:   &progressRow,
				Layout:     HBox{},
				Children: []Widget{
					ProgressBar{
						AssignTo: &progressBar,
						MaxValue: 10000,
						MinSize:  Size{Width: 560, Height: 22},
						MaxSize:  Size{Width: 100000, Height: 22},
					},
				},
			},
			// 撑杆：让 VBox 的多余高度全部落到它身上，上面几行才会保持紧凑，
			// 下方空出来的整块区域留给运行时创建的左右两栏。
			VSpacer{},
		},
	}.Create()
	if err != nil {
		log.Printf("创建窗口失败: %v", err)
		return
	}

	// 参数区列权重：偶数列（标签）不拉伸，奇数列（控件）各 1 份，行一律不伸缩
	if gl, ok := paramsRow.Layout().(*walk.GridLayout); ok {
		for c := 0; c < 8; c++ {
			if c%2 == 0 {
				gl.SetColumnStretchFactor(c, 0)
			} else {
				gl.SetColumnStretchFactor(c, 1)
			}
		}
		for r := 0; r < 8; r++ {
			gl.SetRowStretchFactor(r, 0)
		}
	}

	applyAppIcon(mw, appIconView)

	// 两栏不进 declarative 的 VBox：它在布局管理器里时，每次重排都会把我们设的尺寸改回去。
	// 单独建成 mw 的直接子窗口，关掉它自己的布局，全部由 arrangePanes 按像素摆放。
	buildPanes(mw)

	mw.SizeChanged().Attach(func() { layoutPanes() })
	// 首次显示前把窗口撑到能完整显示 25 行「正在扫描」
	mw.Starting().Attach(func() { fitDefaultHeight() })
	layoutPanes()

	mw.Run()
}

// layoutPanes 按客户区尺寸显式给两栏与进度条定尺寸。
// HBox 只按子项的期望尺寸排布，不写死会被挤成很窄的一条。
var (
	verboseLayout  = true // 布局变化时把关键尺寸记进日志，便于排查
	layoutSeeded   bool   // 尺寸策略是否已经设置过
	layoutBusy     bool
	layoutLeftW    int
	layoutBodyH    int
	layoutBarW     int
	lastResultCols int
	lastResultCell int
)

func layoutPanes() {
	if layoutBusy || mw == nil || panesRow == nil {
		return
	}
	if arrangeTimer != nil {
		arrangeTimer.Stop()
	}
	arrangeTimer = time.AfterFunc(110*time.Millisecond, func() { mw.Synchronize(arrangePanes) })
}

var arrangeTimer *time.Timer

// buildPanes 运行时创建两栏，作为 mw 的直接子窗口并关掉自身布局。
func buildPanes(owner walk.Container) {
	// 两栏是纯附加件：万一这里出问题，也只丢两栏，主窗口必须能正常打开。
	defer func() {
		if r := recover(); r != nil {
			buf := make([]byte, 1<<16)
			n := runtime.Stack(buf, false)
			log.Printf("!!! 构建两栏失败: %v\n%s", r, string(buf[:n]))
			if logFile != nil {
				logFile.Sync()
			}
		}
	}()

	// 注意：不能对主窗口 SetLayout(nil)。walk 的 Form.startLayout 会调用
	// CreateLayoutItemsForContainer(clientComposite)，里面直接 container.Layout().CreateLayoutItems()
	// 取到 nil 就空指针 panic，程序一闪就退。所以整窗布局保留，只是排完我们再按像素覆盖。
	// 系统色要用 NewSystemColorBrush；直接把 COLOR_BTNFACE+1(=16) 当 RGB 传，
	// 得到的是 RGB(16,0,0) 近黑，缝隙就成了黑块。
	if b, berr := walk.NewSystemColorBrush(walk.SysColorBtnFace); berr == nil {
		paneBg = b
	}
	bg := paneBg
	var err error

	if panesRow, err = walk.NewComposite(owner); err != nil {
		log.Printf("创建两栏容器失败: %v", err)
		return
	}
	panesRow.SetLayout(nil)
	if bg != nil {
		panesRow.SetBackground(bg)
	}

	if leftPane, err = walk.NewComposite(panesRow); err != nil {
		log.Printf("创建左栏失败: %v", err)
		return
	}
	leftPane.SetLayout(nil)
	if bg != nil {
		leftPane.SetBackground(bg)
	}

	if rightPane, err = walk.NewComposite(panesRow); err != nil {
		log.Printf("创建右栏失败: %v", err)
		return
	}
	rightPane.SetLayout(nil)
	if bg != nil {
		rightPane.SetBackground(bg)
	}

	// 两栏标题现在画在卡片内部，这两个 Label 只当文本容器留着（不再显示），
	// 以免扫描流程里散落各处的 SetText 调用要全改。
	if currentLbl, err = walk.NewLabel(leftPane); err != nil {
		log.Printf("创建左栏标题失败: %v", err)
		return
	}
	currentLbl.SetText("正在扫描的 IP: 0 个")
	currentLbl.SetVisible(false)

	initPretty()

	if activeView, err = newListCard(leftPane, kindActive, rowHActive,
		func() string { return "正在扫描" },
		func() string {
			n := activeCount()
			if activeView != nil && activeView.needBarN(n) {
				return itoa(n) + " 个 · 滚动"
			}
			return itoa(n) + " 个"
		},
		activeListRows); err != nil {
		log.Printf("创建左栏自绘卡片失败: %v", err)
		return
	}

	if rightTitleLbl, err = walk.NewLabel(rightPane); err != nil {
		log.Printf("创建右栏标题失败: %v", err)
		return
	}
	rightTitleLbl.SetText("扫描结果:")
	rightTitleLbl.SetVisible(false)

	if resultView, err = newListCard(rightPane, kindResult, rowHResult,
		func() string { return "命中结果" },
		resultSubText,
		func() []listRow { return resultRowsSnapshot() }); err != nil {
		log.Printf("创建右栏自绘卡片失败: %v", err)
		return
	}
}

// arrangePanes 按客户区把两栏和进度条摆到位。两栏不在任何布局管理器里，摆完就稳定。
func arrangePanes() {
	defer func() { recover() }()
	if mw == nil {
		return
	}
	cbp := mw.ClientBoundsPixels()
	if cbp.Width < 400 || cbp.Height < 300 {
		return
	}
	w := cbp.Width - 8

	// 进度条拉满到窗口宽度（右侧 340 留给端口/剩余）
	if progressBar != nil {
		bw := w - 6
		if bw < 200 {
			bw = 200
		}
		progressBar.SetBoundsPixels(walk.Rectangle{X: 0, Y: 2, Width: bw, Height: 22})
	}

	// 两栏的顶部接着进度行（取不到进度行位置时的回落值，已按新增品牌行调整）
	y := 320
	if progressRow != nil {
		if b := progressRow.BoundsPixels(); b.Height > 0 && b.Y > 0 {
			y = b.Y + b.Height + 2
		}
	}

	top := y
	h := cbp.Height - top - 4
	if h < 120 {
		h = 120
	}
	if panesRow == nil || leftPane == nil || rightPane == nil || activeView == nil || resultView == nil {
		return
	}

	panesRow.SetBoundsPixels(walk.Rectangle{X: 4, Y: top, Width: w, Height: h})

	lw := int(430*dpiScale + 0.5)
	if lw > w*2/5 {
		lw = w * 2 / 5
	}
	rw := w - lw - 10
	leftPane.SetBoundsPixels(walk.Rectangle{X: 0, Y: 0, Width: lw, Height: h})
	rightPane.SetBoundsPixels(walk.Rectangle{X: lw + 10, Y: 0, Width: rw, Height: h})

	// 标题画在卡片内，两栏各自铺满整栏
	activeView.SetBoundsPixels(walk.Rectangle{X: 0, Y: 0, Width: lw, Height: h})
	resultView.SetBoundsPixels(walk.Rectangle{X: 0, Y: 0, Width: rw, Height: h})

	if verboseLayout {
		log.Printf("摆放: 顶部=%d 两栏=%dx%d 左=%d 右=%d 结果卡片=%dx%d",
			top, w, h, lw, rw, resultView.BoundsPixels().Width, resultView.BoundsPixels().Height)
	}
}

func printLayoutLog(cb walk.Rectangle, bodyH int) {
	if mw == nil || leftPane == nil || rightPane == nil || resultView == nil {
		return
	}
	b := mw.BoundsPixels()
	log.Printf("布局: 客户区 %dx%d 目标两栏高=%d 左栏=%dx%d 右栏=%dx%d 结果卡片=%dx%d 窗口=(%d,%d %dx%d)",
		cb.Width, cb.Height, bodyH,
		leftPane.Bounds().Width, leftPane.Bounds().Height,
		rightPane.Bounds().Width, rightPane.Bounds().Height,
		resultView.Bounds().Width, resultView.Bounds().Height,
		b.X, b.Y, b.Width, b.Height)
}

// getAvailableInterfaces 返回已启用且支持组播的网络接口
func getAvailableInterfaces() []ifaceEntry {
	var list []ifaceEntry
	ifaces, err := net.Interfaces()
	if err != nil {
		log.Printf("无法获取网络接口: %v", err)
		return list
	}
	for _, ifi := range ifaces {
		if ifi.Flags&net.FlagUp == 0 || ifi.Flags&net.FlagMulticast == 0 {
			continue
		}
		addrs, err := ifi.Addrs()
		if err != nil {
			continue
		}
		var ipv4Text string
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			if ip4 := ipnet.IP.To4(); ip4 != nil {
				ipv4Text = ip4.String()
				break
			}
		}
		if ipv4Text == "" {
			continue
		}
		idx := ifi.Index
		list = append(list, ifaceEntry{
			name: fmt.Sprintf("%s (%s)", ifi.Name, ipv4Text),
			ifi:  &net.Interface{Index: idx, MTU: ifi.MTU, Name: ifi.Name, HardwareAddr: ifi.HardwareAddr, Flags: ifi.Flags},
		})
	}
	return list
}

// ipToInt 将 IPv4 转成 uint32
func ipToInt(ip net.IP) uint32 {
	ip4 := ip.To4()
	if ip4 == nil {
		return 0
	}
	return uint32(ip4[0])<<24 | uint32(ip4[1])<<16 | uint32(ip4[2])<<8 | uint32(ip4[3])
}

// intToIP 将 uint32 转成 IPv4
func intToIP(v uint32) net.IP {
	return net.IPv4(byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
}

func ipDiff(a, b uint32) uint32 {
	if b < a {
		return 0
	}
	return b - a
}

func ipLessOrEqual(a, b uint32) bool { return a <= b }

func incIP(ip net.IP) net.IP {
	v := ipToInt(ip) + 1
	return intToIP(v)
}

func mustParseInt(s string) (int, error) {
	return strconv.Atoi(strings.TrimSpace(s))
}

// openLog 用记事本打开日志文件
func openLog() {
	cmd := exec.Command("notepad.exe", logPath)
	if err := cmd.Start(); err != nil {
		walk.MsgBox(mw, "扫描工具", fmt.Sprintf("无法打开日志：%v\n日志路径：%s", err, logPath), walk.MsgBoxIconWarning)
	}
}

// waitIfPaused 暂停时阻塞，返回 false 表示已请求停止
func waitIfPaused() bool {
	for atomic.LoadInt32(&pauseFlag) == 1 {
		if atomic.LoadInt32(&stopFlag) == 1 {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
	return atomic.LoadInt32(&stopFlag) == 0
}

// togglePause 暂停/继续
func togglePause() {
	if atomic.LoadInt32(&scanning) == 0 {
		return
	}
	if atomic.LoadInt32(&pauseFlag) == 1 {
		atomic.StoreInt32(&pauseFlag, 0)
		pauseBtn.SetText("暂停")
		if statusLbl != nil {
			statusLbl.SetText("● 扫描中")
		}
		log.Printf("继续扫描")
		return
	}
	atomic.StoreInt32(&pauseFlag, 1)
	pauseBtn.SetText("继续")
	currentLbl.SetText("已暂停（点「继续」恢复）")
	if statusLbl != nil {
		statusLbl.SetText("已暂停")
	}
	log.Printf("扫描已暂停")
}

// onStop 停止扫描
func onStop() {
	if atomic.LoadInt32(&scanning) == 0 {
		return
	}
	atomic.StoreInt32(&stopFlag, 1)
	atomic.StoreInt32(&pauseFlag, 0)
	pauseBtn.SetEnabled(false)
	stopBtn.SetEnabled(false)
	currentLbl.SetText("正在停止…")
	if statusLbl != nil {
		statusLbl.SetText("● 正在停止")
	}
	log.Printf("用户停止扫描")
}

func onStart() {
	if atomic.LoadInt32(&scanning) == 1 {
		return
	}

	startIP := net.ParseIP(strings.TrimSpace(startIPEdit.Text()))
	if startIP == nil {
		walk.MsgBox(mw, "扫描工具", "无效的起始IP地址", walk.MsgBoxIconWarning)
		return
	}
	endIP := net.ParseIP(strings.TrimSpace(endIPEdit.Text()))
	if endIP == nil {
		walk.MsgBox(mw, "扫描工具", "无效的结束IP地址", walk.MsgBoxIconWarning)
		return
	}
	if startIP.To4() == nil || endIP.To4() == nil {
		walk.MsgBox(mw, "扫描工具", "仅支持IPv4地址", walk.MsgBoxIconWarning)
		return
	}

	segs, err := parsePortSegs(portSegEdit.Text())
	if err != nil {
		walk.MsgBox(mw, "扫描工具", "端口区域无效："+err.Error(), walk.MsgBoxIconWarning)
		return
	}
	segPortsN := segCount(segs)

	workers, err := mustParseInt(workersEdit.Text())
	if err != nil || workers < 1 || workers > 4000 {
		walk.MsgBox(mw, "扫描工具", "无效的总并发数（1-4000）", walk.MsgBoxIconWarning)
		return
	}
	ipConc, err := mustParseInt(ipConcEdit.Text())
	if err != nil || ipConc < 1 || ipConc > 4000 {
		walk.MsgBox(mw, "扫描工具", "无效的IP并发数（1-4000）", walk.MsgBoxIconWarning)
		return
	}
	delayMs, err := mustParseInt(delayEdit.Text())
	if err != nil || delayMs < 50 || delayMs > 60000 {
		walk.MsgBox(mw, "扫描工具", "无效的组播延迟毫秒数", walk.MsgBoxIconWarning)
		return
	}

	s, e := ipToInt(startIP), ipToInt(endIP)
	if s > e {
		walk.MsgBox(mw, "扫描工具", "无效的IP范围: 起始IP大于结束IP", walk.MsgBoxIconWarning)
		return
	}

	idx := ifaceBox.CurrentIndex()
	if idx < 0 || idx >= len(interfaces) {
		walk.MsgBox(mw, "扫描工具", "未找到可用的网络接口", walk.MsgBoxIconWarning)
		return
	}
	ifi := interfaces[idx].ifi
	mediaOnly := mediaOnlyBox.Checked()

	totalIPs := int64(ipDiff(s, e)) + 1

	atomic.StoreInt32(&scanning, 1)
	atomic.StoreInt32(&stopFlag, 0)
	atomic.StoreInt32(&pauseFlag, 0)
	atomic.StoreInt64(&probeFail, 0)
	atomic.StoreInt64(&portDone, 0)
	atomic.StoreInt64(&ipProbeSum, 0)
	atomic.StoreInt32(&failLog, 0)
	atomic.StoreInt32(&phase, 0)
	atomic.StoreInt64(&reDone, 0)
	atomic.StoreInt64(&reTotal, 0)
	curAddr.Store("")

	// 端口总数 = IP 个数 × 每 IP 端口个数（命中即停会让实际探测数小于这个上限）
	totalPorts := totalIPs * int64(segPortsN)

	resMu.Lock()
	resultsByIP = map[string][]string{}
	resMu.Unlock()

	setResultRows(nil, 0)
	if resultView != nil {
		resultView.offset = 0
		resultView.Invalidate()
	}
	if statusLbl != nil {
		statusLbl.SetText("● 扫描中")
	}
	progressBar.SetValue(0)
	progressLbl.SetText(fmt.Sprintf("进度: 0/%d IP", totalIPs))
	totalLbl.SetText(fmt.Sprintf("总数: %d IP", totalIPs))
	portLbl.SetText(fmt.Sprintf("端口: 0 / %s　　剩余: -", fmtThousands(totalPorts)))
	currentLbl.SetText("正在扫描的 IP: 0 个")
	if activeView != nil {
		activeView.Invalidate()
	}
	startBtn.SetEnabled(false)
	pauseBtn.SetText("暂停")
	pauseBtn.SetEnabled(true)
	stopBtn.SetEnabled(true)
	saveBtn.SetEnabled(true) // 扫描过程中随时可保存当前已有结果

	log.Printf("开始扫描 %s 到 %s 的端口范围\n", startIP.String(), endIP.String())
	log.Printf("端口区域 %s（%d 个端口 / IP），总并发 %d，IP并发 %d，组播延迟 %d ms，接口 %s；同一IP命中即跳过其余端口；预置列表优先=%v",
		segText(segs), segPortsN, workers, ipConc, delayMs, interfaces[idx].name, plistBox != nil && plistBox.Checked())

	go func() {
		var doneIPs int64

		ports := segPortList(segs)
		// 单个 IP 每波同时探测的端口数：总并发 ÷ IP并发；下限 8，保证单个 IP 也能较快推进。
		// 下限不能取太小：IP并发 开大时每 IP 每波只剩 1~2 个端口，晚端口的 IP 会一直拖到最后。
		// 真正的"同时最多几个 socket"由 sem 卡死，不受这两个数组合影响。
		wave := workers / ipConc
		if wave < 8 {
			wave = 8
		}
		if wave > workers {
			wave = workers
		}
		if wave > len(ports) {
			wave = len(ports)
		}

		// 全局并发闸门：同一时刻最多 workers 个探测（每个探测 = 一个 socket + 一次 join）
		sem := make(chan struct{}, workers)

		// 第一遍没命中的 IP，复查阶段用更长延迟再扫一遍
		var missedMu sync.Mutex
		var missed []uint32

		// 进度刷新
		startAt := time.Now()
		tickerStop := make(chan struct{})
		tickerDone := make(chan struct{})
		go func() {
			defer close(tickerDone)
			t := time.NewTicker(200 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-tickerStop:
					return
				case <-t.C:
					if atomic.LoadInt32(&phase) == 2 {
						// 预置列表校验阶段
						rd := atomic.LoadInt64(&reDone)
						rt := atomic.LoadInt64(&reTotal)
						pd := atomic.LoadInt64(&portDone)
						activeN := activeCount()
						mw.Synchronize(func() {
							if rt > 0 {
								progressBar.SetValue(int(rd * 10000 / rt))
							}
							progressLbl.SetText(fmt.Sprintf("预置校验: %d/%d IP", rd, rt))
							portLbl.SetText(fmt.Sprintf("累计探测: %s 个端口", fmtThousands(pd)))
							currentLbl.SetText(fmt.Sprintf("正在扫描的 IP: %d 个（预置校验）", activeN))
							if activeView != nil {
								activeView.Invalidate()
							}
						})
						continue
					}
					if atomic.LoadInt32(&phase) == 1 {
						// 复查阶段：进度条与文字改看复查进度
						rd := atomic.LoadInt64(&reDone)
						rt := atomic.LoadInt64(&reTotal)
						pd := atomic.LoadInt64(&portDone)
						activeN := activeCount()
						mw.Synchronize(func() {
							if rt > 0 {
								progressBar.SetValue(int(rd * 10000 / rt))
							}
							progressLbl.SetText(fmt.Sprintf("复查: %d/%d IP", rd, rt))
							portLbl.SetText(fmt.Sprintf("累计探测: %s 个端口（含复查）", fmtThousands(pd)))
							currentLbl.SetText(fmt.Sprintf("正在扫描的 IP: %d 个（复查中）", activeN))
							if activeView != nil {
								activeView.Invalidate()
							}
						})
						continue
					}
					d := atomic.LoadInt64(&doneIPs)
					if d > totalIPs {
						d = totalIPs
					}
					pd := atomic.LoadInt64(&portDone)
					activeN := activeCount()
					eta := estimateRemain(startAt, pd, atomic.LoadInt64(&ipProbeSum), d, totalIPs)
					portText := fmt.Sprintf("端口: %s / %s（%s）　　剩余: %s",
						fmtThousands(pd), fmtThousands(totalPorts), fmtPercent(pd, totalPorts), eta)
					mw.Synchronize(func() {
						progressBar.SetValue(int(d * 10000 / totalIPs))
						progressLbl.SetText(fmt.Sprintf("进度: %d/%d IP", d, totalIPs))
						portLbl.SetText(portText)
						title := fmt.Sprintf("正在扫描的 IP: %d 个", activeN)
						if atomic.LoadInt32(&pauseFlag) == 1 {
							title += "（已暂停）"
						}
						currentLbl.SetText(title)
						if activeView != nil {
							activeView.Invalidate()
						}
					})
				}
			}
		}()

		// ===== 预置列表校验 =====
		// 扫描前先拉取已整理好的地址清单，对清单里落在扫描范围内的 IP 只验证它列出的那一个端口：
		//   - 有效（收到媒体流，勾了「只保留媒体流」时要求是媒体口）→ 直接采用，该 IP 不再扫描；
		//   - 无效 → 该 IP 照旧进全端口范围扫描。
		// 清单里没有的 IP 一律按原规则扫描。
		skipIP := map[uint32]bool{}
		presetInRange, presetOK := 0, 0
		if plistBox != nil && plistBox.Checked() && atomic.LoadInt32(&stopFlag) == 0 {
			listURL := presetURL
			if presetEdit != nil {
				if t := strings.TrimSpace(presetEdit.Text()); t != "" {
					// 框里只填路径（如 chshch1/Csc-TV@main/udp）时自动补上前缀
					if strings.HasPrefix(t, "http://") || strings.HasPrefix(t, "https://") {
						listURL = t
					} else {
						listURL = presetPrefix + strings.TrimPrefix(t, "/")
					}
				}
			}
			log.Printf("开始拉取预置列表 %s", listURL)
			list, err := fetchPresetList(listURL)
			if err != nil {
				log.Printf("预置列表拉取/解析失败：%v；本次按全范围扫描，不跳过任何 IP", err)
			} else {
				// 清单里的台名/分组全部登记下来，供两栏按地址回填
				for _, it := range list {
					setAddrMeta(fmt.Sprintf("%s:%d", intToIP(it.ip).String(), it.port), it.name, it.group)
				}

				addrMetaMu.Lock()
				metaCnt, ipCnt := len(addrMeta), len(ipMeta)
				addrMetaMu.Unlock()
				log.Printf("预置清单登记台名：地址 %d 条，去重 IP %d 个", metaCnt, ipCnt)

				inRange := make([]presetEntry, 0, len(list))
				outCnt := 0
				for _, it := range list {
					// 只按 IP 段过滤：清单里 4K 频道的端口（3007-3011）落在扫描端口段之外，
					// 但它照样是可用的已知地址，没理由不校验、不采用。
					if it.ip >= s && it.ip <= e {
						inRange = append(inRange, it)
					} else {
						outCnt++
					}
				}
				presetInRange = len(inRange)
				log.Printf("预置列表共 %d 条地址，IP 落在扫描范围内 %d 条，范围外 %d 条（忽略）",
					len(list), len(inRange), outCnt)
				if len(inRange) > 0 {
					atomic.StoreInt32(&phase, 2)
					atomic.StoreInt64(&reTotal, int64(len(inRange)))
					atomic.StoreInt64(&reDone, 0)

					var okMu sync.Mutex
					var wgP sync.WaitGroup
					pch := make(chan presetEntry, ipConc)
					for k := 0; k < ipConc; k++ {
						wgP.Add(1)
						go func() {
							defer wgP.Done()
							for it := range pch {
								if atomic.LoadInt32(&stopFlag) == 1 {
									continue
								}
								if !waitIfPaused() {
									continue
								}
								ipStr := intToIP(it.ip).String()
								addr := fmt.Sprintf("%s:%d", ipStr, it.port)
								setActiveIP(ipStr, it.port)
								sem <- struct{}{}
								if atomic.LoadInt32(&stopFlag) == 1 {
									<-sem
									clearActiveIP(ipStr)
									continue
								}
								atomic.AddInt64(&portDone, 1)
								curAddr.Store(addr)
								r := probePort(addr, delayMs, ifi)
								ok := r.open && (!mediaOnly || r.media)
								if !ok && atomic.LoadInt32(&stopFlag) == 0 {
									// 首包晚于窗口是常态，判无效前用翻倍延迟再验一次，避免把有效地址推回全范围扫描
									<-sem
									sem <- struct{}{}
									atomic.AddInt64(&portDone, 1)
									r = probePort(addr, delayMs*2, ifi)
									ok = r.open && (!mediaOnly || r.media)
								}
								<-sem
								clearActiveIP(ipStr)

								if ok {
									resMu.Lock()
									resultsByIP[ipStr] = []string{addr}
									resMu.Unlock()
									okMu.Lock()
									skipIP[it.ip] = true
									okMu.Unlock()
									atomic.AddInt64(&doneIPs, 1)
									atomic.AddInt64(&ipProbeSum, 1)
									note := ""
									if !inSegs(segs, it.port) {
										note = "（端口在扫描端口段之外，仍采用）"
									}
									log.Printf("预置地址 %s（%s）校验通过%s，该 IP 跳过扫描", addr, it.name, note)
									mw.Synchronize(func() { refreshResults() })
								} else {
									kind := r.kind
									if kind == "" {
										kind = "超时无报文"
									}
									log.Printf("预置地址 %s（%s）校验未通过（%s），该 IP 按全范围重新扫描", addr, it.name, kind)
								}
								atomic.AddInt64(&reDone, 1)
							}
						}()
					}
					for _, it := range inRange {
						if atomic.LoadInt32(&stopFlag) == 1 {
							break
						}
						pch <- it
					}
					close(pch)
					wgP.Wait()

					atomic.StoreInt32(&phase, 0)
					presetOK = len(skipIP)
					log.Printf("预置校验完成：%d 个 IP 校验通过并跳过，%d 个 IP 转入全范围扫描",
						presetOK, presetInRange-presetOK)
					mw.Synchronize(func() {
						progressBar.SetValue(int(atomic.LoadInt64(&doneIPs) * 10000 / totalIPs))
						refreshResults()
					})
				}
			}
		}

		// scanIP 扫完一个 IP：端口从小到大分波探测，命中媒体口即停本 IP
		scanIP := func(ip uint32, dly int) {
			ipStr := intToIP(ip).String()
			setActiveIP(ipStr, ports[0])
			defer clearActiveIP(ipStr)
			var myProbes int64 // 本 IP 实际探测了几个端口

			// probe 受全局 sem 限流，返回当前探测结果
			probe := func(port int, dly int) probeResult {
				if atomic.LoadInt32(&stopFlag) == 1 {
					return probeResult{}
				}
				sem <- struct{}{}
				defer func() { <-sem }()
				if atomic.LoadInt32(&stopFlag) == 1 {
					return probeResult{}
				}
				addr := fmt.Sprintf("%s:%d", ipStr, port)
				curAddr.Store(addr)
				atomic.AddInt64(&portDone, 1)
				atomic.AddInt64(&myProbes, 1)
				return probePort(addr, dly, ifi)
			}

			type hit struct {
				port  int
				addr  string
				media bool
				kind  string
			}
			var ipHits []hit
			addHit := func(port int, addr string) {
				ipHits = append(ipHits, hit{port: port, addr: addr})
			}

			// 按波次探测端口，波次内并发；一旦有媒体端口命中，本IP立即结束
			for base := 0; base < len(ports); base += wave {
				if atomic.LoadInt32(&stopFlag) == 1 {
					break
				}
				if !waitIfPaused() {
					break
				}
				hi := base + wave
				if hi > len(ports) {
					hi = len(ports)
				}
				setActiveIP(ipStr, ports[base])

				var mu sync.Mutex
				var waveHits []hit
				var wg sync.WaitGroup

				for _, port := range ports[base:hi] {
					wg.Add(1)
					go func(port int) {
						defer wg.Done()
						r := probe(port, dly)
						if r.open {
							mu.Lock()
							waveHits = append(waveHits, hit{port: port, addr: fmt.Sprintf("%s:%d", ipStr, port), media: r.media, kind: r.kind})
							mu.Unlock()
						}
					}(port)
				}
				wg.Wait()

				if len(waveHits) == 0 {
					continue
				}

				sort.Slice(waveHits, func(i, j int) bool { return waveHits[i].port < waveHits[j].port })

				var mediaHits []hit
				for _, h := range waveHits {
					if h.media {
						mediaHits = append(mediaHits, h)
					}
				}

				if len(mediaHits) == 0 {
					if mediaOnly {
						// 只有 FEC / 非媒体口，不当作命中，继续往后扫
						for _, h := range waveHits {
							log.Printf("端口 %s 非媒体流（%s），跳过", h.addr, h.kind)
						}
						continue
					}
					mediaHits = waveHits
				} else if mediaOnly {
					for _, h := range waveHits {
						if !h.media {
							log.Printf("端口 %s 非媒体流（%s），跳过", h.addr, h.kind)
						}
					}
				}

				for _, h := range mediaHits {
					addHit(h.port, h.addr)
				}

				// 同一路节目常成对占用相邻端口；补测命中最大端口之后的 2 个端口，
				// 避免端口对正好跨在批次边界上被截掉一半。
				maxPort := mediaHits[len(mediaHits)-1].port
				var mu2 sync.Mutex
				var wg2 sync.WaitGroup
				for k := 1; k <= 2; k++ {
					next := maxPort + k
					if !inSegs(segs, next) {
						break
					}
					wg2.Add(1)
					go func(port int) {
						defer wg2.Done()
						addr := fmt.Sprintf("%s:%d", ipStr, port)
						r := probe(port, dly)
						if !r.open {
							return
						}
						if mediaOnly && !r.media {
							log.Printf("端口 %s 非媒体流（%s），跳过", addr, r.kind)
							return
						}
						mu2.Lock()
						ipHits = append(ipHits, hit{port: port, addr: addr, media: r.media, kind: r.kind})
						mu2.Unlock()
					}(next)
				}
				wg2.Wait()

				break
			}

			if len(ipHits) > 0 {
				sort.Slice(ipHits, func(i, j int) bool { return ipHits[i].port < ipHits[j].port })
				addrs := make([]string, 0, len(ipHits))
				seen := make(map[int]bool, len(ipHits))
				for _, h := range ipHits {
					if seen[h.port] {
						continue
					}
					seen[h.port] = true
					addrs = append(addrs, h.addr)
				}

				log.Printf("%s 命中 %d 个端口（%s），本IP停止后续端口扫描",
					ipStr, len(addrs), strings.Join(addrs, ", "))

				resMu.Lock()
				resultsByIP[ipStr] = addrs
				resMu.Unlock()

				mw.Synchronize(func() { refreshResults() })
			} else if atomic.LoadInt32(&stopFlag) == 0 && atomic.LoadInt32(&phase) == 0 {
				// 第一遍没扫到，记下来做复查（延迟翻倍再扫一次）
				missedMu.Lock()
				missed = append(missed, ip)
				missedMu.Unlock()
			}

			atomic.AddInt64(&ipProbeSum, atomic.LoadInt64(&myProbes))
		}

		// IP 生产 → 若干 IP 工作协程并发消费
		var wgIP sync.WaitGroup
		ipCh := make(chan uint32, ipConc)
		for k := 0; k < ipConc; k++ {
			wgIP.Add(1)
			go func() {
				defer wgIP.Done()
				for ip := range ipCh {
					// 停止后只把队列清空，避免生产端阻塞；不再探测、不计数
					if atomic.LoadInt32(&stopFlag) == 1 {
						continue
					}
					if !waitIfPaused() {
						continue
					}
					scanIP(ip, delayMs)
					atomic.AddInt64(&doneIPs, 1)
				}
			}()
		}

		for ip := s; ipLessOrEqual(ip, e); ip++ {
			if atomic.LoadInt32(&stopFlag) == 1 {
				break
			}
			if skipIP[ip] {
				continue // 预置列表已校验通过，本 IP 不再扫描
			}
			ipCh <- ip
		}
		close(ipCh)
		wgIP.Wait()

		// 复查：第一遍没命中的 IP 用翻倍延迟再扫一遍。
		// WiFi 下 IGMP 加入生效慢，首包常常晚于收包窗口，这一遍专门捞这类漏掉的频道。
		if atomic.LoadInt32(&stopFlag) == 0 && recheckBox != nil && recheckBox.Checked() {
			missedMu.Lock()
			todo := append([]uint32(nil), missed...)
			missed = nil
			missedMu.Unlock()

			if len(todo) > 0 {
				firstFound := mapLen()
				atomic.StoreInt32(&phase, 1)
				atomic.StoreInt64(&reTotal, int64(len(todo)))
				atomic.StoreInt64(&reDone, 0)
				log.Printf("第一遍命中 %d 个 IP，%d 个 IP 无命中，开始复查（延迟 %d → %d ms）",
					firstFound, len(todo), delayMs, delayMs*2)

				var wgR sync.WaitGroup
				ch := make(chan uint32, ipConc)
				for k := 0; k < ipConc; k++ {
					wgR.Add(1)
					go func() {
						defer wgR.Done()
						for ip := range ch {
							if atomic.LoadInt32(&stopFlag) == 1 {
								continue
							}
							if !waitIfPaused() {
								continue
							}
							scanIP(ip, delayMs*2)
							atomic.AddInt64(&reDone, 1)
						}
					}()
				}
				for _, ip := range todo {
					if atomic.LoadInt32(&stopFlag) == 1 {
						break
					}
					ch <- ip
				}
				close(ch)
				wgR.Wait()

				after := mapLen()
				log.Printf("复查完成：复查 %d 个 IP，新命中 %d 个，媒体口 IP 数 %d → %d",
					len(todo), after-firstFound, firstFound, after)
				atomic.StoreInt32(&phase, 0)
			} else {
				log.Printf("第一遍已覆盖全部 IP，无需复查")
			}
		}

		close(tickerStop)
		<-tickerDone

		d := atomic.LoadInt64(&doneIPs)
		if d > totalIPs {
			d = totalIPs
		}
		list := snapshotAddrs()
		found := len(list)

		stopped := atomic.LoadInt32(&stopFlag) == 1
		fails := atomic.LoadInt64(&probeFail)
		pd := atomic.LoadInt64(&portDone)
		elapsed := time.Since(startAt).Seconds()
		portText := fmt.Sprintf("端口: %s / %s（%s）　　用时 %s",
			fmtThousands(pd), fmtThousands(totalPorts), fmtPercent(pd, totalPorts), fmtDuration(elapsed))
		if pd > totalPorts {
			portText = fmt.Sprintf("端口: %s 个（含复查）　　用时 %s", fmtThousands(pd), fmtDuration(elapsed))
		}
		mw.Synchronize(func() {
			progressBar.SetValue(int(d * 10000 / totalIPs))
			progressLbl.SetText(fmt.Sprintf("进度: %d/%d IP", d, totalIPs))
			totalLbl.SetText(fmt.Sprintf("总数: %d IP，失败: %d", totalIPs, fails))
			portLbl.SetText(portText)
			currentLbl.SetText("正在扫描的 IP: 0 个")
			if statusLbl != nil {
				if stopped {
					statusLbl.SetText("已停止")
				} else {
					statusLbl.SetText("✔ 扫描完成")
				}
			}
			if activeView != nil {
				activeView.Invalidate()
			}
			refreshResults()
			startBtn.SetEnabled(true)
			pauseBtn.SetText("暂停")
			pauseBtn.SetEnabled(false)
			stopBtn.SetEnabled(false)
			saveBtn.SetEnabled(true)
		})

		atomic.StoreInt32(&scanning, 0)
		time.AfterFunc(400*time.Millisecond, func() {
			mw.Synchronize(func() {
				if activeView != nil {
					activeView.Invalidate()
				}
			})
		})
		log.Printf("扫描结束，共扫描 %d 个IP，探测 %d 个端口（该范围理论上限 %d，含命中即停与复查），耗时 %s，发现 %d 个媒体口（分布在 %d 个IP）",
			d, pd, totalPorts, fmtDuration(elapsed), found, mapLen())
		if fails > 0 {
			log.Printf("探测失败 %d 次（socket 创建或加入组播组失败）；失败即视为该端口无流，可能造成漏扫，建议降低总并发或加大组播延迟后重扫", fails)
		} else {
			log.Printf("探测失败 0 次，本范围未因资源不足漏扫")
		}
		if presetInRange > 0 {
			log.Printf("预置列表：范围内 %d 条，校验通过直接采用 %d 个 IP，其余 %d 个 IP 走了全范围扫描",
				presetInRange, presetOK, presetInRange-presetOK)
		}
	}()
}

// presetEntry 预置列表里的一条地址
type presetEntry struct {
	ip    uint32
	port  int
	name  string
	group string
}

// fetchPresetList 拉取并解析预置地址清单。
//
// 兼容两种写法：纯 IP:端口 一行一条，或 m3u 风格的「频道名,rtp://IP:端口」；
// 忽略空行、#genre# 分组行和无法解析的行。
func fetchPresetList(url string) ([]presetEntry, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	text := strings.TrimPrefix(string(body), "\ufeff")

	var out []presetEntry
	curGroup := ""
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" {
			continue
		}
		// 「县级高清,#genre#」这种分组行：记下当前分组，后续条目归入该组
		if strings.HasSuffix(line, "#genre#") {
			curGroup = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(strings.TrimSuffix(line, "#genre#")), ","))
			continue
		}
		name, addr := "", line
		if i := strings.Index(line, ","); i >= 0 {
			name = strings.TrimSpace(line[:i])
			addr = strings.TrimSpace(line[i+1:])
		}
		addr = strings.TrimPrefix(addr, "rtp://")
		addr = strings.TrimPrefix(addr, "udp://")
		addr = strings.TrimPrefix(addr, "@")
		host, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			continue
		}
		ip := net.ParseIP(strings.TrimSpace(host))
		if ip == nil || ip.To4() == nil {
			continue
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			continue
		}
		out = append(out, presetEntry{ip: ipToInt(ip), port: port, name: name, group: curGroup})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("清单里没有可识别的 IP:端口")
	}
	return out, nil
}

// mapLen 返回命中的 IP 个数
func mapLen() int {
	resMu.Lock()
	defer resMu.Unlock()
	return len(resultsByIP)
}

// fmtThousands 给整数加千分位，1,497,390 这种读起来直观
func fmtThousands(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	var b strings.Builder
	for i, ch := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(ch)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// fmtPercent 返回 a/b 的百分比，保留一位小数
func fmtPercent(a, b int64) string {
	if b <= 0 {
		return "0.0%"
	}
	return fmt.Sprintf("%.1f%%", float64(a)*100/float64(b))
}

// fmtDuration 把秒数写成中文时长
func fmtDuration(secs float64) string {
	if secs < 0 {
		secs = 0
	}
	s := int64(secs + 0.5)
	switch {
	case s < 60:
		return fmt.Sprintf("%d 秒", s)
	case s < 3600:
		return fmt.Sprintf("%d 分 %d 秒", s/60, s%60)
	default:
		return fmt.Sprintf("%d 小时 %d 分", s/3600, (s%3600)/60)
	}
}

// estimateRemain 估算剩余时间
//
// 思路：已完成的 IP 各自花了多少端口探测是已知的（命中即停会让有流的 IP 少探很多），
// 用"已完成 IP 的平均探测数 × 剩余 IP 数"推算还要探测多少端口，再除以当前速率。
// 只统计已完成 IP，不把正在跑的 IP 算进来，否则平均探测数会被低估的中间态拉偏。
func estimateRemain(start time.Time, portDone, ipProbeSum, doneIPs, totalIPs int64) string {
	if doneIPs < 3 || portDone == 0 {
		return "计算中…"
	}
	elapsed := time.Since(start).Seconds()
	if elapsed <= 0 {
		return "计算中…"
	}
	avgPerIP := float64(ipProbeSum) / float64(doneIPs)
	remainPorts := avgPerIP * float64(totalIPs-doneIPs)
	rate := float64(portDone) / elapsed // 每秒探测数
	if rate <= 0 {
		return "计算中…"
	}
	return "约 " + fmtDuration(remainPorts/rate)
}

type probeResult struct {
	open  bool
	media bool
	kind  string
}

// probePort 加入组播组并等待数据，返回是否开放以及载荷类型
//
// 判定规则：
//   - 超时内收到 2 个及以上报文即认为“有流”；
//   - 目的地址明确属于其它组播组的报文按串台丢弃（Windows 上 x/net/ipv4 未实现
//     控制消息，拿不到目的地址，这一条只在 Linux/macOS 生效）；
//   - 载荷按 TS / RTP-TS / RTP-其它 分类，media=true 表示是可直接播放的媒体流。
func probePort(addr string, timeoutMs int, ifi *net.Interface) probeResult {
	var res probeResult

	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		log.Printf("Error parsing addrport: %v", err)
		return res
	}

	if _, err := net.LookupPort("udp", portStr); err != nil {
		log.Printf("Error parsing port: %v", err)
		return res
	}

	udpAddr, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		log.Printf("Error resolving UDP address: %v", err)
		return res
	}

	conn, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		noteProbeFail(addr, "socket 创建失败", err)
		return res
	}
	defer conn.Close()

	groupIP := net.ParseIP(host)
	if groupIP == nil || !groupIP.IsMulticast() {
		log.Printf("Invalid multicast group IP: %v", groupIP)
		return res
	}

	p := ipv4.NewPacketConn(conn)
	if runtime.GOOS != "windows" {
		if err := p.SetControlMessage(ipv4.FlagDst|ipv4.FlagInterface, true); err != nil {
			log.Printf("Error enabling control message: %v", err)
		}
	}
	if err := p.JoinGroup(ifi, &net.UDPAddr{IP: groupIP}); err != nil {
		noteProbeFail(addr, "加入组播组失败", err)
		return res
	}

	deadline := time.Now().Add(time.Duration(timeoutMs) * time.Millisecond)
	buf := make([]byte, 2048)
	const needPackets = 2
	good, foreign, mediaCount := 0, 0, 0
	firstKind, firstLen, firstHex, lastSrc := "", 0, "", ""

	for good < needPackets {
		if err := conn.SetReadDeadline(deadline); err != nil {
			log.Printf("Error setting deadline: %v", err)
			break
		}
		n, cm, src, err := p.ReadFrom(buf)
		if err != nil {
			break
		}
		if src != nil {
			lastSrc = src.String()
		}
		if cm != nil && cm.Dst != nil && !cm.Dst.Equal(groupIP) && cm.Dst.IsMulticast() {
			foreign++
			continue
		}

		kind := classifyPacket(buf[:n])
		if firstLen == 0 {
			firstLen = n
			m := n
			if m > 8 {
				m = 8
			}
			firstHex = fmt.Sprintf("% x", buf[:m])
			firstKind = kind
		}
		if kind == "TS" || kind == "RTP-TS" {
			mediaCount++
		}
		good++
	}

	if good >= needPackets {
		res.open = true
		res.media = mediaCount > 0
		res.kind = firstKind
		log.Printf("端口 %s 开放：来自 %s，首包 %d 字节 [%s]，类型 %s，媒体包 %d/%d，忽略串台 %d 个",
			addr, lastSrc, firstLen, firstHex, firstKind, mediaCount, good, foreign)
		return res
	}

	if good > 0 || foreign > 0 {
		res.kind = firstKind
		log.Printf("端口 %s 未确认：合格报文 %d 个（需 %d 个），类型 %s，首包 %d 字节 [%s]，忽略串台 %d 个",
			addr, good, needPackets, firstKind, firstLen, firstHex, foreign)
	}
	return res
}

// classifyPacket 判断报文类型：TS / RTP-TS / RTP-其他 / 其他
func classifyPacket(b []byte) string {
	if looksLikeMPEGTS(b) {
		return "TS"
	}
	off, ok := rtpPayloadOffset(b)
	if !ok {
		return "其他"
	}
	if b[1]&0x7F == 33 { // 静态载荷类型 MP2T
		return "RTP-TS"
	}
	payload := b[off:]
	if looksLikeMPEGTS(payload) {
		return "RTP-TS"
	}
	if len(payload) >= 376 && payload[0] == 0x47 && payload[188] == 0x47 {
		return "RTP-TS"
	}
	return "RTP-其他"
}

// rtpPayloadOffset 计算 RTP 载荷偏移（处理 CSRC 与扩展头）
func rtpPayloadOffset(b []byte) (int, bool) {
	if len(b) < 12 || b[0]>>6 != 2 {
		return 0, false
	}
	off := 12 + int(b[0]&0x0F)*4
	if off > len(b) {
		return 0, false
	}
	if b[0]&0x10 != 0 {
		if off+4 > len(b) {
			return 0, false
		}
		extLen := int(binary.BigEndian.Uint16(b[off+2 : off+4]))
		off += 4 + extLen*4
		if off > len(b) {
			return 0, false
		}
	}
	return off, true
}

// looksLikeMPEGTS 判断是否为 MPEG-TS 报文（188 字节整包，同步字节 0x47）
func looksLikeMPEGTS(b []byte) bool {
	n := len(b)
	if n < 188 || n%188 != 0 {
		return false
	}
	if b[0] != 0x47 {
		return false
	}
	if n >= 376 && b[188] != 0x47 {
		return false
	}
	return true
}

// scanResultPath 保存文件固定为程序所在目录下的「扫描结果.txt」（该目录不可写时用当前工作目录）
func scanResultPath() string {
	if exe, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(exe), "扫描结果.txt")
	}
	return "扫描结果.txt"
}

// saveResults 把当前已发现的地址写入「扫描结果.txt」，一行一个 rtp://IP:端口
//
// 不弹文件对话框，扫描过程中随时可点：每次覆盖写入当前最新结果。
func saveResults() {
	list := snapshotAddrs()

	if len(list) == 0 {
		walk.MsgBox(mw, "扫描工具", "当前还没有扫描到结果", walk.MsgBoxIconInformation)
		return
	}

	var sb strings.Builder
	for _, addr := range list {
		fmt.Fprintf(&sb, "rtp://%s\r\n", addr)
	}
	data := []byte(sb.String())

	path := scanResultPath()
	if err := os.WriteFile(path, data, 0666); err != nil {
		// exe 目录不可写（U 盘只读、Program Files 等），退回当前工作目录再试一次
		alt := "扫描结果.txt"
		if err2 := os.WriteFile(alt, data, 0666); err2 != nil {
			log.Printf("无法写入结果文件: %v", err)
			walk.MsgBox(mw, "扫描工具",
				fmt.Sprintf("无法写入结果文件：\n%s\n%v", path, err),
				walk.MsgBoxIconError)
			return
		}
		path = alt
	}

	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	log.Printf("结果已保存到 %s（rtp:// 文本，共 %d 条）", path, len(list))

	if atomic.LoadInt32(&scanning) == 1 {
		// 扫描中不弹模态框，按钮上短暂回显，避免打断扫描
		saveBtn.SetText("已保存")
		time.AfterFunc(1500*time.Millisecond, func() {
			mw.Synchronize(func() { saveBtn.SetText("保存") })
		})
		return
	}

	walk.MsgBox(mw, "扫描工具",
		fmt.Sprintf("结果已保存到\n%s\n共 %d 条（rtp://）", path, len(list)),
		walk.MsgBoxIconInformation)
}

// ---------- 参数区：标签左对齐、定宽 ----------
//
// 标签一律左对齐（AlignNear）且宽度固定，于是第一列标签的左边缘与下方「开始」按钮齐平，
// 各列控件也逐列对齐；标签宽度只留够最长的「预置列表:」。

var paramLabelFont = Font{Family: "Microsoft YaHei", PointSize: 11}

// paramLabelW 参数区标签列宽（固定值，够显示「网络接口:」这类 5 个字符即可）。
var paramLabelW = 76

func paramLabel(text string) Label {
	return Label{
		Text:          text,
		Font:          paramLabelFont,
		TextAlignment: AlignNear,
		MinSize:       Size{Width: paramLabelW},
		MaxSize:       Size{Width: paramLabelW},
	}
}

// ---------- 参数区：8 列 Grid，两行各四组 ----------
//
// 第一行：网络接口 / 起始地址 / 结束地址 / 端口段
// 第二行：总并发数 / 并发地址 / 延迟毫秒 / 预置列表
//
// 「扫描方案」不在参数区：它贴在按钮行最右侧，跟勾选项同一行。

func paramCells(names []string) []Widget {
	return []Widget{
		paramLabel("网络接口:"),
		ComboBox{
			AssignTo:     &ifaceBox,
			Model:        names,
			CurrentIndex: 0,
			Font:         paramLabelFont,
			MinSize:      Size{Width: 220},
			MaxSize:      Size{Width: 100000},
		},
		paramLabel("起始地址:"),
		LineEdit{AssignTo: &startIPEdit, Text: defaultStartIP, Font: paramLabelFont, MinSize: Size{Width: 220}, MaxSize: Size{Width: 100000}},
		paramLabel("结束地址:"),
		LineEdit{AssignTo: &endIPEdit, Text: defaultEndIP, Font: paramLabelFont, MinSize: Size{Width: 220}, MaxSize: Size{Width: 100000}},
		paramLabel("端口区域:"),
		LineEdit{AssignTo: &portSegEdit, Text: defaultPortSegs, Font: paramLabelFont, MinSize: Size{Width: 220}, MaxSize: Size{Width: 100000}},

		paramLabel("总并发数:"),
		LineEdit{AssignTo: &workersEdit, Text: defaultWorkers, Font: paramLabelFont, MinSize: Size{Width: 220}, MaxSize: Size{Width: 100000}},
		paramLabel("并发地址:"),
		LineEdit{AssignTo: &ipConcEdit, Text: defaultIPConc, Font: paramLabelFont, MinSize: Size{Width: 220}, MaxSize: Size{Width: 100000}},
		paramLabel("延迟毫秒:"),
		LineEdit{AssignTo: &delayEdit, Text: defaultDelayMs, Font: paramLabelFont, MinSize: Size{Width: 220}, MaxSize: Size{Width: 100000}},
		paramLabel("预置列表:"),
		LineEdit{AssignTo: &presetEdit, Text: presetPath, Font: paramLabelFont, MinSize: Size{Width: 220}, MaxSize: Size{Width: 100000}},
	}
}

// ---------------- 端口段 ----------------

// portSeg 一个闭区间端口段（含 lo、hi）。
type portSeg struct{ lo, hi int }

// parsePortSegs 解析「端口段」输入：逗号/顿号/分号/空格分隔，每段写 "a-b" 或单个端口。
// 解析后按起点排序并合并重叠或紧邻的段，避免同一端口测两次。
func parsePortSegs(s string) ([]portSeg, error) {
	rep := strings.NewReplacer("，", ",", "、", ",", "；", ",", ";", ",", "\t", ",", " ", ",")
	var segs []portSeg
	for _, part := range strings.Split(rep.Replace(s), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		var lo, hi int
		if i := strings.IndexAny(part, "-~"); i > 0 {
			a, err1 := mustParseInt(strings.TrimSpace(part[:i]))
			b, err2 := mustParseInt(strings.TrimSpace(part[i+1:]))
			if err1 != nil || err2 != nil {
				return nil, fmt.Errorf("「%s」格式不对，应写成 6001-6649", part)
			}
			lo, hi = a, b
		} else {
			a, err := mustParseInt(part)
			if err != nil {
				return nil, fmt.Errorf("「%s」不是数字", part)
			}
			lo, hi = a, a
		}
		if lo < 1 || hi > 65535 || lo > hi {
			return nil, fmt.Errorf("「%s」超出 1-65535 或起止颠倒", part)
		}
		segs = append(segs, portSeg{lo, hi})
	}
	if len(segs) == 0 {
		return nil, fmt.Errorf("没有端口段")
	}
	sort.Slice(segs, func(i, j int) bool { return segs[i].lo < segs[j].lo })
	out := []portSeg{segs[0]}
	for _, s2 := range segs[1:] {
		last := &out[len(out)-1]
		if s2.lo <= last.hi+1 {
			if s2.hi > last.hi {
				last.hi = s2.hi
			}
			continue
		}
		out = append(out, s2)
	}
	return out, nil
}

// segCount 各段端口数之和（段已合并，无重复）。
func segCount(segs []portSeg) int {
	n := 0
	for _, s := range segs {
		n += s.hi - s.lo + 1
	}
	return n
}

// segPortList 展开成升序端口列表。
func segPortList(segs []portSeg) []int {
	ports := make([]int, 0, segCount(segs))
	for _, s := range segs {
		for p := s.lo; p <= s.hi; p++ {
			ports = append(ports, p)
		}
	}
	return ports
}

// inSegs 端口是否落在某个段内。
func inSegs(segs []portSeg, p int) bool {
	for _, s := range segs {
		if p >= s.lo && p <= s.hi {
			return true
		}
	}
	return false
}

// segText 段列表转回 "a-b,c-d" 文本，用于日志。
func segText(segs []portSeg) string {
	parts := make([]string, 0, len(segs))
	for _, s := range segs {
		if s.lo == s.hi {
			parts = append(parts, itoa(s.lo))
		} else {
			parts = append(parts, itoa(s.lo)+"-"+itoa(s.hi))
		}
	}
	return strings.Join(parts, ",")
}
