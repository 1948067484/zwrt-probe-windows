//go:build windows

package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"

	"zwrt-probe-launcher/core"
)

const (
	appTitle       = "ZWRT 通用只读探针启动工具"
	appVersion     = "v1.3.0"
	tftpListenAddr = "0.0.0.0:69"
	defaultLocalIP = "192.168.1.100"
	defaultDevIP   = "192.168.1.1"
	defaultBaud    = 115200
)

var (
	colGreen  = walk.RGB(20, 130, 60)
	colRed    = walk.RGB(190, 40, 40)
	colOrange = walk.RGB(190, 110, 20)
	colGray   = walk.RGB(90, 100, 110)
	colBlue   = walk.RGB(25, 85, 160)
)

type sessionInfo struct {
	started   bool
	start     time.Time
	port      string
	localIP   string
	devIP     string
	loadAddr  uint32
	startMode string
	probeFile string
	probeSHA  string
	probeSize int
	soc       string
	result    string
}

type startConfig struct {
	portName  string
	probe     *core.Probe
	localIP   string
	devIP     string
	loadAddr  uint32
	startMode string
}

type App struct {
	mw *walk.MainWindow

	portCB          *walk.ComboBox
	socCB           *walk.ComboBox
	probeLabel      *walk.TextLabel
	localIPEdit     *walk.LineEdit
	devIPEdit       *walk.LineEdit
	localIPHint     *walk.TextLabel
	loadAddrCB      *walk.ComboBox
	startModeCB     *walk.ComboBox
	chkCollect      *walk.CheckBox
	chkQuick        *walk.CheckBox
	chkExtras       *walk.CheckBox
	btnRefresh      *walk.PushButton
	btnChooseProbe  *walk.PushButton
	btnRestoreProbe *walk.PushButton
	btnNetSettings  *walk.PushButton
	btnStart        *walk.PushButton
	btnStop         *walk.PushButton
	btnTFTPOnly     *walk.PushButton
	btnSendCmd      *walk.PushButton
	btnSaveLog      *walk.PushButton
	btnOpenLogs     *walk.PushButton
	btnWebUI        *walk.PushButton
	statusLabel     *walk.TextLabel
	detailLabel     *walk.TextLabel
	webUILabel      *walk.TextLabel
	progressBar     *walk.ProgressBar
	logEdit         *walk.TextEdit
	manualEdit      *walk.LineEdit

	probes         map[string]*core.Probe
	activeProbe    *core.Probe
	ports          []comPortInfo
	localProbePath string

	initializing bool
	closing      atomic.Bool
	busy         bool

	sessionSeq        int
	sessionActive     bool
	probeReady        bool
	port              *winSerialPort
	console           *core.Console
	cancel            context.CancelFunc
	tftp              *core.TFTPServer
	flow              *core.Flow
	sessionMeta       sessionInfo
	sessionTranscript string
	lastReport        *core.ProbeReport
	lastLogPath       string
	webURL            string

	// 新机型体检版 U-Boot（GitHub Actions 云编译，只处理仓库里没有的机型）
	vendorEdit    *walk.LineEdit
	modelEdit     *walk.LineEdit
	editionCB     *walk.ComboBox
	mdioCB        *walk.ComboBox
	ghRepoEdit    *walk.LineEdit
	ghRefEdit     *walk.LineEdit
	ghTokenEdit   *walk.LineEdit
	btnGenBoard   *walk.PushButton
	genBoardLabel *walk.TextLabel
	genBusy       atomic.Bool
	genCancel     context.CancelFunc
	buildLocCB    *walk.ComboBox
	wslDistroEdit *walk.LineEdit
	wslRepoEdit   *walk.LineEdit

	// 正式版 U-Boot 写入闪存（设备原厂 Linux，Telnet：--check → 备份 mtd → --flash）
	depIPEdit        *walk.LineEdit
	depPortEdit      *walk.LineEdit
	depUserEdit      *walk.LineEdit
	depPassEdit      *walk.LineEdit
	depLocalIPEdit   *walk.LineEdit
	depInstallerEdit *walk.LineEdit
	btnDepChoose     *walk.PushButton
	btnDepCheck      *walk.PushButton
	btnDepBackup     *walk.PushButton
	btnDepFlash      *walk.PushButton
	btnDepReboot     *walk.PushButton
	btnDepClose      *walk.PushButton
	depStatusLabel   *walk.TextLabel
	depSess          *core.DeploySession
	depBusy          atomic.Bool
	depConnected     bool
	depChecked       bool
	depBackedUp      bool
	depFlashed       bool
}

func modeDisplay(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "bootm":
		return "新版 bootm 分步（bootm start / loados / go）"
	case "go":
		return "旧版 go 跳转（go <加载地址+0x40>）"
	default:
		return "自动适配（先 bootm 分步，不支持则 go 跳转）"
	}
}

func resultLabel(tag string) string {
	switch tag {
	case "ok":
		return "成功：探针已运行，自动采集完成并校验通过"
	case "collect-fail":
		return "探针已运行，但自动采集失败"
	case "failed":
		return "失败：未能加载探针"
	case "stopped":
		return "用户停止"
	case "manual":
		return "手动保存"
	}
	return tag
}

func shorten(s string, maxRunes int) string {
	s = strings.TrimSpace(stripNUL(s))
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	if maxRunes <= 1 {
		return string(r[:maxRunes])
	}
	return string(r[:maxRunes-1]) + "…"
}

