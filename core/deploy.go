package core

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DeployOptions configures the "stock Linux device: --check -> backup mtd ->
// --flash" flow for a new board's production U-Boot installer.
type DeployOptions struct {
	Host          string // device IP reachable over Telnet, e.g. 192.168.1.1
	Port          int    // telnet port, default 23
	User          string // telnet user (default root)
	Password      string
	LocalIP       string // PC IP reachable by the device (auto if empty)
	InstallerPath string // local path of zwrt-uboot-install-<slug> (ARM64 static ELF)
	BackupDir     string // local directory to save the raw mtd1 backup
	Progress      func(string)
}

// DeploySession drives one device through check -> backup -> flash.
type DeploySession struct {
	opts DeployOptions

	tel  *TelnetClient
	caps map[string]bool

	installer    []byte
	installerSHA string
	slug         string
	remoteInst   string
	serverIP     string

	srv *transferServer

	mtdDev      string
	mtdName     string
	mtdSize     int64
	mtdWritable bool
	checkOutput string
	checked     bool

	backupPath string
	backupSHA  string

	flashOutput string
	flashed     bool
}

func progressf(fn func(string), format string, args ...any) {
	if fn != nil {
		fn(fmt.Sprintf(format, args...))
	}
}

// NewDeploySession loads and validates the installer ELF and prepares a
// session. No network connection is made until Connect is called.
func NewDeploySession(opts DeployOptions) (*DeploySession, error) {
	opts.Host = strings.TrimSpace(opts.Host)
	if opts.Host == "" {
		return nil, errors.New("设备 IP 不能为空")
	}
	if opts.Port == 0 {
		opts.Port = 23
	}
	if strings.TrimSpace(opts.User) == "" {
		opts.User = "root"
	}
	if opts.InstallerPath == "" {
		return nil, errors.New("请先选择正式版安装器（zwrt-uboot-install-<slug>，ARM64 ELF）")
	}
	raw, err := os.ReadFile(opts.InstallerPath)
	if err != nil {
		return nil, fmt.Errorf("读取安装器失败: %w", err)
	}
	if len(raw) < 64 || string(raw[:4]) != "\x7fELF" || raw[4] != 2 || raw[5] != 1 {
		return nil, errors.New("安装器不是 64 位小端 ELF（需为 probe_to_uboot.py --edition prod 产出的 zwrt-uboot-install-<slug>）")
	}
	if m := binary.LittleEndian.Uint16(raw[18:20]); m != 183 {
		return nil, fmt.Errorf("安装器 ELF machine=%d，不是 AArch64(183)", m)
	}
	sum := sha256.Sum256(raw)
	d := &DeploySession{
		opts:         opts,
		installer:    raw,
		installerSHA: hex.EncodeToString(sum[:]),
		remoteInst:   "/tmp/zwrt-uboot-install",
	}
	d.slug = "board"
	base := filepath.Base(opts.InstallerPath)
	if i := strings.LastIndex(base, "-install-"); i >= 0 && i+len("-install-") < len(base) {
		d.slug = sanitizeToken(base[i+len("-install-"):])
	}
	if v := strings.TrimSpace(opts.LocalIP); v != "" {
		d.serverIP = v
	}
	return d, nil
}

var tokenRx = regexp.MustCompile(`[^A-Za-z0-9._-]`)

func sanitizeToken(s string) string {
	s = tokenRx.ReplaceAllString(s, "")
	if s == "" {
		return "board"
	}
	return s
}

