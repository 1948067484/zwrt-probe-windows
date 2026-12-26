package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------- in-memory fake stock U-Boot device ----------

type pipeSerial struct {
	r *io.PipeReader
	w *io.PipeWriter
}

func (p *pipeSerial) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p *pipeSerial) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p *pipeSerial) Close() error {
	err1 := p.r.Close()
	err2 := p.w.Close()
	if err1 != nil {
		return err1
	}
	return err2
}

type fakeConfig struct {
	soC          string // banner SoC, default ZX279133
	prompt       string // U-Boot prompt without trailing space, default "=>"
	oldBootm     bool   // simulate old U-Boot V2.0.x without bootm subcommands
	noPrompt     bool   // simulate a device that never reaches U-Boot prompt
	tftpFail     string // reply this instead of a successful transfer
	tftpHang     bool   // send nothing on tftpboot (simulate silent TC)
	tftpSize     int    // fake "Bytes transferred" size when no real TFTP server
	tftpServer   string // if set, perform a real TFTP transfer from this server
	tftpFilename string
	probeBlock   string // text returned by zwrtprobe
	probeWake    bool   // require CR before printing the probe prompt
}

type fakeUboot struct {
	t    *testing.T
	cfg  fakeConfig
	mu   sync.Mutex
	cmds []string

	state         string // boot / uboot / probe
	promptPending bool
	probePrompt   string
	devW          *io.PipeWriter
}

func newFakeUboot(t *testing.T, cfg fakeConfig) (*fakeUboot, *pipeSerial) {
	t.Helper()
	if cfg.soC == "" {
		cfg.soC = "ZX279133"
	}
	if cfg.prompt == "" {
		cfg.prompt = "=>"
	}
	d := &fakeUboot{t: t, cfg: cfg, state: "boot"}
	if cfg.soC == "ZX279132" {
		d.probePrompt = "ZWRT-132-PROBE>"
	} else {
		d.probePrompt = "ZWRT-133-PROBE>"
	}
	h2dR, h2dW := io.Pipe()
	d2hR, d2hW := io.Pipe()
	d.devW = d2hW
	host := &pipeSerial{r: d2hR, w: h2dW}
	go d.loop(h2dR)
	return d, host
}

func (d *fakeUboot) write(s string) {
	if _, err := d.devW.Write([]byte(s)); err != nil {
		d.t.Logf("fake device write ended: %v", err)
	}
}

func (d *fakeUboot) loop(r *io.PipeReader) {
	buf := make([]byte, 0, 256)
	tmp := make([]byte, 1)
	for {
		_, err := r.Read(tmp)
		if err != nil {
			return
		}
		ch := tmp[0]
		if ch == '\r' || ch == '\n' {
			cmd := strings.TrimSpace(string(buf))
			buf = buf[:0]
			d.handle(cmd)
			continue
		}
		buf = append(buf, ch)
	}
}