func main() {
	defer func() {
		if r := recover(); r != nil {
			path := writeCrashLog("main", r)
			walk.MsgBox(nil, "程序异常（已拦截）",
				stripNUL(fmt.Sprintf("程序发生异常：%v\n\n错误日志：\n%s", r, path)),
				walk.MsgBoxOK|walk.MsgBoxIconError)
		}
	}()

	probes, err := core.BuiltinProbes()
	if err != nil {
		walk.MsgBox(nil, appTitle+" 启动失败",
			stripNUL(fmt.Sprintf("内置探针校验失败，程序无法继续：\n%v", err)),
			walk.MsgBoxOK|walk.MsgBoxIconError)
		return
	}
	a := &App{probes: map[string]*core.Probe{}, initializing: true}
	for _, p := range probes {
		a.probes[p.SoC] = p
	}

	title := fmt.Sprintf("%s %s（zwrt-uboot %s 通用只读探针 · ZX279133 / ZX279132）", appTitle, appVersion, core.ProbeUBootVersion)
	err = MainWindow{
		AssignTo: &a.mw,
		Title:    title,
		MinSize:  Size{Width: 1180, Height: 860},
		Size:     Size{Width: 1260, Height: 980},
		Layout: VBox{
			Margins: Margins{Left: 14, Top: 12, Right: 14, Bottom: 12},
			Spacing: 9,
		},
		Children: []Widget{
			Composite{
				Layout: HBox{MarginsZero: true, Spacing: 8},
				Children: []Widget{
					TextLabel{
						Text:      appTitle,
						Font:      Font{Family: "Microsoft YaHei UI", PointSize: 15, Bold: true},
						TextColor: colBlue,
					},
					TextLabel{
						Text:      fmt.Sprintf("%s · 基于 zwrt-uboot %s（%s）通用只读探针", appVersion, core.ProbeUBootVersion, core.ProbeBuild),
						Font:      Font{Family: "Microsoft YaHei UI", PointSize: 10},
						TextColor: colGray,
					},
				},
			},
			TextLabel{
				Text:      "通过串口自动中断原厂 U-Boot，用内置只读 TFTP 把通用探针纯内存加载到 RAM 并启动，自动采集并校验 zwrtprobe 报告；全程不写 Flash。",
				TextColor: colGray,
				MinSize:   Size{Width: 980},
			},
			GroupBox{
				Title:  "1. 串口与探针镜像",
				Layout: VBox{Spacing: 6},
				Children: []Widget{
					Composite{
						Layout: HBox{MarginsZero: true, Spacing: 8},
						Children: []Widget{
							TextLabel{Text: "串口:", MinSize: Size{Width: 42}},
							ComboBox{AssignTo: &a.portCB, MinSize: Size{Width: 360}, StretchFactor: 1},
							PushButton{AssignTo: &a.btnRefresh, Text: "刷新端口", MinSize: Size{Width: 90, Height: 28}, OnClicked: a.onRefreshPorts},
							TextLabel{Text: "波特率 115200 8N1", TextColor: colGray},
							TextLabel{Text: "SoC:", MinSize: Size{Width: 36}},
							ComboBox{AssignTo: &a.socCB, Model: []string{"ZX279133", "ZX279132"}, MinSize: Size{Width: 115}, OnCurrentIndexChanged: a.onSocChanged},
						},
					},
					Composite{
						Layout: HBox{MarginsZero: true, Spacing: 8},
						Children: []Widget{
							TextLabel{AssignTo: &a.probeLabel, Text: "探针：未加载", TextColor: colGray, StretchFactor: 1},
							PushButton{AssignTo: &a.btnChooseProbe, Text: "选择本地探针…", MinSize: Size{Width: 130, Height: 28}, OnClicked: a.onChooseProbe},
							PushButton{AssignTo: &a.btnRestoreProbe, Text: "恢复内置探针", MinSize: Size{Width: 120, Height: 28}, OnClicked: a.onRestoreProbe},
						},
					},
				},
			},
			GroupBox{
				Title:  "2. U-Boot 与网络参数（内置只读 TFTP 监听 UDP 69，仅提供当前探针）",
				Layout: VBox{Spacing: 6},
				Children: []Widget{
					Composite{
						Layout: HBox{MarginsZero: true, Spacing: 8},
						Children: []Widget{
							TextLabel{Text: "本机 IP (serverip):"},
							LineEdit{AssignTo: &a.localIPEdit, Text: defaultLocalIP, MinSize: Size{Width: 118}, OnTextChanged: a.onLocalIPChanged},
							TextLabel{Text: "设备 IP (ipaddr):"},
							LineEdit{AssignTo: &a.devIPEdit, Text: defaultDevIP, MinSize: Size{Width: 118}},
							TextLabel{Text: "加载地址:"},
							ComboBox{AssignTo: &a.loadAddrCB, Model: []string{"0x81000000（默认）", "0x89200000（备用）"}, MinSize: Size{Width: 170}},
							TextLabel{Text: "启动方式:"},
							ComboBox{AssignTo: &a.startModeCB, Model: []string{"自动适配", "新版 bootm 分步", "旧版 go 跳转"}, MinSize: Size{Width: 118}},
						},
					},
					Composite{
						Layout: HBox{MarginsZero: true, Spacing: 8},
						Children: []Widget{
							TextLabel{AssignTo: &a.localIPHint, Text: "", TextColor: colGray, StretchFactor: 1},
							PushButton{AssignTo: &a.btnNetSettings, Text: "打开网络连接设置", MinSize: Size{Width: 140, Height: 28}, OnClicked: a.onNetSettings},
						},
					},
				},
			},
			GroupBox{
				Title:  "3. 一键加载与采集",
				Layout: VBox{Spacing: 6},
				Children: []Widget{
					Composite{
						Layout: HBox{MarginsZero: true, Spacing: 8},
						Children: []Widget{
							PushButton{AssignTo: &a.btnStart, Text: "开始：中断 U-Boot 并加载探针", MinSize: Size{Width: 240, Height: 36}, OnClicked: a.onStart},
							PushButton{AssignTo: &a.btnStop, Text: "停止", MinSize: Size{Width: 80, Height: 36}, OnClicked: a.onStop},
							PushButton{AssignTo: &a.btnTFTPOnly, Text: "仅启动内置 TFTP 服务", MinSize: Size{Width: 170, Height: 36}, OnClicked: a.onTFTPOnly},
							TextLabel{Text: "流程：中断原厂 U-Boot → setenv → tftpboot → bootm/go → 等待探针提示符 → 采集 zwrtprobe", TextColor: colGray},
						},
					},
					Composite{
						Layout: HBox{MarginsZero: true, Spacing: 16},
						Children: []Widget{
							CheckBox{AssignTo: &a.chkCollect, Text: "启动后自动采集 zwrtprobe 报告（推荐）", Checked: true},
							CheckBox{AssignTo: &a.chkQuick, Text: "使用 zwrtprobe quick 快速采集"},
							CheckBox{AssignTo: &a.chkExtras, Text: "同时采集 zwrtnand info / zwrtnet", Checked: true},
						},
					},
					TextLabel{
						AssignTo:  &a.statusLabel,
						Text:      "等待开始…",
						Font:      Font{Family: "Microsoft YaHei UI", PointSize: 10, Bold: true},
						TextColor: colGray,
					},
					TextLabel{
						AssignTo:  &a.detailLabel,
						Text:      "选择串口后点击“开始”。",
						TextColor: colGray,
						MinSize:   Size{Width: 960},
					},
					Composite{
						Layout: HBox{MarginsZero: true, Spacing: 10},
						Children: []Widget{
							ProgressBar{
								AssignTo:      &a.progressBar,
								MinValue:      0,
								MaxValue:      100,
								Value:         0,
								MinSize:       Size{Height: 18},
								StretchFactor: 1,
							},
							TextLabel{
								AssignTo:  &a.webUILabel,
								Text:      "WebUI：未检测",
								TextColor: colGray,
								MinSize:   Size{Width: 330},
							},
							PushButton{
								AssignTo:  &a.btnWebUI,
								Text:      "打开探针 WebUI",
								MinSize:   Size{Width: 120, Height: 28},
								Enabled:   false,
								OnClicked: a.onOpenWebUI,
							},
						},
					},
				},
			},
			GroupBox{
				Title:  "4. 新机型 U-Boot（只处理仓库里没有的机型；编译位置可选 GitHub Actions 云编译 / 本地 WSL2 编译）",
				Layout: VBox{Spacing: 6},
				Children: []Widget{
					Composite{
						Layout: HBox{MarginsZero: true, Spacing: 8},
						Children: []Widget{
							TextLabel{Text: "厂商 vendor:"},
							LineEdit{AssignTo: &a.vendorEdit, MinSize: Size{Width: 100}, CueBanner: "如 acme"},
							TextLabel{Text: "型号 model:"},
							LineEdit{AssignTo: &a.modelEdit, MinSize: Size{Width: 120}, CueBanner: "如 x1"},
							TextLabel{Text: "编译版本:"},
							ComboBox{AssignTo: &a.editionCB, Model: []string{"体检版（只读探针，推荐）", "正式版", "体检版 + 正式版"}, MinSize: Size{Width: 175}},
							TextLabel{Text: "2.5G PHY:"},
							ComboBox{AssignTo: &a.mdioCB, Model: []string{"MDIO0（默认）", "MDIO1"}, MinSize: Size{Width: 115}},
							TextLabel{Text: "仓库:"},
							LineEdit{AssignTo: &a.ghRepoEdit, Text: "1948067484/zwrt-uboot", MinSize: Size{Width: 225}},
							TextLabel{Text: "分支:"},
							LineEdit{AssignTo: &a.ghRefEdit, Text: "main", MinSize: Size{Width: 65}},
						},
					},
					Composite{
						Layout: HBox{MarginsZero: true, Spacing: 8},
						Children: []Widget{
							TextLabel{Text: "编译位置:"},
							ComboBox{AssignTo: &a.buildLocCB, Model: []string{"GitHub Actions 云编译", "本地 WSL2 编译"}, MinSize: Size{Width: 175}, OnCurrentIndexChanged: a.onBuildLocChanged},
							TextLabel{Text: "WSL 发行版:"},
							LineEdit{AssignTo: &a.wslDistroEdit, Text: "Ubuntu", MinSize: Size{Width: 75}},
							TextLabel{Text: "WSL 仓库路径:"},
							LineEdit{AssignTo: &a.wslRepoEdit, Text: "~/zwrt-uboot", MinSize: Size{Width: 190}, CueBanner: "WSL 里的 zwrt-uboot（需含 probe_to_uboot.py）"},
							TextLabel{Text: "本地模式：在 WSL2 里直接运行同一脚本，不需要 GitHub Token；仓库需已装好 ARM64 交叉工具链与 dtc", TextColor: colGray, StretchFactor: 1},
						},
					},
					Composite{
						Layout: HBox{MarginsZero: true, Spacing: 8},
						Children: []Widget{
							TextLabel{Text: "GitHub Token:"},
							LineEdit{AssignTo: &a.ghTokenEdit, PasswordMode: true, MinSize: Size{Width: 250}, CueBanner: "Actions 读写权限（仅本次运行使用，不落盘）"},
							PushButton{AssignTo: &a.btnGenBoard, Text: "生成体检版 U-Boot（云编译）", MinSize: Size{Width: 230, Height: 30}, OnClicked: a.onGenerateBoard},
							TextLabel{AssignTo: &a.genBoardLabel, Text: "采集 CRC32 通过后可用：自动生成 DTS/单板档案，只编译这台新机型", TextColor: colGray, StretchFactor: 1},
						},
					},
				},
			},
			GroupBox{
				Title:  "5. 正式版写入闪存（设备原厂 Linux，Telnet：--check → 备份 mtd → --flash）",
				Layout: VBox{Spacing: 6},
				Children: []Widget{
					Composite{
						Layout: HBox{MarginsZero: true, Spacing: 8},
						Children: []Widget{
							TextLabel{Text: "设备 IP:"},
							LineEdit{AssignTo: &a.depIPEdit, Text: defaultDevIP, MinSize: Size{Width: 115}},
							TextLabel{Text: "端口:"},
							LineEdit{AssignTo: &a.depPortEdit, Text: "23", MinSize: Size{Width: 42}},
							TextLabel{Text: "用户:"},
							LineEdit{AssignTo: &a.depUserEdit, Text: "root", MinSize: Size{Width: 70}},
							TextLabel{Text: "密码:"},
							LineEdit{AssignTo: &a.depPassEdit, PasswordMode: true, MinSize: Size{Width: 105}},
							TextLabel{Text: "本机 IP（可留空自动）:"},
							LineEdit{AssignTo: &a.depLocalIPEdit, MinSize: Size{Width: 115}, CueBanner: "用于设备 wget/curl 回连"},
							TextLabel{Text: "安装器：云编译正式版产物 zwrt-uboot-install-<slug>（ARM64，无扩展名）", TextColor: colGray, StretchFactor: 1},
						},
					},
					Composite{
						Layout: HBox{MarginsZero: true, Spacing: 8},
						Children: []Widget{
							TextLabel{Text: "安装器路径:"},
							LineEdit{AssignTo: &a.depInstallerEdit, MinSize: Size{Width: 300}, StretchFactor: 1, CueBanner: "build/<vendor>-<model>/zwrt-uboot-install-<slug>"},
							PushButton{AssignTo: &a.btnDepChoose, Text: "选择安装器…", MinSize: Size{Width: 110, Height: 28}, OnClicked: a.onDepChooseInstaller},
							PushButton{AssignTo: &a.btnDepCheck, Text: "1) 连接 + --check（只读）", MinSize: Size{Width: 185, Height: 28}, OnClicked: a.onDepConnectCheck},
						},
					},
					Composite{
						Layout: HBox{MarginsZero: true, Spacing: 8},
						Children: []Widget{
							PushButton{AssignTo: &a.btnDepBackup, Text: "2) 备份 mtd → 本机", MinSize: Size{Width: 160, Height: 28}, OnClicked: a.onDepBackup},
							PushButton{AssignTo: &a.btnDepFlash, Text: "3) --flash 写入正式版", MinSize: Size{Width: 170, Height: 28}, OnClicked: a.onDepFlash},
							PushButton{AssignTo: &a.btnDepReboot, Text: "4) 重启设备", MinSize: Size{Width: 100, Height: 28}, OnClicked: a.onDepReboot},
							PushButton{AssignTo: &a.btnDepClose, Text: "断开", MinSize: Size{Width: 70, Height: 28}, OnClicked: a.onDepClose},
							TextLabel{AssignTo: &a.depStatusLabel, Text: "未连接。顺序固定：--check 通过 → 备份 mtd 到本机 → --flash；未备份前禁止写入。", TextColor: colGray, StretchFactor: 1},
						},
					},
				},
			},
			GroupBox{
				Title:         "6. 运行日志与只读命令",
				StretchFactor: 1,
				Layout:        VBox{Spacing: 6},
				Children: []Widget{
					TextEdit{
						AssignTo:      &a.logEdit,
						ReadOnly:      true,
						VScroll:       true,
						HScroll:       true,
						Font:          Font{Family: "Consolas", PointSize: 9},
						MinSize:       Size{Height: 250},
						StretchFactor: 1,
					},
					Composite{
						Layout: HBox{MarginsZero: true, Spacing: 8},
						Children: []Widget{
							TextLabel{Text: "手动只读命令:"},
							LineEdit{
								AssignTo:      &a.manualEdit,
								MinSize:       Size{Width: 220},
								StretchFactor: 1,
								CueBanner:     "如 zwrtprobe、zwrtprobe quick、zwrtnand info、zwrtkey、bdinfo",
								OnKeyDown:     a.onManualKeyDown,
							},
							PushButton{AssignTo: &a.btnSendCmd, Text: "发送", MinSize: Size{Width: 70, Height: 28}, OnClicked: a.onSendManual},
							PushButton{AssignTo: &a.btnSaveLog, Text: "保存日志…", MinSize: Size{Width: 95, Height: 28}, OnClicked: a.onSaveLog},
							PushButton{AssignTo: &a.btnOpenLogs, Text: "打开日志目录", MinSize: Size{Width: 110, Height: 28}, OnClicked: a.onOpenLogs},
						},
					},
				},
			},
			TextLabel{
				Text:      "安全说明：通用探针 100% 锁死 Flash 写入（只读、纯内存运行、断电即恢复）。本工具仅发送 setenv / tftpboot / bootm / go 与只读探针命令；手动命令会拦截写 Flash、改 Env、复位、跳转等危险命令。",
				TextColor: colOrange,
				MinSize:   Size{Width: 960},
			},
			TextLabel{
				Text:      "本工具不刷写、不修改设备任何分区，原厂 U-Boot 与固件保持原状；若加载失败，请保留自动保存在 logs 目录中的会话日志用于排查。",
				TextColor: colGray,
				MinSize:   Size{Width: 960},
			},
		},
	}.Create()
	if err != nil {
		walk.MsgBox(nil, appTitle+" 启动失败", stripNUL(err.Error()), walk.MsgBoxOK|walk.MsgBoxIconError)
		return
	}

	a.mw.Closing().Attach(func(canceled *bool, reason walk.CloseReason) {
		a.shutdown()
	})
	a.initUI()
	a.mw.Run()
}

