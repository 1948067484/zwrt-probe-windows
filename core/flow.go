package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Console wraps a serial-like ReadWriteCloser, keeps the complete transcript
// and streams freshly received chunks to an optional callback (GUI log pane).
type Console struct {
	rw       io.ReadWriteCloser
	onOutput func([]byte)
	writeMu  sync.Mutex

	mu      sync.Mutex
	buf     []byte
	closed  bool
	readErr error
}

// NewConsole starts a background reader on rw. onOutput may be nil.
func NewConsole(rw io.ReadWriteCloser, onOutput func([]byte)) *Console {
	c := &Console{rw: rw, onOutput: onOutput}
	go c.readLoop()
	return c
}

func (c *Console) readLoop() {
	tmp := make([]byte, 4096)
	for {
		n, err := c.rw.Read(tmp)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, tmp[:n])
			c.mu.Lock()
			c.buf = append(c.buf, chunk...)
			c.mu.Unlock()
			if c.onOutput != nil {
				c.onOutput(chunk)
			}
		}
		if err != nil {
			c.mu.Lock()
			c.closed = true
			c.readErr = err
			c.mu.Unlock()
			return
		}
	}
}

// Mark returns the current transcript length (used as a read offset).
func (c *Console) Mark() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.buf)
}

// Since returns a copy of the transcript starting at byte offset off.
func (c *Console) Since(off int) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	if off < 0 {
		off = 0
	}
	if off >= len(c.buf) {
		return nil
	}
	out := make([]byte, len(c.buf)-off)
	copy(out, c.buf[off:])
	return out
}

// Transcript returns a copy of the whole session transcript.
func (c *Console) Transcript() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return string(c.buf)
}

// Write sends raw bytes to the serial port.
func (c *Console) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.rw.Write(p)
}

// Close closes the underlying serial port; the reader goroutine then exits.
func (c *Console) Close() error {
	return c.rw.Close()
}

// IsClosed reports whether the reader goroutine saw a read error / EOF.
func (c *Console) IsClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// ReadErr returns the read error that ended the reader loop, if any.
func (c *Console) ReadErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.readErr
}

var promptLineRe = regexp.MustCompile(`^(=>|[A-Za-z0-9_.\-]{1,24}[>#])$`)

// tailPrompt inspects the very end of data for a U-Boot-style prompt line
// ("=>", "ZXIC>", "ZWRT-133-PROBE>", "U-Boot#", ...).
func tailPrompt(data []byte) (string, bool) {
	end := len(data)
	for end > 0 && (data[end-1] == ' ' || data[end-1] == '\t' || data[end-1] == 0) {
		end--
	}
	if end == 0 {
		return "", false
	}
	start := end
	for start > 0 {
		b := data[start-1]
		if b == '\n' || b == '\r' {
			break
		}
		start--
	}
	line := strings.TrimSpace(stripANSI(string(data[start:end])))
	if line == "" || len(line) > 48 {
		return "", false
	}
	if promptLineRe.MatchString(line) {
		return line, true
	}
	return "", false
}

func stripANSI(s string) string { return ansiRe.ReplaceAllString(s, "") }

func ctxDone(ctx context.Context) <-chan struct{} {
	if ctx == nil {
		return nil
	}
	return ctx.Done()
}

func ctxErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

