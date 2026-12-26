//go:build windows

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lxn/walk"

	"zwrt-probe-launcher/core"
)

func (a *App) updateDepControls() {
	if a.btnDepChoose == nil {
		return
	}
	busy := a.depBusy.Load()
	a.btnDepChoose.SetEnabled(!busy)
	for _, w := range []walk.Widget{a.depIPEdit, a.depPortEdit, a.depUserEdit, a.depPassEdit, a.depLocalIPEdit, a.depInstallerEdit} {
		if w != nil {
			w.SetEnabled(!busy)
		}
	}
	a.btnDepCheck.SetEnabled(!busy)
	a.btnDepBackup.SetEnabled(!busy && a.depConnected && a.depChecked)
	a.btnDepFlash.SetEnabled(!busy && a.depChecked && a.depBackedUp && !a.depFlashed)
	a.btnDepReboot.SetEnabled(!busy && a.depFlashed)
	a.btnDepClose.SetEnabled(!busy && a.depSess != nil)
}

func (a *App) setDepStatus(text string, color walk.Color) {
	if a.depStatusLabel != nil {
		a.depStatusLabel.SetText(shorten(stripNUL(text), 110))
		a.depStatusLabel.SetTextColor(color)
	}
}

func (a *App) resetDepState() {
	if a.depSess != nil {
		a.depSess.Close()
		a.depSess = nil
	}
	a.depConnected, a.depChecked, a.depBackedUp, a.depFlashed = false, false, false, false
	a.updateDepControls()
}

func (a *App) depProgress(msg string) {
	a.ui(func() {
		if a.closing.Load() {
			return
		}
		a.setDepStatus(msg, colBlue)
		a.appendLogDirect("[写入] " + msg)
	})
}

func (a *App) onDepChooseInstaller() {
	if a.depBusy.Load() {
		return
	}
	dlg := new(walk.FileDialog)
	dlg.Title = "选择正式版安装器（zwrt-uboot-install-<slug>，ARM64 ELF）"
	dlg.Filter = "所有文件 (*.*)|*.*"
	if base, err := exeDir(); err == nil && base != "" {
		dlg.InitialDirPath = filepath.Join(base, "build")
	}
	ok, err := dlg.ShowOpen(a.mw)
	if err != nil || !ok {
		return
	}
	_ = a.depInstallerEdit.SetText(dlg.FilePath)
	a.setDepStatus("已选择安装器："+filepath.Base(dlg.FilePath)+"；点击“1) 连接 + --check（只读）”。", colGray)
}

func (a *App) readDepOptions() (core.DeployOptions, error) {
	var opt core.DeployOptions
	if a.depBusy.Load() {
		return opt, fmt.Errorf("当前有写入任务正在进行")
	}
	opt.Host = strings.TrimSpace(a.depIPEdit.Text())
	if opt.Host == "" {
		return opt, fmt.Errorf("请填写设备 IP（原厂 Linux 的 Telnet 管理地址）")
	}
	port := 23
	if s := strings.TrimSpace(a.depPortEdit.Text()); s != "" {
		v, err := strconv.Atoi(s)
		if err != nil || v <= 0 || v > 65535 {
			return opt, fmt.Errorf("端口无效：%q", s)
		}
		port = v
	}
	opt.Port = port
	opt.User = strings.TrimSpace(a.depUserEdit.Text())
	opt.Password = a.depPassEdit.Text()
	opt.LocalIP = strings.TrimSpace(a.depLocalIPEdit.Text())
	opt.InstallerPath = strings.TrimSpace(a.depInstallerEdit.Text())
	if opt.InstallerPath == "" {
		return opt, fmt.Errorf("请先选择正式版安装器（云编译选“正式版/两者”后产物目录里的 zwrt-uboot-install-<slug>）")
	}
	base, err := exeDir()
	if err != nil || base == "" {
		base = os.TempDir()
	}
	opt.BackupDir = filepath.Join(base, "backups")
	opt.Progress = a.depProgress
	return opt, nil
}