// initUI populates initial values and startup hints after the window exists.
func (a *App) initUI() {
	a.initializing = true
	a.socCB.SetCurrentIndex(0)
	a.loadAddrCB.SetCurrentIndex(0)
	a.startModeCB.SetCurrentIndex(0)
	a.editionCB.SetCurrentIndex(0)
	a.mdioCB.SetCurrentIndex(0)
	a.buildLocCB.SetCurrentIndex(0)
	if tok := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); tok != "" {
		_ = a.ghTokenEdit.SetText(tok)
	} else if tok := strings.TrimSpace(os.Getenv("GH_TOKEN")); tok != "" {
		_ = a.ghTokenEdit.SetText(tok)
	}
	_ = a.localIPEdit.SetText(defaultLocalIP)
	_ = a.devIPEdit.SetText(defaultDevIP)
	a.refreshPorts()
	a.selectBuiltinProbe("ZX279133")
	a.initializing = false
	a.updateLocalIPHint()
	a.updateControlStates()
	a.updateDepControls()

	a.appendLogDirect(fmt.Sprintf("%s %s 已启动。", appTitle, appVersion))
	for _, soc := range []string{"ZX279133", "ZX279132"} {
		if p := a.probes[soc]; p != nil {
			a.appendLogDirect(fmt.Sprintf("[探针] 内置 zwrt-uboot %s 通用只读探针：%s（%d 字节，SHA256 已校验，SoC=%s）。", core.ProbeUBootVersion, p.FileName, p.Size(), p.SoC))
		}
	}
	a.appendLogDirect("[步骤] ① 接好 USB-TTL（115200 8N1，接调试串口）与网线（接 LAN 口）；② 电脑有线网卡设为 192.168.1.100/24；③ 选择 COM 口；④ 点击“开始”，按提示给设备重新上电。")
	a.appendLogDirect("[提示] 新版原厂 U-Boot 支持 bootm 分步命令；旧版会自动回退 go 0x81000040；若提示内存重叠，加载地址改用 0x89200000。")
	a.appendLogDirect("[提示] 通用探针不做板级网口适配，部分单板 WebUI 可能不可达，一切以串口 CLI 输出为准。")
	if len(a.ports) == 0 {
		a.appendLogDirect("[串口] 未发现串口：请插入 USB-TTL 并安装驱动后点击“刷新端口”。")
	} else {
		a.appendLogDirect(fmt.Sprintf("[串口] 已发现 %d 个串口，当前选择：%s。", len(a.ports), a.selectedPort()))
	}
	found, iface, _ := localIPStatus(a.localIPEdit.Text())
	if found {
		a.appendLogDirect(fmt.Sprintf("[网络] 本机已检测到 IP %s（%s）。", a.localIPEdit.Text(), iface))
	} else {
		a.appendLogDirect("[网络] 本机未检测到 IP 192.168.1.100：请点击“打开网络连接设置”，把连接设备的有线网卡设为 192.168.1.100 / 255.255.255.0。")
	}
}

func (a *App) shutdown() {
	a.closing.Store(true)
	if a.genCancel != nil {
		a.genCancel()
		a.genCancel = nil
	}
	if a.cancel != nil {
		a.cancel()
		a.cancel = nil
	}
	if a.console != nil {
		_ = a.console.Close()
		a.console = nil
	}
	if a.tftp != nil {
		a.tftp.Close()
		a.tftp = nil
	}
	if a.depSess != nil {
		a.depSess.Close()
		a.depSess = nil
	}
}

// ---------------------------------------------------------------------------
// UI thread helpers
// ---------------------------------------------------------------------------

// ui queues fn onto the walk message loop. It is safe to call from any
// goroutine and never blocks the caller.
func (a *App) ui(fn func()) {
	if a.closing.Load() || a.mw == nil {
		return
	}
	a.mw.Synchronize(fn)
}

