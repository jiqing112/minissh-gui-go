# Mini SSH Server

<p align="center">
  <img src="icon_256.png" width="128" alt="MiniSSH Server">
</p>

<p align="center">
  <a href="https://github.com/jiqing112/minissh-gui-go/actions/workflows/build.yml"><img src="https://github.com/jiqing112/minissh-gui-go/actions/workflows/build.yml/badge.svg" alt="Build"></a>
  <img src="https://img.shields.io/github/v/release/jiqing112/minissh-gui-go" alt="Release">
  <img src="https://img.shields.io/badge/platform-Windows%2010%2F11-blue" alt="Platform">
  <img src="https://img.shields.io/badge/CGO-disabled-success" alt="CGO">
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-green" alt="License"></a>
</p>

**给 AI Agent 和自动化脚本用的 Windows SSH / SFTP 运维通道。**

把单个 `MiniSSHServer.exe`（约 9 MB，零依赖，免安装）放到任意 Windows 机器上运行，AI 或脚本就能通过标准 SSH 协议在那台机器上执行命令、跑 PowerShell、传文件，并按退出码判断结果。

> **v1.3.0**：exec 命令里的双引号按 cmd 的原样生效；`ssh -T 主机 < a.ps1` 原样执行多行 PowerShell 脚本（退出码、中文、报错都正确）；新增登录保护。旧 exe 上这些地方的行为不一样，见[版本差异](#版本差异)。

> GUI：[lxn/walk](https://github.com/lxn/walk)（纯 Go Win32，无 CGO）；
> SSH/SFTP：[golang.org/x/crypto](https://github.com/golang.org/x/crypto) 与 [pkg/sftp](https://github.com/pkg/sftp)。

| 运行中 | 已停止 |
| --- | --- |
| <img src="screenshots/gui-running.png" alt="运行中"> | <img src="screenshots/gui-stopped.png" alt="已停止"> |

## 定位说明：这是给 AI 用的，不是给人用的

交互式登录体验**有意不做重点**。AI Agent 的标准用法是 exec 模式：每次连接执行一条命令、拿输出和退出码、断开——稳定、可解析、无状态残留。

附带交互 shell（默认 cmd，回显与提示符由 Windows 控制台保证；可随时输入 `powershell` 进入 PowerShell）：中文输出为 UTF-8，**客户端会话编码需设置为 UTF-8** 否则中文乱码。终端 shell 集成探测（UniTerm/WindTerm 的 `__UNITERM` 类探测）会被静默吸收（只认 256 字符以内的短命令，并且立即结束会话）。它的编码、回显和退出码语义见 [3.3](#33-交互终端)。

**本文的服务端行为和脚本投递技巧，都在 Windows 10 + Windows PowerShell 5.1 上用 OpenSSH 10.2、plink 0.85、paramiko 5.1 对 v1.3.0 实测过**（旧版 exe 的差异在[版本差异](#版本差异)里单独实测；仅 [八.2](#2-让远端连得到) 的防火墙 / 跳板命令属标准写法，未逐条实跑）。照抄即可，不需要再摸索。

**章节**：一、给 AI 的 60 秒速查 · 二、能力矩阵 · 三、三种执行通道 · 四、把脚本送上远端 · 五、奇技淫巧 · 六、已知坑速查表 · 七、文件与配置 · 八、部署与暴露面 · 九、客户端代码片段 · 十、安全须知 · 十一、从源码构建

---

**把以下内容发给 AI，让 AI 学会如何调用和避坑本项目。**

## 一、给 AI 的 60 秒速查

### 事实卡

| 项 | 值 |
| --- | --- |
| 默认端口 | `58022`，监听所有网卡的 IPv4 + IPv6 |
| 登录账号 | 首次启动自动生成：用户名 `minissh-<计算机名小写>`，密码 16 位随机（字母表剔除 `0 O o 1 l I i` 这类易看错的字符）。**首次启动即自动开始监听** |
| 凭据文件 | exe 同目录 `mini_ssh_config.ini`（明文） |
| 认证方式 | `password` 与 `publickey`，互相独立，可同时启用 |
| 服务端特征 | banner 是 `SSH-2.0-Go`（`ssh -v` 显示 `remote software version Go`），只有一把 ed25519 主机密钥 |
| 命令的运行身份 | **启动 exe 的那个 Windows 账号**，不是 `minissh-xxx`（它只是登录名）。而且命令处在该账号的**交互桌面会话**里——能读屏幕尺寸、能弹出窗口 |
| 工作目录 | 启动 exe 时的当前目录（双击启动 = exe 所在目录）。**一律用绝对路径** |
| 环境变量 / PATH | 继承自启动 exe 的那个进程 |
| 输出编码 | exec = 系统 OEM 代码页（中文 Windows 是 GBK）；脚本通道 = UTF-8（PowerShell 自己的报错是英文）；交互终端 = UTF-8 |
| 登录保护 | 同一来源 IP 连续 **5** 次密码错误后锁定 **60** 秒（界面「登录保护」或 ini 的 `maxfail` / `locktime`，次数填 0 = 不限制）；只管密码，公钥登录不受影响（未授权的公钥每次失败拖慢 0.25 秒，不计数）。IPv6 按整个 /64 算一个来源 |
| 调试日志 | `%TEMP%\minissh_debug.log`（不含密码）；GUI 的「日志」栏会显示每次登录、密码错误 / 锁定、每条被执行的命令。界面日志只保留最近约 64 KB，更早的自动丢弃 |
| 「停止服务」 | 断开所有已登录的连接和会话。exec 启动的进程照常继续跑（见 [五.2](#2-长任务客户端断开不会杀远程进程)），交互终端里的程序随终端一起结束 |

### 四条黄金法则

1. **exec 命令就是一行 cmd 命令行。** 照 cmd 窗口里的写法写：双引号照常，`|`、`&`、`>` 由 cmd 解释。不能有换行——多行的东西走脚本通道。
2. **多行脚本走脚本通道：`ssh -T 主机 < a.ps1`。** 服务端把它当一个完整的 PowerShell 脚本执行，不用 base64、不用管引号。（服务器还是 v1.2.5 及更早时才用 base64 一行式。）
3. **退出码直接信，结果用标记行从 stdout 里取。** 脚本通道和 exec 的退出码都准（脚本出错返回 1）；exec / `-EncodedCommand` 里 PowerShell 自己写的 stderr 可能是 CLIXML 或模块加载进度，不要拿它做判断。
4. **给远程程序送数据（JSON、配置、带中文或引号的内容）走文件和 stdin，不要拼进参数。** SFTP 把文件传上去，exec 里 `"程序路径" 参数 < "文件"`；在 PowerShell 脚本里用管道。参数只放短而简单的东西。做法和原因见 [五.11](#11-给远程程序传参数和数据)。

### 最小连接片段（下文所有示例都基于它）

```bash
# 连接参数（按目标机器填写）
MSH_HOST=10.0.0.5; MSH_PORT=58022; MSH_USER=minissh-pc001; MSH_PASS='xxxxxxxxxxxxxxxx'
MSH_FP='SHA256:xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx'   # 服务端指纹，取法见下

# ① 单命令（exec 通道）
msh() { plink -batch -hostkey "$MSH_FP" -P "$MSH_PORT" -l "$MSH_USER" -pw "$MSH_PASS" "$MSH_HOST" "$@"; }

# ② 把本地 .ps1 整段送到远端执行（脚本通道：任意多行、中文、引号）
#    退出码 = 脚本里的 exit N；出错 = 1（stderr 一行 ERR: …）；正常跑完 = 0；stdout 是 UTF-8
mshps() { plink -batch -T -hostkey "$MSH_FP" -P "$MSH_PORT" -l "$MSH_USER" -pw "$MSH_PASS" "$MSH_HOST" < "$1"; }
```

```bash
msh hostname                       # 冒烟测试，打印计算机名
mshps task.ps1; echo "exit=$?"     # 跑脚本并取退出码
```

第一次接触一台机器时取指纹（信任首次使用）：

```bash
ssh-keyscan -p 58022 10.0.0.5 2>/dev/null | ssh-keygen -lf -
# 256 SHA256:AbCd...fGh [10.0.0.5]:58022 (ED25519)
```

没有 plink 时把 `plink -batch -hostkey … -P … -l … -pw …` 换成 `ssh -p "$MSH_PORT" -i key "$MSH_USER@$MSH_HOST"` 即可（OpenSSH 的密码登录需要 TTY，Agent 请先按 [五.4](#五奇技淫巧) 配好公钥）。脚本通道的 OpenSSH 写法是 `ssh -T -p "$MSH_PORT" "$MSH_USER@$MSH_HOST" < task.ps1`；其它客户端只要把命令写成 `minissh-script`、再把脚本内容送进 stdin，效果相同（见 [3.2](#32-脚本通道)）。

先探一下服务器版本（旧 exe 的行为差别不小，见[版本差异](#版本差异)）：

```bash
msh "cmd /C echo v"       # 输出 v   = v1.3.0 及以后；输出 v"（多一个引号）= v1.2.5 及更早
```

`msh` 会把调用方的 stdin 传给远程命令。如果调用方的 stdin 不会结束（某些 Agent 框架的子进程管道），命令跑完客户端也不会返回——这时写成 `msh … < /dev/null`。

---

## 二、能力矩阵

| 能力 | 状态 | 说明 |
| --- | :-: | --- |
| exec（单命令，无 PTY） | ✅ | stdout / stderr 分流，退出码原样回传；命令里的双引号、结尾反斜杠、带空格的路径、`\"` 转义的参数都按 cmd 的原样生效 |
| 脚本通道（无 PTY shell，或命令 `minissh-script`） | ✅ | 把 stdin 当一个完整的 PowerShell 脚本执行：多行、中文、`exit N`、报错返回 1，见 [三](#三三种执行通道) |
| SFTP 子系统 | ✅ | 同端口同账号；WinSCP、psftp、sftp、paramiko、Go `pkg/sftp` 都能连 |
| 交互终端（PTY） | ✅ | ConPTY + cmd，UTF-8，终端尺寸实时跟随，退出码原样回传 |
| 密码 + 公钥认证 | ✅ | `mini_ssh_authorized_keys` 改完即时生效，无需重启 |
| 登录保护 | ✅ | 同一来源连续密码错误达到次数后锁定一段时间，见 [七](#七文件配置与启动参数)；公钥登录不受影响 |
| 并发 | ✅ | 多连接、单连接多会话互不阻塞 |
| 未认证连接的限制 | — | 握手最多 2 分钟（同 OpenSSH 的 `LoginGraceTime`），同时进行的握手最多 64 个，超出的新连接直接关闭；登录以后不限时 |
| 端口转发 `-L` / `-R` / `-D` | ❌ | `direct-tcpip` 通道直接被拒绝 |
| `scp`（OpenSSH ≥ 9，SFTP 模式） | ✅ | 走 SFTP，退出码正常 |
| 旧版 scp 协议（`scp -O`） | ❌ | 服务端没有 `scp.exe` |
| exec 命令读取 stdin | ✅ | stdin 原样转发给命令，直到客户端发来 EOF；cmd 的 `<` 重定向照常，给程序送数据首选它，见 [五.11](#11-给远程程序传参数和数据) |
| 信号（Ctrl-C）、`SendEnv` | ❌ | 被静默忽略 |
| Agent 转发 / X11 | ❌ | |
| 多用户 | ❌ | 全局只有一个账号 |

---

## 三、三种执行通道

同一个端口，按客户端的请求方式分出三条通道，语义完全不同：

| | **exec** | **脚本通道** | **交互终端** |
| --- | --- | --- | --- |
| 触发方式 | 带命令：`ssh host "cmd"` | 不带命令且不申请 PTY：`ssh -T host < a.ps1`、`plink -T host < a.ps1`；或命令就是 `minissh-script`：`ssh host minissh-script < a.ps1` | 申请了 PTY：`ssh -t`、`plink host`（不带 `-T`）、paramiko `invoke_shell()` |
| 服务端执行 | `cmd /C <命令>` | stdin 读到 EOF 存成临时 .ps1，包进 `try { … } catch { … }` 后用 `powershell -NoProfile -NonInteractive -ExecutionPolicy Bypass -File` 跑 | ConPTY：`chcp 65001` + `cmd /K` |
| stdin | ✅ 转发给命令 | stdin 就是脚本（脚本自己读不到 stdin） | ✅ |
| stdout / stderr | 分流 | 分流 | 合并 |
| 退出码 | 远程进程的真实退出码 | `exit N` → N；出错 → 1；正常跑完 → 0 | 远程进程的真实退出码 |
| 输出编码 | OEM 代码页（GBK） | UTF-8；报错是英文 | UTF-8 |
| 长度上限 | 约 8000 字符（cmd.exe 的限制） | 32 MB，任意多行 | — |

### 3.1 exec

最简单也最常用的通道。命令串**原样**交给 `cmd /C`，和在 cmd 窗口里敲的完全一致：

- 双引号照常用：`powershell -Command "…"`、带空格的路径、`findstr /C:"a b"` 都正常。
- 整条命令外面由服务端再包一层引号交给 `cmd /S /C`，所以以引号开头、引号又不止两个的命令也和 cmd 窗口里一样：直接调用路径带空格的程序、再传带引号的参数不会断。v1.3.0 的 exe 会把首尾引号剥掉，见[版本差异](#版本差异)。
- cmd 的 `|`、`&`、`<`、`>` 会被 cmd 自己解释。要把它们原样交给 PowerShell，把整段 `-Command` 用双引号括起来，或者用 `^|` 转义。
- 不能有换行：cmd 只会执行第一行，所以服务端直接拒绝（退出码 1，stderr 有一行说明）。多行内容走脚本通道。
- 超过约 8191 字符：cmd 报「命令行太长。」，退出码 1。
- stdin 会原样转发给命令。命令如果读 stdin，会一直等到客户端发来 EOF：OpenSSH / plink 在本地 stdin 结束时发送，paramiko 需要你调用 `shutdown_write()`。

```bash
# ✅ 和在 cmd 窗口里一样写
msh 'powershell -NoProfile -Command "Get-Date -Format s"'
msh 'powershell -NoProfile -Command "Get-PSDrive C | Select-Object Used,Free"'   # 引号里的 | 归 PowerShell
msh 'tasklist /FI "IMAGENAME eq explorer.exe"'
msh "cmd /C exit 3"; echo "exit=$?"          # exit=3
msh '"C:\Program Files (x86)\MyApp\app.exe" profile save --json "{\"name\":\"NewAPI 中转站\"}"'   # 直接调用, 参数里有引号和中文

# 不在引号里的 | 归 cmd；想传给 PowerShell 就转义
msh "powershell -NoProfile -Command Get-PSDrive C ^| Select-Object Used,Free"

# ❌ 多行命令不会被执行：exit=1，stderr: minissh: exec 命令里不能有换行…
# msh "echo first
# echo second"                               → 改用 mshps
```

v1.2.5 及更早的 exe 上双引号不生效、输出末尾还会多一个 `"`，见[版本差异](#版本差异)。

### 3.2 脚本通道

不带命令、不申请 PTY 时，服务端把 stdin 读到 EOF，当成一个完整的 PowerShell 脚本执行。三种客户端的写法：

```bash
ssh -T -p 58022 user@host < task.ps1                       # OpenSSH（stdin 是文件时 -T 可省）
plink -batch -T -hostkey "$MSH_FP" -P 58022 -l user -pw PASS host < task.ps1
plink -batch -hostkey "$MSH_FP" -P 58022 -l user -pw PASS host minissh-script < task.ps1     # 不必 -T
```

```python
stdin, out, err = c.exec_command("minissh-script")
stdin.channel.sendall(open("task.ps1", "rb").read())
stdin.channel.shutdown_write()                 # 发 EOF，服务端才开始执行
code = out.channel.recv_exit_status()
```

| 脚本里的情况 | 结果 |
| --- | --- |
| `exit N` | 退出码 N |
| cmdlet 抛错（包装里已设 `Stop`）、`throw`、`Write-Error` | 退出码 1，stderr 一行 `ERR: <英文报错>`，后面的语句不再执行 |
| 最后一条语句失败（包括原生命令返回非 0） | 退出码 1 |
| 语法错误 | 退出码 1，stderr 是 PowerShell 的英文解析错误（行号、位置） |
| 正常跑完 | 退出码 0 |

- **stdout / stderr 都是 UTF-8，PowerShell 的报错是英文**，不会再出现 GBK 或 CLIXML。脚本里 `ipconfig` 这类老工具的中文输出见 [五.7](#7-中文输出三招)。
- **脚本不能以 `param()` 或 `using` 语句开头**（包装代码必须排在脚本最前面），否则直接返回 1 并在 stderr 说明。要参数就把值写进脚本。
- 脚本落在 `%TEMP%\minissh-script-*.ps1`，跑完即删。所以 `$PSScriptRoot` 是 `%TEMP%`，工作目录是服务端的启动目录——**一律用绝对路径**。
- 输入编码自动识别：UTF-8（带不带 BOM 都行）、UTF-16（带 BOM）；其它按系统代码页（中文 Windows 是 GBK）解码。
- 往原生程序（exe）的管道输入是**不带 BOM 的 UTF-8**：`$json | & app.exe -` 里的中文原样到达（包装里设了 `$OutputEncoding` 和 `[Console]::InputEncoding`；PowerShell 5.1 默认用 ASCII，中文会变成 `?`）。给程序传数据的完整做法见 [五.11](#11-给远程程序传参数和数据)。
- 一次最多 32 MB；客户端发来 EOF 才开始执行。
- 服务器是 **v1.2.5 及更早**时，这个通道是逐行执行的（跨行的代码块会被静默丢弃），改用 [4.3 的一行式](#43-一行式-stdin任意长度兼容旧版-exe)。

### 3.3 交互终端

给人调试用，或给确实需要 TTY 的程序用。

```bash
ssh -t -p 58022 user@host            # 进入 cmd，提示符后输入 exit 断开
```

- 中文输出正常（UTF-8），输入回显由 Windows 控制台负责。
- 用脚本喂按键时**换行必须是 `\r\n`**（只有 `\n` 的行会被丢弃）。
- 退出码原样回传（v1.2.4 及更早会折叠成 0 / 1，见[版本差异](#版本差异)）。
- 带终端的 exec（`ssh -t 主机 命令`）和 [3.1](#31-exec) 一样不能有换行：直接拒绝，退出码 1，说明写在终端输出里（v1.3.0 的 exe 只执行第一行，退出码 0）。
- 客户端窗口大小变化时，服务端实时处理 `window-change`，终端跟着重排。
- 客户端断开（掉线、关窗口、连接被杀）时，终端连同里面正在跑的程序一起结束（断开后最多再活约 1 秒）；断开的终端没法重新接上。
- plink **不带命令时默认申请 PTY**（即使 stdin 是文件），所以走脚本通道时要加 `-T`，或者把命令写成 `minissh-script`。
- exec 命令是 256 字符以内且含 `__UNITERM` 的短命令时，会被当成终端集成探测：什么都不执行，直接返回 0 并结束会话。

---

## 四、把脚本送上远端

```text
要执行的东西
├─ 一行命令 ─────────────────────► msh "…"                      （exec，双引号照常用）
├─ 多行脚本 ─────────────────────► mshps task.ps1                （脚本通道：ssh -T 主机 < task.ps1）
│                                    服务器是 v1.2.5 及更早 ──► 4.3 一行式（base64 包装）
└─ 要反复执行 / 被别的脚本调用 ─────► SFTP 上传 .ps1 + -ExecutionPolicy Bypass -File
```

### 4.1 `-EncodedCommand`（脚本 ≤ 约 2900 字符，兼容旧版 exe）

脚本先编码成 UTF-16LE 再 base64，字符集只剩 `A-Za-z0-9+/=`，彻底绕开 cmd 和引号。v1.3.0 起多行脚本直接走脚本通道更省事；这一招留给 v1.2.5 及更早的 exe。

```bash
B64=$(python -c "import sys,base64; print(base64.b64encode(sys.stdin.buffer.read().decode('utf-8').encode('utf-16-le')).decode())" < task.ps1)
# 没有 python 时：iconv -f UTF-8 -t UTF-16LE task.ps1 | base64 | tr -d '\n'
msh "powershell -NoProfile -NonInteractive -EncodedCommand $B64"; echo "exit=$?"
```

- 退出码：脚本里写了 `exit N` 就是 N；没写时看最后一条语句，失败为 1，否则为 0（中间语句的非终止错误不算）。
- 可放多行脚本、中文、任意引号。
- base64 体积是脚本的 2.67 倍，而 exec 上限约 8000 字符。
- 在这个通道里 PowerShell 自己写的 stderr 是 **CLIXML**（`#< CLIXML …` 一大段 XML），成功时也可能夹带「正在准备首次使用模块」的进度记录——不要解析它；需要报错就在脚本里 `try / catch` 后自己输出，再用 `^ERR:` 这样的行首匹配去取。

### 4.2 SFTP 上传 + `-File`（长期复用的脚本）

```bash
sftp -b - -P 58022 user@host <<'EOF'
put task.ps1 /C:/Users/Public/task.ps1
EOF
msh "powershell -NoProfile -NonInteractive -ExecutionPolicy Bypass -File C:\\Users\\Public\\task.ps1"
```

- `-ExecutionPolicy Bypass` 必须带：执行策略未配置时即 Restricted，`.ps1` 会被拒绝运行。
- 脚本文件请保存为**带 BOM 的 UTF-8**，Windows PowerShell 5.1 才会正确读中文；没有 BOM 会按 GBK 读成乱码。
- 退出码：脚本里写了 `exit N` 就是 N；没写时看最后一条语句，失败为 1，否则为 0。

### 4.3 一行式 stdin（任意长度；兼容旧版 exe）

把脚本 base64 后放进**单独一行**，让远端 PowerShell 自己解码并执行。它绕开了旧版 stdin 通道「一行一个完整语句」的限制，也不受编码、引号、长度限制——v1.2.5 及更早的 exe 上跑长脚本就靠它；v1.3.0 起脚本通道原生支持多行，不必再这样包（`mshps` 已经换成直接投递）。

```bash
B64=$(base64 < task.ps1 | tr -d '\n')
printf '%s\n' "\$ErrorActionPreference='Stop'; try { Invoke-Expression ([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('$B64'))); exit 0 } catch { [Console]::Error.WriteLine('ERR: ' + \$_); exit 1 }" \
  | plink -batch -T -hostkey "$MSH_FP" -P "$MSH_PORT" -l "$MSH_USER" -pw "$MSH_PASS" "$MSH_HOST"
```

（服务器是 v1.2.5 及更早时，把 `mshps` 换成这两行即可。）

| 脚本里的情况 | 结果 |
| --- | --- |
| `exit N` | 退出码 N |
| cmdlet 抛错（包装里已设 `Stop`） | 退出码 1，stderr 一行 `ERR: …`（纯文本） |
| 正常跑完 | 退出码 0 |
| 外部 exe 返回非 0（如 `schtasks` 拒绝访问） | **不算错误**，需自己检查 `$LASTEXITCODE` |

脚本通道的语义见 [3.2](#32-脚本通道)：那里原生命令失败如果恰好是最后一条语句，退出码会是 1；要拿到具体的原生命令退出码就写 `exit $LASTEXITCODE`。下面这些用法两种方式通用：

- 要解析输出时，让脚本用标记行包住结果，只取标记之间的内容：

```powershell
'<<<BEGIN>>>'
Get-ChildItem C:\Windows | Measure-Object | Select-Object -ExpandProperty Count
'<<<END>>>'
```

```bash
mshps count.ps1 | sed -n '/<<<BEGIN>>>/,/<<<END>>>/p'
```

- 脚本以 UTF-8 传输、在远端按 UTF-8 解码，所以**脚本里可以直接写中文**。
- OpenSSH 写法：`printf … | ssh -T -p 58022 user@host`。paramiko 见 [九](#九客户端代码片段)。

---

## 五、奇技淫巧

### 1. 没有 SFTP 客户端也能传二进制文件

只有 `plink` / `ssh` 可用时，用 stdin 写、stdout 读：

```bash
R='C:\Users\Public\tool.zip'
# 上传：文件 → base64 → 一行写入远端（实测 300 KB 瞬间完成；几 MB 以上请改用 SFTP）
{ echo "[IO.File]::WriteAllBytes('$R',[Convert]::FromBase64String('"; base64 < tool.zip | tr -d '\n'; echo "'))"; } \
  | plink -batch -T -hostkey "$MSH_FP" -P "$MSH_PORT" -l "$MSH_USER" -pw "$MSH_PASS" "$MSH_HOST"

# 下载：远端文件 → base64 → stdout
msh "powershell -NoProfile -Command [Convert]::ToBase64String([IO.File]::ReadAllBytes('$R'))" | tr -d '\r\n' | base64 -d > tool.zip

# 校验
sha256sum tool.zip
msh "powershell -NoProfile -Command (Get-FileHash '$R' -Algorithm SHA256).Hash"
```

### 2. 长任务：客户端断开不会杀远程进程

exec 启动的进程**不随 SSH 会话结束而终止**（实测：客户端 4 秒被杀，远程脚本 10 秒后照常写出结果）。反过来这也意味着你没法通过断连来取消它。长任务的标准做法是分离执行 + 轮询：

> 这一条只针对 exec 通道。交互终端（[3.3](#33-交互终端)）里的程序会随终端一起结束，点「停止服务」也会断开所有连接。

```powershell
# job.ps1 —— 用 mshps 投递。Start-Process 拉起的进程拥有独立的生命周期
New-Item -ItemType Directory -Force C:\work | Out-Null
Start-Process cmd -WindowStyle Hidden -ArgumentList '/c ping -n 601 127.0.0.1 >nul & whoami > C:\work\result.txt'
'job scheduled'          # 约 10 分钟后写结果
```

```bash
until msh "type C:\work\result.txt" 2>/dev/null | grep -q .; do sleep 10; done   # 轮询
```

延时用 `ping -n <秒数+1> 127.0.0.1 >nul` 或 PowerShell 的 `Start-Sleep`。**不要用 `timeout /t`**：在这些会话里它检测到 stdin 被重定向后会立刻退出。

### 3. 远程改配置并自重启（换端口 / 换密码 / 升级 exe 而不失联）

ini 只在进程启动时读取；而点「启动服务」「保存并重启服务」或关闭窗口时，程序会**用界面上的值覆盖 ini**（关闭窗口同样先校验：设置不合法会提示，可以留下修改或不保存直接关闭）。所以远程改 ini 之后必须结束进程再启动。顺序是：先派一个独立的辅助进程，让它延时杀掉当前实例、再拉起新实例：

```powershell
# restart.ps1 —— 用 mshps 投递
$d = 'C:\MiniSSH'                                   # exe 所在目录
[IO.File]::WriteAllLines("$d\mini_ssh_config.ini", @('port=58023','user=minissh-pc001','pass=NEW-PASSWORD','autostart=1','admin=0'))
Start-Process powershell -WindowStyle Hidden -ArgumentList '-NoProfile','-Command',"Start-Sleep 3; Stop-Process -Name MiniSSHServer -Force; Start-Sleep 1; Start-Process -FilePath '$d\MiniSSHServer.exe' -ArgumentList '-autostart'"
"restart scheduled at $(Get-Date -Format HH:mm:ss)"
```

```bash
mshps restart.ps1; sleep 6
MSH_PORT=58023 MSH_PASS='NEW-PASSWORD' …            # 约 5 秒后即可用新配置重连
```

- 用 `Stop-Process -Force`（强杀）而不是关窗口：强杀不会触发「保存配置」，你写进 ini 的内容才不会被旧界面的值覆盖。
- ini 里没写的项一律回到默认值（登录保护是 5 次 / 60 秒）。想保留原来的设置，把 `maxfail` / `locktime` 也写进那一行数组里。
- 升级 exe 同理：SFTP 传新文件为 `MiniSSHServer.new` → 脚本里改名覆盖 → 用同样的方法重启。
- 主机密钥文件不变，客户端不用重新信任。

### 4. 密码换公钥，之后 Agent 不再碰密码

```bash
PUB=$(cat ~/.ssh/id_ed25519.pub)          # 没有就先生成：ssh-keygen -t ed25519 -N '' -f ~/.ssh/id_ed25519
cat > addkey.ps1 <<EOF
[IO.File]::AppendAllText('C:\MiniSSH\mini_ssh_authorized_keys', "$PUB\`n")
EOF
mshps addkey.ps1                          # 这一步还用密码
ssh -p 58022 -i ~/.ssh/id_ed25519 minissh-pc001@10.0.0.5 hostname      # 之后只走密钥
```

- 授权文件**每次认证时实时读取**，追加即生效，无需重启。
- 公钥登录**不检查用户名**，`ssh -i key anyname@host` 也能进；未授权的密钥返回 `Permission denied (password,publickey)`。
- 公钥配好后可以把 ini 里的 `pass` 换成新的强随机值收起来，作为应急后门。

### 5. 命令跑在交互桌面会话里

和系统自带的 OpenSSH Server（跑在隔离的 Session 0）不同，MiniSSHServer 是用户登录后启动的普通程序，远程命令和桌面上的 explorer 处在**同一个会话**。因此可以：

```powershell
# desktop.ps1
"this session: $((Get-Process -Id $PID).SessionId)    explorer: $((Get-Process explorer).SessionId)"
Add-Type -AssemblyName System.Windows.Forms
"screen: $([System.Windows.Forms.Screen]::PrimaryScreen.Bounds)"
Start-Process 'C:\Program Files\App\app.exe'      # 窗口会真的出现在对方屏幕上
```

- 启动 GUI 程序、截图（`Graphics.CopyFromScreen`）、SendKeys 这类桌面自动化都可以做；需要真实桌面会话才能运行的程序（典型是各种客户端 UI 自动化）也因此可以远程托管。
- 不想让人看见的辅助进程加 `-WindowStyle Hidden`。
- 代价：用户注销或重启后需要重新把程序拉起来，见 [八.3](#3-开机自启) 开机自启。

### 6. 复制目录 = 克隆身份

主机密钥存在 `mini_ssh_host_key.pem` 里。把整个目录复制到 N 台机器，这 N 台机器的指纹完全相同：

- 客户端只需信任一次：known_hosts 里各写一行 `[ip]:58022`，plink 则共用同一个 `-hostkey`。
- 想让某台机器换身份，删掉它的 `.pem` 再启动即可。
- 反过来，克隆机之间无法靠指纹区分，要区分机器得靠 `hostname` 或 ini 里的用户名。

### 7. 中文输出三招

命令行里**传**中文没问题（走 UTF-16），问题只出在**输出**编码上：

```powershell
# ① PowerShell：命令或脚本开头加一句
[Console]::OutputEncoding = [Text.Encoding]::UTF8
```

```bash
# ② cmd 系工具（dir、ipconfig、tasklist…）：换码页后必须再套一层 cmd，同一层不生效
msh "chcp 65001>nul & cmd /c dir C:\\"

# ③ 改不了输出端时，本地按 GBK 解码
msh "ipconfig" | iconv -f GBK -t UTF-8
```

脚本通道不受这些限制：输入自动识别 UTF-8 / UTF-16 / GBK，输出统一 UTF-8，所以 **`ssh -T host < 含中文的.ps1` 直接可用**。脚本里调用 `ipconfig` 这类老工具时，中文仍然会变成 `?`（UTF-8 控制台下的通病），先切 GBK 解码它们的输出、存进变量，再切回 UTF-8 输出即可：

```powershell
$old = [Console]::OutputEncoding
[Console]::OutputEncoding = [Text.Encoding]::GetEncoding(936)
$raw = ipconfig                       # 老工具在 GBK 控制台下才肯输出中文
[Console]::OutputEncoding = $old
$raw                                  # 以 UTF-8 送给客户端
```

### 8. 一句话判断远程会话是不是管理员

```bash
msh "net session >nul 2>&1 && echo ADMIN || echo NOT-ADMIN"
```

要更细就查完整性级别：`whoami /groups` 里的 `S-1-16-12288`（High）表示已提权，`S-1-16-8192`（Medium）表示普通权限。

### 9. 取「最新版」下载地址

Release 资产名带版本号（`MiniSSHServer-v1.3.0-windows-amd64.zip`），没有固定链接。先从跳转里拿 tag：

```bash
TAG=$(curl -sI https://github.com/jiqing112/minissh-gui-go/releases/latest | grep -i '^location:' | sed 's#.*/tag/##' | tr -d '\r\n')
curl -L -o MiniSSHServer.zip "https://github.com/jiqing112/minissh-gui-go/releases/download/$TAG/MiniSSHServer-$TAG-windows-amd64.zip"
# 发布件没有签名。用当前工作流发布的版本旁边有一个 .zip.sha256 (格式同 sha256sum), v1.3.0 及更早的发布没有这个文件
curl -L -o MiniSSHServer.zip.sha256 "https://github.com/jiqing112/minissh-gui-go/releases/download/$TAG/MiniSSHServer-$TAG-windows-amd64.zip.sha256" && sha256sum -c MiniSSHServer.zip.sha256
```

### 10. 排障入口

```bash
msh "type %TEMP%\minissh_debug.log"       # 启动参数、读了哪份配置、是否提权、监听是否成功、协议层面的连接失败
```

GUI「日志」栏会实时显示登录、密码错误与锁定（`…连续密码错误达到 5 次，锁定 60 秒`、`…处于锁定期，还需等待 42 秒`）、每条执行过的命令和 SFTP 会话——让机器旁边的人看一眼，比什么都快。

### 11. 给远程程序传参数和数据

把配置、JSON 这类**数据**交给远程程序时，不要拼进参数。数据里有中文、空格、引号时，从客户端到程序之间要过好几层各自独立的引号规则（客户端 shell → cmd → PowerShell → 程序自己解析命令行），任何一层写错，内容都会悄悄变样，而且不报错。按稳妥程度排：

**① 文件 + stdin 重定向（首选）。** SFTP 把文件传上去，exec 里用 cmd 的 `<` 交给程序。文件里的字节一个不动地成为程序的 stdin：`& | ^ % < >`、中文、引号全都原样。

```bash
cat > xfer.txt <<'EOF'
put newapi.json /C:/cfg/newapi.json
EOF
psftp -batch -hostkey "$MSH_FP" -P "$MSH_PORT" -l "$MSH_USER" -pw "$MSH_PASS" "$MSH_HOST" -b xfer.txt
msh '"C:\Program Files (x86)\MyApp\app.exe" profile save - < C:\cfg\newapi.json'
```

文件要存成**不带 BOM** 的 UTF-8：文件带 BOM 时 BOM 也会原样进入 stdin，很多 JSON 解析器不认它。

**② 直接调用，参数自己包好引号。** 适合短而简单的参数：程序路径和每个参数都用双引号包住，参数里面的双引号写成 `\"`。

```bash
msh '"C:\Program Files (x86)\MyApp\app.exe" profile save --json "{\"name\":\"NewAPI 中转站\"}"'
```

数据里出现下面任何一种，就不要当参数传，改走 ①：

- `& | < >`：cmd 把它当成自己的符号，命令在这里被截断
- `^`：被 cmd 吃掉；`%…%`：被 cmd 展开成环境变量
- 反斜杠紧挨着引号（比如以 `\` 结尾的路径 `{"dir":"C:\\"}`）：Windows 程序解析参数时，引号前的反斜杠要翻倍才算数，简单替换会把它变成 `C:\"`
- 换行：exec 命令不能有换行

**③ 在 PowerShell 脚本里（脚本通道）：数据走管道。** 包装已经把编码设成不带 BOM 的 UTF-8，中文原样到达：

```powershell
Get-Content -Raw -Encoding UTF8 'C:\cfg\newapi.json' | & 'C:\Program Files (x86)\MyApp\app.exe' profile save -
exit $LASTEXITCODE
```

`-Encoding UTF8` 不能省：PowerShell 5.1 读不带 BOM 的文件默认按系统代码页（中文 Windows 是 GBK），中文会乱码。

**在 PowerShell 里不要把这类数据当参数传。** Windows PowerShell 5.1 交给 exe 的参数不保证原样（实测，`$json` 的值是 `{"name":"NewAPI 中转站"}`）：

| 脚本里的写法 | 程序收到的参数 |
| --- | --- |
| `& $exe save --json $json` | `{name:NewAPI 中转站}` —— 引号全丢，程序报 `key must be a string` |
| `& $exe save --json ($json -replace '"','\"')` | 在空格处被拆成 `{"name":"NewAPI` 和 `中转站"}` 两个参数 |
| 给上一行的结果再包一层双引号 | 同样在空格处被拆开 |
| `& $exe --% save --json "{\"name\":\"NewAPI x\"}"` | `{"name":"NewAPI x"}` —— `--%` 之后 PowerShell 不再插手，按 ② 的写法写 |

规律：不带空格的参数原样交给程序，程序自己解析命令行时把引号吃掉（`{"a":"b"}` 变成 `{a:b}`）；带空格而里面没有 `\"` 时 PowerShell 替它加一对引号，引号同样丢失；里面一有 `\"` PowerShell 就不再加引号，参数被拆开。所以在 PowerShell 里，参数必须当参数传就用 `--%`，数据走 stdin。

**在 exec 里经 `powershell -Command "…"` 用管道时**，脚本通道的包装帮不上忙，要自己设两个编码——只设 `$OutputEncoding` 的话，控制台代码页是 65001 时数据开头会多出 3 个 BOM 字节：

```bash
msh 'powershell -NoProfile -Command "$OutputEncoding = New-Object System.Text.UTF8Encoding($false); [Console]::InputEncoding = $OutputEncoding; Get-Content -Raw -Encoding UTF8 C:\cfg\newapi.json | & C:\Tools\app.exe profile save -"'
```

别把 JSON 本身塞进 `-Command "…"`：那是 cmd、PowerShell、程序三层引号套在一起。`-EncodedCommand` 只是把脚本换成了 base64，程序传参这一层的规矩一点没变——多行脚本走脚本通道（[3.2](#32-脚本通道)）。

---

## 六、已知坑速查表

| # | 现象 | 原因 | 对策 |
| --- | --- | --- | --- |
| 1 | **（旧版 exe）**`powershell -Command "…"` 只把命令原样打印一遍，exit=0 | v1.2.5 及更早把命令转义后才交给 cmd，内层双引号成了字面量 | 升级到 v1.3.0；暂时升级不了就去掉双引号、PowerShell 字符串用单引号，或改走一行式 |
| 2 | **（旧版 exe）**`ssh -T host < a.ps1`：多行代码块之后的内容全没跑，exit=0 | v1.2.5 及更早的 stdin 脚本通道逐行执行，跨行语句不完整 | 升级到 v1.3.0；或用 [4.3 的一行式](#43-一行式-stdin任意长度兼容旧版-exe) |
| 3 | exec / `-EncodedCommand` / `-File` 里脚本明明出错了，退出码还是 0 | PowerShell 的非终止错误不改退出码 | 走脚本通道（出错自动返回 1）；或在脚本里显式 `exit` |
| 4 | `catch { Write-Error $_; exit 1 }` 里 `exit` 没执行 | `Stop` 模式下 `Write-Error` 自己又抛错 | catch 里改用 `[Console]::Error.WriteLine()` |
| 5 | 中文乱码 | 输出默认 GBK；无 BOM 的 .ps1 按 GBK 读 | [五.7](#7-中文输出三招)；上传的 .ps1 存成带 BOM 的 UTF-8；脚本通道不受影响 |
| 6 | stderr 是一大段 `#< CLIXML …` | PowerShell 在非控制台环境把错误序列化成 XML | 只解析 stdout；报错自己输出；脚本通道没有这个问题 |
| 7 | 读 stdin 的命令（`findstr x`、`more`、`set /p`）卡住不返回 | exec 把 stdin 转发给命令，客户端不发 EOF 它就一直等 | OpenSSH / plink 把本地 stdin 接 `< /dev/null`；paramiko 调用后立刻 `shutdown_write()` |
| 8 | 远程命令早已结束，ssh / plink 却迟迟不退出 | SSH 客户端会等本地 stdin 关闭，与服务端无关 | 同上；Python 里用 `subprocess.run(..., stdin=subprocess.DEVNULL)` |
| 9 | SFTP 里 `cd C:/Windows` 报 `stat remote: Failure` | 不以 `/` 开头的路径被当成相对路径 | 绝对路径一律写 `/C:/Windows` |
| 10 | psftp / plink 第一次连接永久卡住 | 在交互式等待「是否信任此主机密钥」 | 永远带 `-batch` 和 `-hostkey <指纹>` |
| 11 | plink 把脚本「敲」进了 cmd，还丢了换行 | plink 不带命令时默认申请 PTY | 加 `-T`，或把命令写成 `minissh-script` |
| 12 | 断开连接后远程命令还在跑 | 设计如此，且无法发信号取消 | 长任务先分离再轮询；每条命令自己加超时 |
| 13 | 临时用 `-port` 改了端口，之后一直是这个端口 | 启动参数会被写回 ini | 改完记得改回去，或直接改 ini |
| 14 | 远程改了 ini 却不生效，甚至被改回去 | ini 只在进程启动时读取；界面保存时会用界面值覆盖 | 用 [五.3](#3-远程改配置并自重启换端口--换密码--升级-exe-而不失联) 的方式重启 |
| 15 | 非管理员会话里 `schtasks /SC ONLOGON` 报「拒绝访问」 | 创建登录触发任务需要管理员 | 用 HKCU Run 键或启动文件夹，见 [八.3](#3-开机自启) |
| 16 | `timeout /t 10` 瞬间返回 | stdin 被重定向时它直接退出 | `ping -n 11 127.0.0.1 >nul` 或 `Start-Sleep 10` |
| 17 | **（旧版 exe）**`findstr /C:"a b"` 之类带引号的参数匹配不到 | 同 #1，引号成了字面量 | 升级到 v1.3.0；或搜索词不含空格时不要加引号 |
| 18 | `dir C:/Windows` 报 `Parameter format not correct` | cmd 自带工具不认正斜杠路径 | cmd 工具的路径用反斜杠；PowerShell 两种都认 |
| 19 | 换端口后 OpenSSH 报 `Host key verification failed` | known_hosts 按 `[主机]:端口` 记录 | 新端口重新信任一次，或 `-o StrictHostKeyChecking=accept-new` |
| 20 | 命令超过 ~8191 字符，输出「命令行太长。」且 exit=1 | cmd.exe 的单行上限 | 脚本通道 / SFTP |
| 21 | exec 返回 1，stderr：`minissh: exec 命令里不能有换行…` | exec 是单行的 cmd 命令行，换行之后的内容 cmd 根本不会执行 | 多行内容走脚本通道：`ssh -T 主机 < a.ps1` / `minissh-script` |
| 22 | 脚本通道返回 1，stderr：`minissh: 脚本不能以 param() 或 using 语句开头…` | 服务端要把脚本包进 `try { }`，包装代码必须排在最前面，而这两者只能是脚本的第一条语句 | 去掉 `param` 块，把值直接写进脚本 |
| 23 | 密码明明正确，却 `Permission denied`；界面日志写着「处于锁定期，还需等待 N 秒」 | 登录保护：同一来源连续 `maxfail` 次密码错误后被锁定 `locktime` 秒 | 等锁定期过去；查日志里的来源和客户端有没有在后台反复试错。经 frp 等本地隧道接入时所有客户端共用一个来源，可把 `maxfail` 调大或设 0 |
| 24 | paramiko 密码正确也报 `Authentication failed: transport shut down or saw EOF`（本机 `~/.ssh` 有密钥或开着 ssh-agent 时） | paramiko 默认先把本机密钥逐个试一遍，每换一种认证方式会重发一次服务请求，服务端据此断开连接 | `connect(..., look_for_keys=False, allow_agent=False)`；同一条连接上不要反复调用 `transport.auth_*()` |
| 25 | exec 命令里含 `__UNITERM`，什么都没执行就返回 0 | 被当成终端集成探测吸收了（只认 256 字符以内的短命令） | 换个写法，别在短命令里带这个字样 |
| 26 | 点了「停止服务」或「保存并重启服务」，客户端全都报连接断开 | 停止 = 断开所有已登录的连接；exec 启动的进程不受影响 | 重启前先停掉客户端，或改用重连 |
| 27 | ssh-agent 里带了好几把钥匙，登录慢了零点几秒 | 排在前面、不在授权名单里的钥匙每把拖慢 0.25 秒 | 正常现象；介意就用 `-o IdentitiesOnly=yes -i 那一把` |
| 28 | PowerShell 里 `& app.exe save --json $json`，程序报 `key must be a string`；改成 `($json -replace '"','\"')` 后 JSON 又在空格处被截断 | PowerShell 5.1 交给 exe 的参数不保证原样：引号被吃掉，或者参数被拆开 | 数据走 stdin（管道或 `<` 重定向）；必须当参数就用 `--%`，见 [五.11](#11-给远程程序传参数和数据) |
| 29 | 经管道喂给程序的中文名变成 `???`；或者数据开头多了 3 个不可见字节，JSON 解析器报错 | PowerShell 5.1 的 `$OutputEncoding` 默认是 ASCII；控制台代码页是 65001 时 `[Console]::InputEncoding` 自带 BOM | 脚本通道已处理好；在 exec 的 `powershell -Command` 里自己把两个编码都设成不带 BOM 的 UTF-8，见 [五.11](#11-给远程程序传参数和数据) |
| 30 | exec 直接调用 `"C:\Program Files (x86)\app.exe" … "{\"k\":\"v\"}"` 报 `'C:\Program' 不是内部或外部命令`（v1.3.0 的 exe） | 命令以引号开头且引号不止两个时，`cmd /C` 把首尾引号剥掉，带空格的路径断开 | 升级到 v1.3.0 之后的版本；或命令外面自己包一层 `cmd /S /C "<原命令>"`（升级后照样可用） |
| 31 | 当参数传的 JSON 里有 `&`、`\|`、`<`、`>`：命令在这里断开；有 `^`、`%…%`：字符被吃掉或被展开 | exec 命令行由 cmd 解析，参数里写成 `\"` 的引号照样让 cmd 翻转引号状态 | 数据走 stdin，见 [五.11](#11-给远程程序传参数和数据) |
| 32 | `Get-Content` 读 SFTP 上传的 JSON，中文乱码，再喂给程序就错了 | PowerShell 5.1 读不带 BOM 的文件默认按系统代码页（GBK） | `Get-Content -Raw -Encoding UTF8` |

### 版本差异

目标机器上如果是 **v1.3.0 的 exe**（本文描述的是 v1.3.0 之后的代码），下面这些地方和本文不一样：

- 「停止服务」只关监听端口，已经登录的连接和会话照常可用。
- 交互终端：窗口大小变化不生效；终端开着时服务端不处理任何请求，一条会话攒到 17 条请求整条连接就卡死；客户端断开后终端里的进程永久残留；最后一段输出偶尔丢失。
- 「公钥登录成功」在签名验证之前就写进日志，拿着公钥、没有私钥也能让日志里出现登录成功。
- 界面日志写满 30000 字符后不再更新；登录名原样写进日志，不登录也能伪造出一行带时间戳的假日志。
- 未认证的连接没有握手时限，数量也不限。
- IPv6 地址逐个计数，换个地址就绕过锁定。
- `mini_ssh_host_key.pem` 损坏时被悄悄换成一把新钥匙，所有客户端都会报主机密钥已变更。
- `admin=1` 时自动监听被强制打开；以管理员身份启动过一次，自动提权就被打开。
- 「保存并重启服务」会先停掉正在跑的服务再校验。
- `cmd` 按 exe 所在目录、当前目录、PATH 的顺序查找。
- exec 的命令原样接在 `cmd /C` 后面：命令以引号开头且引号不止两个时（`"C:\Program Files (x86)\app.exe" save --json "{\"k\":\"v\"}"`），首尾引号被 cmd 剥掉，带空格的程序路径断开。不升级的话把命令写成 `cmd /S /C "<原命令>"`（v1.3.0 之后照样可用）。
- 带终端的 exec（`ssh -t 主机 命令`）命令里有换行时只执行第一行，退出码 0（不带终端的 exec 会拒绝）。
- 脚本通道里往原生程序（exe）的管道输入默认是 ASCII：`$json | app.exe -` 里的中文变成 `?`。不升级的话在脚本开头自己写 `$OutputEncoding = New-Object System.Text.UTF8Encoding($false); [Console]::InputEncoding = $OutputEncoding`。

最省事的区分方法：`msh '"C:\Windows\System32\cmd.exe" /C "echo v"'` 输出 `v` 的是 v1.3.0 之后；v1.3.0 报「目录名称无效。」、退出码 1（cmd 这一侧已实测；v1.3.0 的服务端只是把命令原样接在 `cmd /C` 后面）。用 `ssh -t` 连上后拖动窗口改变大小，终端内容跟着重排的也是 v1.3.0 之后（回环测试验证了 `window-change` 之后终端里的程序看到的宽度随之改变；真实窗口上的重排效果尚未实测）。机器旁有人时，点「停止服务」后已登录的客户端立刻断开，也是 v1.3.0 之后。

目标机器上如果是 **v1.2.5 的 exe**（升级到 v1.3.0 即消失），下面这些地方和本文不一样：

- exec 命令里的双引号不生效：`powershell -Command "…"` 只把命令原样打印一遍，exit=0。
- 带空格的 exec 命令输出末尾多一个 `"`；`dir C:\` 这类结尾反斜杠的命令报「文件名、目录名或卷标语法不正确」。
- 多行的 exec 命令**只执行第一行，其余静默丢弃**，exit=0。
- `ssh -T host < a.ps1` 是逐行执行的：跨行的代码块被静默丢弃，exit=0（要用 [4.3 的一行式](#43-一行式-stdin任意长度兼容旧版-exe)）。
- 没有登录保护。
- 含 `__UNITERM` 的 exec 命令不执行，而且会话一直挂着不返回。

**v1.2.4 及更早**另有：`scp` 传得成功但退出码为 1；`--port` 双横线参数被 ini 覆盖；exec 不转发 stdin；`ssh -tt` 下非 0 退出码一律变成 1；stdin 脚本通道的 stdout 开头可能多一段 PSReadLine 警告。

exe 没有版本号可查，用行为探测最省事：

```bash
msh "cmd /C echo v"                      # 输出 v   = v1.3.0 及以后；输出 v"（多一个引号）= v1.2.5 / v1.2.4
ssh -tt -p 58022 user@host "cmd /C exit 3"; echo "exit=$?"     # 3 = v1.2.5 及以后；1 = v1.2.4 及更早
```

---

## 七、文件、配置与启动参数

exe 同目录下：

```text
MiniSSHServer.exe           主程序，单文件
mini_ssh_config.ini         port / user / pass / autostart / admin / maxfail / locktime
mini_ssh_host_key.pem       服务端 ed25519 主机密钥，首次运行自动生成
mini_ssh_authorized_keys    公钥登录授权，每行一个 OpenSSH 公钥，支持 # 注释
```

```ini
port=58022
user=minissh-pc001
pass=xxxxxxxxxxxxxxxx
autostart=1                 ; 1 = 程序打开即自动开始监听
admin=0                     ; 1 = 启动时请求管理员权限
maxfail=5                   ; 登录保护：同一来源连续密码错误多少次后锁定；0 = 不限制
locktime=60                 ; 锁定时长（秒）
```

- `user` 留空 = 任意用户名都可登录（只验密码）。`pass` 为空则拒绝启动服务。`user` / `pass` 首尾不能有空白字符，也不能有换行（ini 存不住这样的值），否则服务拒绝启动并提示。
- `mini_ssh_config.ini` 和 `mini_ssh_host_key.pem` 都是明文。注意 Windows 上程序写入的文件权限位（0644 / 0600）不构成访问控制，实际保护取决于 exe 所在目录的 ACL：把 exe 放在只有自己能读的目录（比如自己的用户目录），不要放共享目录或别人可写的目录。
- `mini_ssh_host_key.pem` 损坏或不是一把能用的私钥时，服务拒绝启动并在弹窗里说明原因（删掉它再启动即可重新生成），不会悄悄换一把新的。
- `autostart=0` 时打开程序不会监听，需点「启动服务」或用 `-autostart` 参数。
- `admin=1`：启动时若未提权，会通过 UAC 重新拉起自己。机器旁没人点「是」时会回退为普通权限继续运行，并取消管理员勾选（不把 `admin` 存成 1），下次打开不会再弹 UAC；命令是否真的带管理员权限请用 [五.8](#8-一句话判断远程会话是不是管理员) 判断。提权后的实例和平时一样读 ini 里的 `autostart`，所以 `admin=1` 和 `autostart=0` 可以同时成立；以管理员身份直接启动程序（右键「以管理员身份运行」）不会打开这个选项。
- 「保存并重启服务」先校验再重启：密码为空或端口不对时直接提示，正在跑的服务不动。重启会断开所有现有连接。关闭窗口保存配置时也是同一套校验：设置不合法会提示，可以留下修改，或不保存直接关闭。
- **登录保护（`maxfail` / `locktime`，v1.3.0 起，界面上是「登录保护」一行）**：同一来源 IP 连续 `maxfail` 次密码错误后，`locktime` 秒内拒绝该来源的密码登录——密码正确也拒。登录成功清零计数；锁定期间再错不延长锁定；启用后每次密码错误都会拖慢 1 秒。**只针对密码**：公钥登录不计数、也不受锁定影响，客户端「先逐把试本机密钥再输密码」不会把自己锁住（未授权的公钥每次失败拖慢 0.25 秒）。IPv6 地址按整个 /64 算一个来源。改完要点「保存并重启服务」才生效。
- 经 frp 等本地隧道接入时，服务端看到的来源都是 `127.0.0.1`，**所有客户端共用一个计数**：公网上的扫描器连试 5 次会把你一起锁 60 秒。介意的话把 `maxfail` 调大，或设 0 关闭。

启动参数：

```text
MiniSSHServer.exe -port 2222 -user NAME -pass PW -autostart
```

参数优先于 ini，但会被写回 ini（`-port` 与 `--port` 两种写法都认）。全部可省略；首次运行不带任何参数即可。注意进程命令行对本机所有用户可见（任务管理器等都能读到），敏感的密码建议让程序自动生成并存进 ini，而不是用 `-pass` 显式传。

---

## 八、部署与暴露面

### 1. 获取与运行

从 [Releases](https://github.com/jiqing112/minissh-gui-go/releases/latest) 下载 zip，解压，双击 `MiniSSHServer.exe`。首次运行自动生成账号密码并开始监听。凭据在界面上或 `mini_ssh_config.ini` 里。

要让目标机器自己下载（在它的 Windows PowerShell 5.1 里执行）：

```powershell
$tag = (Invoke-WebRequest -UseBasicParsing 'https://github.com/jiqing112/minissh-gui-go/releases/latest').BaseResponse.ResponseUri.Segments[-1]
Invoke-WebRequest -UseBasicParsing "https://github.com/jiqing112/minissh-gui-go/releases/download/$tag/MiniSSHServer-$tag-windows-amd64.zip" -OutFile "$env:TEMP\MiniSSHServer.zip"
Expand-Archive "$env:TEMP\MiniSSHServer.zip" 'C:\MiniSSH'; Start-Process 'C:\MiniSSH\MiniSSHServer.exe'
```

### 2. 让远端连得到

MiniSSHServer 本身不自带穿透，也不自动添加防火墙规则。三种常见接法（本节为标准 frp / Windows / OpenSSH 写法）：

**frp 等反向隧道**（推荐，机器无需公网 IP）。目标机器上 frpc.toml：

```toml
serverAddr = "your-vps-ip"
serverPort = 7000
auth.method = "token"
auth.token = "your-token"

[[proxies]]
name = "ssh-pc001"        # 每台机器唯一
type = "tcp"
localIP = "127.0.0.1"
localPort = 58022         # = ini 里的 port
remotePort = 16001        # VPS 上的端口，每台机器唯一
```

frpc 连的是本机回环地址，不受 Windows 防火墙影响；之后连 `your-vps-ip:16001` 即可。注意这种接法下服务端看到的来源 IP 都是 `127.0.0.1`，[登录保护](#七文件配置与启动参数)会变成全局计数，按那一节的说明决定 `maxfail` 怎么设。

**局域网 / 公网直连**。需在目标机器放行端口（管理员 PowerShell）：

```powershell
New-NetFirewallRule -DisplayName 'MiniSSH' -Direction Inbound -Protocol TCP -LocalPort 58022 -Action Allow
```

**用标准 OpenSSH 做跳板**。MiniSSHServer 不支持端口转发，但目标机器上的 OpenSSH *客户端* 可以：`ssh -N -R 127.0.0.1:16001:127.0.0.1:58022 user@vps`，然后从 VPS 本机连 `127.0.0.1:16001`。

### 3. 开机自启

程序不是服务，随用户登录启动。非管理员可用的两种方式（都通过 `mshps` 投递）：

```powershell
$d = 'C:\MiniSSH'
# ① 当前用户 Run 注册表键（首选，实测可用）
New-ItemProperty -Path 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Run' -Name MiniSSH -Value ('"{0}" -autostart' -f "$d\MiniSSHServer.exe") -PropertyType String -Force | Out-Null

# ② 当前用户的「启动」文件夹放一个 .bat（备选；部分安全软件会拦截向启动目录写入脚本）
$bat = "@echo off`r`nstart """" ""$d\MiniSSHServer.exe"" -autostart"
Set-Content -Path (Join-Path ([Environment]::GetFolderPath('Startup')) 'MiniSSH.bat') -Value $bat
```

管理员会话下也可以用计划任务：`schtasks /Create /TN MiniSSH /SC ONLOGON /TR "C:\MiniSSH\MiniSSHServer.exe -autostart" /F`。要求管理员权限时，在 exe 上右键 → 属性 → 兼容性 → 以管理员身份运行，或勾选界面上的管理员选项。

---

## 九、客户端代码片段

### plink / psftp（命令行）

```bash
plink -batch -hostkey "$MSH_FP" -P 58022 -l minissh-pc001 -pw PASS 10.0.0.5 "hostname" < /dev/null
# -batch：不弹任何交互提示；-hostkey：固定指纹，不匹配立即失败（退出码 1）而不是卡住
# < /dev/null：不让调用方的 stdin 卡住客户端（见坑表）
```

```bash
# psftp 批量传文件：远端绝对路径写 /C:/...，本地路径用 Windows 格式
cat > xfer.txt <<'EOF'
cd /C:/Users/Public
put tool.zip
get log.txt
EOF
psftp -batch -hostkey "$MSH_FP" -P 58022 -l minissh-pc001 -pw PASS 10.0.0.5 -b xfer.txt
```

### OpenSSH

```bash
sftp -b - -P 58022 -i key minissh-pc001@10.0.0.5 <<'EOF'
put tool.zip /C:/Users/Public/tool.zip
EOF
```

### paramiko（Python）

```python
import io, paramiko


class MiniSSH:
    def __init__(self, host, port, user, pw):
        self.c = paramiko.SSHClient()
        self.c.set_missing_host_key_policy(paramiko.AutoAddPolicy())   # 固定部署请改为 RejectPolicy + load_host_keys
        # look_for_keys / allow_agent 必须关掉，否则密码正确也可能登录失败（见坑表 #24）
        self.c.connect(host, port=port, username=user, password=pw, look_for_keys=False, allow_agent=False)

    def exec(self, command, timeout=60):
        """exec 通道：一行 cmd 命令，双引号照常，不能有换行。返回 (stdout: bytes, stderr: str, exit_code)。
        stdout 是系统代码页（GBK），需要时自己 decode('gbk')。"""
        _, out, err = self.c.exec_command(command, timeout=timeout)
        out.channel.shutdown_write()   # 关闭 stdin：exec 会把 stdin 转发给命令，不关的话读 stdin 的命令会一直等
        o, e = out.read(), err.read()
        return o, e.decode('utf-8', 'replace'), out.channel.recv_exit_status()

    def run(self, script, timeout=60):
        """脚本通道（v1.3.0+）：整段 PowerShell 脚本，可多行、含中文和任意引号。
        exit N → N；出错 → 1（stderr 有一行 'ERR: …'）；正常跑完 → 0。stdout 是 UTF-8。"""
        stdin, out, err = self.c.exec_command("minissh-script", timeout=timeout)
        stdin.channel.sendall(script.encode('utf-8'))
        stdin.channel.shutdown_write()   # EOF：服务端收到才开始执行
        o, e = out.read(), err.read()
        return o, e.decode('utf-8', 'replace'), out.channel.recv_exit_status()

    def run_long(self, script, remote='/C:/Users/Public/task.ps1', timeout=60):
        """要反复执行的脚本：SFTP 上传（带 UTF-8 BOM）后用 -File 执行。remote 用 /C:/... 形式。"""
        self.c.open_sftp().putfo(io.BytesIO(b'\xef\xbb\xbf' + script.encode('utf-8')), remote)
        win = remote[1:].replace('/', '\\')
        return self.exec(f'powershell -NoProfile -NonInteractive -ExecutionPolicy Bypass -File {win}', timeout)
```

```python
m = MiniSSH('10.0.0.5', 58022, 'minissh-pc001', 'PASS')
out, err, code = m.run("'共 ' + (Get-ChildItem C:\\Windows).Count + ' 个'\nexit 3\n")
print(code, out.decode())          # 3 共 xxx 个；stdout 是 UTF-8
```

服务器是 v1.2.5 及更早时没有脚本通道，改用 [4.1](#41--encodedcommand脚本--约-2900-字符兼容旧版-exe) 的 `-EncodedCommand`：把脚本套进 `$ErrorActionPreference = 'Stop'; [Console]::OutputEncoding = [Text.Encoding]::UTF8; try { <脚本> exit 0 } catch { [Console]::Error.WriteLine('ERR: ' + $_); exit 1 }`，编码成 UTF-16LE + base64 后交给 `exec`。

SFTP 的绝对路径同样写 `/C:/...`；`sftp.stat('C:/Windows')` 这种带盘符的写法有时能过、有时不能，别依赖。

---

## 十、安全须知

- **密码即完全控制权**：拿到密码 = 以启动程序的那个 Windows 账号的身份执行任意命令，还是带桌面的那种。`mini_ssh_config.ini` 明文保存，注意保管。
- 登录保护只管密码：同一来源连续 5 次密码错误锁定 60 秒（可调，见 [七](#七文件配置与启动参数)；IPv6 按整个 /64 算一个来源），能拖慢在线猜密码，但挡不住端口扫描，也没有 IP 白名单和审计。**务必放在隧道 / VPN / 防火墙之后**，不要把端口裸露在公网。
- 未认证的连接握手最多活 2 分钟，同时进行的握手最多 64 个；已登录的连接没有数量和时长限制。
- 「停止服务」和「保存并重启服务」会断开所有已登录的连接；exec 启动的进程不受影响（[五.2](#2-长任务客户端断开不会杀远程进程)），要停掉它们得自己处理。
- 勾选「以管理员身份运行」后，远程命令等同于管理员权限。
- GUI 日志会显示执行过的完整命令，别把机密写进命令行。日志只在界面上，保留最近约 64 KB，不落盘。
- `mini_ssh_host_key.pem` 是服务端身份，泄露后别人可以伪造你的机器；公开仓库、截图里不要带它。
- 服务端启动 `cmd`、`powershell`、记事本一律用 `System32` 下的绝对路径，不从 PATH、exe 所在目录或当前目录找，放在这些地方的同名程序不会被执行。
- 未签名的 Go 程序可能被杀毒软件误报，加信任即可。

---

## 十一、从源码构建

Go 1.26+，Windows，无需 CGO：

```bash
git clone https://github.com/jiqing112/minissh-gui-go.git
cd minissh-gui-go
go mod tidy -diff   # 没有输出 = go.mod / go.sum 是整洁的
go vet ./...
go test ./...       # 单元测试 + 在 127.0.0.1 临时端口上起真实服务端的回环测试 (会启动 cmd、PowerShell、ConPTY)
go build -trimpath -ldflags "-H windowsgui -s -w" -o MiniSSHServer.exe .
```

图标和清单已编译进仓库里的 `rsrc.syso`，`go build` 直接可用。推送 `v*` 标签 → GitHub Actions 跑格式检查、`go mod tidy`、vet、test、构建（govulncheck 只提醒，不卡构建），发布 `MiniSSHServer-<tag>-windows-amd64.zip` 和它的 `.sha256`。给改代码的 AI 看的说明在 [AGENTS.md](AGENTS.md)。

## License

[MIT](LICENSE)
