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
| 给程序送数据 | JSON、配置、带中文或引号的内容走文件 + stdin，不要拼进参数。见下面「给远程程序传参数和数据」 |
| 登录保护 | 同一来源 IP 连续 5 次密码错误后锁定 60 秒（`maxfail` / `locktime`，次数填 0 = 不限制；IPv6 按整个 /64 算一个来源）。只管密码，公钥登录不受影响（未授权的公钥每次失败拖慢 0.25 秒） |
| 「停止服务」 | 断开所有已登录的连接。exec 启动的进程照常继续跑，交互终端里的程序随终端一起结束 |
| 版本 | exe 里没有版本号，用下面的探测命令区分 |

### 先探版本

```bash
plink -batch -hostkey "$MSH_FP" -P 58022 -l USER -pw PASS HOST "cmd /C echo v"
# 输出 v"  → v1.2.5 及更早：exec 里双引号不生效、stdin 脚本逐行执行、没有脚本通道和登录保护，见 README「版本差异」
# 输出 v   → v1.3.0 或之后，再用下一条区分

plink -batch -hostkey "$MSH_FP" -P 58022 -l USER -pw PASS HOST '"C:\Windows\System32\cmd.exe" /C "echo v"'
# 输出 v                    → v1.3.0 之后：按本文档使用
# 报「目录名称无效。」exit=1  → v1.3.0：exec 会剥掉命令首尾的引号、脚本通道里管道喂给程序的中文变问号、
#                              终端尺寸不跟随、「停止服务」不断开已登录连接。见 README「版本差异」和下面的临时写法
```

v1.3.0 的 exe 上两件事要自己做（不确定版本时这么写也不会错，v1.3.0 之后照样可用）：

```bash
# ① exec 命令外面自己包一层 cmd /S /C "…"：否则带空格的程序路径在空格处断开
msh 'cmd /S /C ""C:\Program Files (x86)\app.exe" profile save --json "{\"name\":\"NewAPI 中转站\"}""'
# ② 脚本通道里往原生程序 (exe) 的管道输入，脚本开头加上（否则中文变成问号）：
#      $OutputEncoding = New-Object System.Text.UTF8Encoding($false); [Console]::InputEncoding = $OutputEncoding
```

### 四条黄金法则

1. **exec 命令就是一行 cmd 命令行**：照 cmd 窗口里的写法写，双引号照常；`|`、`&`、`>` 由 cmd 解释。不能有换行。
2. **多行脚本走脚本通道**：`ssh -T 主机 < a.ps1`（或把命令写成 `minissh-script` 再把脚本送进 stdin）。不要用 base64，不要拼引号。
3. **退出码直接信**，结果用标记行从 stdout 里取。
4. **给程序送数据走文件和 stdin**（SFTP 传文件，exec 里 `"程序" 参数 < "文件"`），参数只放短而简单的东西。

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

### 给远程程序传参数和数据

JSON、配置、带中文或引号的内容**不要拼进参数**：从客户端到程序之间有好几层各自的引号规则（客户端 shell → cmd → PowerShell → 程序自己解析命令行），哪一层写错了都不报错，内容悄悄变样。按顺序选：

```bash
# ① 首选：SFTP 把文件传上去，exec 里用 < 交给程序。文件里的字节原样成为 stdin（文件存成不带 BOM 的 UTF-8）
msh '"C:\Program Files (x86)\App\app.exe" profile save - < C:\cfg\newapi.json'

# ② 参数短而简单时：直接调用，路径和每个参数用双引号包住，参数里的双引号写成 \"
msh '"C:\Program Files (x86)\App\app.exe" profile save --json "{\"name\":\"NewAPI 中转站\"}"'
#    数据里有 & | < > ^ %…%，或者有「反斜杠紧挨引号」（如以 \ 结尾的路径）时不能用 ②，改用 ①
```

```powershell
# ③ 在脚本通道里：数据走管道，包装已把编码设成不带 BOM 的 UTF-8
Get-Content -Raw -Encoding UTF8 'C:\cfg\newapi.json' | & 'C:\Program Files (x86)\App\app.exe' profile save -
exit $LASTEXITCODE
```

- `Get-Content` 必须带 `-Encoding UTF8`：PowerShell 5.1 读不带 BOM 的文件默认按系统代码页（GBK），中文乱码。
- **PowerShell 里不要把这类数据当参数传**（Windows PowerShell 5.1，实测）：`& $exe save --json $json` 到了程序那里引号全丢（`{name:NewAPI 中转站}`）；写成 `($json -replace '"','\"')` 又会在空格处被拆成两个参数。必须当参数传就用 `--%`：`& $exe --% save --json "{\"name\":\"NewAPI x\"}"`。
- 在 exec 里经 `powershell -Command "…"` 用管道时包装帮不上忙，开头加 `$OutputEncoding = New-Object System.Text.UTF8Encoding($false); [Console]::InputEncoding = $OutputEncoding; `。只设 `$OutputEncoding` 的话，控制台代码页是 65001 时数据开头会多出 3 个 BOM 字节。
- 不要把 JSON 塞进 `-Command "…"`（cmd、PowerShell、程序三层引号套在一起），也不要用 `-EncodedCommand` 去绕：它只换掉脚本的传递方式，程序传参这一层的规矩不变。