// appendLogDirect appends to the log view. Must be called on the UI thread.
func (a *App) appendLogDirect(s string) {
	if a.logEdit == nil {
		return
	}
	s = stripNUL(s)
	if s == "" {
		return
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.ReplaceAll(s, "\n", "\r\n")
	a.logEdit.AppendText(s)
	n := a.logEdit.TextLength()
	a.logEdit.SetTextSelection(n, n)
	a.logEdit.ScrollToCaret()
}

// logf is the goroutine-safe logging entry used by core callbacks.
func (a *App) logf(format string, args ...any) {
	line := stripNUL(fmt.Sprintf(format, args...))
	a.ui(func() { a.appendLogDirect(line) })
}

func statusColorFor(p int) walk.Color {
	if p >= 100 {
		return colGreen
	}
	if p > 0 {
		return colBlue
	}
	return colGray
}

func (a *App) setWebUIStateDirect(enabled bool, url string) {
	if a.webUILabel == nil || a.btnWebUI == nil {
		return
	}
	if enabled && url != "" {
		a.webURL = url
		a.webUILabel.SetText("探针 WebUI 可达：" + url)
		a.webUILabel.SetTextColor(colGreen)
		a.btnWebUI.SetEnabled(true)
	} else {
		a.webURL = ""
		a.webUILabel.SetText("WebUI：未检测")
		a.webUILabel.SetTextColor(colGray)
		a.btnWebUI.SetEnabled(false)
	}
}

// updateControlStates must be called on the UI thread.
func (a *App) updateControlStates() {
	cfg := !a.busy
	for _, w := range []walk.Widget{
		a.portCB, a.btnRefresh, a.socCB, a.btnChooseProbe, a.btnRestoreProbe,
		a.localIPEdit, a.devIPEdit, a.loadAddrCB, a.startModeCB,
		a.chkCollect, a.chkQuick, a.chkExtras,
		a.btnStart, a.btnTFTPOnly, a.btnNetSettings,
	} {
		if w != nil {
			w.SetEnabled(cfg)
		}
	}
	if a.btnStop != nil {
		a.btnStop.SetEnabled(a.busy || a.sessionActive || a.tftp != nil || a.console != nil)
	}
	manual := cfg && a.probeReady && a.console != nil
	if a.manualEdit != nil {
		a.manualEdit.SetEnabled(manual)
	}
	if a.btnSendCmd != nil {
		a.btnSendCmd.SetEnabled(manual)
	}
}

// ---------------------------------------------------------------------------
// Serial + TFTP callbacks
// ---------------------------------------------------------------------------

func (a *App) handleSerialOutput(data []byte) {
	if len(data) == 0 || a.closing.Load() {
		return
	}
	clean := stripNUL(core.CleanSerialText(string(data)))
	if clean == "" {
		return
	}
	a.ui(func() { a.appendLogDirect(clean) })
}

// ---------------------------------------------------------------------------
// Probe selection
// ---------------------------------------------------------------------------

func (a *App) selectBuiltinProbe(soc string) {
	if p, ok := a.probes[soc]; ok {
		a.activeProbe = p
		a.localProbePath = ""
		a.updateProbeInfoUI()
	}
}

func (a *App) updateProbeInfoUI() {
	if a.probeLabel == nil {
		return
	}
	p := a.activeProbe
	if p == nil {
		a.probeLabel.SetText("探针：未加载")
		a.probeLabel.SetTextColor(colGray)
		return
	}
	kind := "内置"
	if !p.Builtin {
		kind = "本地"
	}
	sum := p.SHA256
	if len(sum) > 12 {
		sum = sum[:12] + "…"
	}
	a.probeLabel.SetText(fmt.Sprintf("探针（%s）：%s · %d 字节 · SHA256 %s · SoC %s", kind, p.FileName, p.Size(), sum, p.SoC))
	if p.Builtin {
		a.probeLabel.SetTextColor(colGray)
	} else {
		a.probeLabel.SetTextColor(colOrange)
	}
}

func (a *App) selectedSoC() string {
	if a.socCB == nil {
		return ""
	}
	switch a.socCB.CurrentIndex() {
	case 0:
		return "ZX279133"
	case 1:
		return "ZX279132"
	}
	return ""
}

func (a *App) onSocChanged() {
	defer func() {
		if r := recover(); r != nil {
			a.handleCrash("onSocChanged", r)
		}
	}()
	if a.initializing || a.busy {
		return
	}
	soc := a.selectedSoC()
	if soc == "" {
		return
	}
	if a.activeProbe == nil || a.activeProbe.SoC != soc {
		a.selectBuiltinProbe(soc)
		if a.activeProbe != nil {
			a.appendLogDirect("[探针] 已切换 SoC 为 " + soc + "，使用内置探针：" + a.activeProbe.FileName)
		}
	}
}

func (a *App) onChooseProbe() {
	defer func() {
		if r := recover(); r != nil {
			a.handleCrash("onChooseProbe", r)
		}
	}()
	if a.busy {
		return
	}
	dlg := new(walk.FileDialog)
	dlg.Title = "选择 zwrt-uboot 通用探针（.uimg）"
	dlg.Filter = "U-Boot 探针镜像 (*.uimg)|*.uimg|所有文件 (*.*)|*.*"
	dlg.FilterIndex = 1
	accepted, err := dlg.ShowOpen(a.mw)
	if err != nil {
		walk.MsgBox(a.mw, "选择文件失败", stripNUL(err.Error()), walk.MsgBoxOK|walk.MsgBoxIconError)
		return
	}
	if !accepted || strings.TrimSpace(dlg.FilePath) == "" {
		return
	}
	p, err := core.LoadLocalProbe(dlg.FilePath)
	if err != nil {
		walk.MsgBox(a.mw, "本地探针无效", stripNUL(dlg.FilePath+"\n\n"+err.Error()), walk.MsgBoxOK|walk.MsgBoxIconWarning)
		return
	}
	a.activeProbe = p
	a.localProbePath = dlg.FilePath
	if p.SoC == "ZX279133" {
		a.socCB.SetCurrentIndex(0)
	} else if p.SoC == "ZX279132" {
		a.socCB.SetCurrentIndex(1)
	}
	a.updateProbeInfoUI()
	a.appendLogDirect(fmt.Sprintf("[探针] 已切换为本地探针：%s（%d 字节，SoC=%s，SHA256=%s）。", dlg.FilePath, p.Size(), p.SoC, p.SHA256))
	a.appendLogDirect("[提示] 本地探针仅在本次运行中使用，重启工具后自动恢复内置探针。")
}

func (a *App) onRestoreProbe() {
	defer func() {
		if r := recover(); r != nil {
			a.handleCrash("onRestoreProbe", r)
		}
	}()
	if a.busy {
		return
	}
	soc := a.selectedSoC()
	if soc == "" {
		soc = "ZX279133"
	}
	a.selectBuiltinProbe(soc)
	if p := a.activeProbe; p != nil {
		a.appendLogDirect(fmt.Sprintf("[探针] 已恢复内置探针：%s（%d 字节，SHA256 已校验）。", p.FileName, p.Size()))
	}
}

// ---------------------------------------------------------------------------
// Ports + local network
// ---------------------------------------------------------------------------

func pickDefaultPort(ports []comPortInfo) int {
	for i, p := range ports {
		u := strings.ToUpper(p.Desc + " " + p.Port)
		for _, kw := range []string{"USB", "CH340", "CH341", "CH343", "CH9102", "CP210", "FT232", "FT2232", "PL2303", "SILICON", "CDC"} {
			if strings.Contains(u, kw) {
				return i
			}
		}
	}
	return 0
}

func (a *App) refreshPorts() {
	if a.portCB == nil {
		return
	}
	prev := ""
	if idx := a.portCB.CurrentIndex(); idx >= 0 && idx < len(a.ports) {
		prev = a.ports[idx].Port
	}
	ports := listCOMPorts()
	a.ports = ports
	items := make([]string, 0, len(ports))
	for _, p := range ports {
		desc := strings.TrimSpace(p.Desc)
		if desc == "" {
			desc = "串口设备"
		}
		items = append(items, fmt.Sprintf("%s — %s", p.Port, shorten(desc, 46)))
	}
	idx := 0
	switch {
	case len(ports) == 0:
		items = []string{"未发现串口（检查 USB-TTL 驱动后点“刷新端口”）"}
	case prev != "":
		for i, p := range ports {
			if p.Port == prev {
				idx = i
				break
			}
		}
	default:
		idx = pickDefaultPort(ports)
	}
	_ = a.portCB.SetModel(items)
	a.portCB.SetCurrentIndex(idx)
}

func (a *App) selectedPort() string {
	if a.portCB == nil {
		return ""
	}
	idx := a.portCB.CurrentIndex()
	if idx < 0 || idx >= len(a.ports) {
		return ""
	}
	return a.ports[idx].Port
}

func (a *App) onRefreshPorts() {
	defer func() {
		if r := recover(); r != nil {
			a.handleCrash("onRefreshPorts", r)
		}
	}()
	if a.busy {
		return
	}
	a.refreshPorts()
	if len(a.ports) == 0 {
		a.appendLogDirect("[串口] 未发现串口：请插入 USB-TTL 并安装驱动后重试。")
	} else {
		a.appendLogDirect(fmt.Sprintf("[串口] 刷新完成：共 %d 个串口，当前选择 %s。", len(a.ports), a.selectedPort()))
	}
}

type localIPv4Info struct {
	iface string
	ip    string
}

func localIPv4List() []localIPv4Info {
	var out []localIPv4Info
	ifaces, err := net.Interfaces()
	if err != nil {
		return out
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, ad := range addrs {
			ipnet, ok := ad.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipnet.IP.To4()
			if ip4 == nil || ip4.IsLoopback() {
				continue
			}
			out = append(out, localIPv4Info{iface: ifc.Name, ip: ip4.String()})
		}
	}
	return out
}

func localIPStatus(target string) (found bool, iface string, all []string) {
	for _, it := range localIPv4List() {
		all = append(all, it.ip+"("+it.iface+")")
		if it.ip == target {
			found = true
			iface = it.iface
		}
	}
	return found, iface, all
}

func (a *App) onLocalIPChanged() {
	if a.initializing || a.localIPHint == nil {
		return
	}
	a.updateLocalIPHint()
}

func (a *App) updateLocalIPHint() {
	if a.localIPHint == nil || a.localIPEdit == nil {
		return
	}
	target := strings.TrimSpace(a.localIPEdit.Text())
	ip := net.ParseIP(target)
	if ip == nil || ip.To4() == nil {
		a.localIPHint.SetText("本机 IP 格式无效（示例 192.168.1.100）")
		a.localIPHint.SetTextColor(colRed)
		return
	}
	found, iface, all := localIPStatus(ip.To4().String())
	if found {
		a.localIPHint.SetText(fmt.Sprintf("✓ 本机已配置 %s（%s）", target, iface))
		a.localIPHint.SetTextColor(colGreen)
		return
	}
	cur := "无"
	if len(all) > 0 {
		cur = strings.Join(all, "、")
	}
	a.localIPHint.SetText(fmt.Sprintf("✗ 本机未检测到 %s；当前 IPv4：%s", target, shorten(cur, 46)))
	a.localIPHint.SetTextColor(colOrange)
}

func (a *App) onNetSettings() {
	defer func() {
		if r := recover(); r != nil {
			a.handleCrash("onNetSettings", r)
		}
	}()
	cmd := exec.Command("rundll32.exe", "shell32.dll,Control_RunDLL", "ncpa.cpl")
	if err := cmd.Start(); err != nil {
		walk.MsgBox(a.mw, "无法打开网络连接设置", stripNUL("请手动打开：控制面板 → 网络和共享中心 → 更改适配器设置，或按 Win+R 运行 ncpa.cpl。\n\n"+err.Error()), walk.MsgBoxOK|walk.MsgBoxIconWarning)
	}
}

// ---------------------------------------------------------------------------
// Start configuration
// ---------------------------------------------------------------------------

func (a *App) readStartConfig() (*startConfig, error) {
	port := a.selectedPort()
	if port == "" {
		return nil, fmt.Errorf("未选择串口：请插入 USB-TTL 确认驱动已安装，然后点击“刷新端口”")
	}
	soc := a.selectedSoC()
	p := a.activeProbe
	if p == nil {
		return nil, fmt.Errorf("未选择探针镜像")
	}
	if p.SoC != soc {
		return nil, fmt.Errorf("探针 SoC（%s）与当前所选 SoC（%s）不一致，请重新选择探针或恢复内置探针", p.SoC, soc)
	}
	lipRaw := strings.TrimSpace(a.localIPEdit.Text())
	dipRaw := strings.TrimSpace(a.devIPEdit.Text())
	lip := net.ParseIP(lipRaw)
	if lip == nil || lip.To4() == nil {
		return nil, fmt.Errorf("本机 IP“%s”格式无效，应为 IPv4，例如 192.168.1.100", lipRaw)
	}
	dip := net.ParseIP(dipRaw)
	if dip == nil || dip.To4() == nil {
		return nil, fmt.Errorf("设备 IP“%s”格式无效，应为 IPv4，例如 192.168.1.1", dipRaw)
	}
	lip4 := lip.To4()
	dip4 := dip.To4()
	if lip4.Equal(dip4) {
		return nil, fmt.Errorf("本机 IP 与设备 IP 不能相同")
	}
	if lip4[0] != dip4[0] || lip4[1] != dip4[1] || lip4[2] != dip4[2] {
		return nil, fmt.Errorf("本机 IP（%s）与设备 IP（%s）不在同一 /24 网段：U-Boot 将无法访问本机 TFTP，请改为同一网段（如 192.168.1.100 与 192.168.1.1）", lip4.String(), dip4.String())
	}
	loadAddr := core.DefaultLoadAddr
	if a.loadAddrCB != nil && a.loadAddrCB.CurrentIndex() == 1 {
		loadAddr = 0x89200000
	}
	mode := "auto"
	if a.startModeCB != nil {
		switch a.startModeCB.CurrentIndex() {
		case 1:
			mode = "bootm"
		case 2:
			mode = "go"
		}
	}
	return &startConfig{
		portName:  port,
		probe:     p,
		localIP:   lip4.String(),
		devIP:     dip4.String(),
		loadAddr:  loadAddr,
		startMode: mode,
	}, nil
}

// ---------------------------------------------------------------------------
// Session lifecycle
// ---------------------------------------------------------------------------

func (a *App) closeSessionDirect(reason string) {
	if a.cancel != nil {
		a.cancel()
		a.cancel = nil
	}
	if a.console != nil {
		a.sessionTranscript = a.console.Transcript()
		_ = a.console.Close()
		a.console = nil
	}
	wasTFTP := a.tftp != nil
	if a.tftp != nil {
		a.tftp.Close()
		a.tftp = nil
	}
	a.port = nil
	a.sessionActive = false
	a.probeReady = false
	a.flow = nil
	a.busy = false
	if wasTFTP {
		a.appendLogDirect("[TFTP] 内置只读 TFTP 服务已停止。")
	}
	a.setWebUIStateDirect(false, "")
}

func (a *App) logDir() (string, error) {
	base, err := exeDir()
	if err != nil {
		base = os.TempDir()
	}
	dir := filepath.Join(base, "logs")
	if err := os.MkdirAll(dir, 0755); err != nil {
		alt := filepath.Join(os.TempDir(), "zwrt-probe-logs")
		if e2 := os.MkdirAll(alt, 0755); e2 != nil {
			return "", err
		}
		return alt, nil
	}
	return dir, nil
}

func (a *App) currentTranscript() string {
	if a.console != nil {
		a.sessionTranscript = a.console.Transcript()
	}
	return a.sessionTranscript
}

func (a *App) buildLogText(tag string) string {
	now := time.Now()
	m := a.sessionMeta
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("%s %s — 串口会话日志\r\n", appTitle, appVersion))
	sb.WriteString(fmt.Sprintf("生成时间: %s\r\n", now.Format("2006-01-02 15:04:05")))
	if m.started {
		sb.WriteString(fmt.Sprintf("会话开始: %s\r\n", m.start.Format("2006-01-02 15:04:05")))
	}
	sb.WriteString(fmt.Sprintf("结果: %s\r\n", resultLabel(tag)))
	if m.soc != "" {
		sb.WriteString(fmt.Sprintf("探针: %s（SoC %s，%d 字节）\r\n", m.probeFile, m.soc, m.probeSize))
		sb.WriteString(fmt.Sprintf("探针 SHA256: %s\r\n", m.probeSHA))
	}
	if m.port != "" {
		sb.WriteString(fmt.Sprintf("串口: %s @ %d 8N1\r\n", m.port, defaultBaud))
		sb.WriteString(fmt.Sprintf("网络参数: 本机(serverip)=%s 设备(ipaddr)=%s 加载地址=0x%08x 启动方式=%s\r\n", m.localIP, m.devIP, m.loadAddr, modeDisplay(m.startMode)))
	}
	if rep := a.lastReport; rep != nil {
		sb.WriteString(fmt.Sprintf("zwrtprobe 校验: found=%v crcValid=%v lines=%d/%d crc32=0x%08x expected=0x%08x soc=%s profile=%s model=%s\r\n",
			rep.Found, rep.CRCValid, rep.Lines, rep.ExpectedLines, rep.ComputedCRC, rep.ExpectedCRC,
			rep.Meta["soc"], rep.Meta["profile"], rep.Meta["model"]))
		if rep.NANDModel != "" {
			sb.WriteString("NAND: " + rep.NANDModel + "\r\n")
		}
	}
	sb.WriteString("\r\n================ 串口原始记录 ================\r\n")
	tr := a.currentTranscript()
	sb.WriteString(tr)
	if !strings.HasSuffix(tr, "\n") {
		sb.WriteString("\r\n")
	}
	return sb.String()
}

