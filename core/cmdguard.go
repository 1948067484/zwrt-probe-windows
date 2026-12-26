package core

import (
	"fmt"
	"regexp"
	"strings"
)

// The generic probe is 100% read-only for Flash writes, but this tool adds a
// second independent safety net: manual commands typed in the GUI are limited
// to an explicit read-only allow-list. Anything that could touch Flash, boot
// state, U-Boot environment or jump to arbitrary code is refused before it is
// ever written to the serial port.

var manualAllowed = []*regexp.Regexp{
	regexp.MustCompile(`^zwrtprobe( quick| keys| all)?$`),
	regexp.MustCompile(`^zwrtnet( status| lan1 (on|off))?$`),
	regexp.MustCompile(`^zwrtnand (info|ubi)$`),
	regexp.MustCompile(`^zwrtkey( watch)?$`),
	regexp.MustCompile(`^zwrtled$`),
	regexp.MustCompile(`^(help|version|bdinfo|printenv)( [A-Za-z0-9_.\-]{1,32})?$`),
}

var forbiddenChars = regexp.MustCompile("[;\n\r|&`$<>]")

// NormalizeCommand collapses whitespace and trims the command.
func NormalizeCommand(cmd string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(cmd)), " ")
}

// CheckManualCommand returns nil when cmd is a read-only probe/U-Boot query
// command that is safe to type into the generic probe console.
func CheckManualCommand(cmd string) error {
	c := NormalizeCommand(cmd)
	if c == "" {
		return fmt.Errorf("命令为空")
	}
	if forbiddenChars.MatchString(c) {
		return fmt.Errorf("命令包含 ; | & $ < > 或换行等连接符，已拒绝发送")
	}
	for _, re := range manualAllowed {
		if re.MatchString(c) {
			return nil
		}
	}
	return fmt.Errorf("为保证只读安全，手动命令仅允许以下查询类命令：zwrtprobe [quick|keys|all]、zwrtnet [status|lan1 on|off]、zwrtnand info、zwrtnand ubi、zwrtkey [watch]、zwrtled、help、version、bdinfo、printenv [变量]")
}
