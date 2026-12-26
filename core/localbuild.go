package core

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// LocalBuildOptions configures "build the new board U-Boot locally in WSL2"
// instead of dispatching GitHub Actions. It runs the exact same
// tools/zwrt_zte/probe_to_uboot.py script inside the WSL distro and copies the
// produced .uimg / installer / reports back to DestDir on Windows.
type LocalBuildOptions struct {
	Vendor   string
	Model    string
	Edition  string // probe | prod | both
	MDIOBus  string // "0" | "1"
	Distro   string // WSL distro, default Ubuntu
	RepoDir  string // zwrt-uboot path inside WSL, e.g. ~/zwrt-uboot
	DestDir  string // Windows directory to collect artifacts into
	WSLExe   string // default wsl.exe
	Jobs     int
	Progress func(string)
}

// wslRun is a test seam; production always invokes wsl.exe.
var wslRun = func(ctx context.Context, exe string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, exe, args...)
	out, err := cmd.CombinedOutput()
	return strings.ReplaceAll(string(out), "\r\n", "\n"), err
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func shellQuoteWSLPath(p string) string {
	switch {
	case p == "~":
		return `"$HOME"`
	case strings.HasPrefix(p, "~/"):
		return `"$HOME"/` + shellSingleQuote(strings.TrimPrefix(p, "~/"))
	default:
		return shellSingleQuote(p)
	}
}

