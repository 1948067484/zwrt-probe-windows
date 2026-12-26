package core

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// TelnetClient is a minimal RFC 854 client used to drive the stock ZTE Linux
// shell (BusyBox) when deploying the single-binary ARM64 U-Boot installer.
// It intentionally only supports plain login + command execution, which is
// all the deployment flow needs.
type TelnetClient struct {
	conn net.Conn
	raw  []byte // unread bytes after IAC stripping
	n    int    // command sequence counter
}

// NewTelnetClient dials host:port and returns a Telnet client.
func NewTelnetClient(host string, port int, timeout time.Duration) (*TelnetClient, error) {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), timeout)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))
	return &TelnetClient{conn: conn}, nil
}

// Close closes the underlying TCP connection.
func (c *TelnetClient) Close() error {
	if c.conn == nil {
		return nil
	}
	err := c.conn.Close()
	c.conn = nil
	return err
}

const (
	tIAC  = 255
	tDONT = 254
	tDO   = 253
	tWONT = 252
	tWILL = 251
	tSB   = 250
	tSE   = 240
)

// fill reads from the socket, answers telnet option negotiation and appends
// plain data to c.raw. It blocks until at least one plain byte arrives or the
// deadline expires.
func (c *TelnetClient) fill(deadline time.Time) error {
	buf := make([]byte, 4096)
	inSB := false
	for {
		_ = c.conn.SetReadDeadline(deadline)
		n, err := c.conn.Read(buf)
		if n > 0 {
			var reply []byte
			gotPlain := false
			for i := 0; i < n; i++ {
				b := buf[i]
				if b == tIAC {
					if i+1 >= n {
						break // rare split IAC; drop, next read handles it
					}
					cmd := buf[i+1]
					switch {
					case cmd == tIAC:
						c.raw = append(c.raw, tIAC)
						gotPlain = true
						i++
					case cmd == tDO || cmd == tDONT || cmd == tWILL || cmd == tWONT:
						if i+2 >= n {
							i = n
							continue
						}
						opt := buf[i+2]
						switch cmd {
						case tDO:
							reply = append(reply, tIAC, tWONT, opt)
						case tWILL:
							reply = append(reply, tIAC, tDONT, opt)
						}
						i += 2
					case cmd == tSB:
						inSB = true
						i++
					default:
						i++
					}
					continue
				}
				if inSB {
					if b == tSE {
						inSB = false
					}
					continue
				}
				c.raw = append(c.raw, b)
				gotPlain = true
			}
			if len(reply) > 0 {
				_, _ = c.conn.Write(reply)
			}
			if gotPlain {
				return nil
			}
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return errors.New("telnet: connection closed")
		}
	}
}

// ReadUntil waits until one of the regexps matches the buffered output.
// Returned text includes everything up to the end of the match; the match is
// consumed from the buffer.
func (c *TelnetClient) ReadUntil(ctx context.Context, pattern string, timeout time.Duration) (string, error) {
	rx, err := regexp.Compile(pattern)
	if err != nil {
		return "", err
	}
	deadline := time.Now().Add(timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	for {
		if loc := rx.FindIndex(c.raw); loc != nil {
			out := string(c.raw[:loc[1]])
			c.raw = append(c.raw[:0], c.raw[loc[1]:]...)
			return out, nil
		}
		if time.Now().After(deadline) {
			tail := string(c.raw)
			if len(tail) > 300 {
				tail = tail[len(tail)-300:]
			}
			return "", fmt.Errorf("telnet: 等待 %q 超时，末尾输出: %q", pattern, tail)
		}
		if err := c.fill(deadline); err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return "", err
		}
	}
}