// Connect dials the device, logs in and probes busybox capabilities.
func (d *DeploySession) Connect(ctx context.Context) error {
	progressf(d.opts.Progress, "正在 Telnet 连接 %s:%d …", d.opts.Host, d.opts.Port)
	tel, err := NewTelnetClient(d.opts.Host, d.opts.Port, 10*time.Second)
	if err != nil {
		return fmt.Errorf("Telnet 连接失败: %w", err)
	}
	d.tel = tel
	if err := tel.Login(d.opts.User, d.opts.Password); err != nil {
		tel.Close()
		d.tel = nil
		return fmt.Errorf("Telnet 登录失败: %w", err)
	}
	caps, err := tel.Capabilities(ctx)
	if err != nil {
		tel.Close()
		d.tel = nil
		return fmt.Errorf("检测设备命令失败: %w", err)
	}
	d.caps = caps
	rc, uname, _ := tel.Run(ctx, "uname -a", 10*time.Second)
	progressf(d.opts.Progress, "已登录：%s (rc=%d)；可用命令：%s", strings.TrimSpace(uname), rc, capsSummary(caps))
	if d.serverIP == "" {
		d.serverIP = localIPToward(d.opts.Host)
	}
	if d.serverIP == "" {
		return errors.New("无法确定本机与设备通信的 IP，请手动填写本机 IP")
	}
	progressf(d.opts.Progress, "本机传输 IP：%s", d.serverIP)
	return nil
}

func capsSummary(c map[string]bool) string {
	var names []string
	for _, k := range []string{"wget", "curl", "nc", "base64", "sha256sum", "md5sum", "nanddump"} {
		if c[k] {
			names = append(names, k)
		}
	}
	if len(names) == 0 {
		return "无"
	}
	return strings.Join(names, ",")
}

func localIPToward(host string) string {
	c, err := net.DialTimeout("udp", net.JoinHostPort(host, "9"), 3*time.Second)
	if err != nil {
		return ""
	}
	defer c.Close()
	if a, ok := c.LocalAddr().(*net.UDPAddr); ok {
		return a.IP.String()
	}
	return ""
}

// transferServer serves the installer (GET /installer) and accepts the raw
// partition backup (POST /backup) on the PC side.
type transferServer struct {
	ln       net.Listener
	srv      *http.Server
	blob     []byte
	backupCh chan []byte
	once     sync.Once
}

const maxBackupBytes = 16 << 20

func startTransferServer(bindIP string, blob []byte) (*transferServer, error) {
	ln, err := net.Listen("tcp", net.JoinHostPort(bindIP, "0"))
	if err != nil {
		return nil, err
	}
	ts := &transferServer{ln: ln, blob: blob, backupCh: make(chan []byte, 1)}
	mux := http.NewServeMux()
	mux.HandleFunc("/installer", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(ts.blob)))
		_, _ = w.Write(ts.blob)
	})
	mux.HandleFunc("/backup", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		data, err := io.ReadAll(io.LimitReader(r.Body, maxBackupBytes+1))
		if err != nil || len(data) > maxBackupBytes {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		select {
		case ts.backupCh <- data:
		default:
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK"))
	})
	ts.srv = &http.Server{Handler: mux}
	go func() { _ = ts.srv.Serve(ln) }()
	return ts, nil
}

func (ts *transferServer) port() int {
	return ts.ln.Addr().(*net.TCPAddr).Port
}

func (ts *transferServer) Close() {
	if ts == nil {
		return
	}
	ts.once.Do(func() {
		_ = ts.srv.Close()
		_ = ts.ln.Close()
	})
}

