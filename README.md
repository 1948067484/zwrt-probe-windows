# ZWRT 通用只读探针启动工具 · Windows x64

[![License: MIT](https://img.shields.io/badge/License-MIT-green.svg)](LICENSE)

仓库：<https://github.com/1948067484/zwrt-probe-windows> · 下载：<https://github.com/1948067484/zwrt-probe-windows/releases/latest> · 配套新机型生成/安装器脚本在 <https://github.com/1948067484/zwrt-uboot>（`tools/zwrt_zte/probe_to_uboot.py`、`.github/workflows/build-from-probe.yml`）

把 ZX27913x 通用只读探针的手动启动流程做成一个 Windows 图形工具：**串口自动中断原厂 U-Boot → 设置网络参数 → 内置只读 TFTP 把探针加载进 RAM → 自动选择新版 `bootm` 分步或旧版 `go` 跳转 → 等待探针横幅与 CLI 提示符 → 自动执行 `zwrtprobe` 并做 CRC32 校验**。全程纯内存运行，不刷写、不修改设备任何分区。

- 程序：`zwrt-probe-launcher.exe`（Windows x64，单文件，内置两枚探针镜像与图标/清单资源）
- 内嵌探针来源：`zwrt-uboot` 2026.10 构建 `g2656d4c` 的通用只读探针（`board/zte/zx27913x/` 通用 profile）
  - `zwrt-uboot-zx279133-probe-g2656d4c.uimg` — 243,056 字节，SHA256 `c8e0cdb54c99612e8d4952d437f4ffc1c114ae28394247d2122c72b157939605`
  - `zwrt-uboot-zx279132-probe-g2656d4c.uimg` — 226,168 字节，SHA256 `ba924b578c984569ebe99b55d6a4468fbc7f46c878632bbb9853c2ac80966102`
  - 每次启动都会重新校验 SHA256 与 uImage 头（magic / 头 CRC / 数据 CRC / ARM64 / Standalone / load=entry=0x81000000），校验失败直接拒绝运行。

> 说明：本工具是 **纯内存只读探针** 的启动器，不是刷机工具。探针本身 `100% Flash-Write-Locked`，断电重启后设备恢复原厂状态。

## 功能

1. **串口与探针**
   - 自动从注册表枚举 COM 口（显示友好名称），USB 串口（CH340 / CP210x / FT232 / PL2303 等）优先默认选中；一键“刷新端口”。
   - 固定 115200 8N1、无流控，DTR/RTS 使能；20 ms 读超时轮询，停止/退出时可及时释放串口。
   - SoC 下拉选择 `ZX279133` / `ZX279132`，自动使用对应的内置探针；也支持“选择本地探针…”（仅当前运行有效，文件名需纯 ASCII 无空格，并从文件名/uImage 名识别 SoC），可随时“恢复内置探针”。
2. **U-Boot 与网络参数**
   - 本机 IP（`serverip`）默认 `192.168.1.100`、设备 IP（`ipaddr`）默认 `192.168.1.1`，要求同一 `/24` 网段；实时检测本机网卡是否已配置该 IP，未配置时提示仍可选择继续。
   - “打开网络连接设置”按钮直接拉起 `ncpa.cpl`。
   - 加载地址默认 `0x81000000`，可切换备用 `0x89200000`（与原厂内存布局冲突时使用）。
   - 启动方式：`自动适配`（先发 `bootm start 0x<addr>`，若原厂 U-Boot 不识别/报错则自动回退旧版 `go 0x<addr+0x40>`）、`新版 bootm 分步`（强制 `bootm start` → `bootm loados` → `bootm go`）、`旧版 go 跳转`（直接 `go 0x<addr+0x40>`）。
3. **内置只读 TFTP 服务（UDP 69）**
   - 纯 Go 实现的只读 TFTP：只响应 RRQ，仅提供当前这一枚探针文件；拒绝 WRQ（写入请求）、拒绝路径穿越、未知文件返回 `ERROR 1`；支持 `blksize`（钳制 ≤1468）、`timeout`、`tsize`，含超时重传与零长尾块处理。
   - 也可单独点击“仅启动内置 TFTP 服务”，配合手动串口终端使用；按“停止”关闭。
4. **一键加载与自动采集**
   - 一键流程：持续发送回车中断原厂 U-Boot 倒计时（最长 45 s，需在点击“开始”后重新给设备上电/复位，适配 `=>` 与 `ZXIC>` 等提示符）→ `setenv ipaddr <devIP>` / `setenv serverip <localIP>` → `tftpboot 0x<addr> <探针文件名>` → 校验 U-Boot 报告的 `Bytes transferred` 与探针字节数一致 → 启动探针 → 等待 `PROBE-RO [generic-unknown-pcb]: 100% Flash-Write-Locked` 横幅并核对 SoC → 等待 `ZWRT-133-PROBE>` / `ZWRT-132-PROBE>` 提示符。
   - 自动执行 `zwrtprobe`（可选 `zwrtprobe quick`）并对输出块 `=== ZWRT-PROBE-BEGIN v1 === ... === ZWRT-PROBE-END lines=N crc32=0xX ===` 做 CRC32 校验（规则与 `zwrt-uboot/tools/zwrt_zte/parse_zwrtprobe_log.py` 一致：每行 + `\n` 的 IEEE CRC32，ENV 行尾部空格丢失时自动尝试恢复）。
   - 可选同时执行 `zwrtnand info`、`zwrtnet` 补充采集。
   - 采集失败但探针已就绪时保留串口会话，可直接在界面手动重试 `zwrtprobe`。
5. **手动只读命令**
   - 探针就绪后可在界面输入命令并发送（回车即发送）。工具侧有独立白名单，仅允许：`zwrtprobe [quick|keys|all]`、`zwrtnet [status|lan1 on|off]`、`zwrtnand info`、`zwrtnand ubi`、`zwrtkey [watch]`、`zwrtled`、`help`、`version`、`bdinfo`、`printenv [变量]`；包含 `; | & $ < >`、换行等连接符或任何写 Flash / 改 Env / 复位 / 跳转类命令都会被拦截并提示。
6. **日志与结果**
   - 日志面板实时显示串口原始输出（去除 ANSI 控制符、统一换行）与工具流程日志。
   - 每次流程结束自动保存到 EXE 同目录 `logs/<时间>-<soc>-<ok|failed|collect-fail|stopped>.log`；若收到了 zwrtprobe 块，同时导出 `<同名>-zwrtprobe.log`，可直接交给 `parse_zwrtprobe_log.py` 复核。
   - “保存日志…”手动保存到任意路径并顺带导出 zwrtprobe 块；“打开日志目录”直接打开 `logs/`。
   - 探针就绪后后台探测 `http://<设备IP>/`（最多 4 次），可达时点亮“打开探针 WebUI”。通用探针不做板级 PHY/引脚适配，部分单板网口不通属正常现象，以串口 CLI 为准。
7. **新机型体检版 U-Boot 云编译（只处理仓库里没有的机型）**
   - 采集到 CRC32 校验通过的 `zwrtprobe` 块后，在“4. 新机型体检版 U-Boot”里填 `vendor` / `model`（小写字母/数字/连字符，如 `acme` / `x1`）、编译版本（默认体检版，即单板只读探针版 `zte_<slug>_probe_defconfig`；可选正式版/两者）、2.5G PHY 所在 MDIO 总线（默认 MDIO0，PHY 挂 MDIO1 时改选 MDIO1）、目标 GitHub 仓库与分支、GitHub Token（内存中使用，不落盘，可用 `GITHUB_TOKEN` / `GH_TOKEN` 环境变量预填），点“生成体检版 U-Boot（云编译）”。
   - 工具通过 GitHub Actions `workflow_dispatch` 触发仓库里的 `.github/workflows/build-from-probe.yml`：把本次采集块交给 `tools/zwrt_zte/probe_to_uboot.py`，校验 CRC32 → 自动合成 DTS 草案（按键/LED/分区/PAD/SSP0/MDIO PHY）→ `zwrt_dts_to_uboot.py` 登记新单板（profile/defconfig/manifest）→ **只编译这台新机型** → 打包 `.uimg`（体检版命名为 `<slug>-<soc>-probe-ro-uboot2026.10-g<rev>.uimg`）并生成 `new-board-support.patch`。
   - 工具轮询运行状态，完成后下载 artifact 并解压到 EXE 同目录 `build/<vendor>-<model>/`，弹窗给出 `.uimg`、报告与运行链接。
   - 前提：仓库里已存在 `build-from-probe.yml` 与 `probe_to_uboot.py`（本会话配套交付，需推送到 `1948067484/zwrt-uboot` 的对应分支）；Token 需具备 Actions 读写权限。仓库已有的 31 款机型会被脚本明确拒绝（“只处理仓库里没有的”）。
8. **编译位置可选：GitHub Actions 云编译 / 本地 WSL2 编译**
   - 第 4 区新增“编译位置”下拉：`GitHub Actions 云编译`（默认，需 Token 与已推送 workflow）或 `本地 WSL2 编译`（不需要 GitHub Token）。
   - 本地模式填写 `WSL 发行版`（默认 `Ubuntu`）和 `WSL 仓库路径`（默认 `~/zwrt-uboot`）。工具把校验通过的 zwrtprobe 块写成 `build/<vendor>-<model>/probe.log`，再调用 `wsl.exe -d <发行版> -- bash -lc ...` 在 WSL 里运行同一个 `tools/zwrt_zte/probe_to_uboot.py`（参数 `--log/--vendor/--model/--edition/--mdio-bus/--out-dir/--jobs` 与云编译一致），编译完成把 `.uimg`、`zwrt-uboot-install-<slug>`、`probe-to-uboot-report.json` 复制回 `build/<vendor>-<model>/`，并把安装器自动填入第 5 区。
   - 脚本通过 base64 作为单个参数交给 WSL bash，避免 Windows 路径空格/引号被 wsl.exe 破坏；WSL 内先检查 `aarch64-linux-gnu-gcc/ld/strip`、`dtc`、`python3`、`make`，缺失时返回 apt 安装命令。编译输出保存在 `build/<vendor>-<model>/build-local.log`。
   - 前置条件：WSL2 发行版可用；仓库为 Linux 文件系统路径（如 `~/zwrt-uboot`，不要放在 `/mnt/c`）且包含 `probe_to_uboot.py`；WSL 内已安装依赖：`sudo apt install -y gcc-aarch64-linux-gnu binutils-aarch64-linux-gnu device-tree-compiler bison flex libssl-dev libgnutls28-dev uuid-dev python3-pyelftools python3-setuptools python3-dev swig build-essential`。
   - 本地模式直接在 WSL 仓库工作区生成 DTS/板级文件（不自动提交，也不自动生成 `new-board-support.patch`，可自行 `git status` / `git diff`）；产物与云编译一致。

9. **正式版写入闪存（设备原厂 Linux，Telnet：`--check` → 备份 mtd → `--flash`）**
   - 云编译选择“正式版/两者”时，产物目录 `build/<vendor>-<model>/` 会多出 `zwrt-uboot-install-<slug>`（ARM64 静态 ELF，内置当前新机型的正式版 uImage；不是 Windows exe，只在设备上运行）。云编译成功后会自动填入第 5 区“安装器路径”。
   - 第 5 区填写设备原厂 Linux 的 IP/端口/用户/密码（本机 IP 可留空自动判断，用于设备 `wget`/`curl` 回连），严格按顺序点击：
     1. **连接 + `--check`（只读）**：Telnet 登录 → 把安装器传到 `/tmp` 并校验大小 + SHA-256 → 执行 `--check`，必须看到 `[CHECK PASS]` 且目标 MTD 为可写；只读分区或检查失败会直接拒绝后续步骤。
     2. **备份 mtd → 本机**：用 `nanddump --bb=padbad`（或 128 KiB 逐块 dd 补 0xFF）整分区读取，经 `curl POST` / `nc` / Telnet `base64` 传回电脑，保存到 EXE 同目录 `backups/<slug>-mtdN-<时间>.bin` 并校验 SHA-256。安装器 `--rollback` 需要的正是这种整分区原始镜像。
     3. **`--flash` 写入正式版**：二次确认后执行安装器 `--flash`（设备端先自备份 → Slot B → Slot A → Env → 回读校验）；必须看到 `100% byte-for-byte verified` 与 `DONE!` 才判定成功。代码层强制“未检查/未备份禁止写入”。
     4. **重启设备**：仅在 `--flash` 成功后可用；发送 `sync; reboot`，之后设备应进入 ZWRT U-Boot（默认恢复 WebUI `http://192.168.1.1`）。
   - 第 5 区所有输出写入运行日志；`core/deploy.go` / `core/telnet.go` 实现协议与状态机，不调用任何外部 exe（Windows 上无需 ssh/telnet 客户端）。

10. **稳定性**
   - 所有 UI 更新经 walk 消息队列投递，后台流程与串口回调不会阻塞界面；界面回调带 panic 拦截并写入 `zwrt-probe-crash.log`；关闭窗口时释放串口与 TFTP。

## 使用步骤

1. 准备：USB-TTL 接设备调试串口（115200 8N1，GND 共地），网线接设备 LAN 口。
2. 把电脑连接设备的有线网卡设为静态 IP `192.168.1.100`，掩码 `255.255.255.0`（可用界面“打开网络连接设置”）。
3. 首次运行如弹出 Windows 防火墙提示，请勾选“专用网络”允许访问（TFTP 使用 UDP 69 入站）。
4. 双击 `zwrt-probe-launcher.exe`：
   - 确认“串口”下拉框已选中 USB-TTL 对应的 COM 口（可点“刷新端口”）；点击“开始：中断 U-Boot 并加载探针”。
   - 看到提示“请现在给设备重新上电或按复位”后，立即给设备重新上电或按复位。工具会在 45 s 内持续发送回车中断原厂 U-Boot。
5. 工具自动完成 `setenv → tftpboot → bootm/go → 等待探针提示符 → 采集 zwrtprobe`，成功后状态栏显示“zwrtprobe 报告采集完成（CRC32 校验通过）”，会话日志与采集块自动保存在 `logs/`。
6. 成功后界面保持串口会话，可在“手动只读命令”输入 `zwrtprobe`、`zwrtkey`、`bdinfo`、`printenv` 等只读命令继续查看；完成后按“停止”或关闭窗口即可（探针为纯内存运行，设备重新上电即恢复原厂引导）。

手动流程参照（与本工具自动流程一致）：

```text
setenv ipaddr 192.168.1.1
setenv serverip 192.168.1.100
tftpboot 0x81000000 zwrt-uboot-zx279133-probe-g2656d4c.uimg
# 新版 U-Boot（V3.0.6+）
bootm start 0x81000000
bootm loados
bootm go
# 旧版 U-Boot（V2.0.x）：go 0x81000040
# 地址冲突时把 0x81000000 / 0x81000040 换成 0x89200000 / 0x89200040
```

## 常见问题

| 现象 | 处理 |
| --- | --- |
| 45 s 内未检测到 U-Boot 提示符 | 确认串口线接调试口、波特率 115200 8N1；点击“开始”后再重新上电/复位；确认原厂 U-Boot 倒计时未被设为 0。 |
| 内置 TFTP 服务启动失败（UDP 69） | 关闭其他 TFTP 服务（`netstat -ano \| findstr :69`）；在 Windows 防火墙允许本程序或放行 UDP 69 入站；必要时以管理员身份运行。 |
| TFTP 下载失败且未收到请求 | 确认电脑有线网卡已设为 `192.168.1.100/24`、网线接设备 LAN 口、防火墙放行 UDP 69；诊断消息会区分“未收到请求 / 传输未完成 / File not found / retry count exceeded”。 |
| 当前原厂 U-Boot 不接受 `bootm` 分步命令 | “启动方式”保持“自动适配”（自动回退 `go 0x81000040`），或手动选“旧版 go 跳转”。 |
| 提示内存重叠 / 启动后无横幅或异常 | 加载地址改为 `0x89200000` 再试。 |
| 探针 SoC 不匹配 | 确认芯片是 ZX279133 还是 ZX279132，在 SoC 下拉框改选对应型号（会自动切换内置探针）。 |
| WebUI 未检测到 | 通用探针不做单板网口适配，部分机型 WebUI 本来就不通；以串口 CLI 输出与 `zwrtprobe` 报告为准。 |
| 杀毒软件报毒 | 本工具为无签名 Go 程序，可能被启发式误报；优先从可信来源重新获取/重建 EXE（见下文构建命令），不要直接关闭杀软。 |

## 重新构建（Linux 交叉编译 Windows x64）

依赖 Go 1.26（`go.mod` 指定 `go 1.26.0`）；模块缓存可用时可离线构建。

```bash
# 1) 便携核心测试（Linux 可直接跑）
go test ./core

# 2) 生成图标 + 清单资源（可选；仓库已提交 rsrc_windows_amd64.syso）
#    rsrc 源码：github.com/akavel/rsrc
rsrc -arch amd64 -manifest assets/app.manifest -ico assets/app.ico -o rsrc_windows_amd64.syso

# 3) 交叉编译 Windows GUI EXE
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -buildvcs=false \
  -ldflags "-H=windowsgui -s -w" -o zwrt-probe-launcher.exe .
```

GitHub Actions 工作流见 `.github/workflows/build-windows.yml`（Ubuntu 跑 `go test ./core`，Windows 构建 EXE 并上传产物）。

## 测试覆盖与验证边界

- 已执行：`go test ./core` 与 `GOOS=windows GOARCH=amd64 go build` / `go vet`。
- 新机型云编译链路（`core/newboard.go`）已通过 httptest 模拟 GitHub API 的端到端单测：workflow_dispatch 载荷（base64 采集块、vendor/model/edition/mdio）、运行轮询、失败 conclusion 处理、artifact 列表/zip 下载解压与 zip 路径穿越拒绝。未在真实 GitHub 仓库上做过 dispatch 实测。
- `core` 单元/模拟测试覆盖：内置探针 SHA256 校验、uImage 头解析与损坏拒绝、本地探针命名/SoC 识别、只读 TFTP（RRQ/ACK/DATA/OACK/ERROR、blksize 钳制、重传、零长尾块、拒绝 WRQ 与路径穿越、统计计数）、zwrtprobe 块 CRC32 校验与 ENV 尾部空格恢复、手动命令白名单、以及用 `io.Pipe` 模拟原厂 U-Boot 的完整流程（新版 `bootm` 分步、旧版 `go` 回退、`ZXIC>` 提示符、真实 UDP TFTP 端到端、探针唤醒需回车、取消/超时失败路径与诊断文案）。
- 第 5 区“正式版写入闪存”已用本地假 Telnet 设备（模拟 Username/Password 登录、BusyBox 命令、`--check` 输出、`curl POST` 整分区备份、`--flash` 输出）完成单测：覆盖 上传校验 → `--check` → 备份回读比对 SHA-256 → `--flash` → `reboot` 全链路，以及只读分区 / `--check` 失败 / 非 AArch64 ELF 拒绝、未检查或未备份时 `Flash()` 拒绝写入。本地真实工具链也跑通了 `probe_to_uboot.py --edition prod`：产出正式版 `.uimg`（253,896 B，槽位余量 8,248 B）+ `zwrt-uboot-install-x1`（882,480 B，AArch64 static ELF）。
- 本地 WSL2 编译（`core/localbuild.go`）已单测：Windows 盘符路径转 `/mnt/<d>/`（含 UNC/相对路径拒绝）、脚本引号转义与参数透传、base64 单参数命令、产物解析、WSL 缺依赖/缺脚本/失败错误映射，并用 `bash -n` 校验生成的脚本语法（含空格/单引号路径）。**未在真实 Windows + WSL2 上实跑**：`wsl.exe` 参数传递、drvfs 复制权限、真实 WSL 里的工具链安装需上机确认；脚本内部运行的 `probe_to_uboot.py` 本身已在 Linux 真实跑通（见下）。
- **未验证**：新机型云编译的“真实 GitHub Actions 运行 + 真实新设备探针日志”尚未实测（本地已用合成探针日志在 zwrt-uboot 中跑通 `probe_to_uboot.py` → 体检版 `.uimg` 全链路，见配套交付说明）；第 5 区尚未在真实 Windows 上对真实 ZTE 原厂 Linux 设备执行（真实 BusyBox telnetd 回显/提示符、`nanddump` 行为、`/tmp` 空间、只读 MTD 状态需上机确认）；本工具尚未在 Windows 真机 + 实际 ZX279133 / ZX279132 设备上运行验证；串口驱动交互、Windows 防火墙/UDP 69 绑定、真实原厂 U-Boot 提示符兼容性需上机确认。首次实机使用若失败，请保留 `logs/` 目录中的会话日志并反馈。

## 目录结构

```text
zwrt-probe-windows/
├── main.go                    # Windows GUI（walk）：串口/探针/网络/流程/日志/手动命令
├── serial_windows.go          # Win32 串口（CreateFile/DCB/COMMTIMEOUTS，无 cgo）
├── ports_windows.go           # 注册表枚举 COM 口与友好名称
├── crashlog.go                # 崩溃日志与 UI 线程工具函数
├── core/
│   ├── localbuild.go          # 本地 WSL2 编译（生成 bash 脚本、调用 wsl.exe、收集产物）
│   ├── deploy.go              # 第 5 区：Telnet + --check / 备份 mtd / --flash 状态机
│   ├── telnet.go              # 最小 RFC854 Telnet 客户端（登录 + 命令标记捕获）
│   ├── probe.go               # 内嵌探针加载、SHA256 与 uImage 校验、本地探针
│   ├── tftp.go                # 只读 TFTP 服务
│   ├── flow.go                # 串口 Console + U-Boot/探针流程状态机
│   ├── logparse.go            # zwrtprobe 块解析与 CRC32 校验
│   ├── newboard.go            # 新机型体检版 U-Boot：GitHub Actions dispatch/轮询/artifact 下载解压
│   ├── cmdguard.go            # 手动只读命令白名单
│   ├── assets/probes/*.uimg   # 内嵌通用探针（zwrt-uboot 2026.10-g2656d4c）
│   └── *_test.go              # 单元/模拟测试
├── assets/app.ico, app.manifest
├── rsrc_windows_amd64.syso
├── .github/workflows/build-windows.yml
├── go.mod / go.sum
├── LICENSE
└── README.md
```

## 安全与免责声明

- 通用探针本身 100% 锁死 Flash 写入、纯内存运行；本工具不会发送 `erase`、`sf`、`nand erase/write`、`saveenv`、`reset` 等任何写操作命令。
- 本工具不修改原厂 U-Boot 环境（只 `setenv` 运行期 `ipaddr` / `serverip`，不执行 `saveenv`），不刷写任何分区；但串口误操作、供电不稳、选错 SoC/加载地址仍可能导致设备异常。请仅在**你拥有或已获授权**的设备上使用并自行承担风险。
- 手动命令白名单只是第二道保险，实际探针命令以 `zwrt-uboot` 源码为准。

## 第三方组件与许可

- 本项目源代码采用 [MIT License](LICENSE)。
- `core/assets/probes/*.uimg` 来自 [zwrt-uboot](https://github.com/1948067484/zwrt-uboot)（构建 `g2656d4c`），U-Boot 相关代码遵循其上游许可证。
- GUI 使用 [github.com/lxn/walk](https://github.com/lxn/walk)；COM 口枚举使用 [golang.org/x/sys](https://pkg.go.dev/golang.org/x/sys)。
- 图标资源复用自同作者的 ZWRT U-Boot 一键刷机工具。