func (d *fakeUboot) handle(cmd string) {
	if cmd == "" {
		switch d.state {
		case "boot":
			if d.cfg.noPrompt {
				d.write("\r\nU-Boot 2021.01 (fake)\r\nBooting Linux kernel...\r\n")
				return
			}
			d.state = "uboot"
			d.write("\r\nU-Boot 2021.01 (fake)\r\nHit any key to stop autoboot: 0\r\n" + d.cfg.prompt + " ")
		case "uboot":
			d.write("\r\n" + d.cfg.prompt + " ")
		case "probe":
			if d.promptPending {
				d.promptPending = false
			}
			d.write("\r\n" + d.probePrompt + " ")
		}
		return
	}

	d.mu.Lock()
	d.cmds = append(d.cmds, cmd)
	d.mu.Unlock()

	if d.state == "probe" {
		d.handleProbe(cmd)
		return
	}
	if d.state != "uboot" {
		return
	}
	d.write("\r\n" + cmd + "\r\n")
	p := d.cfg.prompt + " "
	switch {
	case strings.HasPrefix(cmd, "setenv "):
		d.write(p)
	case strings.HasPrefix(cmd, "tftpboot "):
		if d.cfg.tftpHang {
			return // simulate total network silence -> flow must time out
		}
		if d.cfg.tftpFail != "" {
			d.write(d.cfg.tftpFail + "\r\n" + p)
			return
		}
		size := d.cfg.tftpSize
		if d.cfg.tftpServer != "" {
			res, err := tftpClientGet(d.cfg.tftpServer, d.cfg.tftpFilename,
				map[string]string{"blksize": "1468", "timeout": "1", "tsize": "0"}, 0)
			if err != nil {
				d.write("TFTP error: '" + err.Error() + "' (1)\r\n" + p)
				return
			}
			size = len(res.data)
		}
		d.write(fmt.Sprintf("Loading: ####################\r\nBytes transferred = %d (%x hex)\r\n%s", size, size, p))
	case strings.HasPrefix(cmd, "bootm start"):
		if d.cfg.oldBootm {
			d.write("Unknown command 'bootm' - try 'help'\r\n" + p)
			return
		}
		d.write("## Booting kernel from Legacy Image at 81000000 ...\r\n   Image Name:   probe\r\n   Image Type:   AArch64 U-Boot Standalone Program (uncompressed)\r\n   Verifying Checksum ... OK\r\n" + p)
	case cmd == "bootm loados":
		d.write("Loading Kernel Image to 81000000\r\nOK\r\n" + p)
	case cmd == "bootm go" || strings.HasPrefix(cmd, "go 0x"):
		d.enterProbe(cmd == "bootm go")
	default:
		d.write("Unknown command '" + cmd + "' - try 'help'\r\n" + p)
	}
}

func (d *fakeUboot) enterProbe(fromBootm bool) {
	d.state = "probe"
	if fromBootm {
		d.write("## Starting application at 0x81000000 ...\r\n")
	} else {
		d.write("## Starting application at 0x81000040 ...\r\n")
	}
	if d.cfg.soC == "ZX279132" {
		d.write("zx279132-probe ZX279132 [PROBE-RO] (U-Boot 2026.10-g2656d4c, EL2, mode=manual)\r\n")
	} else {
		d.write("zx279133-probe ZX279133 [PROBE-RO] (U-Boot 2026.10-g2656d4c, EL2, mode=manual)\r\n")
	}
	d.write("PROBE-RO [generic-unknown-pcb]: 100% Flash-Write-Locked | AUTO-START: HTTP+DHCP+Telnet+DNS (:80/:67/:23/:53)\r\n")
	if d.cfg.probeWake {
		d.promptPending = true
	} else {
		d.write(d.probePrompt + " ")
	}
}

func (d *fakeUboot) handleProbe(cmd string) {
	d.write("\r\n" + cmd + "\r\n")
	p := d.probePrompt + " "
	switch {
	case cmd == "zwrtprobe" || strings.HasPrefix(cmd, "zwrtprobe "):
		block := strings.ReplaceAll(d.cfg.probeBlock, "\n", "\r\n")
		d.write(block + p)
	case cmd == "zwrtnand info":
		d.write("NAND: fake info\r\n" + p)
	case cmd == "zwrtnet":
		d.write("NET: fake status\r\n" + p)
	default:
		d.write("Unknown command '" + cmd + "' - try 'help'\r\n" + p)
	}
}

func (d *fakeUboot) commandList() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.cmds...)
}

// ---------- helpers ----------