// UploadInstaller stages the ELF to /tmp on the device and verifies its size
// and SHA-256/MD5 before any execution.
func (d *DeploySession) UploadInstaller(ctx context.Context) error {
	if d.tel == nil {
		return errors.New("尚未连接设备")
	}
	if d.srv == nil {
		ts, err := startTransferServer(d.serverIP, d.installer)
		if err != nil {
			return fmt.Errorf("启动本机传输服务失败(%s): %w", d.serverIP, err)
		}
		d.srv = ts
	}
	url := fmt.Sprintf("http://%s:%d/installer", d.serverIP, d.srv.port())
	remote := d.remoteInst
	progressf(d.opts.Progress, "上传安装器 (%d B) → %s …", len(d.installer), remote)
	_, _, _ = d.tel.Run(ctx, "rm -f "+remote, 10*time.Second)

	staged := false
	if d.caps["wget"] {
		rc, out, err := d.tel.Run(ctx, fmt.Sprintf("wget -q -O %s %s", remote, url), 60*time.Second)
		if err == nil && rc == 0 {
			staged = true
		} else {
			progressf(d.opts.Progress, "wget 上传失败(rc=%d)：%s", rc, trimOutput(out, 200))
		}
	}
	if !staged && d.caps["curl"] {
		rc, out, err := d.tel.Run(ctx, fmt.Sprintf("curl -fsSL -o %s %s", remote, url), 60*time.Second)
		if err == nil && rc == 0 {
			staged = true
		} else {
			progressf(d.opts.Progress, "curl 上传失败(rc=%d)：%s", rc, trimOutput(out, 200))
		}
	}
	if !staged && d.caps["base64"] {
		progressf(d.opts.Progress, "设备无 wget/curl，改用 Telnet base64 分块上传（较慢）…")
		b64 := base64.StdEncoding.EncodeToString(d.installer)
		tmp := remote + ".b64"
		if rc, out, err := d.tel.Run(ctx, ": > "+tmp, 10*time.Second); err != nil || rc != 0 {
			return fmt.Errorf("创建临时文件失败: %v %s", err, trimOutput(out, 200))
		}
		for i := 0; i < len(b64); i += 768 {
			end := i + 768
			if end > len(b64) {
				end = len(b64)
			}
			rc, out, err := d.tel.Run(ctx, fmt.Sprintf("printf '%%s' '%s' >> %s", b64[i:end], tmp), 20*time.Second)
			if err != nil || rc != 0 {
				return fmt.Errorf("base64 分块上传失败 @%d: %v %s", i, err, trimOutput(out, 200))
			}
		}
		rc, out, err := d.tel.Run(ctx, fmt.Sprintf("base64 -d %s > %s && rm -f %s", tmp, remote, tmp), 30*time.Second)
		if err != nil || rc != 0 {
			return fmt.Errorf("base64 解码失败: %v %s", err, trimOutput(out, 200))
		}
		staged = true
	}
	if !staged {
		return errors.New("设备缺少 wget/curl/base64，无法上传安装器")
	}

	rc, out, err := d.tel.Run(ctx, "wc -c < "+remote, 15*time.Second)
	if err != nil || rc != 0 {
		return fmt.Errorf("校验安装器大小失败: %v %s", err, trimOutput(out, 200))
	}
	got, _ := strconv.Atoi(strings.TrimSpace(out))
	if got != len(d.installer) {
		return fmt.Errorf("安装器大小不一致：设备 %d B（输出 %q），本机 %d B", got, out, len(d.installer))
	}
	if d.caps["sha256sum"] {
		rc, out, err := d.tel.Run(ctx, "sha256sum "+remote, 15*time.Second)
		fields := strings.Fields(out)
		if err != nil || rc != 0 || len(fields) == 0 || !strings.EqualFold(fields[0], d.installerSHA) {
			return fmt.Errorf("安装器 SHA-256 校验失败（设备=%q 本机=%s）", out, d.installerSHA)
		}
	} else if d.caps["md5sum"] {
		m := md5.Sum(d.installer)
		rc, out, err := d.tel.Run(ctx, "md5sum "+remote, 15*time.Second)
		fields := strings.Fields(out)
		if err != nil || rc != 0 || len(fields) == 0 || !strings.EqualFold(fields[0], hex.EncodeToString(m[:])) {
			return fmt.Errorf("安装器 MD5 校验失败（设备=%q）", out)
		}
	}
	if rc, out, err := d.tel.Run(ctx, "chmod +x "+remote, 10*time.Second); err != nil || rc != 0 {
		return fmt.Errorf("chmod +x 失败: %v %s", err, trimOutput(out, 200))
	}
	progressf(d.opts.Progress, "安装器已上传并校验：%s (%d B, sha256=%s…)", remote, len(d.installer), d.installerSHA[:16])
	return nil
}

