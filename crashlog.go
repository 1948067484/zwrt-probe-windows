//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"github.com/lxn/walk"
)

// exeDir returns the directory containing the running EXE (fallback: cwd).
func exeDir() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return os.Getwd()
	}
	return filepath.Dir(exe), nil
}

// stripNUL removes NUL bytes. Windows GUI text APIs reject strings containing
// NUL (syscall.UTF16FromString panics), while serial output can contain them.
func stripNUL(s string) string {
	if strings.IndexByte(s, 0) < 0 {
		return s
	}
	return strings.ReplaceAll(s, "\x00", "")
}

func writeCrashLog(where string, r interface{}) string {
	dir, err := exeDir()
	if err != nil {
		dir = os.TempDir()
	}
	text := fmt.Sprintf("time: %s\nwhere: %s\npanic: %v\n\n%s",
		time.Now().Format("2006-01-02 15:04:05"), where, r, debug.Stack())
	path := filepath.Join(dir, "zwrt-probe-crash.log")
	if err := os.WriteFile(path, []byte(text), 0644); err != nil {
		path = filepath.Join(os.TempDir(), "zwrt-probe-crash.log")
		_ = os.WriteFile(path, []byte(text), 0644)
	}
	return path
}

// handleCrash records a recovered panic and informs the user. If the crash
// happened on the UI thread the message box is shown directly; otherwise the
// whole handler is queued onto the UI thread first.
func (a *App) handleCrash(where string, r interface{}) {
	path := writeCrashLog(where, r)
	body := stripNUL(fmt.Sprintf("操作发生异常，程序未退出。\n\n位置：%s\n错误：%v\n\n错误日志：\n%s\n\n请把该日志发给助手继续定位。", where, r, path))
	if a.closing.Load() || a.mw == nil {
		return
	}
	// Walk 的 Synchronize 只是把函数放进队列；若当前已在 UI 线程，会在本轮
	// 消息处理结束后执行，因此这里直接排队弹窗不会阻塞。
	a.ui(func() {
		a.busy = false
		a.updateControlStates()
		walk.MsgBox(a.mw, "程序异常（已拦截）", body, walk.MsgBoxOK|walk.MsgBoxIconError)
	})
}