// WinPathToWSL converts a Windows absolute path (C:\a\b or C:/a/b) to its
// /mnt/c/a/b form. UNC paths are rejected.
func WinPathToWSL(winPath string) (string, error) {
	p := strings.TrimSpace(winPath)
	if p == "" {
		return "", errors.New("路径为空")
	}
	if strings.HasPrefix(p, "/") {
		return p, nil
	}
	if strings.HasPrefix(p, `\\`) {
		return "", fmt.Errorf("不支持 UNC/网络路径 %q，请使用本机盘符路径（如 C:\\...）", winPath)
	}
	if len(p) >= 2 && p[1] == ':' {
		d := p[0]
		if (d >= 'A' && d <= 'Z') || (d >= 'a' && d <= 'z') {
			rest := strings.ReplaceAll(p[2:], `\`, "/")
			if rest == "" {
				rest = "/"
			}
			if !strings.HasPrefix(rest, "/") {
				rest = "/" + rest
			}
			return "/mnt/" + strings.ToLower(string(d)) + rest, nil
		}
	}
	return "", fmt.Errorf("不是 Windows 绝对路径：%q", winPath)
}

// buildLocalScript returns the bash script executed inside WSL and the WSL
// output directory it builds into.
func buildLocalScript(opts LocalBuildOptions, logWSLPath, outWSLDir, destWSLDir string) (string, error) {
	edition := strings.ToLower(strings.TrimSpace(opts.Edition))
	if edition == "" {
		edition = "probe"
	}
	mdio := strings.TrimSpace(opts.MDIOBus)
	if mdio == "" {
		mdio = "0"
	}
	if err := ValidateNewBoardFields(opts.Vendor, opts.Model, edition, mdio); err != nil {
		return "", err
	}
	if strings.TrimSpace(opts.RepoDir) == "" {
		return "", errors.New("请填写 WSL 里的 zwrt-uboot 仓库路径（如 ~/zwrt-uboot）")
	}
	jobs := opts.Jobs
	if jobs <= 0 {
		jobs = runtime.NumCPU()
		if jobs > 4 {
			jobs = 4
		}
	}
	vendor := strings.ToLower(strings.TrimSpace(opts.Vendor))
	model := strings.ToLower(strings.TrimSpace(opts.Model))
	script := strings.Join([]string{
		"set -euo pipefail",
		"cd " + shellQuoteWSLPath(strings.TrimSpace(opts.RepoDir)),
		"if [ ! -f tools/zwrt_zte/probe_to_uboot.py ]; then echo ZWRT_LOCAL_MISSING_SCRIPT; exit 91; fi",
		"missing=; for c in aarch64-linux-gnu-gcc aarch64-linux-gnu-ld aarch64-linux-gnu-strip dtc python3 make; do command -v $c >/dev/null 2>&1 || missing=$missing:$c; done; if [ -n \"$missing\" ]; then echo ZWRT_LOCAL_MISSING_PREREQ$missing; exit 90; fi",
		"mkdir -p " + shellSingleQuote(destWSLDir),
		"OUT=" + shellQuoteWSLPath(outWSLDir),
		"python3 tools/zwrt_zte/probe_to_uboot.py --log " + shellSingleQuote(logWSLPath) +
			" --vendor " + shellSingleQuote(vendor) + " --model " + shellSingleQuote(model) +
			" --edition " + shellSingleQuote(edition) + " --mdio-bus " + shellSingleQuote(mdio) +
			" --out-dir \"$OUT\" --jobs " + shellSingleQuote(fmt.Sprintf("%d", jobs)),
		"cp \"$OUT\"/*.uimg \"$OUT\"/*.json " + shellSingleQuote(destWSLDir) + "/ 2>/dev/null || true",
		"cp \"$OUT\"/zwrt-uboot-install-* " + shellSingleQuote(destWSLDir) + "/ 2>/dev/null || true",
		"echo ZWRT_LOCAL_OK",
	}, "\n") + "\n"
	return script, nil
}

// LocalBuildNewBoard builds the new board U-Boot in WSL2. ProbeBlock must be
// the CRC32-verified zwrtprobe capture block.
func LocalBuildNewBoard(ctx context.Context, opts LocalBuildOptions, probeBlock string) (*NewBoardBuildResult, error) {
	edition := strings.ToLower(strings.TrimSpace(opts.Edition))
	if edition == "" {
		edition = "probe"
	}
	mdio := strings.TrimSpace(opts.MDIOBus)
	if mdio == "" {
		mdio = "0"
	}
	if err := ValidateNewBoardFields(opts.Vendor, opts.Model, edition, mdio); err != nil {
		return nil, err
	}
	block := strings.TrimSpace(probeBlock)
	if !strings.Contains(block, "=== ZWRT-PROBE-BEGIN v1 ===") || !strings.Contains(block, "=== ZWRT-PROBE-END ") {
		return nil, errors.New("没有可用的 zwrtprobe 采集块：请先完成一次 CRC32 校验通过的探针采集")
	}
	block = strings.ReplaceAll(block, "\r\n", "\n") + "\n"

	destDir := strings.TrimSpace(opts.DestDir)
	if destDir == "" {
		return nil, errors.New("未设置本地产物目录")
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建产物目录失败: %w", err)
	}
	destWSL, err := WinPathToWSL(destDir)
	if err != nil {
		return nil, err
	}

	// Write the probe log next to the artifacts so WSL can read it via /mnt/<drive>.
	logPath := filepath.Join(destDir, "probe.log")
	if err := os.WriteFile(logPath, []byte(block), 0o644); err != nil {
		return nil, fmt.Errorf("写入探针日志失败: %w", err)
	}
	defer os.Remove(logPath)
	logWSL, err := WinPathToWSL(logPath)
	if err != nil {
		return nil, err
	}

	distro := strings.TrimSpace(opts.Distro)
	if distro == "" {
		distro = "Ubuntu"
	}
	exe := strings.TrimSpace(opts.WSLExe)
	if exe == "" {
		exe = "wsl.exe"
	}
	ts := time.Now().Format("20060102-150405")
	outWSL := strings.TrimRight(strings.TrimSpace(opts.RepoDir), "/") + "/out/local-build-" + sanitizeToken(opts.Vendor+"-"+opts.Model) + "-" + ts
	script, err := buildLocalScript(opts, logWSL, outWSL, destWSL)
	if err != nil {
		return nil, err
	}
	if opts.Progress != nil {
		opts.Progress(fmt.Sprintf("本地 WSL2 编译（发行版 %s）：在 %s 中运行 probe_to_uboot.py …", distro, strings.TrimSpace(opts.RepoDir)))
	}
	// Pass the script base64-encoded (single safe token) so wsl.exe argument
	// quoting can never mangle quotes/paths inside the script.
	cmdline := "echo " + base64.StdEncoding.EncodeToString([]byte(script)) + "|base64 -d|bash"
	out, runErr := wslRun(ctx, exe, "-d", distro, "--", "bash", "-lc", cmdline)
	_ = os.WriteFile(filepath.Join(destDir, "build-local.log"), []byte(out), 0o644)
	if runErr != nil {
		msg := strings.TrimSpace(out)
		if idx := strings.Index(msg, "ZWRT_LOCAL_MISSING_PREREQ"); idx >= 0 {
			line := msg[idx:]
			if nl := strings.IndexByte(line, '\n'); nl >= 0 {
				line = line[:nl]
			}
			missing := strings.TrimPrefix(strings.TrimSpace(line), "ZWRT_LOCAL_MISSING_PREREQ")
			return nil, fmt.Errorf("WSL 缺少编译依赖：%s\n请在 WSL 里安装：sudo apt update && sudo apt install -y gcc-aarch64-linux-gnu binutils-aarch64-linux-gnu device-tree-compiler bison flex libssl-dev libgnutls28-dev uuid-dev python3-pyelftools python3-setuptools python3-dev swig build-essential", missing)
		}
		if strings.Contains(out, "ZWRT_LOCAL_MISSING_SCRIPT") {
			return nil, fmt.Errorf("WSL 仓库 %q 里没有 tools/zwrt_zte/probe_to_uboot.py；请更新到包含该脚本的 zwrt-uboot 分支/提交", opts.RepoDir)
		}
		tail := out
		if len(tail) > 1200 {
			tail = tail[len(tail)-1200:]
		}
		return nil, fmt.Errorf("本地编译失败：%v\n%s", runErr, strings.TrimSpace(tail))
	}
	if !strings.Contains(out, "ZWRT_LOCAL_OK") {
		tail := out
		if len(tail) > 1200 {
			tail = tail[len(tail)-1200:]
		}
		return nil, fmt.Errorf("本地编译未输出完成标记 ZWRT_LOCAL_OK：\n%s", strings.TrimSpace(tail))
	}
	res, err := ParseLocalArtifacts(destDir)
	if err != nil {
		return nil, err
	}
	res.Conclusion = "local-ok"
	if opts.Progress != nil {
		opts.Progress("本地 WSL2 编译完成，产物已复制到 " + destDir)
	}
	return res, nil
}

// ParseLocalArtifacts scans destDir for the .uimg, installer and reports
// produced by probe_to_uboot.py.
func ParseLocalArtifacts(destDir string) (*NewBoardBuildResult, error) {
	entries, err := os.ReadDir(destDir)
	if err != nil {
		return nil, fmt.Errorf("读取产物目录失败: %w", err)
	}
	res := &NewBoardBuildResult{DestDir: destDir}
	for _, en := range entries {
		if en.IsDir() {
			continue
		}
		name := en.Name()
		full := filepath.Join(destDir, name)
		switch {
		case strings.HasSuffix(name, ".uimg"):
			res.Files = append(res.Files, full)
			if res.UIMG == "" || strings.Contains(name, "uboot") {
				res.UIMG = full
			}
		case strings.HasPrefix(name, "zwrt-uboot-install-"):
			res.Files = append(res.Files, full)
		case name == "probe-to-uboot-report.json":
			res.Report = full
			res.Files = append(res.Files, full)
		}
	}
	if res.UIMG == "" {
		return nil, fmt.Errorf("本地编译完成但产物目录 %s 中没有 .uimg", destDir)
	}
	return res, nil
}
