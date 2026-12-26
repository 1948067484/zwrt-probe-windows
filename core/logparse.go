package core

import (
	"fmt"
	"hash/crc32"
	"regexp"
	"strconv"
	"strings"
)

// ProbeReport is the result of locating and CRC32-verifying a zwrtprobe v1
// telemetry block in captured serial text. The CRC rules mirror
// zwrt-uboot/tools/zwrt_zte/parse_zwrtprobe_log.py exactly.
type ProbeReport struct {
	Found         bool
	CRCValid      bool
	RecoveredENV  bool
	Lines         int
	ExpectedLines int
	ComputedCRC   uint32
	ExpectedCRC   uint32
	Meta          map[string]string
	NANDModel     string
	Block         string // complete === ZWRT-PROBE-BEGIN ... === ZWRT-PROBE-END ... === text
}

var (
	ansiRe    = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)
	endLineRe = regexp.MustCompile(`^=== ZWRT-PROBE-END lines=(\d+)\s+crc32=0x([0-9a-fA-F]{8}) ===$`)
)

// CleanSerialText strips ANSI escape sequences and normalizes line endings.
func CleanSerialText(raw string) string {
	s := ansiRe.ReplaceAllString(raw, "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return s
}

func crcLines(lines []string) uint32 {
	var c uint32
	for _, ln := range lines {
		c = crc32.Update(c, crc32.IEEETable, []byte(ln+"\n"))
	}
	return c
}

// VerifyProbeBlock scans raw serial text for the last complete
// "=== ZWRT-PROBE-BEGIN v1 ===" ... "=== ZWRT-PROBE-END lines=N crc32=0xX ==="
// block and verifies line count and CRC32.
func VerifyProbeBlock(raw string) (*ProbeReport, error) {
	rep := &ProbeReport{Meta: map[string]string{}}
	clean := CleanSerialText(raw)
	lines := strings.Split(clean, "\n")

	bIdx := -1
	var body []string
	var expLines int
	var expCRC uint32
	var block string
	for i, ln := range lines {
		s := strings.TrimSpace(ln)
		if s == "=== ZWRT-PROBE-BEGIN v1 ===" {
			bIdx = i
			continue
		}
		if bIdx >= 0 && strings.HasPrefix(s, "=== ZWRT-PROBE-END ") {
			m := endLineRe.FindStringSubmatch(s)
			if m == nil {
				return rep, fmt.Errorf("ZWRT-PROBE-END 页脚格式异常：%q", s)
			}
			n, err1 := strconv.Atoi(m[1])
			c, err2 := strconv.ParseUint(m[2], 16, 32)
			if err1 != nil || err2 != nil {
				return rep, fmt.Errorf("ZWRT-PROBE-END 页脚数值解析失败：%q", s)
			}
			rep.Found = true
			body = append([]string(nil), lines[bIdx+1:i]...)
			expLines = n
			expCRC = uint32(c)
			block = strings.Join(lines[bIdx:i+1], "\n")
			bIdx = -1 // keep scanning for a later, newer block
		}
	}
	if !rep.Found {
		return rep, fmt.Errorf("串口日志中未找到完整的 ZWRT-PROBE-BEGIN ... ZWRT-PROBE-END 采集块（可能采集被中断或输出被截断）")
	}

	rep.Block = block
	rep.Lines = len(body)
	rep.ExpectedLines = expLines
	rep.ExpectedCRC = expCRC
	parseProbeMeta(body, rep)

	if len(body) != expLines {
		rep.ComputedCRC = crcLines(body)
		return rep, fmt.Errorf("行数不匹配：实际 %d 行，页脚声明 %d 行（串口日志被截断或丢字符）", len(body), expLines)
	}
	got := crcLines(body)
	if got != expCRC {
		// Same recovery as parse_zwrtprobe_log.py: some terminal copy paths
		// strip the trailing space of ENV| lines. Try restoring up to 8 of them.
		if recovered, ok := tryRecoverENVLines(body, expCRC); ok {
			body = recovered
			got = expCRC
			rep.RecoveredENV = true
			var sb strings.Builder
			sb.WriteString("=== ZWRT-PROBE-BEGIN v1 ===\n")
			for _, ln := range body {
				sb.WriteString(ln + "\n")
			}
			sb.WriteString(fmt.Sprintf("=== ZWRT-PROBE-END lines=%d crc32=0x%08x ===", expLines, expCRC))
			rep.Block = sb.String()
		}
	}
	rep.ComputedCRC = got
	if got != expCRC {
		return rep, fmt.Errorf("CRC32 校验失败：计算值 0x%08x != 页脚 0x%08x（串口噪声或丢字节）", got, expCRC)
	}
	rep.CRCValid = true
	return rep, nil
}

func tryRecoverENVLines(body []string, expCRC uint32) ([]string, bool) {
	var idxs []int
	for i, ln := range body {
		if strings.HasPrefix(ln, "ENV|") && !strings.HasSuffix(ln, " ") {
			idxs = append(idxs, i)
		}
	}
	if len(idxs) == 0 || len(idxs) > 8 {
		return nil, false
	}
	for mask := 1; mask < (1 << len(idxs)); mask++ {
		cand := append([]string(nil), body...)
		for bit, li := range idxs {
			if mask&(1<<bit) != 0 {
				cand[li] += " "
			}
		}
		if crcLines(cand) == expCRC {
			return cand, true
		}
	}
	return nil, false
}

var (
	metaProfileRe = regexp.MustCompile(` profile=(\S+)`)
	metaModelRe   = regexp.MustCompile(` model=(.*?) soc=`)
	metaSocRe     = regexp.MustCompile(` soc=(\S+)`)
	metaVerRe     = regexp.MustCompile(`ver=(\S+)`)
	metaIs132Re   = regexp.MustCompile(` is132=(\d+)`)
	metaGenericRe = regexp.MustCompile(` generic_probe=(\d+)`)
	metaProbeRORe = regexp.MustCompile(` probe_ro=(\d+)`)
	nandModelRe   = regexp.MustCompile(` model=(\S+)`)
)

func parseProbeMeta(body []string, rep *ProbeReport) {
	for _, ln := range body {
		if strings.HasPrefix(ln, "META|") {
			if m := metaVerRe.FindStringSubmatch(ln); m != nil {
				rep.Meta["ver"] = m[1]
			}
			if m := metaProfileRe.FindStringSubmatch(ln); m != nil {
				rep.Meta["profile"] = m[1]
			}
			if m := metaModelRe.FindStringSubmatch(ln); m != nil {
				rep.Meta["model"] = strings.TrimSpace(m[1])
			}
			if m := metaSocRe.FindStringSubmatch(ln); m != nil {
				rep.Meta["soc"] = m[1]
			}
			if m := metaIs132Re.FindStringSubmatch(ln); m != nil {
				rep.Meta["is132"] = m[1]
			}
			if m := metaGenericRe.FindStringSubmatch(ln); m != nil {
				rep.Meta["generic_probe"] = m[1]
			}
			if m := metaProbeRORe.FindStringSubmatch(ln); m != nil {
				rep.Meta["probe_ro"] = m[1]
			}
		}
		if strings.HasPrefix(ln, "NAND|") {
			if m := nandModelRe.FindStringSubmatch(ln); m != nil {
				rep.NANDModel = m[1]
			}
		}
	}
}
