package core

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Read-only TFTP server (RFC 1350 + RFC 2347/2348/2349 options) that serves
// exactly one in-memory probe image by exact file name. WRQ (uploads) are
// always rejected with ERROR 2 (Access violation); nothing is ever written to
// disk or to the device.
const (
	tftpOpRRQ   = 1
	tftpOpWRQ   = 2
	tftpOpDATA  = 3
	tftpOpACK   = 4
	tftpOpERROR = 5
	tftpOpOACK  = 6

	tftpMaxBlksize = 1468 // U-Boot's default request; larger requests are clamped
	tftpMinBlksize = 8
	tftpMaxRetries = 5
)

type tftpSession struct {
	addr      *net.UDPAddr
	name      string
	data      []byte
	blksize   int
	timeout   time.Duration
	ackCh     chan uint16
	abort     chan struct{}
	abortOnce sync.Once
}

func (s *tftpSession) abortNow() {
	s.abortOnce.Do(func() { close(s.abort) })
}

// TFTPServer is a minimal, read-only TFTP server for U-Boot `tftpboot`.
type TFTPServer struct {
	conn     *net.UDPConn
	logf     func(string, ...any)
	closed   chan struct{}
	closeOne sync.Once
	wg       sync.WaitGroup

	mu       sync.RWMutex
	files    map[string][]byte
	sessions map[string]*tftpSession

	requests    atomic.Int64
	completed   atomic.Int64
	bytesServed atomic.Int64
}

// ListenTFTP binds a UDP socket (for example "0.0.0.0:69" or "127.0.0.1:0")
// and starts serving. logf may be nil.
func ListenTFTP(listenAddr string, logf func(string, ...any)) (*TFTPServer, error) {
	udpAddr, err := net.ResolveUDPAddr("udp4", listenAddr)
	if err != nil {
		return nil, fmt.Errorf("解析 TFTP 监听地址失败：%w", err)
	}
	conn, err := net.ListenUDP("udp4", udpAddr)
	if err != nil {
		return nil, fmt.Errorf("监听 UDP %s 失败：%w", listenAddr, err)
	}
	s := &TFTPServer{
		conn:     conn,
		logf:     logf,
		closed:   make(chan struct{}),
		files:    make(map[string][]byte),
		sessions: make(map[string]*tftpSession),
	}
	go s.serveLoop()
	return s, nil
}

// Addr returns the bound UDP address (useful when listening on port 0).
func (s *TFTPServer) Addr() *net.UDPAddr { return s.conn.LocalAddr().(*net.UDPAddr) }

// SetFile replaces the served file set with this single file.
func (s *TFTPServer) SetFile(name string, data []byte) {
	s.mu.Lock()
	s.files = map[string][]byte{name: data}
	s.mu.Unlock()
}

// FileName returns the currently served file name ("" if none).
func (s *TFTPServer) FileName() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for k := range s.files {
		return k
	}
	return ""
}

// Requests returns how many RRQ requests were received.
func (s *TFTPServer) Requests() int64 { return s.requests.Load() }

// Completed returns how many transfers finished with the final ACK.
func (s *TFTPServer) Completed() int64 { return s.completed.Load() }

// BytesServed returns the number of payload bytes acknowledged by clients.
func (s *TFTPServer) BytesServed() int64 { return s.bytesServed.Load() }

// Close shuts the server down and waits for session goroutines to exit.
func (s *TFTPServer) Close() {
	s.closeOne.Do(func() {
		close(s.closed)
		_ = s.conn.Close()
		s.wg.Wait()
	})
}

func (s *TFTPServer) log(format string, args ...any) {
	if s.logf != nil {
		s.logf(format, args...)
	}
}

func (s *TFTPServer) serveLoop() {
	buf := make([]byte, 2048)
	for {
		n, addr, err := s.conn.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-s.closed:
				return
			default:
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			// Socket closed or network torn down: stop quietly.
			return
		}
		pkt := make([]byte, n)
		copy(pkt, buf[:n])
		s.handlePacket(addr, pkt)
	}
}