### 最常踩的坑

| 现象 | 原因 | 对策 |
| --- | --- | --- |
| 命令读 stdin（`findstr`、`more`）卡住不返回 | exec 把 stdin 转发给命令，客户端不发 EOF 它就一直等 | OpenSSH / plink 加 `< /dev/null`；paramiko 调用后立刻 `shutdown_write()` |
| paramiko 密码正确也报 `Authentication failed: transport shut down or saw EOF` | paramiko 默认先逐把试本机密钥，每换一种方式重发一次服务请求，服务端据此断开 | `look_for_keys=False, allow_agent=False` |
| 密码正确却 `Permission denied` | 登录保护：来源被锁定 | 等锁定期过去；看服务端界面日志；经 frp 等本地隧道时所有客户端共用一个来源，可调大 `maxfail` 或设 0 |
| plink 把脚本「敲」进了 cmd | plink 不带命令时默认申请 PTY | 加 `-T`，或命令写成 `minissh-script` |
| 中文乱码 | exec 输出是 GBK；上传的 .ps1 无 BOM | PowerShell 里设 `[Console]::OutputEncoding = [Text.Encoding]::UTF8`；上传的 .ps1 存成带 BOM 的 UTF-8 |
| 多行 exec 返回 1：`exec 命令里不能有换行` | exec 是单行命令；带终端（`ssh -t`）的 exec 同样拒绝 | 走脚本通道 |
| 远程改了 ini 不生效 | ini 只在启动时读取，界面保存时会覆盖 | 改 ini 后强杀进程再启动（README 五.3 的自重启配方） |
| 点「停止服务」后客户端全都断开 | 停止 = 断开所有已登录的连接 | 重启前先停客户端，或让客户端会重连 |
| ssh-agent 里带了好几把钥匙，登录慢零点几秒 | 排在前面、没授权的钥匙每把拖慢 0.25 秒 | `IdentitiesOnly=yes -i`，或接受这点延迟 |
| PowerShell 里 `& app.exe save --json $json` 报 `key must be a string`；把 `"` 换成 `\"` 后 JSON 又在空格处被截断 | PowerShell 5.1 交给 exe 的参数不保证原样：引号被吃掉，或者参数被拆开 | 数据走 stdin；必须当参数就用 `--%`，见上面「给远程程序传参数和数据」 |
| 管道喂给程序的中文名变成 `???`，或者数据开头多了 3 个不可见字节 | PowerShell 5.1 的 `$OutputEncoding` 默认是 ASCII；控制台代码页是 65001 时 `[Console]::InputEncoding` 自带 BOM | 新版脚本通道已处理；v1.3.0 的 exe 上、以及 exec 的 `powershell -Command` 里，自己把这两个编码设成不带 BOM 的 UTF-8 |
| exec 调用 `"C:\Program Files (x86)\app.exe" … "{\"k\":\"v\"}"` 报 `'C:\Program' 不是内部或外部命令` | v1.3.0 的 exe：`cmd /C` 把命令首尾的引号剥掉，带空格的路径断开 | 升级；或命令外面自己包一层 `cmd /S /C "<命令>"` |
| 当参数传的数据里有 `&`、`\|`、`<`、`>` 时命令被截断，有 `^`、`%…%` 时字符被吃掉或被展开 | exec 命令行由 cmd 解析 | 数据走 stdin，见上面「给远程程序传参数和数据」 |
| `Get-Content` 读上传的 JSON，中文乱码 | PowerShell 5.1 读不带 BOM 的文件默认按系统代码页 | `Get-Content -Raw -Encoding UTF8` |

端口转发（`-L` / `-R`）不支持。文件传输用 SFTP（`sftp`、`psftp`、`scp`、paramiko `open_sftp()`），远端绝对路径写 `/C:/...`。

---

## 第二部分：修改这个仓库

### 构建与测试

Windows + Go 1.26+，无 CGO，`main.go` 是唯一的产品代码。

```bash
gofmt -l .              # 什么都不该列出（仓库用 .gitattributes 统一成 LF；CRLF 检出会让它列出所有文件）
go mod tidy -diff       # 没有输出 = go.mod / go.sum 是整洁的
go vet ./...
go test ./...           # main_test.go 是纯函数的单元测试；server_test.go 在 127.0.0.1 的临时端口上起真实服务端走一遍
go build -trimpath -ldflags "-H windowsgui -s -w" -o MiniSSHServer.exe .
```

