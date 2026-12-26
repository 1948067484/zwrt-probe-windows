// Package core contains the portable (non-GUI) logic of the ZWRT generic
// probe Windows launcher: embedded probe images, a read-only TFTP server,
// the U-Boot serial state machine and zwrtprobe log verification.
package core

import (
	"crypto/sha256"
	"embed"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ProbeBuild identifies the zwrt-uboot build embedded in this tool.
const (
	ProbeBuild        = "g2656d4c"
	ProbeUBootVersion = "2026.10"
	DefaultLoadAddr   = uint32(0x81000000)

	uiMagic          = 0x27051956
	ihTypeStandalone = 1
	ihArchARM64      = 22
	ihOSUBoot        = 17
	uiHeaderSize     = 64
)

//go:embed assets/probes/*.uimg
var builtinFS embed.FS

// UIImageHeader is the decoded 64-byte legacy U-Boot uImage header.
type UIImageHeader struct {
	Magic   uint32
	HCrc    uint32
	Time    uint32
	Size    uint32
	Load    uint32
	Entry   uint32
	DataCRC uint32
	OS      uint8
	Arch    uint8
	Type    uint8
	Comp    uint8
	Name    string
}

// Probe is a generic read-only probe image ready to be served over TFTP.
type Probe struct {
	SoC      string // ZX279133 / ZX279132
	FileName string // file name used in `tftpboot <addr> <FileName>`
	Data     []byte
	SHA256   string
	Header   UIImageHeader
	Builtin  bool
}

// Size returns the byte length of the probe image.
func (p *Probe) Size() int { return len(p.Data) }

// ParseUIImage validates a legacy U-Boot uImage: magic, header CRC, payload
// CRC, payload length, ARM64 standalone U-Boot program type.
func ParseUIImage(data []byte) (UIImageHeader, error) {
	var h UIImageHeader
	if len(data) < uiHeaderSize {
		return h, fmt.Errorf("文件过小（%d 字节），不是 uImage", len(data))
	}
	h.Magic = binary.BigEndian.Uint32(data[0:4])
	if h.Magic != uiMagic {
		return h, fmt.Errorf("uImage 魔数错误：0x%08x（应为 0x%08x）", h.Magic, uiMagic)
	}
	h.HCrc = binary.BigEndian.Uint32(data[4:8])
	h.Time = binary.BigEndian.Uint32(data[8:12])
	h.Size = binary.BigEndian.Uint32(data[12:16])
	h.Load = binary.BigEndian.Uint32(data[16:20])
	h.Entry = binary.BigEndian.Uint32(data[20:24])
	h.DataCRC = binary.BigEndian.Uint32(data[24:28])
	h.OS = data[28]
	h.Arch = data[29]
	h.Type = data[30]
	h.Comp = data[31]
	name := data[32:64]
	if i := strings.IndexByte(string(name), 0); i >= 0 {
		name = name[:i]
	}
	h.Name = strings.TrimSpace(string(name))

	var hc [uiHeaderSize]byte
	copy(hc[:], data[:uiHeaderSize])
	hc[4], hc[5], hc[6], hc[7] = 0, 0, 0, 0
	if calc := crc32.ChecksumIEEE(hc[:]); calc != h.HCrc {
		return h, fmt.Errorf("uImage 头 CRC 校验失败：计算 0x%08x != 头内 0x%08x", calc, h.HCrc)
	}
	if int(h.Size) != len(data)-uiHeaderSize {
		return h, fmt.Errorf("uImage 数据长度不符：头内 %d 字节，实际 %d 字节", h.Size, len(data)-uiHeaderSize)
	}
	if calc := crc32.ChecksumIEEE(data[uiHeaderSize:]); calc != h.DataCRC {
		return h, fmt.Errorf("uImage 数据 CRC 校验失败：计算 0x%08x != 头内 0x%08x", calc, h.DataCRC)
	}
	if h.Arch != ihArchARM64 {
		return h, fmt.Errorf("uImage 架构不是 ARM64（ih_arch=%d）", h.Arch)
	}
	if h.Type != ihTypeStandalone {
		return h, fmt.Errorf("uImage 类型不是 Standalone Program（ih_type=%d）", h.Type)
	}
	if h.OS != ihOSUBoot {
		return h, fmt.Errorf("uImage 类型不是 U-Boot 独立程序（ih_os=%d）", h.OS)
	}
	if h.Comp != 0 {
		return h, fmt.Errorf("uImage 使用了不支持的压缩方式（ih_comp=%d）", h.Comp)
	}
	if h.Load != DefaultLoadAddr || h.Entry != DefaultLoadAddr {
		return h, fmt.Errorf("探针链接地址不符：load=0x%08x entry=0x%08x（应为 0x%08x）", h.Load, h.Entry, DefaultLoadAddr)
	}
	return h, nil
}

type builtinSpec struct {
	soc  string
	file string
	sha  string
}

// Builtin probe images (zwrt-uboot 2026.10-g2656d4c). The SHA256 values are
// pinned and verified on every start; any mismatch aborts with an error.
var builtinSpecs = []builtinSpec{
	{"ZX279133", "zwrt-uboot-zx279133-probe-g2656d4c.uimg", "c8e0cdb54c99612e8d4952d437f4ffc1c114ae28394247d2122c72b157939605"},
	{"ZX279132", "zwrt-uboot-zx279132-probe-g2656d4c.uimg", "ba924b578c984569ebe99b55d6a4468fbc7f46c878632bbb9853c2ac80966102"},
}

var validProbeName = regexp.MustCompile(`^[A-Za-z0-9_.\-]+$`)

// BuiltinProbes loads and verifies both embedded generic probe images.
func BuiltinProbes() ([]*Probe, error) {
	out := make([]*Probe, 0, len(builtinSpecs))
	for _, sp := range builtinSpecs {
		p, err := loadBuiltin(sp)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// BuiltinProbe returns the verified embedded probe for the given SoC.
func BuiltinProbe(soc string) (*Probe, error) {
	want := strings.ToUpper(strings.TrimSpace(soc))
	for _, sp := range builtinSpecs {
		if sp.soc == want {
			return loadBuiltin(sp)
		}
	}
	return nil, fmt.Errorf("没有内置 %s 对应的通用探针（仅支持 ZX279133 / ZX279132）", soc)
}

func loadBuiltin(sp builtinSpec) (*Probe, error) {
	data, err := builtinFS.ReadFile("assets/probes/" + sp.file)
	if err != nil {
		return nil, fmt.Errorf("读取内置探针 %s 失败：%w", sp.file, err)
	}
	sum := sha256.Sum256(data)
	got := hex.EncodeToString(sum[:])
	if got != sp.sha {
		return nil, fmt.Errorf("内置探针 %s SHA256 校验失败：%s != %s", sp.file, got, sp.sha)
	}
	hdr, err := ParseUIImage(data)
	if err != nil {
		return nil, fmt.Errorf("内置探针 %s 格式校验失败：%w", sp.file, err)
	}
	return &Probe{SoC: sp.soc, FileName: sp.file, Data: data, SHA256: got, Header: hdr, Builtin: true}, nil
}

// LoadLocalProbe loads a user-selected probe .uimg and validates it with the
// same rules as the built-in images. The SoC is identified from the file name
// or the uImage name; the file name must be ASCII and space-free because it is
// sent verbatim in the U-Boot `tftpboot` command.
func LoadLocalProbe(path string) (*Probe, error) {
	base := filepath.Base(path)
	if !validProbeName.MatchString(base) || len(base) > 120 {
		return nil, fmt.Errorf("探针文件名“%s”包含空格或非 ASCII 字符，请重命名为纯英文/数字/._- 的文件名后再选择", base)
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if st.Size() <= uiHeaderSize || st.Size() > 4*1024*1024 {
		return nil, fmt.Errorf("探针文件大小异常：%d 字节（应为 64 字节 uImage 头 + 探针数据，且不超过 4 MiB）", st.Size())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	hdr, err := ParseUIImage(data)
	if err != nil {
		return nil, err
	}
	hay := strings.ToLower(base + " " + hdr.Name)
	soc := ""
	switch {
	case strings.Contains(hay, "279133"):
		soc = "ZX279133"
	case strings.Contains(hay, "279132"):
		soc = "ZX279132"
	default:
		return nil, errors.New("无法从文件名或 uImage 名称识别 SoC（需包含 zx279133 或 zx279132，例如 zwrt-uboot-zx279133-probe-xxxx.uimg）")
	}
	sum := sha256.Sum256(data)
	return &Probe{SoC: soc, FileName: base, Data: data, SHA256: hex.EncodeToString(sum[:]), Header: hdr, Builtin: false}, nil
}
