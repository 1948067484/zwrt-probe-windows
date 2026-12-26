package core

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

type tftpServerError struct {
	code uint16
	msg  string
}

func (e *tftpServerError) Error() string {
	return fmt.Sprintf("TFTP ERROR %d: %s", e.code, e.msg)
}

type tftpGetResult struct {
	data    []byte
	options map[string]string
	blocks  int
}

// tftpClientGet is a tiny TFTP client used by tests to exercise the server.
func tftpClientGet(server, filename string, opts map[string]string, dropAckBlock uint16) (*tftpGetResult, error) {
	raddr, err := net.ResolveUDPAddr("udp4", server)
	if err != nil {
		return nil, err
	}
	conn, err := net.DialUDP("udp4", nil, raddr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(12 * time.Second))

	pkt := []byte{0, tftpOpRRQ}
	pkt = append(pkt, []byte(filename)...)
	pkt = append(pkt, 0)
	pkt = append(pkt, []byte("octet")...)
	pkt = append(pkt, 0)
	for _, k := range []string{"blksize", "timeout", "tsize"} {
		if v, ok := opts[k]; ok {
			pkt = append(pkt, []byte(k)...)
			pkt = append(pkt, 0)
			pkt = append(pkt, []byte(v)...)
			pkt = append(pkt, 0)
		}
	}
	if _, err := conn.Write(pkt); err != nil {
		return nil, err
	}

	res := &tftpGetResult{options: map[string]string{}}
	buf := make([]byte, 70000)
	blksize := 512
	expected := uint16(1)
	dropped := false
	ack := func(block uint16) error {
		p := []byte{0, tftpOpACK, byte(block >> 8), byte(block)}
		_, err := conn.Write(p)
		return err
	}
	for {
		n, err := conn.Read(buf)
		if err != nil {
			return res, fmt.Errorf("tftp client read: %w", err)
		}
		if n < 4 {
			continue
		}
		op := binary.BigEndian.Uint16(buf[:2])
		switch op {
		case tftpOpERROR:
			code := binary.BigEndian.Uint16(buf[2:4])
			msg := strings.TrimRight(string(buf[4:n]), "\x00")
			return res, &tftpServerError{code: code, msg: msg}
		case tftpOpOACK:
			res.options = parseTFTPOptions(buf[2:n])
			if v, ok := res.options["blksize"]; ok {
				if bs, err := strconv.Atoi(v); err == nil {
					blksize = bs
				}
			}
			if err := ack(0); err != nil {
				return res, err
			}
		case tftpOpDATA:
			blk := binary.BigEndian.Uint16(buf[2:4])
			payload := buf[4:n]
			if blk == expected {
				if dropAckBlock != 0 && blk == dropAckBlock && !dropped {
					dropped = true
					continue // deliberately drop this ACK: server must retransmit
				}
				res.data = append(res.data, payload...)
				res.blocks++
				if err := ack(blk); err != nil {
					return res, err
				}
				if len(payload) < blksize {
					return res, nil
				}
				expected++
			} else if blk == expected-1 {
				_ = ack(blk) // duplicate data block: re-ACK
			}
		}
	}
}

