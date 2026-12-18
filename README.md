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

把单个 `MiniSSHServer.exe`（8.8 MB，零依赖，免安装）放到任意 Windows 机器上运行，AI 或脚本就能通过标准 SSH 协议在那台机器上执行命令、跑 PowerShell、传文件，并按退出码判断结果。

> GUI：[lxn/walk](https://github.com/lxn/walk)（纯 Go Win32，无 CGO）；
> SSH/SFTP：[golang.org/x/crypto](https://github.com/golang.org/x/crypto) 与 [pkg/sftp](https://github.com/pkg/sftp)。

| 运行中 | 已停止 |
| --- | --- |
| <img src="screenshots/gui-running.png" alt="运行中"> | <img src="screenshots/gui-stopped.png" alt="已停止"> |

## 定位说明：这是给 AI 用的，不是给人用的

交互式登录体验**有意不做重点**。AI Agent 的标准用法是 exec 模式：每次连接执行一条命令、拿输出和退出码、断开——稳定、可解析、无状态残留。

附带交互 shell（默认 cmd，回显与提示符由 Windows 控制台保证；可随时输入 `powershell` 进入 PowerShell）：中文输出为 UTF-8，**客户端会话编码需设置为 UTF-8** 否则中文乱码。终端 shell 集成探测（UniTerm/WindTerm 的 `__UNITERM` 类探测）会被静默吸收。它的编码、回显和退出码语义见 [3.3](#33-交互终端)。

**本文的服务端行为和脚本投递技巧，都在 Windows 10 + Windows PowerShell 5.1 上用 OpenSSH 10、plink 0.85、paramiko 5.1 实测过**（仅 [八.2](#2-让远端连得到) 的防火墙 / 跳板命令属标准写法，未逐条实跑）。照抄即可，不需要再摸索。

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
| 输出编码 | exec 与脚本通道 = 系统 OEM 代码页（中文 Windows 是 GBK）；交互终端 = UTF-8 |
| 调试日志 | `%TEMP%\minissh_debug.log`（不含密码）；GUI 的「日志」栏会显示每条被执行的命令 |

### 三条黄金法则

1. **exec 命令里不要出现双引号 `"`。** 它们不会按你预期的方式到达 PowerShell 或 cmd，最坏的情况是命令被当成字符串原样打印、退出码还是 0。PowerShell 字符串用单引号。
2. **复杂脚本一律 base64 投递**（`-EncodedCommand` 或「一行式」），不要在引号转义上浪费时间。
3. **退出码只信显式的 `exit N`，结果用标记行从 stdout 里取。** stderr 可能是 CLIXML 或模块加载进度，不要拿它做判断。

### 最小连接片段（下文所有示例都基于它）

```bash
# 连接参数（按目标机器填写）
MSH_HOST=10.0.0.5; MSH_PORT=58022; MSH_USER=minissh-pc001; MSH_PASS='xxxxxxxxxxxxxxxx'
MSH_FP='SHA256:xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx'   # 服务端指纹，取法见下

# ① 单命令（exec 通道）
msh() { plink -batch -hostkey "$MSH_FP" -P "$MSH_PORT" -l "$MSH_USER" -pw "$MSH_PASS" "$MSH_HOST" "$@"; }

# ② 把本地 .ps1 整段送到远端执行（一行式，不限长度）
#    退出码 = 脚本里的 exit N；脚本抛错 = 1（stderr 里有一行 ERR: …）；正常跑完 = 0
mshps() {
  local b64; b64=$(base64 < "$1" | tr -d '\n')
  printf '%s\n' "\$ErrorActionPreference='Stop'; try { Invoke-Expression ([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('$b64'))); exit 0 } catch { [Console]::Error.WriteLine('ERR: ' + \$_); exit 1 }" \
  | plink -batch -T -hostkey "$MSH_FP" -P "$MSH_PORT" -l "$MSH_USER" -pw "$MSH_PASS" "$MSH_HOST"
}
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

没有 plink 时把 `plink -batch -hostkey … -P … -l … -pw …` 换成 `ssh -p "$MSH_PORT" -i key "$MSH_USER@$MSH_HOST"` 即可（OpenSSH 的密码登录需要 TTY，Agent 请先按 [五.4](#五奇技淫巧) 配好公钥）。

`msh` 会把调用方的 stdin 传给远程命令。如果调用方的 stdin 不会结束（某些 Agent 框架的子进程管道），命令跑完客户端也不会返回——这时写成 `msh … < /dev/null`。

---

## 二、能力矩阵

| 能力 | 状态 | 说明 |
| --- | :-: | --- |
| exec（单命令，无 PTY） | ✅ | stdout / stderr 分流，退出码原样回传 |
| 无 PTY shell（stdin 脚本） | ✅ | 服务端用 PowerShell 读 stdin 执行，见 [三](#三三种执行通道) |
| SFTP 子系统 | ✅ | 同端口同账号；WinSCP、psftp、sftp、paramiko、Go `pkg/sftp` 都能连 |
| 交互终端（PTY） | ✅ | ConPTY + cmd，UTF-8，终端尺寸实时跟随，退出码原样回传 |
| 密码 + 公钥认证 | ✅ | `mini_ssh_authorized_keys` 改完即时生效，无需重启 |
| 并发 | ✅ | 多连接、单连接多会话互不阻塞 |
| 端口转发 `-L` / `-R` / `-D` | ❌ | `direct-tcpip` 通道直接被拒绝 |
| `scp`（OpenSSH ≥ 9，SFTP 模式） | ✅ | 走 SFTP，退出码正常 |
| 旧版 scp 协议（`scp -O`） | ❌ | 服务端没有 `scp.exe` |
| exec 命令读取 stdin | ✅ | stdin 原样转发给命令，直到客户端发来 EOF |
| 信号（Ctrl-C）、`SendEnv` | ❌ | 被静默忽略 |
| Agent 转发 / X11 | ❌ | |
| 多用户 | ❌ | 全局只有一个账号 |

---

## 三、三种执行通道

同一个端口，按客户端的请求方式分出三条通道，语义完全不同：

| | **exec** | **stdin 脚本** | **交互终端** |
| --- | --- | --- | --- |
| 触发方式 | 带命令：`ssh host "cmd"` | 不带命令且不申请 PTY：`ssh -T host`、`plink -T host` | 申请了 PTY：`ssh -t`、`plink host`（不带 `-T`）、paramiko `invoke_shell()` |
| 服务端执行 | `cmd /C <命令>` | `powershell -NoProfile -NonInteractive -Command -` 读 stdin | ConPTY：`chcp 65001` + `cmd /K` |
| stdin | ✅ 转发给命令 | ✅ stdin 就是脚本 | ✅ |
| stdout / stderr | 分流 | 分流 | 合并 |
| 退出码 | 远程进程的真实退出码 | 只有显式 `exit N` 才可信，否则恒为 0 | 远程进程的真实退出码 |
| 输出编码 | OEM 代码页（GBK） | OEM 代码页（GBK） | UTF-8 |
| 长度上限 | 约 8000 字符（cmd.exe 的限制） | 无（实测单行 400 KB） | — |

### 3.1 exec

最简单也最容易被误用的通道。要点：

- 命令串交给 `cmd /C`，再由 cmd 启动真正的程序。**内层双引号会变成字面量**——`powershell -Command "Get-Date"` 到达 PowerShell 时带着引号，被当成字符串打印出来。正确写法是去掉双引号、PowerShell 字符串改单引号。
- cmd 的 `|`、`&`、`<`、`>` 会被 cmd 自己解释；确实需要给 PowerShell 传管道时用 `^|` 转义。
- 超过约 8191 字符：cmd 报「命令行太长。」，**退出码仍是 0**。
- stdin 会原样转发给命令。命令如果读 stdin，会一直等到客户端发来 EOF：OpenSSH / plink 在本地 stdin 结束时发送，paramiko 需要你调用 `shutdown_write()`。

```bash
# ✅ 单行、无双引号
msh "powershell -NoProfile -Command Get-PSDrive C ^| Select-Object Used,Free"
msh "powershell -NoProfile -Command (Get-ChildItem 'C:\Program Files').Count"
msh "cmd /C exit 3"; echo "exit=$?"          # exit=3

# ❌ 内层双引号：只会打印这串文字，exit=0
msh 'powershell -NoProfile -Command "Get-Date -Format s"'
```

### 3.2 stdin 脚本

不带命令、不申请 PTY 时，服务端启动 `powershell -NoProfile -NonInteractive -Command -`，把 stdin 的内容当脚本。exec 通道也转发 stdin，所以 `ssh host "powershell -NoProfile -NonInteractive -Command -" < a.ps1` 同样能用，语义完全一样。它是本工具最有价值的通道，但**原生语义是逐行独立执行**：

- 每个顶层语句必须**单独占一整行**。一旦出现跨行的代码块（多行 `ForEach-Object {`、多行 `try {`、多行 `if {`），脚本从那一行起**静默丢弃，退出码 0**。
- 某一行出错不会中断后面的行，退出码也不会变。
- `trap` 不生效；`$ErrorActionPreference = 'Stop'` 不会让脚本停下。

所以不要直接 `ssh host < task.ps1`，而是用 [四.3 的一行式](#43-一行式-stdin任意长度推荐用于长脚本) 包装，它会绕开以上全部问题。

### 3.3 交互终端

给人调试用，或给确实需要 TTY 的程序用。

```bash
ssh -t -p 58022 user@host            # 进入 cmd，提示符后输入 exit 断开
```

- 中文输出正常（UTF-8），输入回显由 Windows 控制台负责。
- 用脚本喂按键时**换行必须是 `\r\n`**（只有 `\n` 的行会被丢弃）。
- 退出码原样回传（v1.2.4 及更早会折叠成 0 / 1，见[版本差异](#版本差异)）。
- plink **不带命令时默认申请 PTY**（即使 stdin 是文件），所以走 stdin 脚本通道时必须加 `-T`。

---

## 四、把脚本送上远端

```text
要执行的东西
├─ 一行能写完、不含双引号 ─────────► msh "..."
├─ 脚本 ≤ 约 2900 字符 ────────────► msh "powershell ... -EncodedCommand <base64>"
├─ 更长的脚本 ─────────────────────► mshps script.ps1      （一行式）
└─ 要反复执行 / 被别的脚本调用 ─────► SFTP 上传 .ps1 + -ExecutionPolicy Bypass -File
```

### 4.1 `-EncodedCommand`（脚本 ≤ 约 2900 字符）

脚本先编码成 UTF-16LE 再 base64，字符集只剩 `A-Za-z0-9+/=`，彻底绕开 cmd 和引号。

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

### 4.3 一行式 stdin（任意长度，推荐用于长脚本）

把脚本 base64 后放进**单独一行**，让远端 PowerShell 自己解码并执行。既满足 stdin 通道「一行一个完整语句」的要求，又不受编码、引号、长度限制：

```bash
B64=$(base64 < task.ps1 | tr -d '\n')
printf '%s\n' "\$ErrorActionPreference='Stop'; try { Invoke-Expression ([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('$B64'))); exit 0 } catch { [Console]::Error.WriteLine('ERR: ' + \$_); exit 1 }" \
  | plink -batch -T -hostkey "$MSH_FP" -P "$MSH_PORT" -l "$MSH_USER" -pw "$MSH_PASS" "$MSH_HOST"
```

（`mshps` 就是这段代码的函数封装。）

| 脚本里的情况 | 结果 |
| --- | --- |
| `exit N` | 退出码 N |
| cmdlet 抛错（包装里已设 `Stop`） | 退出码 1，stderr 一行 `ERR: …`（纯文本） |
| 正常跑完 | 退出码 0 |
| 外部 exe 返回非 0（如 `schtasks` 拒绝访问） | **不算错误**，需自己检查 `$LASTEXITCODE` |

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

ini 只在进程启动时读取；而点「启动服务」「保存并重启服务」或关闭窗口时，程序会**用界面上的值覆盖 ini**。所以远程改 ini 之后必须结束进程再启动。顺序是：先派一个独立的辅助进程，让它延时杀掉当前实例、再拉起新实例：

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

stdin 脚本通道按系统代码页解码 stdin，所以**直接 `ssh -T host < 含中文的.ps1` 会乱码**；一行式和 `-EncodedCommand` 不受影响。

### 8. 一句话判断远程会话是不是管理员

```bash
msh "net session >nul 2>&1 && echo ADMIN || echo NOT-ADMIN"
```

要更细就查完整性级别：`whoami /groups` 里的 `S-1-16-12288`（High）表示已提权，`S-1-16-8192`（Medium）表示普通权限。

### 9. 取「最新版」下载地址

Release 资产名带版本号（`MiniSSHServer-v1.2.4-windows-amd64.zip`），没有固定链接。先从跳转里拿 tag：

```bash
TAG=$(curl -sI https://github.com/jiqing112/minissh-gui-go/releases/latest | grep -i '^location:' | sed 's#.*/tag/##' | tr -d '\r\n')
curl -L -o MiniSSHServer.zip "https://github.com/jiqing112/minissh-gui-go/releases/download/$TAG/MiniSSHServer-$TAG-windows-amd64.zip"
```

### 10. 排障入口

```bash
msh "type %TEMP%\minissh_debug.log"       # 启动参数、读了哪份配置、是否提权、监听是否成功
```

GUI「日志」栏会实时显示登录、每条执行过的命令和 SFTP 会话——让机器旁边的人看一眼，比什么都快。

---

## 六、已知坑速查表

| # | 现象 | 原因 | 对策 |
| --- | --- | --- | --- |
| 1 | `powershell -Command "…"` 只把命令原样打印一遍，exit=0 | 内层双引号经 `cmd /C` 后变成字面量 | 去掉双引号，PowerShell 字符串用单引号；或改走 base64 |
| 2 | `ssh -T host < a.ps1`：多行代码块之后的内容全没跑，exit=0 | stdin 脚本通道逐行执行，跨行语句不完整 | 一行式；或保证每个顶层语句独占一行 |
| 3 | 脚本明明出错了，退出码还是 0 | PowerShell 的非终止错误不改退出码；stdin 通道出错也不中断 | 用一行式的 try/catch 包装，或脚本里显式 `exit` |
| 4 | `catch { Write-Error $_; exit 1 }` 里 `exit` 没执行 | `Stop` 模式下 `Write-Error` 自己又抛错 | catch 里改用 `[Console]::Error.WriteLine()` |
| 5 | 中文乱码 | 输出默认 GBK；无 BOM 的 .ps1 按 GBK 读；stdin 脚本按 GBK 解码 | [五.7](#7-中文输出三招)；.ps1 存成带 BOM 的 UTF-8；stdin 只走一行式 |
| 6 | stderr 是一大段 `#< CLIXML …` | PowerShell 在非控制台环境把错误序列化成 XML | 只解析 stdout；报错自己输出 |
| 7 | 读 stdin 的命令（`findstr x`、`more`、`set /p`）卡住不返回 | exec 把 stdin 转发给命令，客户端不发 EOF 它就一直等 | OpenSSH / plink 把本地 stdin 接 `< /dev/null`；paramiko 调用后立刻 `shutdown_write()` |
| 8 | 远程命令早已结束，ssh / plink 却迟迟不退出 | SSH 客户端会等本地 stdin 关闭，与服务端无关 | 同上；Python 里用 `subprocess.run(..., stdin=subprocess.DEVNULL)` |
| 9 | SFTP 里 `cd C:/Windows` 报 `stat remote: Failure` | 不以 `/` 开头的路径被当成相对路径 | 绝对路径一律写 `/C:/Windows` |
| 10 | psftp / plink 第一次连接永久卡住 | 在交互式等待「是否信任此主机密钥」 | 永远带 `-batch` 和 `-hostkey <指纹>` |
| 11 | plink 把脚本「敲」进了 cmd，还丢了换行 | plink 不带命令时默认申请 PTY | stdin 通道必须 `plink -T` |
| 12 | 断开连接后远程命令还在跑 | 设计如此，且无法发信号取消 | 长任务先分离再轮询；每条命令自己加超时 |
| 13 | 临时用 `-port` 改了端口，之后一直是这个端口 | 启动参数会被写回 ini | 改完记得改回去，或直接改 ini |
| 14 | 远程改了 ini 却不生效，甚至被改回去 | ini 只在进程启动时读取；界面保存时会用界面值覆盖 | 用 [五.3](#3-远程改配置并自重启换端口--换密码--升级-exe-而不失联) 的方式重启 |
| 15 | 非管理员会话里 `schtasks /SC ONLOGON` 报「拒绝访问」 | 创建登录触发任务需要管理员 | 用 HKCU Run 键或启动文件夹，见 [八.3](#3-开机自启) |
| 16 | `timeout /t 10` 瞬间返回 | stdin 被重定向时它直接退出 | `ping -n 11 127.0.0.1 >nul` 或 `Start-Sleep 10` |
| 17 | `findstr /C:"a b"` 之类带引号的参数匹配不到 | 同 #1，引号成了字面量 | 搜索词不含空格时不要加引号；或改用 PowerShell `Select-String` |
| 18 | `dir C:/Windows` 报 `Parameter format not correct` | cmd 自带工具不认正斜杠路径 | cmd 工具的路径用反斜杠；PowerShell 两种都认 |
| 19 | 换端口后 OpenSSH 报 `Host key verification failed` | known_hosts 按 `[主机]:端口` 记录 | 新端口重新信任一次，或 `-o StrictHostKeyChecking=accept-new` |
| 20 | 命令超过 ~8191 字符，输出「命令行太长。」且 exit=0 | cmd.exe 的单行上限 | 一行式 / SFTP |

### 版本差异

目标机器上如果是 **v1.2.4 及更早的 exe**，下面这些老行为仍然存在（升级到 v1.2.5 即消失）：`scp` 传得成功但退出码为 1；`--port` 双横线参数被 ini 覆盖；exec 不转发 stdin；`ssh -tt` 下非 0 退出码一律变成 1；stdin 脚本通道的 stdout 开头可能多一段 PSReadLine 警告。exe 没有版本号可查，用行为探测最省事：`ssh -tt host "cmd /C exit 3"` 返回 3 就是新版。

---

## 七、文件、配置与启动参数

exe 同目录下：

```text
MiniSSHServer.exe           主程序，单文件
mini_ssh_config.ini         port / user / pass / autostart / admin
mini_ssh_host_key.pem       服务端 ed25519 主机密钥，首次运行自动生成
mini_ssh_authorized_keys    公钥登录授权，每行一个 OpenSSH 公钥，支持 # 注释
```

```ini
port=58022
user=minissh-pc001
pass=xxxxxxxxxxxxxxxx
autostart=1                 ; 1 = 程序打开即自动开始监听
admin=0                     ; 1 = 启动时请求管理员权限
```

- `user` 留空 = 任意用户名都可登录（只验密码）。`pass` 为空则拒绝启动服务。
- `autostart=0` 时打开程序不会监听，需点「启动服务」或用 `-autostart` 参数。
- `admin=1`：启动时若未提权，会通过 UAC 重新拉起自己。机器旁没人点「是」时会回退为普通权限继续运行；命令是否真的带管理员权限请用 [五.8](#8-一句话判断远程会话是不是管理员) 判断。

启动参数：

```text
MiniSSHServer.exe -port 2222 -user NAME -pass PW -autostart
```

参数优先于 ini，但会被写回 ini（`-port` 与 `--port` 两种写法都认）。全部可省略；首次运行不带任何参数即可。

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

frpc 连的是本机回环地址，不受 Windows 防火墙影响；之后连 `your-vps-ip:16001` 即可。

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
import base64, io, paramiko

TEMPLATE = """$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [Text.Encoding]::UTF8
try {{
{script}
exit 0
}} catch {{
[Console]::Error.WriteLine('ERR: ' + $_)
exit 1
}}"""


class MiniSSH:
    def __init__(self, host, port, user, pw):
        self.c = paramiko.SSHClient()
        self.c.set_missing_host_key_policy(paramiko.AutoAddPolicy())   # 固定部署请改为 RejectPolicy + load_host_keys
        self.c.connect(host, port=port, username=user, password=pw, look_for_keys=False, allow_agent=False)

    def exec(self, command, timeout=60):
        """exec 通道：单命令。返回 (stdout: bytes, stderr: str, exit_code)。命令里不要有双引号。"""
        _, out, err = self.c.exec_command(command, timeout=timeout)
        out.channel.shutdown_write()   # 关闭 stdin：exec 会把 stdin 转发给命令，不关的话读 stdin 的命令会一直等
        o, e = out.read(), err.read()
        return o, e.decode('utf-8', 'replace'), out.channel.recv_exit_status()

    def run(self, script, timeout=60):
        """整段 PowerShell 脚本（可多行、可含中文和任意引号，≤ 约 2900 字符）。抛错时 exit_code = 1，
        stderr 里有一行 'ERR: …'，前面可能夹着 CLIXML 噪音，用行首匹配取。"""
        b64 = base64.b64encode(TEMPLATE.format(script=script).encode('utf-16-le')).decode()
        return self.exec(f'powershell -NoProfile -NonInteractive -EncodedCommand {b64}', timeout)

    def run_long(self, script, remote='/C:/Users/Public/task.ps1', timeout=60):
        """更长的脚本：SFTP 上传（带 UTF-8 BOM）后用 -File 执行。remote 用 /C:/... 形式。"""
        self.c.open_sftp().putfo(io.BytesIO(b'\xef\xbb\xbf' + script.encode('utf-8')), remote)
        win = remote[1:].replace('/', '\\')
        return self.exec(f'powershell -NoProfile -NonInteractive -ExecutionPolicy Bypass -File {win}', timeout)
```

```python
m = MiniSSH('10.0.0.5', 58022, 'minissh-pc001', 'PASS')
out, err, code = m.run("Get-ChildItem C:\\Windows | Measure-Object | Select-Object -ExpandProperty Count\n")
print(code, out.decode())          # 0 + 数量；stdout 是 UTF-8
```

SFTP 的绝对路径同样写 `/C:/...`；`sftp.stat('C:/Windows')` 这种带盘符的写法有时能过、有时不能，别依赖。

---

## 十、安全须知

- **密码即完全控制权**：拿到密码 = 以启动程序的那个 Windows 账号的身份执行任意命令，还是带桌面的那种。`mini_ssh_config.ini` 明文保存，注意保管。
- 没有失败次数限制、没有 IP 白名单、没有审计。**务必放在隧道 / VPN / 防火墙之后**，不要把端口裸露在公网。
- 勾选「以管理员身份运行」后，远程命令等同于管理员权限。
- GUI 日志会显示执行过的完整命令，别把机密写进命令行。
- `mini_ssh_host_key.pem` 是服务端身份，泄露后别人可以伪造你的机器；公开仓库、截图里不要带它。
- 未签名的 Go 程序可能被杀毒软件误报，加信任即可。

---

## 十一、从源码构建

Go 1.26+，Windows，无需 CGO：

```bash
git clone https://github.com/jiqing112/minissh-gui-go.git
cd minissh-gui-go
go vet ./...
go build -trimpath -ldflags "-H windowsgui -s -w" -o MiniSSHServer.exe .
```

图标和清单已编译进仓库里的 `rsrc.syso`，`go build` 直接可用。推送 `v*` 标签 → GitHub Actions 自动构建，发布 `MiniSSHServer-<tag>-windows-amd64.zip`。

## License

[MIT](LICENSE)