var (
	reTargetMTD = regexp.MustCompile(`Target MTD\s*:\s*(/dev/mtd(\d+))\s*\(name='([^']*)',\s*size=(\d+)\s*KiB[^)]*rw=(YES|NO\(read-only\))`)
)

// Check runs the installer's read-only `--check` audit and records the
// detected boot MTD, partition size and writability.
func (d *DeploySession) Check(ctx context.Context) (string, error) {
	if d.tel == nil {
		return "", errors.New("尚未连接设备")
	}
	progressf(d.opts.Progress, "执行只读检查：%s --check …", d.remoteInst)
	rc, out, err := d.tel.Run(ctx, "cd /tmp && ./zwrt-uboot-install --check", 90*time.Second)
	if err != nil {
		return out, fmt.Errorf("执行 --check 失败: %w", err)
	}
	d.checkOutput = out
	if rc != 0 || !strings.Contains(out, "[CHECK PASS]") {
		d.checked = false
		return out, fmt.Errorf("--check 未通过（rc=%d）：%s", rc, trimOutput(out, 400))
	}
	m := reTargetMTD.FindStringSubmatch(out)
	if m == nil {
		d.checked = false
		return out, errors.New("--check 输出中未找到 Target MTD 行，无法确定备份分区")
	}
	d.mtdDev = m[1]
	d.mtdName = m[3]
	kib, _ := strconv.ParseInt(m[4], 10, 64)
	d.mtdSize = kib * 1024
	d.mtdWritable = m[5] == "YES"
	if !d.mtdWritable {
		d.checked = false
		return out, fmt.Errorf("目标分区 %s (%s) 当前为只读（rw=NO），无法直接 --flash；请确认原厂固件下可写，或先在 ZWRT 中 insmod mtd-rw", d.mtdDev, d.mtdName)
	}
	if d.mtdSize <= 0 || d.mtdSize%131072 != 0 {
		d.checked = false
		return out, errors.New("目标分区大小无效或不是 128 KiB 擦除块的整数倍")
	}
	d.checked = true
	// Reset backup/flash state from any previous attempt.
	d.backupPath, d.backupSHA, d.flashed = "", "", false
	progressf(d.opts.Progress, "只读检查通过：%s (%s, %d KiB, 可写)", d.mtdDev, d.mtdName, d.mtdSize/1024)
	return out, nil
}

// dumpCommand builds a shell pipeline that emits the exact raw bytes of the
// whole MTD partition, preserving physical offsets for bad blocks.
func (d *DeploySession) dumpCommand() string {
	blocks := d.mtdSize / 131072
	return fmt.Sprintf(
		"if command -v nanddump >/dev/null 2>&1 && nanddump --help 2>&1 | grep -q padbad; then "+
			"nanddump -q --bb=padbad -s 0 -l 0x%x %s; "+
			"else b=0; while [ $b -lt %d ]; do "+
			"if ! dd if=%s bs=131072 count=1 skip=$b 2>/dev/null; then "+
			"dd if=/dev/zero bs=131072 count=1 2>/dev/null | tr '\\000' '\\377'; fi; "+
			"b=$((b + 1)); done; fi",
		d.mtdSize, d.mtdDev, blocks, d.mtdDev)
}