func sampleProbeBlock(soc string) string {
	is132 := "0"
	if soc == "ZX279132" {
		is132 = "1"
	}
	profile := strings.ToLower(soc) + "_probe"
	body := []string{
		fmt.Sprintf("META|ver=2026.10-g2656d4c profile=%s model=ZTE %s Hardware Adaptation Probe (Read-Only) soc=%s is132=%s probe_ro=1 generic_probe=1 dts=%s.dtsi (probe-ro) el_entry=2 el_cur=2 mode=manual", profile, soc, soc, is132, strings.ToLower(soc)),
		"CPU|midr=0x410fd034 mpidr=0x0 vbar_el3=0x0 scr_el3=0x0 vbar_el2=0x0 psci_ready=1 psci_mode=stock",
		"NAND|id=c8:c1:80 id_a0=00:00:00:00 id_dm=00:00:00:00 model=GD5F1GQ5REYIG size_mib=128 oob=64 planes=1 ecc_mode=0 flags=0x00 tail_bbt=0 fence_start=0x0ff00000 fence_end=0x0",
		"ENV|key=bootcmd val=run o;bootzpon ",
		"PROFILE_AUDIT|kind=generic-probe zx201_cfg=1 zx201_live=0 c45_cnt=2 ge_cnt=0 stock_fdt=1 fence_cfg=0x0ff00000 ded_bm=0",
	}
	return makeBlock(body, len(body), crcOf(body))
}

func fastTimeouts() *Timeouts {
	return &Timeouts{
		Interrupt:   2 * time.Second,
		Command:     1500 * time.Millisecond,
		TFTP:        4 * time.Second,
		Banner:      1500 * time.Millisecond,
		ProbePrompt: 1500 * time.Millisecond,
		ProbeRun:    3 * time.Second,
		Extra:       1500 * time.Millisecond,
	}
}

func newTestConsole(t *testing.T, host *pipeSerial) (*Console, *[]string) {
	t.Helper()
	logs := &[]string{}
	con := NewConsole(host, nil)
	t.Cleanup(func() { _ = con.Close() })
	return con, logs
}

