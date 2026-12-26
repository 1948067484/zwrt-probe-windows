package core

import (
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuiltinProbes(t *testing.T) {
	probes, err := BuiltinProbes()
	if err != nil {
		t.Fatalf("BuiltinProbes: %v", err)
	}
	if len(probes) != 2 {
		t.Fatalf("expected 2 builtin probes, got %d", len(probes))
	}
	want := map[string]struct {
		file string
		size int
		sha  string
	}{
		"ZX279133": {"zwrt-uboot-zx279133-probe-g2656d4c.uimg", 243056, "c8e0cdb54c99612e8d4952d437f4ffc1c114ae28394247d2122c72b157939605"},
		"ZX279132": {"zwrt-uboot-zx279132-probe-g2656d4c.uimg", 226168, "ba924b578c984569ebe99b55d6a4468fbc7f46c878632bbb9853c2ac80966102"},
	}
	for _, p := range probes {
		w, ok := want[p.SoC]
		if !ok {
			t.Fatalf("unexpected SoC %s", p.SoC)
		}
		if p.FileName != w.file || p.Size() != w.size || p.SHA256 != w.sha {
			t.Fatalf("%s mismatch: %+v", p.SoC, p)
		}
		if !p.Builtin {
			t.Fatalf("%s should be marked builtin", p.SoC)
		}
		if p.Header.Load != 0x81000000 || p.Header.Entry != 0x81000000 {
			t.Fatalf("%s header addr mismatch: %+v", p.SoC, p.Header)
		}
		if !strings.Contains(p.Header.Name, "PROBE-RO") {
			t.Fatalf("%s uImage name unexpected: %q", p.SoC, p.Header.Name)
		}
	}
}

func TestBuiltinProbeUnknownSoC(t *testing.T) {
	if _, err := BuiltinProbe("ZX279131"); err == nil {
		t.Fatal("expected error for unsupported SoC")
	}
}

func TestParseUIImageRejectsCorruption(t *testing.T) {
	p, err := BuiltinProbe("ZX279133")
	if err != nil {
		t.Fatal(err)
	}
	data := append([]byte(nil), p.Data...)
	data[len(data)-1] ^= 0xff
	if _, err := ParseUIImage(data); err == nil || !strings.Contains(err.Error(), "数据 CRC") {
		t.Fatalf("expected data CRC error, got %v", err)
	}
	// Corrupt header without updating its CRC.
	data2 := append([]byte(nil), p.Data...)
	data2[40] ^= 0x01
	if _, err := ParseUIImage(data2); err == nil || !strings.Contains(err.Error(), "头 CRC") {
		t.Fatalf("expected header CRC error, got %v", err)
	}
	if _, err := ParseUIImage(p.Data[:40]); err == nil {
		t.Fatal("expected error for truncated image")
	}
}

func TestLoadLocalProbe(t *testing.T) {
	p, err := BuiltinProbe("ZX279132")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	okPath := filepath.Join(dir, "zwrt-uboot-zx279132-probe-custom.uimg")
	if err := os.WriteFile(okPath, p.Data, 0644); err != nil {
		t.Fatal(err)
	}
	local, err := LoadLocalProbe(okPath)
	if err != nil {
		t.Fatalf("LoadLocalProbe: %v", err)
	}
	if local.SoC != "ZX279132" || local.FileName != "zwrt-uboot-zx279132-probe-custom.uimg" || local.Builtin || local.Size() != p.Size() {
		t.Fatalf("unexpected local probe: %+v", local)
	}
	if local.SHA256 != p.SHA256 {
		t.Fatalf("sha mismatch")
	}

	badName := filepath.Join(dir, "zwrt probe 133.uimg")
	_ = os.WriteFile(badName, p.Data, 0644)
	if _, err := LoadLocalProbe(badName); err == nil || !strings.Contains(err.Error(), "空格") {
		t.Fatalf("expected filename error, got %v", err)
	}
	// Build a valid uImage whose name/file do not identify any SoC.
	noSocData := append([]byte(nil), p.Data...)
	copy(noSocData[32:64], []byte("generic probe unknown"))
	for i := 32 + len("generic probe unknown"); i < 64; i++ {
		noSocData[i] = 0
	}
	noSocData[4], noSocData[5], noSocData[6], noSocData[7] = 0, 0, 0, 0
	hcrc := crc32.ChecksumIEEE(noSocData[:64])
	binary.BigEndian.PutUint32(noSocData[4:8], hcrc)
	unknown := filepath.Join(dir, "probe-unknown.uimg")
	_ = os.WriteFile(unknown, noSocData, 0644)
	if _, err := LoadLocalProbe(unknown); err == nil || !strings.Contains(err.Error(), "无法从") {
		t.Fatalf("expected SoC detection error, got %v", err)
	}
}
