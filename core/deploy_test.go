package core

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeTelnetDevice is a tiny shell simulator for the deployment flow.
type fakeTelnetDevice struct {
	ln        net.Listener
	files     map[string][]byte
	mu        sync.Mutex
	partition []byte
	checkOut  string
	caps      []string
	sawFlash  bool
	flashOK   bool
}

var (
	reMarker = regexp.MustCompile(`echo (__ZWRT_DONE_\d+__)\$\?`)
	reURL    = regexp.MustCompile(`http://[^\s)]+`)
)

func (f *fakeTelnetDevice) serve(t *testing.T) {
	go func() {
		for {
			conn, err := f.ln.Accept()
			if err != nil {
				return
			}
			go f.handle(t, conn)
		}
	}()
}

func (f *fakeTelnetDevice) handle(t *testing.T, conn net.Conn) {
	defer conn.Close()
	rd := bufio.NewReader(conn)
	write := func(s string) { _, _ = conn.Write([]byte(s)) }
	write("Username: ")
	if _, err := rd.ReadString('\n'); err != nil {
		return
	}
	write("Password: ")
	if _, err := rd.ReadString('\n'); err != nil {
		return
	}
	write("\r\nZXHN# ")
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		// Strip telnet negotiation triples if any leaked into the line.
		for strings.ContainsAny(line, "\xff\xfe\xfd\xfc") {
			line = strings.Map(func(r rune) rune {
				if r == 0xff || r == 0xfe || r == 0xfd || r == 0xfc {
					return -1
				}
				return r
			}, line)
		}
		write(line + "\r\n")
		rc := 0
		out := ""
		switch {
		case strings.Contains(line, "for c in wget curl"):
			for _, c := range f.caps {
				out += "CAP_" + c + "\n"
			}
		case strings.Contains(line, "uname -a"):
			out = "Linux ZXHN 4.19.0 aarch64 GNU/Linux\n"
		case strings.Contains(line, "rm -f /tmp/zwrt-uboot-install"):
		case strings.Contains(line, "wget -q -O "):
			url := reURL.FindString(line)
			resp, e := http.Get(url)
			if e != nil {
				rc = 1
			} else {
				b, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				f.files["/tmp/zwrt-uboot-install"] = b
			}
		case strings.Contains(line, "wc -c < "):
			f.mu.Lock()
			out = fmt.Sprintf("%d\n", len(f.files["/tmp/zwrt-uboot-install"]))
			f.mu.Unlock()
		case strings.Contains(line, "sha256sum "):
			f.mu.Lock()
			sum := sha256.Sum256(f.files["/tmp/zwrt-uboot-install"])
			f.mu.Unlock()
			out = hex.EncodeToString(sum[:]) + "  /tmp/zwrt-uboot-install\n"
		case strings.Contains(line, "chmod +x "):
		case strings.Contains(line, "--check"):
			out = f.checkOut
			if !strings.Contains(f.checkOut, "[CHECK PASS]") {
				rc = 1
			}
		case strings.Contains(line, "--data-binary @- "):
			url := reURL.FindString(line)
			resp, e := http.Post(url, "application/octet-stream", bytes.NewReader(f.partition))
			if e != nil || resp.StatusCode != 200 {
				rc = 1
			} else {
				resp.Body.Close()
			}
		case strings.Contains(line, "--flash"):
			f.sawFlash = true
			if f.flashOK {
				out = "[1/4] backup...\n[2/4] programming...\n[3/4] verify...\n  [OK] 100% byte-for-byte verified (3072 KiB, sha256=deadbeef)\n\n[4/4] DONE! ZWRT U-Boot installed safely (recovery WebUI: http://192.168.1.1).\n"
			} else {
				rc = 1
				out = "FAIL-CLOSED: simulated failure\n"
			}
		}
		if out != "" {
			write(out)
		}
		if m := reMarker.FindStringSubmatch(line); m != nil {
			write(fmt.Sprintf("%s%d\r\nZXHN# ", m[1], rc))
		}
	}
}