func (a *App) onDepConnectCheck() {
	defer func() {
		if r := recover(); r != nil {
			a.handleCrash("onDepConnectCheck", r)
		}
	}()
	if a.depBusy.Load() {
		return
	}
	opt, err := a.readDepOptions()
	if err != nil {
		walk.MsgBox(a.mw, "参数不完整", stripNUL(err.Error()), walk.MsgBoxOK|walk.MsgBoxIconWarning)
		return
	}
	a.resetDepState()
	sess, err := core.NewDeploySession(opt)
	if err != nil {
		walk.MsgBox(a.mw, "安装器不可用", stripNUL(err.Error()), walk.MsgBoxOK|walk.MsgBoxIconError)
		return
	}
	a.depSess = sess
	a.depBusy.Store(true)
	a.updateDepControls()
	a.setDepStatus("正在连接并执行只读 --check …", colBlue)
	a.appendLogDirect(fmt.Sprintf("[写入] 连接 %s:%d，上传安装器 %s 并执行 --check", opt.Host, opt.Port, filepath.Base(opt.InstallerPath)))

	go func() {
		defer func() {
			if r := recover(); r != nil {
				a.ui(func() {
					a.depBusy.Store(false)
					a.resetDepState()
					a.handleCrash("onDepConnectCheck.goroutine", r)
				})
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
		defer cancel()
		var err error
		if err = sess.Connect(ctx); err == nil {
			if err = sess.UploadInstaller(ctx); err == nil {
				var out string
				out, err = sess.Check(ctx)
				if err == nil {
					a.ui(func() {
						a.appendLogDirect("[写入] ---- --check 输出（只读） ----\n" + stripNUL(out) + "\n[写入] ---- 结束 ----")
					})
				}
			}
		}
		a.ui(func() {
			a.depBusy.Store(false)
			if err != nil {
				a.resetDepState()
				a.setDepStatus("--check 失败："+err.Error(), colRed)
				a.appendLogDirect("[写入] 连接/--check 失败：" + stripNUL(err.Error()))
				walk.MsgBox(a.mw, "--check 失败", stripNUL("连接或只读检查失败：\n"+err.Error()+"\n\n由于 --check 未通过，已拒绝后续备份/写入。"), walk.MsgBoxOK|walk.MsgBoxIconError)
				return
			}
			a.depConnected, a.depChecked = true, true
			a.updateDepControls()
			_, dev, _, _ := sess.State()
			a.setDepStatus("--check 通过（"+dev+"，可写）；下一步：2) 备份 mtd → 本机。", colGreen)
			a.appendLogDirect("[写入] --check 通过；目标 " + dev + "；请执行“2) 备份 mtd → 本机”。")
		})
	}()
}

func (a *App) onDepBackup() {
	defer func() {
		if r := recover(); r != nil {
			a.handleCrash("onDepBackup", r)
		}
	}()
	if a.depBusy.Load() {
		return
	}
	sess := a.depSess
	if sess == nil || !a.depConnected || !a.depChecked {
		walk.MsgBox(a.mw, "请先完成 --check", "必须先用“1) 连接 + --check（只读）”通过检查，才能备份 mtd。", walk.MsgBoxOK|walk.MsgBoxIconWarning)
		return
	}
	a.depBusy.Store(true)
	a.updateDepControls()
	a.setDepStatus("正在把 mtd 完整备份到本机 …", colBlue)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				a.ui(func() {
					a.depBusy.Store(false)
					a.updateDepControls()
					a.handleCrash("onDepBackup.goroutine", r)
				})
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		path, sha, err := sess.BackupMTD(ctx)
		a.ui(func() {
			a.depBusy.Store(false)
			if err != nil {
				a.setDepStatus("备份失败："+err.Error(), colRed)
				a.appendLogDirect("[写入] 备份失败：" + stripNUL(err.Error()))
				a.updateDepControls()
				walk.MsgBox(a.mw, "备份 mtd 失败", stripNUL("备份失败，未写入任何 Flash：\n"+err.Error()), walk.MsgBoxOK|walk.MsgBoxIconError)
				return
			}
			a.depBackedUp = true
			a.updateDepControls()
			a.setDepStatus("备份已保存并校验："+filepath.Base(path)+"；下一步：3) --flash 写入正式版。", colGreen)
			a.appendLogDirect(fmt.Sprintf("[写入] 备份已保存并校验：%s（SHA256=%s）", path, sha))
			walk.MsgBox(a.mw, "mtd 备份完成",
				stripNUL(fmt.Sprintf("整分区备份已保存到本机并校验：\n%s\nSHA256：%s\n\n此文件可用于回滚：\n./zwrt-uboot-install --rollback <备份文件>\n\n下一步：确认备份文件已妥善保存后，点击“3) --flash 写入正式版”。", path, sha)),
				walk.MsgBoxOK|walk.MsgBoxIconInformation)
		})
	}()
}

func (a *App) onDepFlash() {
	defer func() {
		if r := recover(); r != nil {
			a.handleCrash("onDepFlash", r)
		}
	}()
	if a.depBusy.Load() {
		return
	}
	sess := a.depSess
	if sess == nil || !a.depChecked || !a.depBackedUp {
		walk.MsgBox(a.mw, "安全限制", "必须先通过 --check，并把 mtd 完整备份到本机，才允许 --flash 写入。", walk.MsgBoxOK|walk.MsgBoxIconWarning)
		return
	}
	_, dev, bk, _ := sess.State()
	ret := walk.MsgBox(a.mw, "确认写入正式版 U-Boot？",
		stripNUL(fmt.Sprintf("即将在设备上执行 --flash（写入正式版 U-Boot 到 %s）：\n· 安装器会先自行生成设备端备份并校验；\n· 随后按 Slot B → Slot A → Env（必要时含 Stage-2 bootzpon 钩子）原子写入并全程回读校验；\n· 本机备份：%s\n\n该操作会擦写 boot 分区（不改 Stage-1/2 原有布局，除非自动 bootzpon 钩子）。\n确认已核对安装器对应这台新机型，继续写入？", dev, bk)),
		walk.MsgBoxYesNo|walk.MsgBoxIconQuestion|walk.MsgBoxDefButton2)
	if ret != walk.DlgCmdYes {
		a.appendLogDirect("[写入] 用户取消 --flash。")
		return
	}
	a.depBusy.Store(true)
	a.updateDepControls()
	a.setDepStatus("正在执行 --flash（设备端自备份 → 原子写入 → 回读校验）…", colBlue)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				a.ui(func() {
					a.depBusy.Store(false)
					a.updateDepControls()
					a.handleCrash("onDepFlash.goroutine", r)
				})
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		out, err := sess.Flash(ctx)
		a.ui(func() {
			a.depBusy.Store(false)
			if out != "" {
				a.appendLogDirect("[写入] ---- --flash 输出 ----\n" + stripNUL(out) + "\n[写入] ---- 结束 ----")
			}
			if err != nil {
				a.setDepStatus("--flash 未确认成功："+err.Error(), colRed)
				a.appendLogDirect("[写入] --flash 失败：" + stripNUL(err.Error()))
				a.updateDepControls()
				walk.MsgBox(a.mw, "--flash 未确认成功",
					stripNUL("写入未确认成功：\n"+err.Error()+"\n\n请先不要断电或重启；保留本机备份，可查看运行日志/串口确认设备状态。\n若安装器提示 FAIL-CLOSED，说明未写入任何分区。"),
					walk.MsgBoxOK|walk.MsgBoxIconError)
				return
			}
			a.depFlashed = true
			a.updateDepControls()
			a.setDepStatus("--flash 成功（100% byte-for-byte verified）；可点击“4) 重启设备”。", colGreen)
			a.appendLogDirect("[写入] --flash 成功：100% byte-for-byte verified。")
			walk.MsgBox(a.mw, "正式版 U-Boot 写入成功",
				stripNUL("安装器已确认：100% byte-for-byte verified。\n\n下一步：点击“4) 重启设备”，设备应进入 ZWRT U-Boot（恢复 WebUI 地址见安装器输出，默认 http://192.168.1.1）。\n如需回滚：在设备上运行 ./zwrt-uboot-install --rollback <安装器输出中提示的备份路径>，或上传本机备份后回滚。"),
				walk.MsgBoxOK|walk.MsgBoxIconInformation)
		})
	}()
}

