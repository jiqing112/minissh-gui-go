# AGENTS.md

给 AI 的两份说明：**调用 MiniSSHServer**（通过 SSH 操作一台装了它的 Windows 机器）看第一部分；**修改这个仓库**看第二部分。
完整细节、原理和更多例子在 [README.md](README.md)，两份文档的行为描述保持一致。

---

## 第一部分：调用 MiniSSHServer —— 速查卡

### 事实卡

| 项 | 值 |
| --- | --- |
| 是什么 | 单文件 Windows SSH / SFTP 服务端（`MiniSSHServer.exe`，免安装），给 AI 和脚本当运维通道 |
| 默认端口 | `58022` |
| 登录 | `password` 与 `publickey`。凭据在 exe 同目录的 `mini_ssh_config.ini`（`user` / `pass`）；公钥授权文件 `mini_ssh_authorized_keys`，改完即时生效 |
| 命令的运行身份 | **启动 exe 的那个 Windows 账号**，处在该账号的交互桌面会话里（能弹窗口）；`minissh-xxx` 只是登录名 |
| 工作目录 | 服务端的启动目录。**一律用绝对路径**，cmd 工具用反斜杠 |
| 输出编码 | exec = GBK（系统 OEM 代码页）；脚本通道 = UTF-8，报错为英文；交互终端 = UTF-8 |
| 登录保护 | 同一来源 IP 连续 5 次密码错误后锁定 60 秒（`maxfail` / `locktime`，次数填 0 = 不限制）。只管密码，公钥登录不受影响 |
| 版本 | exe 里没有版本号，用下面的探测命令区分 |

### 先探版本

```bash
plink -batch -hostkey "$MSH_FP" -P 58022 -l USER -pw PASS HOST "cmd /C echo v"
# 输出 v   → v1.3.0 及以后：按本文档使用
# 输出 v"  → v1.2.5 及更早：exec 里双引号不生效、stdin 脚本逐行执行、没有脚本通道和登录保护，见 README「版本差异」
```

### 三条黄金法则

1. **exec 命令就是一行 cmd 命令行**：照 cmd 窗口里的写法写，双引号照常；`|`、`&`、`>` 由 cmd 解释。不能有换行。
2. **多行脚本走脚本通道**：`ssh -T 主机 < a.ps1`（或把命令写成 `minissh-script` 再把脚本送进 stdin）。不要用 base64，不要拼引号。
3. **退出码直接信**，结果用标记行从 stdout 里取。

### 最小连接片段

```bash
MSH_HOST=10.0.0.5; MSH_PORT=58022; MSH_USER=minissh-pc001; MSH_PASS='…'
MSH_FP='SHA256:…'        # ssh-keyscan -p 58022 "$MSH_HOST" 2>/dev/null | ssh-keygen -lf -

msh()   { plink -batch -hostkey "$MSH_FP" -P "$MSH_PORT" -l "$MSH_USER" -pw "$MSH_PASS" "$MSH_HOST" "$@"; }
mshps() { plink -batch -T -hostkey "$MSH_FP" -P "$MSH_PORT" -l "$MSH_USER" -pw "$MSH_PASS" "$MSH_HOST" < "$1"; }

msh hostname                                  # 冒烟测试
msh 'powershell -NoProfile -Command "Get-Date -Format s"'
mshps task.ps1; echo "exit=$?"                # 多行脚本；exit N → N，出错 → 1，正常 → 0
```

paramiko（Python）：

```python
c = paramiko.SSHClient(); c.set_missing_host_key_policy(paramiko.AutoAddPolicy())
c.connect(host, port=port, username=user, password=pw, look_for_keys=False, allow_agent=False)   # 后两个参数必须写
stdin, out, err = c.exec_command("minissh-script")
stdin.channel.sendall(script.encode("utf-8")); stdin.channel.shutdown_write()                    # EOF 后才开始执行
print(out.read().decode("utf-8"), err.read().decode("utf-8"), out.channel.recv_exit_status())
```

### 脚本通道的语义

| 脚本里 | 结果 |
| --- | --- |
| `exit N` | 退出码 N |
| cmdlet 抛错、`throw`、`Write-Error`、最后一条语句失败 | 退出码 1，stderr 一行 `ERR: <英文>` |
| 语法错误 | 退出码 1，stderr 是英文解析错误 |
| 正常跑完 | 退出码 0 |

- 不能以 `param()` 或 `using` 开头（会被拒绝并说明）；要参数就把值写进脚本。
- stdin 就是脚本本身，脚本里读不到 stdin；客户端发来 EOF 才开始执行。
- 脚本落在 `%TEMP%\minissh-script-*.ps1`，跑完即删，所以 `$PSScriptRoot` 不是你的目录。

### 最常踩的坑