// BackupMTD dumps the full boot partition to the PC and verifies its length.
// A backup is mandatory before Flash will run.
func (d *DeploySession) BackupMTD(ctx context.Context) (string, string, error) {
	if d.tel == nil || d.srv == nil {
		return "", "", errors.New("尚未连接设备或安装器尚未上传")
	}
	if !d.checked {
		return "", "", errors.New("必须先通过 --check 才能备份")
	}
	gen := d.dumpCommand()
	var data []byte

	// 1) HTTP POST via curl.
	if d.caps["curl"] {
		// Drain any stale entry.
		select {
		case <-d.srv.backupCh:
		default:
		}
		progressf(d.opts.Progress, "备份 %s (%d KiB) → 本机（curl POST）…", d.mtdDev, d.mtdSize/1024)
		url := fmt.Sprintf("http://%s:%d/backup", d.serverIP, d.srv.port())
		rc, out, err := d.tel.Run(ctx, fmt.Sprintf("(%s) | curl -fsS --data-binary @- %s", gen, url), 180*time.Second)
		if err == nil && rc == 0 {
			select {
			case b := <-d.srv.backupCh:
				if int64(len(b)) == d.mtdSize {
					data = b
				} else {
					progressf(d.opts.Progress, "curl 备份长度不符：%d != %d", len(b), d.mtdSize)
				}
			case <-time.After(20 * time.Second):
				progressf(d.opts.Progress, "等待 curl 备份数据超时")
			}
		} else {
			progressf(d.opts.Progress, "curl 备份失败(rc=%d)：%s", rc, trimOutput(out, 200))
		}
	}
	// 2) Raw TCP via nc.
	if data == nil && d.caps["nc"] {
		progressf(d.opts.Progress, "备份 %s (%d KiB) → 本机（nc 直连）…", d.mtdDev, d.mtdSize/1024)
		ln, err := net.Listen("tcp", net.JoinHostPort(d.serverIP, "0"))
		if err == nil {
			port := ln.Addr().(*net.TCPAddr).Port
			type res struct {
				b   []byte
				err error
			}
			ch := make(chan res, 1)
			go func() {
				conn, e := ln.Accept()
				if e != nil {
					ch <- res{nil, e}
					return
				}
				defer conn.Close()
				_ = conn.SetReadDeadline(time.Now().Add(170 * time.Second))
				b, e := io.ReadAll(io.LimitReader(conn, maxBackupBytes))
				ch <- res{b, e}
			}()
			_, _, _ = d.tel.Run(ctx, fmt.Sprintf("(%s) | (nc -w 3 %s %d 2>/dev/null || nc %s %d)", gen, d.serverIP, port, d.serverIP, port), 180*time.Second)
			ln.Close()
			select {
			case r := <-ch:
				if r.err == nil && int64(len(r.b)) == d.mtdSize {
					data = r.b
				} else {
					progressf(d.opts.Progress, "nc 备份失败：len=%d err=%v", len(r.b), r.err)
				}
			case <-time.After(10 * time.Second):
				progressf(d.opts.Progress, "等待 nc 备份数据超时")
			}
		}
	}
	// 3) Telnet base64 fallback.
	if data == nil && d.caps["base64"] {
		progressf(d.opts.Progress, "备份 %s (%d KiB) → 本机（Telnet base64，较慢）…", d.mtdDev, d.mtdSize/1024)
		rc, out, err := d.tel.Run(ctx, fmt.Sprintf("(%s) | base64", gen), 240*time.Second)
		if err == nil && rc == 0 {
			var sb strings.Builder
			for _, ln := range strings.Split(out, "\n") {
				ln = strings.TrimSpace(ln)
				if ln != "" && base64LineRx.MatchString(ln) {
					sb.WriteString(ln)
				}
			}
			if raw, e := base64.StdEncoding.DecodeString(sb.String()); e == nil && int64(len(raw)) == d.mtdSize {
				data = raw
			} else {
				progressf(d.opts.Progress, "base64 备份解码失败或长度不符：%v len=%d", e, len(raw))
			}
		} else {
			progressf(d.opts.Progress, "base64 备份失败(rc=%d)：%s", rc, trimOutput(out, 200))
		}
	}
	if data == nil {
		return "", "", fmt.Errorf("备份 %s 失败：未获得 %d B 的完整分区镜像（需 curl/nc/base64 之一）", d.mtdDev, d.mtdSize)
	}

	dir := d.opts.BackupDir
	if dir == "" {
		dir = "backups"
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", fmt.Errorf("创建备份目录失败: %w", err)
	}
	mtdBase := "mtd" + strings.TrimPrefix(d.mtdDev, "/dev/mtd")
	name := fmt.Sprintf("%s-%s-%s.bin", d.slug, mtdBase, time.Now().Format("20060102-150405"))
	path := filepath.Join(dir, name)
	if err := writeFileVerified(path, data); err != nil {
		return "", "", fmt.Errorf("写入本机备份失败: %w", err)
	}
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	d.backupPath = path
	d.backupSHA = sha
	progressf(d.opts.Progress, "备份已保存并校验：%s (%d KiB, sha256=%s…)", path, d.mtdSize/1024, sha[:16])
	return path, sha, nil
}