`server_test.go` 会真的启动 cmd、PowerShell、ConPTY（只听回环地址，整套约 15 秒），覆盖 exec、脚本通道、公钥认证、停止服务、握手限制和终端会话。`quoting_test.go` 用一个把收到的参数和 stdin 原样打印出来的辅助进程，核对 README「五.11 给远程程序传参数和数据」里的每一条：直接调用传参、`<` 重定向、cmd 的特殊字符边界、PowerShell 5.1 传参和管道编码的规矩。`openssh_test.go` 默认跳过：把 `MINISSH_TEST_SSH` 指向 ssh.exe 后，会用真实的 OpenSSH 客户端（ssh / sftp / scp）对着回环服务端再走一遍，例如 `set MINISSH_TEST_SSH=C:\Windows\System32\OpenSSH\ssh.exe&& go test -run TestOpenSSH -v`。

测试进程里的子进程共用一个控制台，脚本通道的 `chcp 65001` 会留到后面的测试。依赖控制台代码页的行为（PowerShell 管道有没有 BOM）要在命令里自己先 `chcp`，两种代码页都测。

CI（`.github/workflows/`）：push 跑 gofmt、`go mod tidy -diff`、vet、test、build（govulncheck 只提醒，不卡构建）；推 `v*` 标签发 Release，产物 `MiniSSHServer-<tag>-windows-amd64.zip` 和它的 `.sha256`。action 固定到提交哈希，升级时同时改哈希和旁边的版本注释。exe 里没有版本号，版本只存在于标签里。

### 验证方式：必须实跑

这个项目的价值在于「文档说的和程序做的一致」。改动服务端行为后，起一个真实实例，用三种客户端都验一遍：

```powershell
Start-Process .\MiniSSHServer.exe -ArgumentList '-port','58099','-user','tester','-pass','<随机>','-autostart'
```

- OpenSSH（`ssh` / `scp` / `sftp`）、plink / psftp（带 `-batch -hostkey`）、paramiko。
- 退出码、stdout / stderr 的编码和分流、中文、多行、错误路径（cmdlet 抛错、语法错误、原生命令非 0）都要看。
- 纯逻辑（`hasScriptHeader`、`scriptText`、`authFailed`、`sourceIP`）改了要同步改 `main_test.go`；改了服务端行为要在 `server_test.go` 里加对应的回环测试。
- 传参、编码相关的行为以 `quoting_test.go` 的断言为准：PowerShell 5.1 和 cmd 的规矩都是实测出来的，不是查文档抄的。

Git Bash 里跑这些客户端时注意两件事，否则会把测试结果看错：`export MSYS_NO_PATHCONV=1 MSYS2_ARG_CONV_EXCL='*'`；`echo "… $(cmd) … exit=$?"` 里的 `$?` 是命令替换的退出码，要先存进变量。

### 代码地图（main.go）

| 位置 | 内容 |
| --- | --- |
| `settings` / `parseIni` / `formatIni` / `validate` / `guiSettings` | ini 的读写、启动前的校验和界面取值；新增配置项这几处都要加 |
| `authFailed` / `authLocked` / `authOK` / `authDenied` | 登录保护的状态机 |
| `newServerConfig` | 密码 / 公钥回调；公钥登录成功的日志记在 `VerifiedPublicKeyCallback` |
| `startServer` / `acceptLoop` / `stopServer` | 监听、收连接；停止时断开全部连接 |
| `handleConn` | 登记连接、握手限时和并发上限；协议层面的失败写进调试日志 |
| `handleSession` | 请求循环：`pty-req`、`window-change`、`exec`、`shell`、`subsystem sftp`；终端会话放到后台跑，循环接着收请求 |
| `cmdCommandLine` / `runExec` | exec 通道：整条命令包一层引号交给 `cmd /S /C` |
| `runScript` + `scriptText` / `hasScriptHeader` | 脚本通道（包装里的三行编码设置见下） |
| `startPTY` / `runPTY` / `drainPTY` / `resize` / `catchUpResize` | 交互终端（ConPTY）：登记结束办法、断开即结束、退出前排空输出、尺寸跟随 |
| `logf` / `logName` / `logLine` / `syncLogWidget` | 有上限的日志缓冲，以及把它显示到界面上的那一步 |
| `cmdPath` / `powershellPath` / `system32Path` | 系统程序的绝对路径 |
| `// ---- gui ----` 之后 | walk 界面 |

### 不要改坏的设计

