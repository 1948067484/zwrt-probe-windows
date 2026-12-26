package core

import (
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWinPathToWSL(t *testing.T) {
	cases := []struct {
		in   string
		want string
		err  bool
	}{
		{`C:\Users\me\zwrt\probe.log`, `/mnt/c/Users/me/zwrt/probe.log`, false},
		{`D:/work/zwrt-probe/backups`, `/mnt/d/work/zwrt-probe/backups`, false},
		{`c:\`, `/mnt/c/`, false},
		{`/already/linux`, `/already/linux`, false},
		{`\\server\share\x`, ``, true},
		{`relative/path`, ``, true},
		{``, ``, true},
	}
	for _, tc := range cases {
		got, err := WinPathToWSL(tc.in)
		if tc.err {
			if err == nil {
				t.Errorf("WinPathToWSL(%q): expected error, got %q", tc.in, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("WinPathToWSL(%q)=%q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
}

func TestBuildLocalScriptQuotingAndFlags(t *testing.T) {
	opts := LocalBuildOptions{
		Vendor: "Acme", Model: "X1", Edition: "prod", MDIOBus: "1",
		RepoDir: "~/zwrt-uboot", Jobs: 3,
	}
	script, err := buildLocalScript(opts, "/mnt/c/My Logs/probe.log", "/home/u/zwrt-uboot/out/local-build-acme-x1", "/mnt/c/My Logs/out's")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`cd "$HOME"/'zwrt-uboot'`,
		"tools/zwrt_zte/probe_to_uboot.py",
		`--log '/mnt/c/My Logs/probe.log'`,
		`--vendor 'acme'`, `--model 'x1'`, `--edition 'prod'`, `--mdio-bus '1'`,
		`--out-dir "$OUT" --jobs '3'`,
		`mkdir -p '/mnt/c/My Logs/out'\''s'`,
		"ZWRT_LOCAL_MISSING_PREREQ",
		"ZWRT_LOCAL_OK",
		`cp "$OUT"/zwrt-uboot-install-* '/mnt/c/My Logs/out'\''s'/`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script missing %q:\n%s", want, script)
		}
	}
	if _, err := buildLocalScript(LocalBuildOptions{Vendor: "Bad Vendor", Model: "x1", RepoDir: "~/z"}, "l", "o", "d"); err == nil {
		t.Fatal("expected validation error for invalid vendor")
	}
	if _, err := buildLocalScript(LocalBuildOptions{Vendor: "acme", Model: "x1"}, "l", "o", "d"); err == nil {
		t.Fatal("expected error for empty repo dir")
	}
}

func TestLocalBuildNewBoardSuccessWithFakeWSL(t *testing.T) {
	orig := wslRun
	t.Cleanup(func() { wslRun = orig })
	dest := t.TempDir()
	var gotExe string
	var probeSeen string
	wslRun = func(ctx context.Context, exe string, args ...string) (string, error) {
		gotExe = exe
		if len(args) != 6 || args[0] != "-d" || args[1] != "Ubuntu" || args[2] != "--" || args[3] != "bash" || args[4] != "-lc" {
			t.Fatalf("unexpected wsl args: %v", args)
		}
		cmd := args[5]
		b64 := strings.TrimSuffix(strings.TrimPrefix(cmd, "echo "), "|base64 -d|bash")
		if b64 == "" || strings.ContainsAny(b64, " '\"\n") {
			t.Fatalf("base64 token malformed: %q", cmd)
		}
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			t.Fatalf("decode script: %v", err)
		}
		if !strings.Contains(string(raw), "--edition 'both'") || !strings.Contains(string(raw), "--mdio-bus '1'") {
			t.Fatalf("script missing flags: %s", raw)
		}
		// The probe log is written before WSL runs.
		b, err := os.ReadFile(filepath.Join(dest, "probe.log"))
		if err != nil {
			t.Fatalf("probe.log not written: %v", err)
		}
		probeSeen = string(b)
		// Simulate artifacts copied back by the script.
		_ = os.WriteFile(filepath.Join(dest, "x1-zx279133-uboot2026.10-gabc.uimg"), []byte("uimg"), 0o644)
		_ = os.WriteFile(filepath.Join(dest, "zwrt-uboot-install-x1"), []byte("elf"), 0o755)
		_ = os.WriteFile(filepath.Join(dest, "probe-to-uboot-report.json"), []byte("{}"), 0o644)
		return "some build output\nZWRT_LOCAL_OK\n", nil
	}
	block := "boot\n=== ZWRT-PROBE-BEGIN v1 ===\nMETA|...\n=== ZWRT-PROBE-END lines=1 crc32=0x0 ===\n"
	res, err := LocalBuildNewBoard(context.Background(), LocalBuildOptions{
		Vendor: "acme", Model: "x1", Edition: "both", MDIOBus: "1",
		Distro: "Ubuntu", RepoDir: "~/zwrt-uboot", DestDir: dest,
	}, block)
	if err != nil {
		t.Fatalf("LocalBuildNewBoard: %v", err)
	}
	if gotExe != "wsl.exe" {
		t.Errorf("exe=%q", gotExe)
	}
	if !strings.Contains(probeSeen, "=== ZWRT-PROBE-BEGIN v1 ===") || !strings.HasSuffix(probeSeen, "\n") {
		t.Errorf("probe.log content unexpected: %q", probeSeen)
	}
	if _, err := os.Stat(filepath.Join(dest, "probe.log")); err == nil {
		t.Error("probe.log should be removed after build")
	}
	if _, err := os.Stat(filepath.Join(dest, "build-local.log")); err != nil {
		t.Errorf("build-local.log should be saved: %v", err)
	}
	if res.Conclusion != "local-ok" || !strings.HasSuffix(res.UIMG, ".uimg") ||
		!strings.HasSuffix(res.Report, "probe-to-uboot-report.json") || res.DestDir != dest {
		t.Errorf("unexpected result: %+v", res)
	}
	hasInstaller := false
	for _, f := range res.Files {
		if strings.HasSuffix(f, "zwrt-uboot-install-x1") {
			hasInstaller = true
		}
	}
	if !hasInstaller {
		t.Errorf("installer missing from result files: %v", res.Files)
	}
}