var base64LineRx = regexp.MustCompile(`^[A-Za-z0-9+/=]+$`)

func writeFileVerified(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		_ = os.Remove(path)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	back, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(back) != len(data) {
		return errors.New("回读备份长度不一致")
	}
	return nil
}

// Flash runs the installer's `--flash` (it takes its own verified on-device
// backup, then programs Slot B -> Slot A -> Env with read-back verification).
// It refuses unless Check passed and a local MTD backup has been saved.
func (d *DeploySession) Flash(ctx context.Context) (string, error) {
	if d.tel == nil {
		return "", errors.New("尚未连接设备")
	}
	if !d.checked {
		return "", errors.New("安全限制：必须先通过 --check 才能 --flash")
	}
	if d.backupPath == "" || d.backupSHA == "" {
		return "", errors.New("安全限制：必须先完成并保存 mtd 备份（备份 mtd1）才能 --flash")
	}
	if _, err := os.Stat(d.backupPath); err != nil {
		return "", fmt.Errorf("本机备份文件不存在，拒绝写入: %w", err)
	}
	progressf(d.opts.Progress, "写入正式版 U-Boot：%s --flash（设备会先自备份再原子写入并回读校验）…", d.remoteInst)
	rc, out, err := d.tel.Run(ctx, "cd /tmp && ./zwrt-uboot-install --flash", 240*time.Second)
	d.flashOutput = out
	if err != nil {
		return out, fmt.Errorf("执行 --flash 失败: %w", err)
	}
	if rc != 0 || !strings.Contains(out, "100% byte-for-byte verified") || !strings.Contains(out, "DONE!") {
		return out, fmt.Errorf("--flash 未确认成功（rc=%d）：%s", rc, trimOutput(out, 500))
	}
	d.flashed = true
	progressf(d.opts.Progress, "正式版 U-Boot 写入并回读校验成功（100%% byte-for-byte verified）")
	return out, nil
}

// Reboot asks the device to reboot after a verified flash.
func (d *DeploySession) Reboot() error {
	if d.tel == nil {
		return errors.New("尚未连接设备")
	}
	if !d.flashed {
		return errors.New("尚未成功 --flash，禁止重启")
	}
	if err := d.tel.RunDetached("sync; reboot"); err != nil {
		return err
	}
	progressf(d.opts.Progress, "已发送 reboot；设备重启后应进入 ZWRT U-Boot（WebUI 恢复口）")
	return nil
}

// State exposes read-only progress info for the UI.
func (d *DeploySession) State() (checked bool, mtdDev string, backupPath string, flashed bool) {
	return d.checked, d.mtdDev, d.backupPath, d.flashed
}

// Close releases the telnet connection and PC-side transfer server.
func (d *DeploySession) Close() {
	if d.tel != nil {
		_ = d.tel.Close()
		d.tel = nil
	}
	if d.srv != nil {
		d.srv.Close()
		d.srv = nil
	}
}