// writeAutoLog saves the current transcript and (if available) the verified
// zwrtprobe block. Must be called on the UI thread.
func (a *App) writeAutoLog(tag string) (logPath, blockPath string) {
	dir, err := a.logDir()
	if err != nil {
		a.appendLogDirect("[警告] 无法创建日志目录：" + err.Error())
		return "", ""
	}
	meta := a.sessionMeta
	soc := strings.ToLower(meta.soc)
	if soc == "" {
		soc = "probe"
	}
	stem := fmt.Sprintf("%s-%s-%s", time.Now().Format("20060102-150405"), soc, tag)
	p := filepath.Join(dir, stem+".log")
	for i := 1; ; i++ {
		if _, err := os.Stat(p); os.IsNotExist(err) {
			break
		}
		p = filepath.Join(dir, fmt.Sprintf("%s-%d.log", stem, i))
	}
	if err := os.WriteFile(p, []byte(a.buildLogText(tag)), 0644); err != nil {
		a.appendLogDirect("[警告] 自动保存日志失败：" + err.Error())
		return "", ""
	}
	if rep := a.lastReport; rep != nil && rep.Found && rep.Block != "" {
		bp := strings.TrimSuffix(p, ".log") + "-zwrtprobe.log"
		if err := os.WriteFile(bp, []byte(rep.Block+"\r\n"), 0644); err == nil {
			blockPath = bp
		}
	}
	return p, blockPath
}

// ---------------------------------------------------------------------------
// Buttons: start / stop / tftp-only
// ---------------------------------------------------------------------------

func (a *App) onStart() {
	defer func() {
		if r := recover(); r != nil {
			a.handleCrash("onStart", r)
		}
	}()
	if a.busy {
		return
	}
	cfg, err := a.readStartConfig()
	if err != nil {
		walk.MsgBox(a.mw, "请先完成配置", stripNUL(err.Error()), walk.MsgBoxOK|walk.MsgBoxIconWarning)
		return
	}
	if found, _, all := localIPStatus(cfg.localIP); !found {
		cur := "（无）"
		if len(all) > 0 {
			cur = strings.Join(all, "，")
		}
		msg := fmt.Sprintf("本机网卡上未检测到 IP %s。\n\n当前本机 IPv4：%s\n\nU-Boot 的 tftpboot 需要访问本机 %s。请先把连接设备的有线网卡设为 %s / 255.255.255.0（可点击“打开网络连接设置”），否则 TFTP 下载会超时。\n\n仍要继续吗？",
			cfg.localIP, cur, cfg.localIP, cfg.localIP)
		if walk.MsgBox(a.mw, "本机未配置 TFTP 服务 IP", stripNUL(msg), walk.MsgBoxYesNo|walk.MsgBoxIconWarning) != walk.DlgCmdYes {
			return
		}
	}
	if a.console != nil || a.sessionActive || a.tftp != nil {
		a.closeSessionDirect("重新开始")
	}
	if a.tftp == nil {
		srv, err := core.ListenTFTP(tftpListenAddr, func(format string, args ...any) {
			a.logf(format, args...)
		})
		if err != nil {
			msg := fmt.Sprintf("无法监听 UDP 69：%v\n\n请确认：\n① 没有其他 TFTP 服务（Tftpd64 / 3CDaemon 等）占用 UDP 69：可执行 netstat -ano | findstr :69 查看；\n② 首次运行请在 Windows 防火墙提示中允许本程序访问网络，或放行 UDP 69 入站；\n③ 如仍失败，可尝试以管理员身份运行本工具。", err)
			walk.MsgBox(a.mw, "内置只读 TFTP 服务启动失败", stripNUL(msg), walk.MsgBoxOK|walk.MsgBoxIconError)
			return
		}
		a.tftp = srv
		a.appendLogDirect("[TFTP] 内置只读 TFTP 服务已启动：监听 UDP 69（仅提供当前探针，拒绝任何写入请求）。")
	}
	a.tftp.SetFile(cfg.probe.FileName, cfg.probe.Data)

	port, err := openSerialPort(cfg.portName, defaultBaud)
	if err != nil {
		msg := fmt.Sprintf("无法打开串口 %s：%v\n\n请确认：\n① USB-TTL 已插好并安装驱动（CH340 / CP2102 / FT232 等）；\n② 串口未被其他终端软件占用（PuTTY / Xshell / MobaXterm / 串口助手）；\n③ 端口号选择正确。", cfg.portName, err)
		walk.MsgBox(a.mw, "打开串口失败", stripNUL(msg), walk.MsgBoxOK|walk.MsgBoxIconError)
		a.updateControlStates()
		return
	}

	a.port = port
	a.console = core.NewConsole(port, a.handleSerialOutput)
	a.sessionSeq++
	seq := a.sessionSeq
	ctx, cancel := context.WithCancel(context.Background())
	a.cancel = cancel
	a.sessionActive = true
	a.probeReady = false
	a.lastReport = nil
	a.sessionTranscript = ""
	a.sessionMeta = sessionInfo{
		started:   true,
		start:     time.Now(),
		port:      cfg.portName,
		localIP:   cfg.localIP,
		devIP:     cfg.devIP,
		loadAddr:  cfg.loadAddr,
		startMode: cfg.startMode,
		probeFile: cfg.probe.FileName,
		probeSHA:  cfg.probe.SHA256,
		probeSize: cfg.probe.Size(),
		soc:       cfg.probe.SoC,
	}
	a.busy = true
	a.progressBar.SetValue(2)
	a.statusLabel.SetText("等待中断原厂 U-Boot…")
	a.statusLabel.SetTextColor(colBlue)
	a.detailLabel.SetText("请立即给设备重新上电或按复位；工具会自动发送回车中断倒计时")
	a.detailLabel.SetTextColor(colGray)
	a.setWebUIStateDirect(false, "")
	a.updateControlStates()

	a.appendLogDirect("")
	a.appendLogDirect(fmt.Sprintf("=== 开始：SoC %s · 探针 %s（%d 字节）· 串口 %s @%d · 本机 %s · 设备 %s · 加载地址 0x%08x · 启动方式：%s ===",
		cfg.probe.SoC, cfg.probe.FileName, cfg.probe.Size(), cfg.portName, defaultBaud, cfg.localIP, cfg.devIP, cfg.loadAddr, modeDisplay(cfg.startMode)))
	a.appendLogDirect("请现在给设备重新上电或按复位；工具会持续发送回车中断原厂 U-Boot，并自动完成 setenv → tftpboot → 启动探针。")

	flow := core.NewFlow(core.FlowConfig{
		Console:   a.console,
		ProbeFile: cfg.probe.FileName,
		ProbeSize: cfg.probe.Size(),
		ProbeSoC:  cfg.probe.SoC,
		LoadAddr:  cfg.loadAddr,
		IPAddr:    cfg.devIP,
		ServerIP:  cfg.localIP,
		StartMode: cfg.startMode,
		Stats:     a.tftp,
		Logf: func(format string, args ...any) {
			a.logf(format, args...)
		},
	})
	a.flow = flow

	opts := core.RunOptions{
		Collect: a.chkCollect.Checked(),
		Quick:   a.chkQuick.Checked(),
		Extras:  a.chkExtras.Checked(),
		Progress: func(p int, title, detail string) {
			a.ui(func() {
				if seq != a.sessionSeq || a.closing.Load() {
					return
				}
				a.progressBar.SetValue(p)
				a.statusLabel.SetText(stripNUL(title))
				a.statusLabel.SetTextColor(statusColorFor(p))
				a.detailLabel.SetText(shorten(detail, 110))
				a.detailLabel.SetTextColor(colGray)
			})
		},
	}

	go func() {
		defer func() {
			if r := recover(); r != nil {
				path := writeCrashLog("flow", r)
				a.ui(func() {
					if seq != a.sessionSeq || a.closing.Load() {
						return
					}
					msg := fmt.Sprintf("流程发生异常：%v\n\n错误日志：%s", r, path)
					a.appendLogDirect("[异常] " + msg)
					a.busy = false
					a.closeSessionDirect("异常")
					a.statusLabel.SetText("流程异常（已拦截）")
					a.statusLabel.SetTextColor(colRed)
					a.detailLabel.SetText(shorten(msg, 110))
					a.detailLabel.SetTextColor(colRed)
					a.updateControlStates()
					walk.MsgBox(a.mw, "程序异常（已拦截）", stripNUL(msg), walk.MsgBoxOK|walk.MsgBoxIconError)
				})
			}
		}()
		rep, runErr := flow.Run(ctx, opts)
		a.onFlowDone(seq, flow, cfg, ctx, rep, runErr)
	}()
}