func (s *TFTPServer) handlePacket(addr *net.UDPAddr, pkt []byte) {
	if len(pkt) < 2 {
		return
	}
	op := binary.BigEndian.Uint16(pkt[:2])
	switch op {
	case tftpOpRRQ:
		s.handleRRQ(addr, pkt)
	case tftpOpWRQ:
		// Never accept uploads.
		s.sendError(addr, 2, "Access violation: read-only probe TFTP server")
		s.log("TFTP: 已拒绝来自 %s 的写请求（WRQ），本工具为只读 TFTP 服务。", addr)
	case tftpOpACK:
		if len(pkt) < 4 {
			return
		}
		blk := binary.BigEndian.Uint16(pkt[2:4])
		key := addr.String()
		s.mu.RLock()
		sess := s.sessions[key]
		s.mu.RUnlock()
		if sess != nil {
			// Drop stale ACKs, then deliver the newest one without blocking.
			for {
				select {
				case <-sess.ackCh:
					continue
				default:
				}
				break
			}
			select {
			case sess.ackCh <- blk:
			default:
			}
		}
	case tftpOpERROR:
		key := addr.String()
		s.mu.RLock()
		sess := s.sessions[key]
		s.mu.RUnlock()
		if sess != nil {
			sess.abortNow()
		}
		s.log("TFTP: 客户端 %s 返回 ERROR 包。", addr)
	}
}

func (s *TFTPServer) sendError(addr *net.UDPAddr, code uint16, msg string) {
	pkt := make([]byte, 4+len(msg)+1)
	binary.BigEndian.PutUint16(pkt[0:2], tftpOpERROR)
	binary.BigEndian.PutUint16(pkt[2:4], code)
	copy(pkt[4:], msg)
	pkt[len(pkt)-1] = 0
	_, _ = s.conn.WriteToUDP(pkt, addr)
}

func (s *TFTPServer) handleRRQ(addr *net.UDPAddr, pkt []byte) {
	// Parse filename\0mode\0[opt\0val\0]...
	rest := pkt[2:]
	i := bytes.IndexByte(rest, 0)
	if i < 0 {
		return
	}
	filename := string(rest[:i])
	rest = rest[i+1:]
	j := bytes.IndexByte(rest, 0)
	if j < 0 {
		return
	}
	mode := strings.ToLower(string(rest[:j]))
	rest = rest[j+1:]
	if mode != "octet" && mode != "netascii" {
		s.sendError(addr, 4, "Unsupported transfer mode")
		return
	}

	s.mu.RLock()
	data, ok := s.files[filename]
	s.mu.RUnlock()
	if !ok {
		s.sendError(addr, 1, "File not found")
		s.log("TFTP: 请求的文件不存在：%q（当前提供：%q）", filename, s.FileName())
		return
	}

	s.requests.Add(1)
	// A retransmitted RRQ from the same TID restarts the session.
	key := addr.String()
	newSess := &tftpSession{
		addr:    addr,
		name:    filename,
		data:    data,
		blksize: 512,
		timeout: time.Second,
		ackCh:   make(chan uint16, 8),
		abort:   make(chan struct{}),
	}
	s.mu.Lock()
	if old, ok := s.sessions[key]; ok {
		old.abortNow()
	}
	s.sessions[key] = newSess
	s.mu.Unlock()

	// Negotiate options (blksize / timeout / tsize); ignore anything else.
	var oack []byte
	oack = append(oack, 0, tftpOpOACK)
	opts := parseTFTPOptions(rest)
	// Keep deterministic option order: blksize, timeout, tsize.
	if v, ok := opts["blksize"]; ok {
		bs, err := strconv.Atoi(v)
		if err == nil && bs >= tftpMinBlksize {
			if bs > tftpMaxBlksize {
				bs = tftpMaxBlksize
			}
			newSess.blksize = bs
			oack = appendOption(oack, "blksize", strconv.Itoa(bs))
		}
	}
	if v, ok := opts["timeout"]; ok {
		to, err := strconv.Atoi(v)
		if err == nil && to >= 1 && to <= 255 {
			newSess.timeout = time.Duration(to) * time.Second
			oack = appendOption(oack, "timeout", strconv.Itoa(to))
		}
	}
	if _, ok := opts["tsize"]; ok {
		oack = appendOption(oack, "tsize", strconv.Itoa(len(data)))
	}
	hasOACK := len(oack) > 2

	s.log("TFTP: 收到来自 %s 的读请求：%s（%d 字节，blksize=%d，%s）",
		addr, filename, len(data), newSess.blksize, map[bool]string{true: "使用 OACK 选项", false: "无选项"}[hasOACK])

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			if cur := s.sessions[key]; cur == newSess {
				delete(s.sessions, key)
			}
			s.mu.Unlock()
		}()
		s.runSession(newSess, oack, hasOACK)
	}()
}

