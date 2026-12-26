package core

import (
	"fmt"
	"hash/crc32"
	"strings"
	"testing"
)

func makeBlock(lines []string, footerLines int, footerCRC uint32) string {
	var sb strings.Builder
	sb.WriteString("=== ZWRT-PROBE-BEGIN v1 ===\n")
	for _, ln := range lines {
		sb.WriteString(ln + "\n")
	}
	sb.WriteString(fmt.Sprintf("=== ZWRT-PROBE-END lines=%d crc32=0x%08x ===\n", footerLines, footerCRC))
	return sb.String()
}

func crcOf(lines []string) uint32 {
	var c uint32
	for _, ln := range lines {
		c = crc32.Update(c, crc32.IEEETable, []byte(ln+"\n"))
	}
	return c
}

const metaLine = "META|ver=2026.10-g2656d4c profile=zx279133_probe model=ZTE ZX279133 Hardware Adaptation Probe (Read-Only) soc=ZX279133 is132=0 probe_ro=1 generic_probe=1 dts=zx279133.dtsi (probe-ro) el_entry=2 el_cur=2 mode=manual"

func TestVerifyProbeBlockOK(t *testing.T) {
	body := []string{
		metaLine,
		"NAND|id=c8:c1:80 id_a0=00:00:00:00 model=GD5F1GQ5REYIG size_mib=128",
		"ENV|key=bootcmd val=run o;bootzpon ",
	}
	raw := "some noise\r\n" + strings.ReplaceAll(makeBlock(body, len(body), crcOf(body)), "\n", "\r\n")
	rep, err := VerifyProbeBlock(raw)
	if err != nil {
		t.Fatalf("VerifyProbeBlock: %v", err)
	}
	if !rep.Found || !rep.CRCValid || rep.Lines != 3 || rep.ExpectedCRC != crcOf(body) || rep.RecoveredENV {
		t.Fatalf("unexpected report: %+v", rep)
	}
	if rep.Meta["profile"] != "zx279133_probe" || rep.Meta["soc"] != "ZX279133" || rep.Meta["generic_probe"] != "1" {
		t.Fatalf("meta parse wrong: %+v", rep.Meta)
	}
	if !strings.Contains(rep.Meta["model"], "Hardware Adaptation Probe") {
		t.Fatalf("model parse wrong: %q", rep.Meta["model"])
	}
	if rep.NANDModel != "GD5F1GQ5REYIG" {
		t.Fatalf("nand model = %q", rep.NANDModel)
	}
}

func TestVerifyProbeBlockENVSpaceRecovery(t *testing.T) {
	body := []string{
		metaLine,
		"ENV|key=bootcmd val=run o;bootzpon ",
		"ENV|key=ub_orig_bootcmd val=nand read 0x81000000 0x180000 0x300000 ",
	}
	crc := crcOf(body)
	// Simulate a terminal path stripping trailing spaces.
	stripped := []string{
		metaLine,
		"ENV|key=bootcmd val=run o;bootzpon",
		"ENV|key=ub_orig_bootcmd val=nand read 0x81000000 0x180000 0x300000",
	}
	raw := makeBlock(stripped, 3, crc)
	rep, err := VerifyProbeBlock(raw)
	if err != nil {
		t.Fatalf("VerifyProbeBlock recovery: %v", err)
	}
	if !rep.CRCValid || !rep.RecoveredENV {
		t.Fatalf("expected recovered CRC, got %+v", rep)
	}
	if !strings.Contains(rep.Block, "val=run o;bootzpon ") {
		t.Fatalf("recovered block should contain restored trailing spaces")
	}
}

func TestVerifyProbeBlockErrors(t *testing.T) {
	body := []string{metaLine, "ENV|key=a val=b "}
	// Wrong CRC.
	rep, err := VerifyProbeBlock(makeBlock(body, 2, crcOf(body)+1))
	if err == nil || rep.CRCValid || !strings.Contains(err.Error(), "CRC32") {
		t.Fatalf("expected CRC mismatch, got rep=%+v err=%v", rep, err)
	}
	// Wrong line count.
	rep, err = VerifyProbeBlock(makeBlock(body, 5, crcOf(body)))
	if err == nil || rep.CRCValid || !strings.Contains(err.Error(), "行数不匹配") {
		t.Fatalf("expected line-count error, got rep=%+v err=%v", rep, err)
	}
	// Truncated block (no END line).
	raw := "=== ZWRT-PROBE-BEGIN v1 ===\nMETA|ver=1\n"
	rep, err = VerifyProbeBlock(raw)
	if err == nil || rep.Found || !strings.Contains(err.Error(), "未找到") {
		t.Fatalf("expected missing-end error, got rep=%+v err=%v", rep, err)
	}
	// Newer block replaces older one; both present, last valid wins.
	oldBlock := makeBlock([]string{"META|ver=old profile=old"}, 1, crcOf([]string{"META|ver=old profile=old"}))
	newRaw := oldBlock + "\r\nnoise\r\n" + makeBlock(body, 2, crcOf(body))
	rep, err = VerifyProbeBlock(newRaw)
	if err != nil {
		t.Fatalf("last block should win: %v", err)
	}
	if rep.Meta["ver"] != "2026.10-g2656d4c" {
		t.Fatalf("expected newest block meta, got %+v", rep.Meta)
	}
}

func TestCheckManualCommand(t *testing.T) {
	allowed := []string{
		"zwrtprobe", "zwrtprobe quick", "zwrtprobe  keys", "zwrtprobe all",
		"zwrtnet", "zwrtnet status", "zwrtnet lan1 on", "zwrtnet lan1 off",
		"zwrtnand info", "zwrtnand ubi", "zwrtkey", "zwrtkey watch",
		"help", "help zwrtprobe", "version", "bdinfo", "printenv", "printenv bootcmd",
	}
	for _, c := range allowed {
		if err := CheckManualCommand(c); err != nil {
			t.Errorf("expected allowed %q, got %v", c, err)
		}
	}
	denied := []string{
		"", "saveenv", "setenv ipaddr 192.168.1.1", "go 0x81000040", "bootm start 0x81000000",
		"tftpboot 0x81000000 x.uimg", "nand write 0x81000000 0 0x100", "nand erase 0 0x1000",
		"mtd erase probe", "mw 0x81000000 0 10", "sf write 0x1 0x81000000 0x100", "reset",
		"httpd", "zwrtip 192.168.2.1", "zwrtnand wipe", "zwrtprobe; reset", "zwrtprobe | reset",
		"zwrtprobe && reset", "zwrtprobe\r\nreset", "zwrtled write 1", "zwrtprobe extra",
	}
	for _, c := range denied {
		if err := CheckManualCommand(c); err == nil {
			t.Errorf("expected denied %q", c)
		}
	}
}