// onFlowDone runs on the flow goroutine and applies results on the UI thread.
func (a *App) onFlowDone(seq int, flow *core.Flow, cfg *startConfig, ctx context.Context, rep *core.ProbeReport, err error) {
	a.ui(func() {
		defer func() {
			if r := recover(); r != nil {
				a.handleCrash("onFlowDone", r)
			}
		}()
		if seq != a.sessionSeq || a.closing.Load() {
			return
		}
		a.busy = false
		canceled := ctx.Err() != nil
		probeReady := flow.ProbeReady()
		a.lastReport = rep
		switch {
		case err == nil:
			a.sessionActive = true
			a.probeReady = true
			a.progressBar.SetValue(100)
			if rep != nil && rep.CRCValid {
				a.statusLabel.SetText("探针已运行 · zwrtprobe 报告采集完成（CRC32 校验通过）")
				a.statusLabel.SetTextColor(colGreen)
				detail := fmt.Sprintf("SoC=%s · profile=%s · %d 行 · CRC32=0x%08x · 可继续手动执行只读命令",
					rep.Meta["soc"], rep.Meta["profile"], rep.Lines, rep.ExpectedCRC)
				a.detailLabel.SetText(shorten(detail, 110))
				a.detailLabel.SetTextColor(colGreen)
				a.appendLogDirect(fmt.Sprintf("[完成] 通用只读探针已运行，zwrtprobe 报告校验通过（%d 行，CRC32=0x%08x）。", rep.Lines, rep.ExpectedCRC))
				if rep.NANDModel != "" {
					a.appendLogDirect("[完成] NAND：" + rep.NANDModel)
				}
			} else if rep != nil {
				a.statusLabel.SetText("探针已运行（zwrtprobe 报告已收到，但 CRC32 未通过）")
				a.statusLabel.SetTextColor(colOrange)
				a.detailLabel.SetText(fmt.Sprintf("期望 CRC32=0x%08x，实际=0x%08x；可手动执行 zwrtprobe 重试", rep.ExpectedCRC, rep.ComputedCRC))
				a.detailLabel.SetTextColor(colOrange)
				a.appendLogDirect(fmt.Sprintf("[完成] 探针已运行，但 zwrtprobe 块校验未通过：lines=%d/%d crc32=0x%08x expected=0x%08x。", rep.Lines, rep.ExpectedLines, rep.ComputedCRC, rep.ExpectedCRC))
			} else {
				a.statusLabel.SetText("通用只读探针已运行（只读写锁已生效）")
				a.statusLabel.SetTextColor(colGreen)
				a.detailLabel.SetText(shorten(fmt.Sprintf("探针提示符 %s 已就绪；可手动执行 zwrtprobe 等只读命令。", strings.TrimSpace(flow.ProbePrompt())), 110))
				a.detailLabel.SetTextColor(colGreen)
				a.appendLogDirect("[完成] 通用只读探针已运行，提示符已就绪。")
			}
			a.sessionMeta.result = "ok"
			a.updateControlStates()
			logPath, blockPath := a.writeAutoLog("ok")
			if logPath != "" {
				a.lastLogPath = logPath
				a.appendLogDirect("[日志] 会话日志已自动保存：" + logPath)
			}
			if blockPath != "" {
				a.appendLogDirect("[日志] 已导出 zwrtprobe 采集块（可交给 parse_zwrtprobe_log.py 复核）：" + blockPath)
			}
			a.startWebUICheck(cfg.devIP, seq)
		case canceled:
			a.statusLabel.SetText("已停止")
			a.statusLabel.SetTextColor(colGray)
			a.detailLabel.SetText("串口与内置 TFTP 已释放；可重新点击“开始”。")
			a.detailLabel.SetTextColor(colGray)
			a.closeSessionDirect("取消")
			a.updateControlStates()
		case probeReady:
			a.probeReady = true
			a.sessionActive = true
			a.sessionMeta.result = "collect-fail"
			msg := stripNUL(err.Error())
			a.statusLabel.SetText("探针已运行（自动采集失败，可在下方手动执行 zwrtprobe 重试）")
			a.statusLabel.SetTextColor(colOrange)
			a.detailLabel.SetText(shorten(msg, 110))
			a.detailLabel.SetTextColor(colOrange)
			a.appendLogDirect("[采集失败] 探针已运行，但自动采集未完成：" + msg)
			a.updateControlStates()
			logPath, _ := a.writeAutoLog("collect-fail")
			if logPath != "" {
				a.lastLogPath = logPath
				a.appendLogDirect("[日志] 会话日志已自动保存：" + logPath)
			}
			a.startWebUICheck(cfg.devIP, seq)
			walk.MsgBox(a.mw, "自动采集未完成", stripNUL(fmt.Sprintf("通用只读探针已经运行（只读锁生效），串口会话保持打开。\n\n采集失败原因：\n%s\n\n你可以在下方“手动只读命令”中输入 zwrtprobe 重试采集，或输入 zwrtprobe quick 快速采集。\n\n会话日志：\n%s", msg, logPath)), walk.MsgBoxOK|walk.MsgBoxIconWarning)
		default:
			a.sessionMeta.result = "failed"
			msg := stripNUL(err.Error())
			a.statusLabel.SetText("失败：" + shorten(msg, 46))
			a.statusLabel.SetTextColor(colRed)
			a.detailLabel.SetText(shorten(msg, 110))
			a.detailLabel.SetTextColor(colRed)
			a.appendLogDirect("[失败] 加载探针失败：" + msg)
			a.closeSessionDirect("失败")
			a.updateControlStates()
			logPath, _ := a.writeAutoLog("failed")
			if logPath != "" {
				a.lastLogPath = logPath
				a.appendLogDirect("[日志] 会话日志已自动保存：" + logPath)
			}
			tip := fmt.Sprintf("%s\n\n------------------------------\n排查建议：\n· 未出现 U-Boot 提示符：确认串口线接调试口、波特率 115200 8N1，点击开始后已重新给设备上电。\n· TFTP 超时 / 未收到请求：确认电脑有线网卡已设为 %s/24、网线接设备 LAN 口、Windows 防火墙允许 UDP 69。\n· 原厂 U-Boot 不支持 bootm：启动方式改为“自动适配”或“旧版 go 跳转”。\n· 启动无输出或异常：加载地址改用 0x89200000。\n· 提示探针 SoC 不匹配：确认芯片是 ZX279133 还是 ZX279132，并选择对应探针。\n\n会话日志：\n%s", msg, cfg.localIP, logPath)
			walk.MsgBox(a.mw, "加载探针失败", stripNUL(tip), walk.MsgBoxOK|walk.MsgBoxIconError)
		}
	})
}

func (a *App) onStop() {
	defer func() {
		if r := recover(); r != nil {
			a.handleCrash("onStop", r)
		}
	}()
	if !a.busy && !a.sessionActive && a.tftp == nil && a.console == nil {
		a.appendLogDirect("[提示] 当前没有正在运行的会话。")
		return
	}
	if a.cancel != nil {
		a.cancel()
	}
	a.sessionSeq++ // 让旧流程的回调失效
	a.appendLogDirect("[停止] 正在停止流程并释放串口 / 内置 TFTP…")
	if a.console != nil && a.sessionMeta.started {
		if p, _ := a.writeAutoLog("stopped"); p != "" {
			a.lastLogPath = p
			a.appendLogDirect("[日志] 已保存：" + p)
		}
	}
	a.closeSessionDirect("用户停止")
	a.statusLabel.SetText("已停止")
	a.statusLabel.SetTextColor(colGray)
	a.detailLabel.SetText("串口与内置 TFTP 已释放；可重新点击“开始”。")
	a.detailLabel.SetTextColor(colGray)
	a.updateControlStates()
}

func (a *App) onTFTPOnly() {
	defer func() {
		if r := recover(); r != nil {
			a.handleCrash("onTFTPOnly", r)
		}
	}()
	if a.busy {
		return
	}
	p := a.activeProbe
	if p == nil {
		walk.MsgBox(a.mw, "未选择探针", "请先选择探针镜像。", walk.MsgBoxOK|walk.MsgBoxIconWarning)
		return
	}
	if a.tftp != nil {
		a.statusLabel.SetText("内置只读 TFTP 服务已在运行（UDP 69）")
		a.statusLabel.SetTextColor(colBlue)
		a.detailLabel.SetText("当前提供文件：" + a.tftp.FileName())
		a.detailLabel.SetTextColor(colGray)
		a.appendLogDirect("[TFTP] 服务已在运行，当前提供文件：" + a.tftp.FileName())
		return
	}
	srv, err := core.ListenTFTP(tftpListenAddr, func(format string, args ...any) {
		a.logf(format, args...)
	})
	if err != nil {
		msg := fmt.Sprintf("无法监听 UDP 69：%v\n\n请确认：\n① 没有其他 TFTP 服务占用 UDP 69（netstat -ano | findstr :69）；\n② Windows 防火墙允许本程序 / UDP 69 入站；\n③ 必要时以管理员身份运行。", err)
		walk.MsgBox(a.mw, "内置只读 TFTP 服务启动失败", stripNUL(msg), walk.MsgBoxOK|walk.MsgBoxIconError)
		return
	}
	a.tftp = srv
	a.tftp.SetFile(p.FileName, p.Data)
	a.statusLabel.SetText("内置只读 TFTP 服务运行中（仅提供当前探针文件）")
	a.statusLabel.SetTextColor(colBlue)
	a.detailLabel.SetText(shorten(fmt.Sprintf("UDP 69 · 文件 %s（%d 字节）· 本机需有 IP %s；按“停止”可关闭。", p.FileName, p.Size(), strings.TrimSpace(a.localIPEdit.Text())), 110))
	a.detailLabel.SetTextColor(colGray)
	a.appendLogDirect(fmt.Sprintf("[TFTP] 内置只读 TFTP 服务已启动：监听 UDP 69，提供 %s（%d 字节）。", p.FileName, p.Size()))
	a.updateControlStates()
}