| 现象 | 原因 | 对策 |
| --- | --- | --- |
| 命令读 stdin（`findstr`、`more`）卡住不返回 | exec 把 stdin 转发给命令，客户端不发 EOF 它就一直等 | OpenSSH / plink 加 `< /dev/null`；paramiko 调用后立刻 `shutdown_write()` |
| paramiko 密码正确也报 `Authentication failed: transport shut down or saw EOF` | paramiko 默认先逐把试本机密钥，每换一种方式重发一次服务请求，服务端据此断开 | `look_for_keys=False, allow_agent=False` |
| 密码正确却 `Permission denied` | 登录保护：来源被锁定 | 等锁定期过去；看服务端界面日志；经 frp 等本地隧道时所有客户端共用一个来源，可调大 `maxfail` 或设 0 |
| plink 把脚本「敲」进了 cmd | plink 不带命令时默认申请 PTY | 加 `-T`，或命令写成 `minissh-script` |
| 中文乱码 | exec 输出是 GBK；上传的 .ps1 无 BOM | PowerShell 里设 `[Console]::OutputEncoding = [Text.Encoding]::UTF8`；上传的 .ps1 存成带 BOM 的 UTF-8 |
| 多行 exec 返回 1：`exec 命令里不能有换行` | exec 是单行命令 | 走脚本通道 |
| 远程改了 ini 不生效 | ini 只在启动时读取，界面保存时会覆盖 | 改 ini 后强杀进程再启动（README 五.3 的自重启配方） |

端口转发（`-L` / `-R`）不支持。文件传输用 SFTP（`sftp`、`psftp`、`scp`、paramiko `open_sftp()`），远端绝对路径写 `/C:/...`。

---

## 第二部分：修改这个仓库

### 构建与测试

Windows + Go 1.26+，无 CGO，`main.go` 是唯一的产品代码。

```bash
gofmt -l .              # 只应有 icon_b64.go 被列出（生成文件，不用管）
go vet ./...
go test ./...           # 纯函数的单元测试在 main_test.go
go build -trimpath -ldflags "-H windowsgui -s -w" -o MiniSSHServer.exe .
```

CI（`.github/workflows/`）：push 跑 vet + test + build；推 `v*` 标签发 Release，产物 `MiniSSHServer-<tag>-windows-amd64.zip`。exe 里没有版本号，版本只存在于标签里。

### 验证方式：必须实跑

这个项目的价值在于「文档说的和程序做的一致」。改动服务端行为后，起一个真实实例，用三种客户端都验一遍：

```powershell
Start-Process .\MiniSSHServer.exe -ArgumentList '-port','58099','-user','tester','-pass','<随机>','-autostart'
```

- OpenSSH（`ssh` / `scp` / `sftp`）、plink / psftp（带 `-batch -hostkey`）、paramiko。
- 退出码、stdout / stderr 的编码和分流、中文、多行、错误路径（cmdlet 抛错、语法错误、原生命令非 0）都要看。
- 纯逻辑（`hasScriptHeader`、`scriptText`、`authFailed`、`sourceIP`）改了要同步改 `main_test.go`。

Git Bash 里跑这些客户端时注意两件事，否则会把测试结果看错：`export MSYS_NO_PATHCONV=1 MSYS2_ARG_CONV_EXCL='*'`；`echo "… $(cmd) … exit=$?"` 里的 `$?` 是命令替换的退出码，要先存进变量。

### 代码地图（main.go）

| 位置 | 内容 |
| --- | --- |
| `settings` / `loadIni` / `saveIni` / `guiSettings` | ini 的读写和界面取值；新增配置项三处都要加 |
| `authFailed` / `authLocked` / `authOK` / `authDenied` | 登录保护的状态机 |
| `startServer` | `ssh.ServerConfig` 的密码 / 公钥回调 |
| `handleConn` | 握手；协议层面的失败写进调试日志 |
| `handleSession` | 请求分发：`pty-req`、`exec`、`shell`、`subsystem sftp` |
| `runExec` | exec 通道 |
| `runScript` + `scriptText` / `hasScriptHeader` | 脚本通道 |
| `runPTY` | 交互终端（ConPTY） |
| `// ---- gui ----` 之后 | walk 界面 |

### 不要改坏的设计

- **exec 命令原样接在 `cmd /C` 后面**（`SysProcAttr.CmdLine`），不要改回 `exec.Command("cmd", "/C", cmd)`：Go 的参数转义会让双引号变成 `\"`、结尾反斜杠出错、输出多一个引号。
- **exec 命令里不能有换行**：cmd 只执行第一行，所以直接拒绝，不要「帮你执行第一行」。
- **脚本通道是一个文件**：把用户脚本包进同一个 `.ps1` 的 `try { } catch { }` 再 `-File`。不要拆成两个文件点调用（`exit N` 传不出来），不要用 `powershell -Command -`（逐行执行，多行代码块被丢弃）。启动前先 `chcp 65001`，PowerShell 的报错才是英文而不是系统代码页的中文。
- **登录保护只数密码**：`PublicKeyCallback` 不计数、不受锁影响。x/crypto 对「客户端询问某把公钥能不能用」也会回调它，把它算作失败会让带密钥的客户端把自己锁住。
- 密码回调里用常量时间比较；日志里不要输出密码。
- 不引入 CGO，不拆文件，不加需要管理员权限才能用的功能。

### 文档与安全

- 行为变了就同步改 `README.md` 和本文件：README 给出原理和例子，AGENTS.md 保持速查。版本间的行为差异写进 README 的「版本差异」，并给出一条能区分新旧版的行为探测命令。
- 文档里每个行为都要在真实实例上验证过再写；没验证的明确标注。
- 文档、截图、示例里**不得出现真实的** frps 地址 / token、密码、主机密钥指纹、机器名。截图用 `minissh-demo` / `DemoPass…` 这类演示凭据。
- 界面布局变了要重拍 `screenshots/gui-running.png` 和 `gui-stopped.png`。