func (a *App) onDepReboot() {
	defer func() {
		if r := recover(); r != nil {
			a.handleCrash("onDepReboot", r)
		}
	}()
	if a.depBusy.Load() {
		return
	}
	sess := a.depSess
	if sess == nil || !a.depFlashed {
		walk.MsgBox(a.mw, "尚未写入", "只有 --flash 成功后才能重启设备。", walk.MsgBoxOK|walk.MsgBoxIconWarning)
		return
	}
	ret := walk.MsgBox(a.mw, "确认重启设备？", "设备将执行 sync; reboot。\n确认已看到“100% byte-for-byte verified”且备份已保存后再重启。", walk.MsgBoxYesNo|walk.MsgBoxIconQuestion|walk.MsgBoxDefButton2)
	if ret != walk.DlgCmdYes {
		return
	}
	if err := sess.Reboot(); err != nil {
		walk.MsgBox(a.mw, "发送重启失败", stripNUL(err.Error()), walk.MsgBoxOK|walk.MsgBoxIconError)
		return
	}
	a.appendLogDirect("[写入] 已发送 sync; reboot。设备重启后请用串口/WebUI 验证 ZWRT U-Boot。")
	a.resetDepState()
	a.setDepStatus("已发送重启。设备启动后应进入 ZWRT U-Boot（默认恢复 WebUI http://192.168.1.1）。", colGreen)
}

func (a *App) onDepClose() {
	if a.depBusy.Load() {
		return
	}
	a.resetDepState()
	a.setDepStatus("已断开。", colGray)
	a.appendLogDirect("[写入] 已断开 Telnet 会话。")
}