// ---------------------------------------------------------------------------
// Manual read-only command / log buttons / WebUI
// ---------------------------------------------------------------------------

func (a *App) onManualKeyDown(key walk.Key) {
	if key == walk.KeyReturn {
		a.onSendManual()
	}
}

func (a *App) onSendManual() {
	defer func() {
		if r := recover(); r != nil {
			a.handleCrash("onSendManual", r)
		}
	}()
	if a.busy {
		a.appendLogDirect("[提示] 自动流程运行中，请等待完成或先点击“停止”。")
		return
	}
	if a.console == nil || !a.probeReady {
		walk.MsgBox(a.mw, "尚无探针会话", "请先点击“开始”让通用探针运行起来，再执行手动只读命令。", walk.MsgBoxOK|walk.MsgBoxIconInformation)
		return
	}
	raw := a.manualEdit.Text()
	cmd := core.NormalizeCommand(raw)
	if cmd == "" {
		return
	}
	if err := core.CheckManualCommand(cmd); err != nil {
		a.appendLogDirect("[拦截] 手动命令被安全策略拒绝：" + strings.TrimSpace(raw))
		walk.MsgBox(a.mw, "命令被安全策略拦截", stripNUL(fmt.Sprintf("命令：%s\n\n%v\n\n为保护设备，本工具只允许在探针 CLI 中执行只读命令。", strings.TrimSpace(raw), err)), walk.MsgBoxOK|walk.MsgBoxIconWarning)
		return
	}
	if _, err := a.console.Write([]byte(cmd + "\r")); err != nil {
		a.appendLogDirect("[失败] 串口写入失败：" + err.Error())
		walk.MsgBox(a.mw, "发送失败", stripNUL(err.Error()), walk.MsgBoxOK|walk.MsgBoxIconError)
		return
	}
	a.appendLogDirect("（手动发送）→ " + cmd)
	_ = a.manualEdit.SetText("")
}

func (a *App) onSaveLog() {
	defer func() {
		if r := recover(); r != nil {
			a.handleCrash("onSaveLog", r)
		}
	}()
	if strings.TrimSpace(a.currentTranscript()) == "" {
		walk.MsgBox(a.mw, "暂无日志", "当前还没有串口会话日志可保存。", walk.MsgBoxOK|walk.MsgBoxIconInformation)
		return
	}
	dlg := new(walk.FileDialog)
	dlg.Title = "保存串口会话日志"
	dlg.Filter = "日志文件 (*.log)|*.log|所有文件 (*.*)|*.*"
	dlg.FilterIndex = 1
	dlg.FilePath = fmt.Sprintf("zwrt-probe-%s.log", time.Now().Format("20060102-150405"))
	accepted, err := dlg.ShowSave(a.mw)
	if err != nil {
		walk.MsgBox(a.mw, "保存日志失败", stripNUL(err.Error()), walk.MsgBoxOK|walk.MsgBoxIconError)
		return
	}
	if !accepted || strings.TrimSpace(dlg.FilePath) == "" {
		return
	}
	p := dlg.FilePath
	if err := os.WriteFile(p, []byte(a.buildLogText("manual")), 0644); err != nil {
		walk.MsgBox(a.mw, "保存日志失败", stripNUL(err.Error()), walk.MsgBoxOK|walk.MsgBoxIconError)
		return
	}
	a.lastLogPath = p
	a.appendLogDirect("[日志] 已保存：" + p)
	extra := ""
	if rep := a.lastReport; rep != nil && rep.Found && rep.Block != "" {
		bp := strings.TrimSuffix(p, ".log") + "-zwrtprobe.log"
		if err := os.WriteFile(bp, []byte(rep.Block+"\r\n"), 0644); err == nil {
			a.appendLogDirect("[日志] 已导出 zwrtprobe 采集块：" + bp)
			extra = "\n\nzwrtprobe 采集块已导出：\n" + bp + "\n可直接交给 zwrt-uboot/tools/zwrt_zte/parse_zwrtprobe_log.py 复核。"
		}
	}
	walk.MsgBox(a.mw, "日志已保存", stripNUL("会话日志已保存到：\n"+p+extra), walk.MsgBoxOK|walk.MsgBoxIconInformation)
}

func (a *App) onOpenLogs() {
	defer func() {
		if r := recover(); r != nil {
			a.handleCrash("onOpenLogs", r)
		}
	}()
	dir, err := a.logDir()
	if err != nil {
		walk.MsgBox(a.mw, "无法打开日志目录", stripNUL(err.Error()), walk.MsgBoxOK|walk.MsgBoxIconError)
		return
	}
	if err := exec.Command("explorer.exe", dir).Start(); err != nil {
		walk.MsgBox(a.mw, "无法打开日志目录", stripNUL("日志目录：\n"+dir+"\n\n"+err.Error()), walk.MsgBoxOK|walk.MsgBoxIconWarning)
	}
}

func (a *App) startWebUICheck(devIP string, seq int) {
	go func() {
		url := "http://" + devIP + "/"
		client := &http.Client{Timeout: 1200 * time.Millisecond}
		reachable := false
		for i := 0; i < 4; i++ {
			resp, err := client.Get(url)
			if err == nil {
				_ = resp.Body.Close()
				reachable = true
				break
			}
			time.Sleep(1500 * time.Millisecond)
		}
		a.ui(func() {
			if seq != a.sessionSeq || a.closing.Load() {
				return
			}
			if reachable {
				a.setWebUIStateDirect(true, url)
				a.appendLogDirect("[WebUI] 探针 HTTP 服务可达：" + url + "（取决于当前单板网口与通用探针的板级适配情况）")
			} else {
				a.setWebUIStateDirect(false, "")
				a.appendLogDirect("[WebUI] 未检测到探针 HTTP 服务（通用探针不做板级 PHY 复位/引脚映射，部分单板网口不通属正常现象，以串口 CLI 输出为准）。")
			}
		})
	}()
}

func (a *App) onOpenWebUI() {
	defer func() {
		if r := recover(); r != nil {
			a.handleCrash("onOpenWebUI", r)
		}
	}()
	url := a.webURL
	if url == "" {
		return
	}
	if err := exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", url).Start(); err != nil {
		walk.MsgBox(a.mw, "无法打开 WebUI", stripNUL("请手动在浏览器中打开："+url+"\n\n"+err.Error()), walk.MsgBoxOK|walk.MsgBoxIconWarning)
	}
}

// ---------------------------------------------------------------------------
// New-board checkup U-Boot (GitHub Actions cloud build)
// ---------------------------------------------------------------------------

// setGenControlsEnabled toggles the new-board input group. UI thread only.
func (a *App) setGenControlsEnabled(enabled bool) {
	for _, w := range []walk.Widget{
		a.vendorEdit, a.modelEdit, a.editionCB, a.mdioCB, a.buildLocCB,
		a.ghRepoEdit, a.ghRefEdit, a.ghTokenEdit, a.wslDistroEdit, a.wslRepoEdit, a.btnGenBoard,
	} {
		if w != nil {
			w.SetEnabled(enabled)
		}
	}
	if enabled {
		a.onBuildLocChanged()
	}
}

func (a *App) buildLocalMode() bool {
	return a.buildLocCB != nil && a.buildLocCB.CurrentIndex() == 1
}

// onBuildLocChanged toggles GitHub vs local-WSL2 inputs. UI thread only.
func (a *App) onBuildLocChanged() {
	if a.buildLocCB == nil || a.genBusy.Load() {
		return
	}
	local := a.buildLocalMode()
	for _, w := range []walk.Widget{a.ghRepoEdit, a.ghRefEdit, a.ghTokenEdit} {
		if w != nil {
			w.SetEnabled(!local)
		}
	}
	for _, w := range []walk.Widget{a.wslDistroEdit, a.wslRepoEdit} {
		if w != nil {
			w.SetEnabled(local)
		}
	}
	if a.btnGenBoard != nil {
		if local {
			a.btnGenBoard.SetText("本地 WSL2 编译 U-Boot")
		} else {
			a.btnGenBoard.SetText("生成体检版 U-Boot（云编译）")
		}
	}
	if a.genBoardLabel != nil {
		if local {
			a.genBoardLabel.SetText("本地模式：在 WSL2 里运行 probe_to_uboot.py，产物复制回 build/<vendor>-<model>/")
		} else {
			a.genBoardLabel.SetText("采集 CRC32 通过后可用：自动生成 DTS/单板档案，只编译这台新机型")
		}
		a.genBoardLabel.SetTextColor(colGray)
	}
}