func makeFakeELF(t *testing.T) string {
	t.Helper()
	b := make([]byte, 128)
	copy(b, "\x7fELF")
	b[4] = 2 // 64-bit
	b[5] = 1 // little endian
	b[18] = 183
	b[19] = 0
	p := filepath.Join(t.TempDir(), "zwrt-uboot-install-acme-x1")
	if err := os.WriteFile(p, b, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func startFakeDevice(t *testing.T, partition []byte, caps []string) *fakeTelnetDevice {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeTelnetDevice{
		ln:        ln,
		files:     map[string][]byte{},
		partition: partition,
		caps:      caps,
		flashOK:   true,
		checkOut: "=== ZWRT Single-Binary U-Boot Installer (acme-x1 / zx279133) ===\n" +
			"Target MTD : /dev/mtd1 (name='boot', size=3072 KiB, erase=128 KiB, page=2048 B, rw=YES, bad_blks=0)\n" +
			"[CHECK PASS] Audit succeeded cleanly (read-only mode, 0 bytes written).\nReady to install: run `/tmp/zwrt-uboot-install --flash`.\n",
	}
	f.serve(t)
	t.Cleanup(func() { ln.Close() })
	return f
}

func TestDeploySessionCheckBackupFlash(t *testing.T) {
	partition := bytes.Repeat([]byte{0x5A}, 0x300000)
	f := startFakeDevice(t, partition, []string{"wget", "curl", "base64", "sha256sum", "nanddump"})
	elf := makeFakeELF(t)
	backupDir := t.TempDir()
	var logs []string
	sess, err := NewDeploySession(DeployOptions{
		Host: "127.0.0.1", Port: f.ln.Addr().(*net.TCPAddr).Port,
		User: "root", Password: "pw", LocalIP: "127.0.0.1",
		InstallerPath: elf, BackupDir: backupDir,
		Progress: func(s string) { logs = append(logs, s) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// State machine: Flash must refuse before check + backup.
	if _, err := sess.Flash(ctx); err == nil {
		t.Fatal("Flash before check must be refused")
	}
	if err := sess.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err := sess.UploadInstaller(ctx); err != nil {
		t.Fatalf("UploadInstaller: %v", err)
	}
	if _, err := sess.Flash(ctx); err == nil {
		t.Fatal("Flash before Check must be refused")
	}
	if _, err := sess.Check(ctx); err != nil {
		t.Fatalf("Check: %v", err)
	}
	// Flash still refused without a local backup.
	if _, err := sess.Flash(ctx); err == nil {
		t.Fatal("Flash before BackupMTD must be refused")
	}
	if f.sawFlash {
		t.Fatal("device received --flash before backup")
	}
	path, sha, err := sess.BackupMTD(ctx)
	if err != nil {
		t.Fatalf("BackupMTD: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, partition) {
		t.Fatalf("backup content mismatch: len=%d", len(got))
	}
	wantSum := sha256.Sum256(partition)
	if sha != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("backup sha mismatch")
	}
	if _, err := sess.Flash(ctx); err != nil {
		t.Fatalf("Flash: %v\nlogs=%v", err, logs)
	}
	checked, dev, bk, flashed := sess.State()
	if !checked || dev != "/dev/mtd1" || bk != path || !flashed {
		t.Fatalf("unexpected state: %v %s %s %v", checked, dev, bk, flashed)
	}
	if err := sess.Reboot(); err != nil {
		t.Fatalf("Reboot: %v", err)
	}
}

func TestDeployRefusesReadOnlyOrFailedCheck(t *testing.T) {
	elf := makeFakeELF(t)
	cases := []struct {
		name string
		out  string
	}{
		{"readonly", "Target MTD : /dev/mtd1 (name='boot', size=3072 KiB, rw=NO(read-only), bad_blks=0)\n[CHECK PASS] Audit succeeded cleanly\n"},
		{"fail-closed", "Target MTD : /dev/mtd1 (name='boot', size=3072 KiB, rw=YES, bad_blks=0)\nFAIL-CLOSED: bad block\n"},
		{"no-mtd", "[CHECK PASS]\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := startFakeDevice(t, make([]byte, 0x300000), []string{"wget", "curl", "sha256sum"})
			f.checkOut = tc.out
			sess, err := NewDeploySession(DeployOptions{
				Host: "127.0.0.1", Port: f.ln.Addr().(*net.TCPAddr).Port,
				LocalIP: "127.0.0.1", InstallerPath: elf, BackupDir: t.TempDir(),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if err := sess.Connect(ctx); err != nil {
				t.Fatal(err)
			}
			if err := sess.UploadInstaller(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := sess.Check(ctx); err == nil {
				t.Fatalf("expected Check to fail for %s", tc.name)
			}
			if _, _, err := sess.BackupMTD(ctx); err == nil {
				t.Fatalf("backup must be refused after failed check")
			}
		})
	}
}

func TestNewDeploySessionRejectsNonARM64(t *testing.T) {
	p := filepath.Join(t.TempDir(), "zwrt-uboot-install-x1")
	bad := make([]byte, 128)
	copy(bad, "\x7fELF")
	bad[4], bad[5] = 2, 1
	bad[18] = 62 // x86-64
	_ = os.WriteFile(p, bad, 0o755)
	if _, err := NewDeploySession(DeployOptions{Host: "1.2.3.4", InstallerPath: p}); err == nil {
		t.Fatal("expected non-AArch64 ELF rejection")
	}
	_ = os.WriteFile(p, []byte("not elf"), 0o755)
	if _, err := NewDeploySession(DeployOptions{Host: "1.2.3.4", InstallerPath: p}); err == nil {
		t.Fatal("expected non-ELF rejection")
	}
}
