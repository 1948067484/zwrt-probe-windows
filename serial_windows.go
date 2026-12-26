//go:build windows

package main

import (
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// Minimal Win32 serial port implementation (no cgo, no third-party dependency).
// 115200 8N1, no flow control, DTR/RTS enabled; Read polls with a 20 ms
// timeout so Close can stop the reader promptly without overlapped I/O.

// errInvalidHandle is Win32 ERROR_INVALID_HANDLE (6).
const errInvalidHandle = syscall.Errno(6)

var (
	modKernel32         = syscall.NewLazyDLL("kernel32.dll")
	procGetCommState    = modKernel32.NewProc("GetCommState")
	procSetCommState    = modKernel32.NewProc("SetCommState")
	procSetCommTimeouts = modKernel32.NewProc("SetCommTimeouts")
	procPurgeComm       = modKernel32.NewProc("PurgeComm")
	procCancelIoEx      = modKernel32.NewProc("CancelIoEx")
)

type dcbStruct struct {
	DCBlength  uint32
	BaudRate   uint32
	Flags      uint32
	wReserved  uint16
	XonLim     uint16
	XoffLim    uint16
	ByteSize   uint8
	Parity     uint8
	StopBits   uint8
	XonChar    byte
	XoffChar   byte
	ErrorChar  byte
	EofChar    byte
	EvtChar    byte
	wReserved1 uint16
}

type commTimeouts struct {
	ReadIntervalTimeout         uint32
	ReadTotalTimeoutMultiplier  uint32
	ReadTotalTimeoutConstant    uint32
	WriteTotalTimeoutMultiplier uint32
	WriteTotalTimeoutConstant   uint32
}

type winSerialPort struct {
	handle syscall.Handle
	closed atomic.Bool
	inRead atomic.Int32
}

func openSerialPort(portName string, baud int) (*winSerialPort, error) {
	path := `\\.\` + portName
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, fmt.Errorf("串口名无效：%w", err)
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_EXISTING, 0, 0)
	if err != nil {
		return nil, fmt.Errorf("打开 %s 失败（可能被其他串口工具占用，或端口不存在）：%w", portName, err)
	}

	var dcb dcbStruct
	dcb.DCBlength = uint32(unsafe.Sizeof(dcb))
	r1, _, e1 := procGetCommState.Call(uintptr(h), uintptr(unsafe.Pointer(&dcb)))
	if r1 == 0 {
		_ = syscall.CloseHandle(h)
		return nil, fmt.Errorf("读取 %s 串口参数失败：%v", portName, e1)
	}
	dcb.BaudRate = uint32(baud)
	dcb.ByteSize = 8
	dcb.Parity = 0   // NOPARITY
	dcb.StopBits = 0 // ONESTOPBIT
	// fBinary | DTR_CONTROL_ENABLE | RTS_CONTROL_ENABLE, no flow control.
	dcb.Flags = 0x0001 | (1 << 4) | (1 << 12)
	r1, _, e1 = procSetCommState.Call(uintptr(h), uintptr(unsafe.Pointer(&dcb)))
	if r1 == 0 {
		_ = syscall.CloseHandle(h)
		return nil, fmt.Errorf("设置 %s 串口参数失败（%d 8N1）：%v", portName, baud, e1)
	}

	var to commTimeouts
	to.ReadIntervalTimeout = 0xFFFFFFFF
	to.ReadTotalTimeoutMultiplier = 0
	to.ReadTotalTimeoutConstant = 20 // ms
	to.WriteTotalTimeoutMultiplier = 0
	to.WriteTotalTimeoutConstant = 2000
	r1, _, e1 = procSetCommTimeouts.Call(uintptr(h), uintptr(unsafe.Pointer(&to)))
	if r1 == 0 {
		_ = syscall.CloseHandle(h)
		return nil, fmt.Errorf("设置 %s 串口超时失败：%v", portName, e1)
	}
	// PURGE_TXCLEAR (0x4) | PURGE_RXCLEAR (0x8)
	_, _, _ = procPurgeComm.Call(uintptr(h), 0x000C)

	return &winSerialPort{handle: h}, nil
}

func (p *winSerialPort) Read(buf []byte) (int, error) {
	for {
		if p.closed.Load() {
			return 0, io.EOF
		}
		var n uint32
		p.inRead.Add(1)
		err := syscall.ReadFile(p.handle, buf, &n, nil)
		p.inRead.Add(-1)
		if err != nil {
			if errors.Is(err, syscall.ERROR_OPERATION_ABORTED) || errors.Is(err, errInvalidHandle) || p.closed.Load() {
				return 0, io.EOF
			}
			return 0, err
		}
		if n > 0 {
			return int(n), nil
		}
		// Read timeout elapsed with no data: loop and re-check closed flag.
	}
}

func (p *winSerialPort) Write(b []byte) (int, error) {
	if p.closed.Load() {
		return 0, errors.New("串口已关闭")
	}
	total := 0
	for total < len(b) {
		var n uint32
		if err := syscall.WriteFile(p.handle, b[total:], &n, nil); err != nil {
			if p.closed.Load() {
				return total, errors.New("串口已关闭")
			}
			return total, fmt.Errorf("串口写入失败：%w", err)
		}
		if n == 0 {
			return total, io.ErrShortWrite
		}
		total += int(n)
	}
	return total, nil
}

func (p *winSerialPort) Close() error {
	if p.closed.Swap(true) {
		return nil
	}
	_, _, _ = procCancelIoEx.Call(uintptr(p.handle), 0)
	deadline := time.Now().Add(400 * time.Millisecond)
	for p.inRead.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	return syscall.CloseHandle(p.handle)
}