func (a *App) onGenerateBoard() {
	defer func() {
		if r := recover(); r != nil {
			a.handleCrash("onGenerateBoard", r)
		}
	}()
	if a.genBusy.Load() {
		return
	}
	rep := a.lastReport
	if rep == nil || !rep.CRCValid || strings.TrimSpace(rep.Block) == "" {
		walk.MsgBox(a.mw, "还没有可用的探针数据",
			stripNUL("请先点击“开始：中断 U-Boot 并加载探针”，完成一次 CRC32 校验通过的 zwrtprobe 采集，\n再根据这台新设备的探针数据生成体检版 U-Boot。\n\n（本功能只处理仓库里没有的全新机型；已有 31 款机型不在此处编译。）"),
			walk.MsgBoxOK|walk.MsgBoxIconWarning)
		return
	}
	vendor := strings.TrimSpace(a.vendorEdit.Text())
	model := strings.TrimSpace(a.modelEdit.Text())
	edition := "probe"
	switch a.editionCB.CurrentIndex() {
	case 1:
		edition = "prod"
	case 2:
		edition = "both"
	}
	mdio := "0"
	if a.mdioCB.CurrentIndex() == 1 {
		mdio = "1"
	}
	localMode := a.buildLocalMode()
	distro := strings.TrimSpace(a.wslDistroEdit.Text())
	if distro == "" {
		distro = "Ubuntu"
	}
	repoDir := strings.TrimSpace(a.wslRepoEdit.Text())
	if repoDir == "" {
		repoDir = "~/zwrt-uboot"
	}
	repo := strings.TrimSpace(a.ghRepoEdit.Text())
	ref := strings.TrimSpace(a.ghRefEdit.Text())
	token := strings.TrimSpace(a.ghTokenEdit.Text())
	if token == "" {
		token = strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
	}
	if token == "" {
		token = strings.TrimSpace(os.Getenv("GH_TOKEN"))
	}
	if err := core.ValidateNewBoardFields(vendor, model, edition, mdio); err != nil {
		walk.MsgBox(a.mw, "新机型参数不完整", stripNUL(err.Error()+"\n\n厂商/型号用于生成 DTS 文件名 zx279133-<vendor>-<model>.dts；只能小写字母、数字、连字符。"),
			walk.MsgBoxOK|walk.MsgBoxIconWarning)
		return
	}
	if !localMode {
		if repo == "" || !strings.Contains(repo, "/") {
			walk.MsgBox(a.mw, "GitHub 仓库格式不正确", "请填写 owner/repo，例如 1948067484/zwrt-uboot。", walk.MsgBoxOK|walk.MsgBoxIconWarning)
			return
		}
		if ref == "" {
			ref = "main"
		}
		if token == "" {
			walk.MsgBox(a.mw, "需要 GitHub Token",
				stripNUL("云编译通过 GitHub Actions workflow_dispatch 触发，需要一个有 Actions 读写权限的 GitHub Token。\n\n"+
					"· 经典 Token：勾选 repo；或 Fine-grained Token：仓库 1948067484/zwrt-uboot 的 Actions: Read and write。\n"+
					"· Token 只保存在本次程序内存中，不写入磁盘；也可用环境变量 GITHUB_TOKEN / GH_TOKEN 提供。\n"+
					"· 仓库里需已推送 .github/workflows/build-from-probe.yml（本会话配套交付）。\n"+
					"· 不想用云编译：把“编译位置”改成“本地 WSL2 编译”。"),
				walk.MsgBoxOK|walk.MsgBoxIconWarning)
			return
		}
	}
	modeName := "云编译"
	if localMode {
		modeName = "本地 WSL2 编译"
	}
	baseDir, err := exeDir()
	if err != nil || baseDir == "" {
		baseDir = os.TempDir()
	}
	destDir := filepath.Join(baseDir, "build", vendor+"-"+model)

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	a.genCancel = cancel
	a.genBusy.Store(true)
	a.setGenControlsEnabled(false)
	if a.btnGenBoard != nil {
		if localMode {
			a.btnGenBoard.SetText("本地 WSL2 编译中…")
		} else {
			a.btnGenBoard.SetText("云编译中…")
		}
	}
	if a.genBoardLabel != nil {
		if localMode {
			a.genBoardLabel.SetText(fmt.Sprintf("正在 WSL2（%s）中编译 %s …", distro, repoDir))
		} else {
			a.genBoardLabel.SetText("已提交 GitHub Actions，等待运行…")
		}
		a.genBoardLabel.SetTextColor(colBlue)
	}
	if localMode {
		a.appendLogDirect(fmt.Sprintf("[新机型] 开始生成 %s/%s（edition=%s，MDIO%s）U-Boot：%s（WSL 发行版 %s，仓库 %s）", vendor, model, edition, mdio, modeName, distro, repoDir))
	} else {
		a.appendLogDirect(fmt.Sprintf("[新机型] 开始生成 %s/%s（edition=%s，MDIO%s）U-Boot：仓库 %s@%s（%s）", vendor, model, edition, mdio, repo, ref, modeName))
	}

	progress := func(msg string) {
		a.ui(func() {
			if a.closing.Load() {
				return
			}
			if a.genBoardLabel != nil {
				a.genBoardLabel.SetText(shorten(msg, 90))
			}
			a.appendLogDirect("[新机型] " + msg)
		})
	}

	go func() {
		defer func() {
			if r := recover(); r != nil {
				a.ui(func() {
					a.genBusy.Store(false)
					a.setGenControlsEnabled(true)
					if a.btnGenBoard != nil {
						a.btnGenBoard.SetText("生成体检版 U-Boot（云编译）")
					}
					a.handleCrash("onGenerateBoard.goroutine", r)
				})
			}
		}()
		var res *core.NewBoardBuildResult
		var callErr error
		if localMode {
			res, callErr = core.LocalBuildNewBoard(ctx, core.LocalBuildOptions{
				Vendor:   vendor,
				Model:    model,
				Edition:  edition,
				MDIOBus:  mdio,
				Distro:   distro,
				RepoDir:  repoDir,
				DestDir:  destDir,
				Progress: progress,
			}, rep.Block)
		} else {
			client := &core.GitHubClient{Token: token}
			res, callErr = client.BuildNewBoardFromProbe(ctx, core.NewBoardOptions{
				Vendor:       vendor,
				Model:        model,
				Edition:      edition,
				MDIOBus:      mdio,
				Repo:         repo,
				Ref:          ref,
				ArtifactsDir: destDir,
				Progress:     progress,
			}, rep.Block)
		}
		cancel()
		a.ui(func() {
			a.genCancel = nil
			a.genBusy.Store(false)
			a.setGenControlsEnabled(true)
			if callErr != nil {
				if a.genBoardLabel != nil {
					a.genBoardLabel.SetText("生成失败：" + shorten(stripNUL(callErr.Error()), 80))
					a.genBoardLabel.SetTextColor(colRed)
				}
				a.appendLogDirect("[新机型] 生成失败：" + stripNUL(callErr.Error()))
				tip := "生成失败：\n" + stripNUL(callErr.Error())
				if res != nil && res.RunURL != "" {
					tip += "\n\n运行页面：" + res.RunURL
				}
				if localMode {
					tip += "\n\n常见原因：\n· WSL 里没有该发行版或未启动过（先在终端运行 wsl -d " + distro + " 确认可用）；\n· WSL 仓库路径不对或缺少 probe_to_uboot.py（需更新仓库到含该脚本的提交）；\n· 未安装 ARM64 交叉工具链/dtc（报错里会给出 apt 安装命令）；\n· 探针日志缺失关键标签（FDT_PART/STOCK_FDT）导致生成失败，可查看 build-local.log。"
				} else {
					tip += "\n\n常见原因：\n· 仓库里还没有 build-from-probe.yml（需先推送配套 workflow 到该分支）；\n· Token 无 Actions 读写权限或已过期；\n· 探针日志缺失关键标签（FDT_PART/STOCK_FDT）导致生成失败，可查看 Actions 运行日志。"
				}
				walk.MsgBox(a.mw, "生成 U-Boot 失败（"+modeName+"）", stripNUL(tip), walk.MsgBoxOK|walk.MsgBoxIconError)
				return
			}
			summary := fmt.Sprintf("云编译成功（%s）。", res.Conclusion)
			if localMode {
				summary = "本地 WSL2 编译成功。"
			}
			if res.UIMG != "" {
				summary = "体检版/正式版 U-Boot 已生成：" + res.UIMG
			}
			if a.genBoardLabel != nil {
				a.genBoardLabel.SetText(shorten(summary, 90))
				a.genBoardLabel.SetTextColor(colGreen)
			}
			a.appendLogDirect("[新机型] 完成：" + summary)
			if res.RunURL != "" {
				a.appendLogDirect("[新机型] 运行页面：" + res.RunURL)
			}
			a.appendLogDirect("[新机型] 产物目录：" + res.DestDir)
			if localMode {
				a.appendLogDirect("[新机型] 本地编译日志：" + filepath.Join(res.DestDir, "build-local.log"))
				a.appendLogDirect("[新机型] 提示：DTS/板级档案已写入 WSL 仓库工作区（未自动提交）；可自行 git status / git diff 检查后提交。")
			}
			installerFound := ""
			if entries, e := os.ReadDir(res.DestDir); e == nil {
				for _, en := range entries {
					if !en.IsDir() && strings.HasPrefix(en.Name(), "zwrt-uboot-install-") {
						installerFound = filepath.Join(res.DestDir, en.Name())
						break
					}
				}
			}
			if installerFound != "" {
				_ = a.depInstallerEdit.SetText(installerFound)
				a.appendLogDirect("[新机型] 已自动填入正式版安装器：" + installerFound)
			}
			var msg string
			if localMode {
				msg = fmt.Sprintf("本地 WSL2 编译成功！\n\n产物目录：%s\n本地编译日志：%s\n", res.DestDir, filepath.Join(res.DestDir, "build-local.log"))
				msg += "\n提示：DTS/板级档案已写入 WSL 里的仓库工作区（未自动提交），可在 WSL 仓库里 git status / git diff 检查；本次未生成 new-board-support.patch。"
			} else {
				msg = fmt.Sprintf("云编译成功！\n\n运行页面：%s\n产物目录：%s\n", res.RunURL, res.DestDir)
			}
			if res.UIMG != "" {
				msg += "\nU-Boot 镜像：\n" + res.UIMG + "\n"
			}
			if res.Report != "" {
				msg += "\n探针/板级报告：\n" + res.Report + "\n"
			}
			if installerFound != "" {
				msg += "\n正式版安装器（ARM64）：\n" + installerFound + "\n（已自动填入第 5 区，可按顺序执行：1) 连接 + --check → 2) 备份 mtd → 3) --flash 写入 → 4) 重启）\n"
			}
			msg += "\n下一步：用 TTL 串口在原厂 U-Boot 下 `tftpboot 0x81000000 <镜像.uimg>` 纯内存启动（0 写入 Flash），核对横幅/提示符/LED/Reset 键/网口/WebUI。"
			if !localMode {
				msg += "\n产物里的 new-board-support.patch 是该新机型的板级支持补丁，验证通过后可合入仓库。"
			}
			walk.MsgBox(a.mw, "U-Boot 生成完成（"+modeName+"）", stripNUL(msg), walk.MsgBoxOK|walk.MsgBoxIconInformation)
		})
	}()
}