func TestTFTPTransferWithOptions(t *testing.T) {
	data := make([]byte, 100000)
	rand.New(rand.NewSource(42)).Read(data)
	srv, err := ListenTFTP("127.0.0.1:0", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	srv.SetFile("zwrt-uboot-zx279133-probe-test.uimg", data)

	res, err := tftpClientGet(srv.Addr().String(), "zwrt-uboot-zx279133-probe-test.uimg",
		map[string]string{"blksize": "1468", "timeout": "1", "tsize": "0"}, 0)
	if err != nil {
		t.Fatalf("tftp get: %v", err)
	}
	if !bytes.Equal(res.data, data) {
		t.Fatalf("data mismatch: got %d bytes, want %d", len(res.data), len(data))
	}
	if res.options["blksize"] != "1468" || res.options["timeout"] != "1" || res.options["tsize"] != strconv.Itoa(len(data)) {
		t.Fatalf("OACK options wrong: %+v", res.options)
	}
	wantBlocks := (len(data) + 1468 - 1) / 1468
	if res.blocks != wantBlocks {
		t.Fatalf("blocks=%d want %d", res.blocks, wantBlocks)
	}
	waitTFTPStats(t, srv, 1, 1, int64(len(data)))
}

func TestTFTPTransferDefaultBlksize(t *testing.T) {
	data := make([]byte, 3000)
	rand.New(rand.NewSource(7)).Read(data)
	srv, err := ListenTFTP("127.0.0.1:0", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	srv.SetFile("probe.uimg", data)

	res, err := tftpClientGet(srv.Addr().String(), "probe.uimg", nil, 0)
	if err != nil {
		t.Fatalf("tftp get: %v", err)
	}
	if !bytes.Equal(res.data, data) {
		t.Fatal("data mismatch")
	}
	if len(res.options) != 0 {
		t.Fatalf("expected no OACK options, got %+v", res.options)
	}
	if res.blocks != 6 { // 5 * 512 + 440
		t.Fatalf("blocks=%d want 6", res.blocks)
	}
}

func TestTFTPExactMultipleSendsZeroLengthFinalBlock(t *testing.T) {
	data := bytes.Repeat([]byte{0x5a}, 1024+512) // 3 * 512 exactly
	srv, err := ListenTFTP("127.0.0.1:0", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	srv.SetFile("probe.uimg", data)

	res, err := tftpClientGet(srv.Addr().String(), "probe.uimg",
		map[string]string{"blksize": "512", "timeout": "1"}, 0)
	if err != nil {
		t.Fatalf("tftp get: %v", err)
	}
	if !bytes.Equal(res.data, data) {
		t.Fatalf("data mismatch: %d vs %d", len(res.data), len(data))
	}
	if res.blocks != 4 { // 3 full blocks + one zero-length terminating block
		t.Fatalf("blocks=%d want 4 (three full blocks + empty terminating block)", res.blocks)
	}
}

func TestTFTPClampsHugeBlksize(t *testing.T) {
	data := make([]byte, 5000)
	srv, err := ListenTFTP("127.0.0.1:0", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	srv.SetFile("probe.uimg", data)
	res, err := tftpClientGet(srv.Addr().String(), "probe.uimg",
		map[string]string{"blksize": "65464", "timeout": "1"}, 0)
	if err != nil {
		t.Fatalf("tftp get: %v", err)
	}
	if res.options["blksize"] != strconv.Itoa(tftpMaxBlksize) {
		t.Fatalf("blksize OACK = %q, want %d", res.options["blksize"], tftpMaxBlksize)
	}
	if !bytes.Equal(res.data, data) {
		t.Fatal("data mismatch")
	}
}

func TestTFTPRetransmitsDroppedBlock(t *testing.T) {
	data := make([]byte, 1500)
	rand.New(rand.NewSource(99)).Read(data)
	srv, err := ListenTFTP("127.0.0.1:0", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	srv.SetFile("probe.uimg", data)
	start := time.Now()
	res, err := tftpClientGet(srv.Addr().String(), "probe.uimg",
		map[string]string{"blksize": "512", "timeout": "1"}, 1)
	if err != nil {
		t.Fatalf("tftp get with dropped ack: %v", err)
	}
	if !bytes.Equal(res.data, data) {
		t.Fatal("data mismatch after retransmit")
	}
	if time.Since(start) < 700*time.Millisecond {
		t.Fatalf("retransmission did not wait for the negotiated timeout (%v)", time.Since(start))
	}
	waitTFTPStats(t, srv, 1, 1, int64(len(data)))
}

func TestTFTPUnknownFile(t *testing.T) {
	srv, err := ListenTFTP("127.0.0.1:0", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	srv.SetFile("probe.uimg", []byte("abc"))
	for _, name := range []string{"other.uimg", "../probe.uimg", "probe.uimg/"} {
		_, err := tftpClientGet(srv.Addr().String(), name, nil, 0)
		te, ok := err.(*tftpServerError)
		if !ok || te.code != 1 {
			t.Fatalf("filename %q: want ERROR 1, got %v", name, err)
		}
	}
	if srv.Requests() != 0 {
		t.Fatalf("requests=%d want 0", srv.Requests())
	}
}

func TestTFTPRejectsWriteRequests(t *testing.T) {
	srv, err := ListenTFTP("127.0.0.1:0", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	srv.SetFile("probe.uimg", []byte("original"))

	conn, err := net.Dial("udp4", srv.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	wrq := []byte{0, tftpOpWRQ}
	wrq = append(wrq, []byte("probe.uimg")...)
	wrq = append(wrq, 0)
	wrq = append(wrq, []byte("octet")...)
	wrq = append(wrq, 0)
	if _, err := conn.Write(wrq); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 512)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("no ERROR reply: %v", err)
	}
	if n < 4 || binary.BigEndian.Uint16(buf[:2]) != tftpOpERROR || binary.BigEndian.Uint16(buf[2:4]) != 2 {
		t.Fatalf("expected ERROR 2, got %v", buf[:n])
	}
	if srv.Requests() != 0 {
		t.Fatalf("WRQ must not count as read request")
	}
	// Served file must be untouched.
	res, err := tftpClientGet(srv.Addr().String(), "probe.uimg", nil, 0)
	if err != nil || string(res.data) != "original" {
		t.Fatalf("served file changed: %v %q", err, res.data)
	}
}

func TestTFTPCloseStopsServer(t *testing.T) {
	srv, err := ListenTFTP("127.0.0.1:0", nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.Close()
	srv.Close() // idempotent
	if _, err := tftpClientGet(srv.Addr().String(), "x", nil, 0); err == nil {
		t.Fatal("expected error after server close")
	}
}
func waitTFTPStats(t *testing.T, srv *TFTPServer, wantReq, wantDone int64, wantBytes int64) {
	t.Helper()
	deadline := time.Now().Add(1500 * time.Millisecond)
	for {
		if srv.Requests() == wantReq && srv.Completed() == wantDone && srv.BytesServed() == wantBytes {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("stats wrong: req=%d done=%d bytes=%d (want %d/%d/%d)",
				srv.Requests(), srv.Completed(), srv.BytesServed(), wantReq, wantDone, wantBytes)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