func runFlow(t *testing.T, d *fakeUboot, host *pipeSerial, cfg FlowConfig, opts RunOptions) (*ProbeReport, error, []string) {
	t.Helper()
	con, logs := newTestConsole(t, host)
	cfg.Console = con
	if cfg.Timeouts == nil {
		cfg.Timeouts = fastTimeouts()
	}
	mu := sync.Mutex{}
	lf := cfg.Logf
	cfg.Logf = func(format string, args ...any) {
		if lf != nil {
			lf(format, args...)
		}
		mu.Lock()
		*logs = append(*logs, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	f := NewFlow(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	rep, err := f.Run(ctx, opts)
	mu.Lock()
	out := append([]string(nil), (*logs)...)
	mu.Unlock()
	return rep, err, out
}

func baseCfg(probe *Probe) FlowConfig {
	return FlowConfig{
		ProbeFile: probe.FileName,
		ProbeSize: probe.Size(),
		ProbeSoC:  probe.SoC,
		LoadAddr:  0x81000000,
		IPAddr:    "192.168.1.1",
		ServerIP:  "192.168.1.100",
		StartMode: "auto",
	}
}

func containsCmd(cmds []string, want string) bool {
	for _, c := range cmds {
		if c == want {
			return true
		}
	}
	return false
}

func indexCmd(cmds []string, want string) int {
	for i, c := range cmds {
		if c == want {
			return i
		}
	}
	return -1
}

// ---------- tests ----------

func TestFlowAutoNewBootmEndToEndWithTFTP(t *testing.T) {
	probe, err := BuiltinProbe("ZX279133")
	if err != nil {
		t.Fatal(err)
	}
	srv, err := ListenTFTP("127.0.0.1:0", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	srv.SetFile(probe.FileName, probe.Data)

	d, host := newFakeUboot(t, fakeConfig{
		soC:          "ZX279133",
		tftpServer:   srv.Addr().String(),
		tftpFilename: probe.FileName,
		probeBlock:   sampleProbeBlock("ZX279133"),
	})
	cfg := baseCfg(probe)
	cfg.Stats = srv

	var percents []int
	var titles []string
	rep, err, logs := runFlow(t, d, host, cfg, RunOptions{
		Collect: true,
		Extras:  true,
		Progress: func(p int, title, detail string) {
			percents = append(percents, p)
			titles = append(titles, title)
		},
	})
	if err != nil {
		t.Fatalf("flow failed: %v\nlogs: %s", err, strings.Join(logs, "\n"))
	}
	if rep == nil || !rep.CRCValid || rep.Lines != 5 || rep.ExpectedLines != 5 {
		t.Fatalf("bad probe report: %+v", rep)
	}
	if rep.Meta["profile"] != "zx279133_probe" || rep.Meta["soc"] != "ZX279133" || rep.Meta["generic_probe"] != "1" {
		t.Fatalf("bad meta: %+v", rep.Meta)
	}
	if rep.NANDModel != "GD5F1GQ5REYIG" {
		t.Fatalf("bad NAND model: %q", rep.NANDModel)
	}
	if srv.Requests() != 1 || srv.Completed() != 1 || srv.BytesServed() != int64(probe.Size()) {
		t.Fatalf("TFTP stats wrong: req=%d done=%d bytes=%d", srv.Requests(), srv.Completed(), srv.BytesServed())
	}

	wantCmds := []string{
		"setenv ipaddr 192.168.1.1",
		"setenv serverip 192.168.1.100",
		"tftpboot 0x81000000 " + probe.FileName,
		"bootm start 0x81000000",
		"bootm loados",
		"bootm go",
		"zwrtprobe",
		"zwrtnand info",
		"zwrtnet",
	}
	got := d.commandList()
	last := -1
	for _, w := range wantCmds {
		idx := indexCmd(got, w)
		if idx < 0 {
			t.Fatalf("missing command %q in %v", w, got)
		}
		if idx <= last {
			t.Fatalf("command %q out of order in %v", w, got)
		}
		last = idx
	}
	if len(percents) == 0 || percents[len(percents)-1] != 100 {
		t.Fatalf("progress did not reach 100: %v", percents)
	}
	for i := 1; i < len(percents); i++ {
		if percents[i] < percents[i-1] {
			t.Fatalf("progress went backwards: %v", percents)
		}
	}
	_ = titles
}

func TestFlowAutoFallsBackToGoOnOldUBoot(t *testing.T) {
	probe, err := BuiltinProbe("ZX279133")
	if err != nil {
		t.Fatal(err)
	}
	d, host := newFakeUboot(t, fakeConfig{
		soC:        "ZX279133",
		prompt:     "ZXIC>",
		oldBootm:   true,
		tftpSize:   probe.Size(),
		probeBlock: sampleProbeBlock("ZX279133"),
	})
	cfg := baseCfg(probe)
	cfg.Timeouts = fastTimeouts()
	_, err, logs := runFlow(t, d, host, cfg, RunOptions{Collect: false})
	if err != nil {
		t.Fatalf("flow failed: %v\nlogs: %s", err, strings.Join(logs, "\n"))
	}
	got := d.commandList()
	if !containsCmd(got, "bootm start 0x81000000") || !containsCmd(got, "go 0x81000040") {
		t.Fatalf("expected bootm start then go fallback, got %v", got)
	}
	if containsCmd(got, "bootm loados") || containsCmd(got, "bootm go") {
		t.Fatalf("must not send bootm loados/go after fallback: %v", got)
	}
	if indexCmd(got, "go 0x81000040") < indexCmd(got, "bootm start 0x81000000") {
		t.Fatalf("go fallback sent before bootm start: %v", got)
	}
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "已停在 U-Boot 提示符：ZXIC>") || !strings.Contains(joined, "自动回退旧版跳转") {
		t.Fatalf("logs missing expected messages:\n%s", joined)
	}
}

func TestFlowGoModeAlternateLoadAddress(t *testing.T) {
	probe, err := BuiltinProbe("ZX279132")
	if err != nil {
		t.Fatal(err)
	}
	d, host := newFakeUboot(t, fakeConfig{
		soC:        "ZX279132",
		tftpSize:   probe.Size(),
		probeBlock: sampleProbeBlock("ZX279132"),
	})
	cfg := baseCfg(probe)
	cfg.StartMode = "go"
	cfg.LoadAddr = 0x89200000
	cfg.Timeouts = fastTimeouts()
	_, err, logs := runFlow(t, d, host, cfg, RunOptions{Collect: false})
	if err != nil {
		t.Fatalf("flow failed: %v\nlogs: %s", err, strings.Join(logs, "\n"))
	}
	got := d.commandList()
	if !containsCmd(got, "tftpboot 0x89200000 "+probe.FileName) {
		t.Fatalf("tftpboot addr not applied: %v", got)
	}
	if !containsCmd(got, "go 0x89200040") {
		t.Fatalf("expected go 0x89200040: %v", got)
	}
	if containsCmd(got, "bootm start 0x89200000") {
		t.Fatalf("go mode should not send bootm start: %v", got)
	}
}

func TestFlowStrictBootmRejectedOnOldUBoot(t *testing.T) {
	probe, err := BuiltinProbe("ZX279133")
	if err != nil {
		t.Fatal(err)
	}
	d, host := newFakeUboot(t, fakeConfig{soC: "ZX279133", oldBootm: true, tftpSize: probe.Size()})
	cfg := baseCfg(probe)
	cfg.StartMode = "bootm"
	cfg.Timeouts = fastTimeouts()
	_, err, _ = runFlow(t, d, host, cfg, RunOptions{Collect: false})
	if err == nil || !strings.Contains(err.Error(), "不接受 bootm 分步命令") {
		t.Fatalf("expected bootm rejection error, got %v", err)
	}
	for _, c := range d.commandList() {
		if strings.HasPrefix(c, "go ") {
			t.Fatalf("strict bootm mode must not fall back to go: %v", d.commandList())
		}
	}
}

func TestFlowTFTPFailureHints(t *testing.T) {
	probe, err := BuiltinProbe("ZX279133")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("file not found hint", func(t *testing.T) {
		d, host := newFakeUboot(t, fakeConfig{soC: "ZX279133", tftpFail: "TFTP error: 'File not found' (1)"})
		cfg := baseCfg(probe)
		cfg.Timeouts = fastTimeouts()
		_, err, _ := runFlow(t, d, host, cfg, RunOptions{})
		if err == nil || !strings.Contains(err.Error(), "TFTP 下载失败") || !strings.Contains(err.Error(), "未找到文件") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("retry exceeded hint", func(t *testing.T) {
		d, host := newFakeUboot(t, fakeConfig{soC: "ZX279133", tftpFail: "Retry count exceeded; starting again"})
		cfg := baseCfg(probe)
		cfg.Timeouts = fastTimeouts()
		_, err, _ := runFlow(t, d, host, cfg, RunOptions{})
		if err == nil || !strings.Contains(err.Error(), "网络重试超限") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("silent network reports no TFTP request", func(t *testing.T) {
		srv, err := ListenTFTP("127.0.0.1:0", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()
		srv.SetFile(probe.FileName, probe.Data)
		d, host := newFakeUboot(t, fakeConfig{soC: "ZX279133", tftpHang: true})
		cfg := baseCfg(probe)
		cfg.Stats = srv
		tmo := fastTimeouts()
		tmo.TFTP = 350 * time.Millisecond
		cfg.Timeouts = tmo
		_, err, _ = runFlow(t, d, host, cfg, RunOptions{})
		if err == nil || !strings.Contains(err.Error(), "没有收到任何请求") {
			t.Fatalf("expected no-request hint, got %v", err)
		}
		if srv.Requests() != 0 {
			t.Fatalf("server should not have received requests")
		}
	})

	t.Run("size mismatch", func(t *testing.T) {
		d, host := newFakeUboot(t, fakeConfig{soC: "ZX279133", tftpSize: 12345})
		cfg := baseCfg(probe)
		cfg.Timeouts = fastTimeouts()
		_, err, _ := runFlow(t, d, host, cfg, RunOptions{})
		if err == nil || !strings.Contains(err.Error(), "长度不符") {
			t.Fatalf("expected size mismatch error, got %v", err)
		}
	})
}

func TestFlowCRC32MismatchDetected(t *testing.T) {
	probe, err := BuiltinProbe("ZX279133")
	if err != nil {
		t.Fatal(err)
	}
	body := []string{
		"META|ver=2026.10 profile=zx279133_probe model=ZTE ZX279133 soc=ZX279133 is132=0 probe_ro=1 generic_probe=1",
		"NAND|id=ff:ff:ff model=FAKE size_mib=128",
	}
	badBlock := makeBlock(body, len(body), crcOf(body)+1)
	d, host := newFakeUboot(t, fakeConfig{soC: "ZX279133", tftpSize: probe.Size(), probeBlock: badBlock})
	cfg := baseCfg(probe)
	cfg.Timeouts = fastTimeouts()
	rep, err, _ := runFlow(t, d, host, cfg, RunOptions{Collect: true})
	if err == nil || !strings.Contains(err.Error(), "zwrtprobe 采集块校验失败") || !strings.Contains(err.Error(), "CRC32") {
		t.Fatalf("expected CRC failure, got %v", err)
	}
	if rep == nil || !rep.Found || rep.CRCValid {
		t.Fatalf("expected found-but-invalid report, got %+v", rep)
	}
}

func TestFlowProbeWakeWithCR(t *testing.T) {
	probe, err := BuiltinProbe("ZX279133")
	if err != nil {
		t.Fatal(err)
	}
	d, host := newFakeUboot(t, fakeConfig{
		soC:        "ZX279133",
		tftpSize:   probe.Size(),
		probeBlock: sampleProbeBlock("ZX279133"),
		probeWake:  true,
	})
	cfg := baseCfg(probe)
	cfg.Timeouts = fastTimeouts()
	_, err, logs := runFlow(t, d, host, cfg, RunOptions{Collect: false})
	if err != nil {
		t.Fatalf("flow failed: %v\nlogs: %s", err, strings.Join(logs, "\n"))
	}
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "通用只读探针已就绪") {
		t.Fatalf("probe should be ready after CR wake:\n%s", joined)
	}
}

func TestFlowSoCMismatchDetected(t *testing.T) {
	probe, err := BuiltinProbe("ZX279133")
	if err != nil {
		t.Fatal(err)
	}
	d, host := newFakeUboot(t, fakeConfig{soC: "ZX279132", tftpSize: probe.Size()})
	cfg := baseCfg(probe) // asks for 133 probe
	cfg.Timeouts = fastTimeouts()
	_, err, _ = runFlow(t, d, host, cfg, RunOptions{Collect: false})
	if err == nil || !strings.Contains(err.Error(), "探针 SoC 不匹配") {
		t.Fatalf("expected SoC mismatch error, got %v", err)
	}
}

func TestFlowInterruptTimeout(t *testing.T) {
	probe, err := BuiltinProbe("ZX279133")
	if err != nil {
		t.Fatal(err)
	}
	d, host := newFakeUboot(t, fakeConfig{soC: "ZX279133", noPrompt: true})
	cfg := baseCfg(probe)
	tmo := fastTimeouts()
	tmo.Interrupt = 300 * time.Millisecond
	cfg.Timeouts = tmo
	_, err, _ = runFlow(t, d, host, cfg, RunOptions{})
	if err == nil || !strings.Contains(err.Error(), "未检测到 U-Boot 提示符") {
		t.Fatalf("expected interrupt timeout error, got %v", err)
	}
	_ = d
}

func TestFlowCancellation(t *testing.T) {
	probe, err := BuiltinProbe("ZX279133")
	if err != nil {
		t.Fatal(err)
	}
	_, host := newFakeUboot(t, fakeConfig{soC: "ZX279133", noPrompt: true})
	con, _ := newTestConsole(t, host)
	cfg := baseCfg(probe)
	tmo := fastTimeouts()
	tmo.Interrupt = 5 * time.Second
	cfg.Timeouts = tmo
	cfg.Console = con
	f := NewFlow(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_, err = f.Run(ctx, RunOptions{})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context deadline, got %v", err)
	}
}