func TestLocalBuildErrorMapping(t *testing.T) {
	orig := wslRun
	t.Cleanup(func() { wslRun = orig })
	dest := t.TempDir()
	block := "=== ZWRT-PROBE-BEGIN v1 ===\nx\n=== ZWRT-PROBE-END lines=1 crc32=0x0 ===\n"

	wslRun = func(ctx context.Context, exe string, args ...string) (string, error) {
		return "ZWRT_LOCAL_MISSING_PREREQ:dtc\n", context.Canceled
	}
	baseOpts := LocalBuildOptions{Vendor: "acme", Model: "x1", RepoDir: "~/zwrt-uboot", DestDir: dest}
	_, err := LocalBuildNewBoard(context.Background(), baseOpts, block)
	if err == nil || !strings.Contains(err.Error(), "缺少编译依赖") || !strings.Contains(err.Error(), "device-tree-compiler") {
		t.Fatalf("expected prereq guidance, got %v", err)
	}

	wslRun = func(ctx context.Context, exe string, args ...string) (string, error) {
		return "ZWRT_LOCAL_MISSING_SCRIPT\n", context.Canceled
	}
	_, err = LocalBuildNewBoard(context.Background(), baseOpts, block)
	if err == nil || !strings.Contains(err.Error(), "probe_to_uboot.py") {
		t.Fatalf("expected missing-script error, got %v", err)
	}

	wslRun = func(ctx context.Context, exe string, args ...string) (string, error) {
		return "boom without marker\n", context.Canceled
	}
	_, err = LocalBuildNewBoard(context.Background(), baseOpts, block)
	if err == nil || !strings.Contains(err.Error(), "本地编译失败") {
		t.Fatalf("expected local failure, got %v", err)
	}
}

func TestBuildLocalScriptBashSyntax(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	for _, tc := range []LocalBuildOptions{
		{Vendor: "acme", Model: "x1", RepoDir: "~/zwrt-uboot", Edition: "probe", MDIOBus: "0"},
		{Vendor: "acme", Model: "x1-pro", RepoDir: "/home/a b/zwrt uboot", Edition: "both", MDIOBus: "1", Jobs: 2},
	} {
		script, err := buildLocalScript(tc, "/mnt/c/My Logs/probe.log", tc.RepoDir+"/out/local-build", "/mnt/c/My Logs/out's")
		if err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(t.TempDir(), "s.sh")
		if err := os.WriteFile(f, []byte(script), 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("bash", "-n", f).CombinedOutput(); err != nil {
			t.Fatalf("bash -n failed: %v\n%s\nscript:\n%s", err, out, script)
		}
	}
}