func appendOption(b []byte, name, val string) []byte {
	b = append(b, []byte(name)...)
	b = append(b, 0)
	b = append(b, []byte(val)...)
	b = append(b, 0)
	return b
}

func parseTFTPOptions(b []byte) map[string]string {
	out := map[string]string{}
	fields := bytes.Split(b, []byte{0})
	for i := 0; i+1 < len(fields); i += 2 {
		k := strings.ToLower(strings.TrimSpace(string(fields[i])))
		if k == "" {
			continue
		}
		out[k] = strings.TrimSpace(string(fields[i+1]))
	}
	return out
}

func (s *TFTPServer) runSession(sess *tftpSession, oack []byte, hasOACK bool) {
	total := len(sess.data)
	start := time.Now()
	if hasOACK {
		if !s.transmitAndWaitAck(sess, oack, 0) {
			s.log("TFTP: 等待 OACK 确认失败（客户端 %s），传输终止。", sess.addr)
			return
		}
	}

	block := uint16(1)
	off := 0
	nextPct := 25
	blocks := 0
	for {
		end := off + sess.blksize
		if end > total {
			end = total
		}
		payload := sess.data[off:end]
		pkt := make([]byte, 4+len(payload))
		binary.BigEndian.PutUint16(pkt[0:2], tftpOpDATA)
		binary.BigEndian.PutUint16(pkt[2:4], block)
		copy(pkt[4:], payload)
		if !s.transmitAndWaitAck(sess, pkt, block) {
			s.log("TFTP: 块 %d 未被设备确认（已发送 %d / %d 字节），传输中止。", block, off, total)
			return
		}
		off = end
		blocks++
		s.bytesServed.Add(int64(len(payload)))
		if total > 0 {
			pct := off * 100 / total
			if pct >= nextPct || off >= total {
				s.log("TFTP: 已发送 %d / %d 字节（%d%%）", off, total, pct)
				for nextPct <= pct {
					nextPct += 25
				}
			}
		}
		if len(payload) < sess.blksize {
			break
		}
		block++ // wraps naturally modulo 65536 per RFC 1350
	}
	s.completed.Add(1)
	s.log("TFTP: 传输完成 %s：%d 字节 / %d 块，用时 %.1f 秒。", sess.name, total, blocks, time.Since(start).Seconds())
}

func (s *TFTPServer) transmitAndWaitAck(sess *tftpSession, pkt []byte, wantBlock uint16) bool {
	for attempt := 0; attempt < tftpMaxRetries; attempt++ {
		if _, err := s.conn.WriteToUDP(pkt, sess.addr); err != nil {
			select {
			case <-s.closed:
				return false
			default:
			}
		}
		timer := time.NewTimer(sess.timeout)
	waitLoop:
		for {
			select {
			case a := <-sess.ackCh:
				if a == wantBlock {
					timer.Stop()
					return true
				}
				// Stale/duplicate ACK: keep waiting until the deadline.
			case <-sess.abort:
				timer.Stop()
				return false
			case <-s.closed:
				timer.Stop()
				return false
			case <-timer.C:
				break waitLoop
			}
		}
	}
	return false
}

// ErrTFTPClosed is returned by helpers when the server was shut down.
var ErrTFTPClosed = errors.New("TFTP 服务已停止")