// waitPromptLine polls newly received data since off until it ends with a line
// accepted by accept().
func (c *Console) waitPromptLine(off int, accept func(string) bool, timeout time.Duration, ctx context.Context) ([]byte, string, error) {
	deadline := time.Now().Add(timeout)
	for {
		data := c.Since(off)
		if line, ok := tailPrompt(data); ok && accept(line) {
			return data, line, nil
		}
		if err := ctxErr(ctx); err != nil {
			return data, "", err
		}
		if c.IsClosed() {
			return data, "", errors.New("串口已关闭或设备断开")
		}
		if time.Now().After(deadline) {
			return data, "", fmt.Errorf("等待提示符超时（%s）", timeout)
		}
		select {
		case <-ctxDone(ctx):
			return c.Since(off), "", ctxErr(ctx)
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// waitRegex polls data since off until re matches. It returns the matched
// prefix (data up to and including the match).
func (c *Console) waitRegex(off int, re *regexp.Regexp, timeout time.Duration, ctx context.Context) ([]byte, error) {
	deadline := time.Now().Add(timeout)
	for {
		data := c.Since(off)
		if loc := re.FindIndex(data); loc != nil {
			out := make([]byte, loc[1])
			copy(out, data[:loc[1]])
			return out, nil
		}
		if err := ctxErr(ctx); err != nil {
			return data, err
		}
		if c.IsClosed() {
			return data, errors.New("串口已关闭或设备断开")
		}
		if time.Now().After(deadline) {
			return data, fmt.Errorf("等待串口输出超时（%s）", timeout)
		}
		select {
		case <-ctxDone(ctx):
			return c.Since(off), ctxErr(ctx)
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// Timeouts groups every stage timeout of the U-Boot flow.
type Timeouts struct {
	Interrupt   time.Duration // wait for stock U-Boot prompt while sending CR
	Command     time.Duration // ordinary command round trip
	TFTP        time.Duration // tftpboot transfer
	Banner      time.Duration // after jump, wait for PROBE-RO banner
	ProbePrompt time.Duration // wait for ZWRT-133/132-PROBE> prompt
	ProbeRun    time.Duration // zwrtprobe execution
	Extra       time.Duration // zwrtnand info / zwrtnet
}

// DefaultTimeouts returns real-world timeouts suited for a 115200 serial link.
func DefaultTimeouts() Timeouts {
	return Timeouts{
		Interrupt:   45 * time.Second,
		Command:     15 * time.Second,
		TFTP:        90 * time.Second,
		Banner:      30 * time.Second,
		ProbePrompt: 15 * time.Second,
		ProbeRun:    180 * time.Second,
		Extra:       45 * time.Second,
	}
}

// FlowConfig configures a Flow.
type FlowConfig struct {
	Console   *Console
	ProbeFile string // file name sent in tftpboot
	ProbeSize int    // expected byte count reported by U-Boot
	ProbeSoC  string // ZX279133 / ZX279132
	LoadAddr  uint32 // tftpboot download address (default 0x81000000)
	IPAddr    string // U-Boot ipaddr (device)
	ServerIP  string // U-Boot serverip (PC running built-in TFTP)
	StartMode string // auto | bootm | go
	Logf      func(string, ...any)
	Stats     *TFTPServer
	Timeouts  *Timeouts
}

// Flow drives the stock U-Boot console through the generic probe boot.
type Flow struct {
	con         *Console
	probeFile   string
	probeSize   int
	probeSoC    string
	loadAddr    uint32
	ipAddr      string
	serverIP    string
	startMode   string
	logf        func(string, ...any)
	stats       *TFTPServer
	t           Timeouts
	ubPrompt    string
	probePrompt string
	jumpMark    int
}

// NewFlow builds a Flow with sensible defaults.
func NewFlow(cfg FlowConfig) *Flow {
	f := &Flow{
		con:       cfg.Console,
		probeFile: cfg.ProbeFile,
		probeSize: cfg.ProbeSize,
		probeSoC:  strings.ToUpper(cfg.ProbeSoC),
		loadAddr:  cfg.LoadAddr,
		ipAddr:    cfg.IPAddr,
		serverIP:  cfg.ServerIP,
		startMode: strings.ToLower(cfg.StartMode),
		logf:      cfg.Logf,
		stats:     cfg.Stats,
	}
	if f.logf == nil {
		f.logf = func(string, ...any) {}
	}
	if f.loadAddr == 0 {
		f.loadAddr = DefaultLoadAddr
	}
	if f.startMode == "" {
		f.startMode = "auto"
	}
	if cfg.Timeouts != nil {
		f.t = *cfg.Timeouts
	} else {
		f.t = DefaultTimeouts()
	}
	return f
}

// Timeouts returns the active timeout configuration.
func (f *Flow) Timeouts() Timeouts { return f.t }

// ProbeReady reports whether the probe CLI prompt has been reached.
func (f *Flow) ProbeReady() bool { return f.probePrompt != "" }

// ProbePrompt returns the observed probe CLI prompt ("" until ready).
func (f *Flow) ProbePrompt() string { return f.probePrompt }

func (f *Flow) log(format string, args ...any) { f.logf(format, args...) }

func lastLines(s string, n int) string {
	clean := CleanSerialText(s)
	lines := strings.Split(clean, "\n")
	// drop trailing empty lines and echoed CR fragments
	filtered := make([]string, 0, len(lines))
	for _, l := range lines {
		l = strings.TrimRight(l, " \t")
		if strings.TrimSpace(l) == "" {
			continue
		}
		filtered = append(filtered, l)
	}
	if len(filtered) > n {
		filtered = filtered[len(filtered)-n:]
	}
	return strings.Join(filtered, " | ")
}

var errHintRe = regexp.MustCompile(`(?i)(unknown command|usage:|## error|error:|wrong image|bad magic|can't get kernel image|invalid|not supported|unsupported|failed|timeout|tftp error|file not found|retry count exceeded|data abort|synchronous abort)`)

func errorExcerpt(out string, maxLen int) string {
	for _, ln := range strings.Split(CleanSerialText(out), "\n") {
		l := strings.TrimSpace(ln)
		if errHintRe.MatchString(l) {
			if len(l) > maxLen {
				l = l[:maxLen] + "…"
			}
			return l
		}
	}
	return lastLines(out, 2)
}

// Interrupt sends CR repeatedly until a stock U-Boot prompt appears.
func (f *Flow) Interrupt(ctx context.Context, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = f.t.Interrupt
	}
	start := f.con.Mark()
	deadline := time.Now().Add(timeout)
	f.log("等待原厂 U-Boot 提示符：请现在给设备重新上电或按复位（%s 内有效）；工具会每 250ms 发送回车中断倒计时。", timeout)
	var lastSent time.Time
	for {
		if err := ctxErr(ctx); err != nil {
			return err
		}
		data := f.con.Since(start)
		if line, ok := tailPrompt(data); ok {
			f.ubPrompt = line
			f.log("已停在 U-Boot 提示符：%s", line)
			return nil
		}
		if f.con.IsClosed() {
			return errors.New("串口已关闭或设备断开")
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("在 %s 内未检测到 U-Boot 提示符。请确认：① 串口线接在设备调试口、参数 115200 8N1；② 点击“开始”后已重新上电/复位；③ 原厂 U-Boot 倒计时未被设为 0 或禁止中断。最近串口输出：%s", timeout, lastLines(string(data), 4))
		}
		if time.Since(lastSent) >= 250*time.Millisecond {
			_, _ = f.con.Write([]byte("\r"))
			lastSent = time.Now()
		}
		time.Sleep(30 * time.Millisecond)
	}
}

func (f *Flow) writeRaw(cmd string) error {
	f.log("→ %s", cmd)
	if _, err := f.con.Write([]byte(cmd + "\r")); err != nil {
		return fmt.Errorf("串口写入失败：%w", err)
	}
	return nil
}

// SendCommand sends one U-Boot command and waits for the recorded prompt.
func (f *Flow) SendCommand(ctx context.Context, cmd string, timeout time.Duration) (string, error) {
	if timeout <= 0 {
		timeout = f.t.Command
	}
	if f.ubPrompt == "" {
		return "", errors.New("尚未进入 U-Boot 提示符")
	}
	base := f.con.Mark()
	if err := f.writeRaw(cmd); err != nil {
		return "", err
	}
	want := f.ubPrompt
	data, _, err := f.con.waitPromptLine(base, func(l string) bool { return l == want }, timeout, ctx)
	out := CleanSerialText(string(data))
	if err != nil {
		if ce := ctxErr(ctx); ce != nil {
			return out, ce
		}
		return out, fmt.Errorf("等待 U-Boot 提示符“%s”超时（命令：%s，%s）", want, cmd, timeout)
	}
	return out, nil
}

func hasCommandError(out string) bool {
	for _, ln := range strings.Split(CleanSerialText(out), "\n") {
		l := strings.TrimSpace(ln)
		if l == "" || strings.HasPrefix(l, "setenv ") {
			continue
		}
		if errHintRe.MatchString(l) {
			return true
		}
	}
	return false
}

// SetEnv sets U-Boot ipaddr and serverip for the TFTP transfer.
func (f *Flow) SetEnv(ctx context.Context) error {
	pairs := [][2]string{{"ipaddr", f.ipAddr}, {"serverip", f.serverIP}}
	for _, kv := range pairs {
		out, err := f.SendCommand(ctx, "setenv "+kv[0]+" "+kv[1], f.t.Command)
		if err != nil {
			return err
		}
		if hasCommandError(out) {
			return fmt.Errorf("设置 %s 时 U-Boot 返回异常：%s", kv[0], errorExcerpt(out, 160))
		}
	}
	f.log("已设置 U-Boot 网络参数：ipaddr=%s，serverip=%s。", f.ipAddr, f.serverIP)
	return nil
}

var bytesTransferredRe = regexp.MustCompile(`Bytes transferred\s*=\s*(\d+)\s*\(([0-9a-fA-F]+)\s*hex\)`)

// TFTPDownload runs `tftpboot <loadAddr> <probeFile>` and validates the byte
// count reported by U-Boot against the expected probe size.
func (f *Flow) TFTPDownload(ctx context.Context) error {
	var beforeReq, beforeComp int64
	if f.stats != nil {
		beforeReq = f.stats.Requests()
		beforeComp = f.stats.Completed()
	}
	cmd := fmt.Sprintf("tftpboot 0x%08x %s", f.loadAddr, f.probeFile)
	out, err := f.SendCommand(ctx, cmd, f.t.TFTP)
	if ce := ctxErr(ctx); ce != nil {
		return ce
	}
	if err != nil {
		hint := ""
		if f.stats != nil {
			reqs := f.stats.Requests() - beforeReq
			done := f.stats.Completed() - beforeComp
			switch {
			case reqs == 0:
				hint = fmt.Sprintf("内置 TFTP 服务没有收到任何请求：请检查电脑有线网卡是否设为 %s/24、网线是否接在设备 LAN 口、Windows 防火墙是否放行 UDP 69 入站，以及 U-Boot 的 ipaddr/serverip 是否同网段。", f.serverIP)
			case done == 0:
				hint = "设备已向内置 TFTP 服务发起请求，但传输未完成：请检查网线/网口协商或重试。"
			}
		}
		detail := lastLines(out, 4)
		if detail == "" {
			detail = "（无输出）"
		}
		return fmt.Errorf("TFTP 下载失败：%v%s%s", err, hint, appendDetail(detail))
	}
	m := bytesTransferredRe.FindStringSubmatch(out)
	if m == nil {
		ex := errorExcerpt(out, 180)
		hint := ""
		lower := strings.ToLower(out)
		switch {
		case strings.Contains(lower, "file not found"):
			hint = "（U-Boot 未找到文件：请确认 TFTP 服务提供的文件名与命令一致，或重新选择探针）"
		case strings.Contains(lower, "tftp error"):
			hint = "（U-Boot 报告 TFTP 错误：请确认电脑 IP 为 " + f.serverIP + " 且防火墙放行 UDP 69）"
		case strings.Contains(lower, "retry count exceeded"):
			hint = "（网络重试超限：请确认网线接 LAN 口、电脑网卡在 " + f.serverIP[:strings.LastIndex(f.serverIP, ".")] + ".x 网段）"
		}
		return fmt.Errorf("TFTP 下载失败：U-Boot 未报告 “Bytes transferred”（%s）%s", ex, hint)
	}
	n, _ := strconv.Atoi(m[1])
	if n != f.probeSize {
		return fmt.Errorf("TFTP 传输长度不符：U-Boot 报告接收 %d 字节，但探针文件应为 %d 字节，请重试或更换网线。", n, f.probeSize)
	}
	f.log("TFTP 下载完成：U-Boot 报告接收 %d 字节，与探针文件大小一致（校验通过）。", n)
	return nil
}

func appendDetail(detail string) string {
	if detail == "" {
		return ""
	}
	return " 最近输出：" + detail
}

var bootmRejectRe = regexp.MustCompile(`(?i)(unknown command|usage:|## error|error:|wrong image|bad magic|can't get kernel image|invalid|not supported|unsupported|failed)`)

func (f *Flow) bootmStart(ctx context.Context) (bool, string, error) {
	cmd := fmt.Sprintf("bootm start 0x%08x", f.loadAddr)
	out, err := f.SendCommand(ctx, cmd, f.t.Command)
	if ce := ctxErr(ctx); ce != nil {
		return false, out, ce
	}
	if err != nil {
		return false, out, err
	}
	if bootmRejectRe.MatchString(out) {
		return false, out, nil
	}
	return true, out, nil
}

func (f *Flow) bootmLoadAndGo(ctx context.Context) error {
	out, err := f.SendCommand(ctx, "bootm loados", f.t.Command)
	if ce := ctxErr(ctx); ce != nil {
		return ce
	}
	if err != nil {
		return fmt.Errorf("bootm loados 失败：%w%s", err, appendDetail(lastLines(out, 3)))
	}
	if bootmRejectRe.MatchString(out) {
		return fmt.Errorf("bootm loados 报错：%s", errorExcerpt(out, 180))
	}
	f.jumpMark = f.con.Mark()
	return f.writeRaw("bootm go")
}

func (f *Flow) startGo(ctx context.Context) error {
	if err := ctxErr(ctx); err != nil {
		return err
	}
	addr := f.loadAddr + uiHeaderSize
	f.jumpMark = f.con.Mark()
	return f.writeRaw(fmt.Sprintf("go 0x%08x", addr))
}

// StartProbe sends the jump sequence for the selected U-Boot version mode.
// "auto" tries the new-U-Boot `bootm start/loados/go` sequence first and
// falls back to `go <loadAddr+0x40>` on old U-Boot V2.0.x.
func (f *Flow) StartProbe(ctx context.Context) error {
	switch f.startMode {
	case "go":
		f.log("使用旧版 U-Boot 跳转方式：go 0x%08x（跳过 64 字节 uImage 头）。", f.loadAddr+uiHeaderSize)
		return f.startGo(ctx)
	case "bootm":
		ok, out, err := f.bootmStart(ctx)
		if err != nil {
			return fmt.Errorf("发送 bootm start 失败：%w%s", err, appendDetail(lastLines(out, 3)))
		}
		if !ok {
			return fmt.Errorf("当前原厂 U-Boot 不接受 bootm 分步命令（%s）。请把“启动方式”改为“自动适配”或“旧版 U-Boot（go 跳转）”后重试。", errorExcerpt(out, 160))
		}
		return f.bootmLoadAndGo(ctx)
	default: // auto
		ok, out, err := f.bootmStart(ctx)
		if err != nil {
			return fmt.Errorf("发送 bootm start 失败：%w%s", err, appendDetail(lastLines(out, 3)))
		}
		if !ok {
			f.log("原厂 U-Boot 不支持 bootm 分步命令（%s），自动回退旧版跳转：go 0x%08x。", errorExcerpt(out, 120), f.loadAddr+uiHeaderSize)
			return f.startGo(ctx)
		}
		return f.bootmLoadAndGo(ctx)
	}
}

var (
	probeBannerRe = regexp.MustCompile(`PROBE-RO \[(generic-unknown-pcb|per-board [A-Za-z0-9_]+)\]: 100% Flash-Write-Locked`)
	probePromptRe = regexp.MustCompile(`^ZWRT-(133|132)-PROBE>$`)
)

// WaitProbeReady waits for the PROBE-RO banner and then for the probe CLI
// prompt, verifying that the running probe matches the selected SoC.
func (f *Flow) WaitProbeReady(ctx context.Context) error {
	if f.jumpMark == 0 {
		f.jumpMark = f.con.Mark()
	}
	data, err := f.con.waitRegex(f.jumpMark, probeBannerRe, f.t.Banner, ctx)
	if err != nil {
		if ce := ctxErr(ctx); ce != nil {
			return ce
		}
		all := string(f.con.Since(f.jumpMark))
		lower := strings.ToLower(all)
		hint := ""
		switch {
		case strings.Contains(lower, "bad magic") || strings.Contains(lower, "wrong image"):
			hint = "（镜像头解析失败：请重新选择探针文件，或先确认 TFTP 传输完整）"
		case strings.Contains(lower, "data abort") || strings.Contains(lower, "synchronous abort") || strings.Contains(lower, "pc :"):
			hint = "（CPU 异常：可能 SoC 型号选错，或该探针不适合当前硬件）"
		case strings.Contains(lower, "unknown command"):
			hint = "（U-Boot 不认识启动命令：请尝试把启动方式改为“自动适配”或“旧版 go 跳转”）"
		}
		return fmt.Errorf("探针未启动：%s 内未看到 PROBE-RO 启动横幅%s。可能原因：加载地址与内存重叠（改用 0x89200000）、原厂 U-Boot 不支持当前跳转方式、串口干扰。最近输出：%s", f.t.Banner, hint, lastLines(all, 5))
	}
	banner := string(data)
	want := "ZX279133"
	other := "ZX279132"
	if f.probeSoC == "ZX279132" {
		want, other = "ZX279132", "ZX279133"
	}
	if strings.Contains(banner, other+" [PROBE-RO]") || strings.Contains(banner, "-probe "+other) {
		return fmt.Errorf("探针 SoC 不匹配：串口显示正在运行 %s 探针，但当前选择的是 %s。请改选对应 SoC 的探针文件。", other, want)
	}
	f.log("已看到 PROBE-RO 只读锁启动横幅（generic-unknown-pcb，100%% Flash-Write-Locked）。")

	// Wake the probe CLI: it may be busy starting httpd/dhcp; send CR until the
	// ZWRT-133-PROBE> / ZWRT-132-PROBE> prompt appears.
	deadline := time.Now().Add(f.t.ProbePrompt)
	var lastSent time.Time
	for {
		all := f.con.Since(f.jumpMark)
		if line, ok := tailPrompt(all); ok && probePromptRe.MatchString(line) {
			f.probePrompt = line
			wantPrompt := "ZWRT-133-PROBE"
			if f.probeSoC == "ZX279132" {
				wantPrompt = "ZWRT-132-PROBE"
			}
			if line != wantPrompt && line != wantPrompt+">" {
				return fmt.Errorf("探针提示符 %s 与所选 SoC %s 不匹配。", line, f.probeSoC)
			}
			f.log("通用只读探针已就绪，串口 CLI 提示符：%s", line)
			return nil
		}
		if err := ctxErr(ctx); err != nil {
			return err
		}
		if f.con.IsClosed() {
			return errors.New("串口已关闭或设备断开")
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("探针已打印启动横幅，但在 %s 内未出现 %s 提示符；可按回车或 Ctrl-C 唤醒串口 CLI，或检查串口输出：%s", f.t.ProbePrompt, wantPromptOf(f.probeSoC), lastLines(string(all), 4))
		}
		if time.Since(lastSent) >= 400*time.Millisecond {
			_, _ = f.con.Write([]byte("\r"))
			lastSent = time.Now()
		}
		select {
		case <-ctxDone(ctx):
			return ctxErr(ctx)
		case <-time.After(30 * time.Millisecond):
		}
	}
}

func wantPromptOf(soc string) string {
	if strings.ToUpper(soc) == "ZX279132" {
		return "ZWRT-132-PROBE>"
	}
	return "ZWRT-133-PROBE>"
}

// SendProbeCommand sends a command to the probe CLI and waits for its prompt.
func (f *Flow) SendProbeCommand(ctx context.Context, cmd string, timeout time.Duration) (string, error) {
	if timeout <= 0 {
		timeout = f.t.Extra
	}
	if f.probePrompt == "" {
		return "", errors.New("探针尚未就绪")
	}
	base := f.con.Mark()
	if err := f.writeRaw(cmd); err != nil {
		return "", err
	}
	data, _, err := f.con.waitPromptLine(base, func(l string) bool { return l == f.probePrompt }, timeout, ctx)
	out := CleanSerialText(string(data))
	if err != nil {
		if ce := ctxErr(ctx); ce != nil {
			return out, ce
		}
		return out, fmt.Errorf("等待探针提示符“%s”超时（命令：%s，%s）", f.probePrompt, cmd, timeout)
	}
	return out, nil
}

// CollectOptions controls automatic telemetry collection after the probe runs.
type CollectOptions struct {
	Quick  bool // use `zwrtprobe quick`
	Extras bool // also run `zwrtnand info` and `zwrtnet`
}

// Collect runs zwrtprobe and verifies the CRC32-sealed block.
func (f *Flow) Collect(ctx context.Context, opts CollectOptions) (*ProbeReport, error) {
	cmd := "zwrtprobe"
	if opts.Quick {
		cmd = "zwrtprobe quick"
	}
	out, err := f.SendProbeCommand(ctx, cmd, f.t.ProbeRun)
	if ce := ctxErr(ctx); ce != nil {
		return nil, ce
	}
	if err != nil {
		// Even if the prompt read timed out, accept a complete verified block.
		if rep, perr := VerifyProbeBlock(out); perr == nil {
			f.log("%s 采集完成：%d 行，CRC32=0x%08x 校验通过。", cmd, rep.Lines, rep.ExpectedCRC)
			return f.collectExtras(ctx, rep, opts)
		}
		return nil, fmt.Errorf("执行 %s 失败：%w%s", cmd, err, appendDetail(errorExcerpt(out, 160)))
	}
	rep, perr := VerifyProbeBlock(out)
	if perr != nil {
		if rep != nil && rep.Found {
			f.log("zwrtprobe 输出已收到，但校验未通过：%v", perr)
		}
		return rep, fmt.Errorf("zwrtprobe 采集块校验失败：%w", perr)
	}
	f.log("zwrtprobe 采集完成：%d 行，CRC32=0x%08x 校验通过。", rep.Lines, rep.ExpectedCRC)
	return f.collectExtras(ctx, rep, opts)
}

func (f *Flow) collectExtras(ctx context.Context, rep *ProbeReport, opts CollectOptions) (*ProbeReport, error) {
	if !opts.Extras {
		return rep, nil
	}
	for _, c := range []string{"zwrtnand info", "zwrtnet"} {
		out, err := f.SendProbeCommand(ctx, c, f.t.Extra)
		if err != nil {
			f.log("[提示] %s 未正常返回：%v", c, err)
			continue
		}
		if strings.Contains(strings.ToLower(out), "unknown command") {
			f.log("[提示] 当前探针不支持命令：%s", c)
		} else {
			f.log("已采集 %s。", c)
		}
	}
	return rep, nil
}

// RunOptions controls the one-click flow.
type RunOptions struct {
	Collect          bool
	Quick            bool
	Extras           bool
	InterruptTimeout time.Duration
	Progress         func(percent int, title, detail string)
}

// Run executes the complete one-click sequence: interrupt stock U-Boot,
// configure network, load the probe over the built-in TFTP server, jump to
// it, then optionally collect and verify zwrtprobe output.
func (f *Flow) Run(ctx context.Context, opts RunOptions) (*ProbeReport, error) {
	progress := func(p int, title, detail string) {
		if opts.Progress != nil {
			opts.Progress(p, title, detail)
		}
	}
	progress(5, "等待进入原厂 U-Boot", "请立即给设备重新上电或按复位；工具将自动发送回车中断倒计时")
	if err := f.Interrupt(ctx, opts.InterruptTimeout); err != nil {
		return nil, err
	}
	progress(20, "已进入 U-Boot", fmt.Sprintf("设置 ipaddr=%s，serverip=%s", f.ipAddr, f.serverIP))
	if err := f.SetEnv(ctx); err != nil {
		return nil, err
	}
	progress(30, "通过 TFTP 加载探针", fmt.Sprintf("tftpboot 0x%08x %s", f.loadAddr, f.probeFile))
	if err := f.TFTPDownload(ctx); err != nil {
		return nil, err
	}
	progress(50, "跳转启动通用只读探针", "发送启动命令，等待 PROBE-RO 横幅")
	if err := f.StartProbe(ctx); err != nil {
		return nil, err
	}
	if err := f.WaitProbeReady(ctx); err != nil {
		return nil, err
	}
	if !opts.Collect {
		progress(100, "通用只读探针已就绪", "未启用自动采集；可在下方手动输入只读探针命令")
		return nil, nil
	}
	progress(78, "正在采集 zwrtprobe 报告", "执行 zwrtprobe 并校验行数与 CRC32，请稍候…")
	rep, err := f.Collect(ctx, CollectOptions{Quick: opts.Quick, Extras: opts.Extras})
	if err != nil {
		return rep, err
	}
	progress(100, "探针报告采集完成", fmt.Sprintf("CRC32=0x%08x 校验通过（%d 行）", rep.ExpectedCRC, rep.Lines))
	return rep, nil
}