// Login performs a telnet login (or detects an already-open root shell).
func (c *TelnetClient) Login(user, password string) error {
	ctx := context.Background()
	promptRx := `(?i)(?m)(?:login:|username:)\s*$|password:\s*$|(?:^|\n)[^\n]*[#$]\s*$|(?:^|\n)[^\n]*>\s*$`
	out, err := c.ReadUntil(ctx, promptRx, 12*time.Second)
	if err != nil {
		return fmt.Errorf("等待登录提示失败: %w", err)
	}
	low := strings.ToLower(out)
	switch {
	case strings.Contains(low, "login:") || strings.Contains(low, "username:"):
		if _, err := c.conn.Write([]byte(user + "\r\n")); err != nil {
			return err
		}
		if _, err := c.ReadUntil(ctx, `(?i)password:\s*$`, 10*time.Second); err != nil {
			return fmt.Errorf("等待密码提示失败: %w", err)
		}
		if _, err := c.conn.Write([]byte(password + "\r\n")); err != nil {
			return err
		}
		if _, err := c.ReadUntil(ctx, `(?m)(?:^|\n)[^\n]*[#$]\s*$`, 12*time.Second); err != nil {
			return fmt.Errorf("登录失败（未出现 shell 提示符）: %w", err)
		}
		return nil
	case strings.Contains(low, "password:"):
		if _, err := c.conn.Write([]byte(password + "\r\n")); err != nil {
			return err
		}
		if _, err := c.ReadUntil(ctx, `(?m)(?:^|\n)[^\n]*[#$]\s*$`, 12*time.Second); err != nil {
			return fmt.Errorf("登录失败（未出现 shell 提示符）: %w", err)
		}
		return nil
	default:
		// Already at a shell prompt (e.g. telnet without auth on some stock builds).
		return nil
	}
}

var ansiRx = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

// Run executes one shell command and returns its exit code and combined
// stdout/stderr. A unique marker is echoed after the command so output capture
// does not depend on the device's prompt format.
func (c *TelnetClient) Run(ctx context.Context, cmd string, timeout time.Duration) (int, string, error) {
	c.n++
	marker := fmt.Sprintf("__ZWRT_DONE_%d__", c.n)
	full := fmt.Sprintf("(%s) 2>&1; echo %s$?", cmd, marker)
	if _, err := c.conn.Write([]byte(full + "\r\n")); err != nil {
		return -1, "", err
	}
	out, err := c.ReadUntil(ctx, regexp.QuoteMeta(marker)+`(\d+)`, timeout)
	if err != nil {
		return -1, "", err
	}
	// The output ends with "<marker><rc>"; split rc out.
	idx := strings.LastIndex(out, marker)
	body := out
	rc := 0
	if idx >= 0 {
		body = out[:idx]
		rest := out[idx+len(marker):]
		end := 0
		for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
			end++
		}
		if v, e := strconv.Atoi(rest[:end]); e == nil {
			rc = v
		}
	}
	body = strings.ReplaceAll(body, "\r", "")
	body = ansiRx.ReplaceAllString(body, "")
	// Strip leading blank lines / stale shell prompts (e.g. "\nZXHN# ") and
	// the echoed command line ("(cmd) 2>&1; echo marker$?").
	for {
		i := strings.Index(body, "\n")
		if i < 0 {
			break
		}
		first := strings.TrimSpace(body[:i])
		isPrompt := first != "" && i < 200 &&
			(strings.HasSuffix(first, "#") || strings.HasSuffix(first, "$") || strings.HasSuffix(first, ">"))
		if first == "" || isPrompt {
			body = body[i+1:]
			continue
		}
		break
	}
	if strings.TrimSpace(body) == "" {
		return rc, "", nil
	}
	if i := strings.Index(body, "\n"); i >= 0 && strings.Contains(body[:i], "echo "+marker) {
		body = body[i+1:]
	} else if !strings.Contains(body, "\n") && strings.Contains(body, "echo "+marker) {
		body = ""
	}
	body = strings.TrimRight(body, "\n")
	return rc, body, nil
}

// RunDetached sends a command without waiting for its completion marker.
// Only used for `reboot`, where the shell/connection is expected to drop.
func (c *TelnetClient) RunDetached(cmd string) error {
	_, err := c.conn.Write([]byte(cmd + "\r\n"))
	return err
}

// Capabilities returns which of the busybox helpers exist on the device.
func (c *TelnetClient) Capabilities(ctx context.Context) (map[string]bool, error) {
	_, out, err := c.Run(ctx, `for c in wget curl nc base64 sha256sum md5sum nanddump; do command -v "$c" >/dev/null 2>&1 && echo "CAP_$c"; done; true`, 15*time.Second)
	if err != nil {
		return nil, err
	}
	m := map[string]bool{}
	for _, ln := range strings.Split(out, "\n") {
		ln = strings.TrimSpace(ln)
		if strings.HasPrefix(ln, "CAP_") {
			m[strings.TrimPrefix(ln, "CAP_")] = true
		}
	}
	return m, nil
}

func trimOutput(s string, max int) string {
	s = strings.TrimSpace(s)
	if max > 0 && len(s) > max {
		s = s[len(s)-max:]
	}
	return s
}