- **exec 命令整条包一层引号交给 `cmd /S /C`**（`cmdCommandLine`，用的是 `SysProcAttr.CmdLine`）：cmd 对 `/C` 后面的内容有条老规矩——命令以引号开头、引号又不止两个时，把第一个和最后一个引号剥掉，`"C:\Program Files (x86)\app.exe" a "b"` 的路径就这样断了。包一层以后 cmd 只剥这一对。不要改回 `exec.Command("cmd", "/C", cmd)`：Go 的参数转义会让双引号变成 `\"`、结尾反斜杠出错、输出多一个引号。
- **exec 命令里不能有换行**：cmd 只执行第一行，所以直接拒绝，不要「帮你执行第一行」。检查放在 `handleSession` 里，带终端和不带终端两条路径共用（带终端时命令行直接交给 cmd，否则它会悄悄只跑第一行、退出码 0）。
- **脚本通道是一个文件**：把用户脚本包进同一个 `.ps1` 的 `try { } catch { }` 再 `-File`。不要拆成两个文件点调用（`exit N` 传不出来），不要用 `powershell -Command -`（逐行执行，多行代码块被丢弃）。启动前先 `chcp 65001`，PowerShell 的报错才是英文而不是系统代码页的中文。
- **脚本通道包装里的三行编码设置各有用处，少一行就出问题**：`[Console]::OutputEncoding` 管原生程序输出的解码；`$OutputEncoding` 管管道喂给原生程序的文本（PowerShell 5.1 默认 ASCII，中文变成 `?`）；`[Console]::InputEncoding` 必须设成**不带 BOM** 的 UTF-8——`chcp 65001` 之后它默认带 BOM，.NET 给原生程序 stdin 建的写入器用的是它，数据开头会多出 3 个字节，JSON 解析器报错。
- **登录保护只数密码**：`PublicKeyCallback` 不计数、不受锁影响。x/crypto 对「客户端询问某把公钥能不能用」也会回调它，把它算作失败会让带密钥的客户端把自己锁住。
- **公钥登录成功的日志只记在 `VerifiedPublicKeyCallback`**：`PublicKeyCallback` 在客户端只是来询问、还没出示签名时同样会被调用，记在那里的话拿着公钥、没有私钥的人也能让日志出现「登录成功」。
- **日志只经 `logf` 进缓冲，客户端数据先过 `logName` / `logLine`**：登录名来自没登录的一方，exec 命令来自登录的一方，不转义都能伪造出带时间戳的假日志行（命令里的换行尤其）。不要直接往日志框里追加：编辑控件有字符上限，写满以后日志会悄悄停住。
- **终端会话放到后台跑，请求循环必须一直收请求**：x/crypto 用阻塞发送投递请求，没人收的话攒满 16 条整条连接就卡死，`window-change` 也没人处理。通道关闭时用 `stopPTY` 结束终端，不要直接去关 `ConPty`。
- **`window-change` 一律记进 `ctx.ptyW / ptyH`**（`resize`），`startPTY` 只认 `ctx` 里记着的尺寸：终端还没起来时报来的尺寸留给启动时用，客户端不会重发。改大小在 `ctx.mu` 里面做，`runPTY` 收尾先经 `setResize(nil)` 拿到锁再关伪终端，两者不会撞上；刚登记完改大小的办法要调一次 `catchUpResize`，补上伪终端启动那几十毫秒里报来的新尺寸。要求回复的请求按「终端是否在跑」回复，终端已经在跑时再来一个 `pty-req` 按失败回。
- **系统程序用绝对路径启动**（`cmdPath()`、`powershellPath()`、`system32Path()`）：不带路径的 `cmd` 交给 CreateProcess，它会先搜 exe 所在目录和当前目录。
- **停止服务要断开已有连接**：只关监听器的话，已经登录的会话照常可用。
- **主机密钥文件用不了时要报错**（`loadHostKeyFrom`），不要悄悄换一把；ini 和密钥都用 `writeFileAtomic` 写。
- **启动服务前先 `validate`**：「保存并重启」遇到不合法的设置时，不能先把正在跑的服务停掉。
- 密码回调里用常量时间比较；日志里不要输出密码。
- 不引入 CGO，不拆文件，不加需要管理员权限才能用的功能。

### 文档与安全

- 行为变了就同步改 `README.md` 和本文件：README 给出原理和例子，AGENTS.md 保持速查。版本间的行为差异写进 README 的「版本差异」，并给出一条能区分新旧版的行为探测命令。
- 文档里每个行为都要在真实实例上验证过再写；没验证的明确标注。
- 文档、截图、示例里**不得出现真实的** frps 地址 / token、密码、主机密钥指纹、机器名。截图用 `minissh-demo` / `DemoPass…` 这类演示凭据。
- 界面布局变了要重拍 `screenshots/gui-running.png` 和 `gui-stopped.png`。
