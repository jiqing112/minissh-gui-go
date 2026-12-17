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

**给 AI Agent 和自动化脚本用的 Windows SSH/SFTP 运维通道。**

单文件、零依赖、带 GUI 控制面板。设计目标是让 AI（Claude/ZCode 等 Agent）或运维脚本通过标准 SSH 协议远程操作一台 Windows 机器：执行命令、传文件、按退出码判断结果——不面向人类交互式使用。

> GUI 基于 [lxn/walk](https://github.com/lxn/walk)（纯 Go Win32，无 CGO）；
> SSH/SFTP 基于 [golang.org/x/crypto](https://github.com/golang.org/x/crypto) 与 [pkg/sftp](https://github.com/pkg/sftp)。

![GUI](screenshots/gui-running.png)

## 定位说明：这是给 AI 用的，不是给人用的

交互式登录体验**有意不做重点**。AI Agent 的标准用法是 exec 模式：每次连接执行一条命令、拿输出和退出码、断开——稳定、可解析、无状态残留。

附带交互 shell（默认 cmd，回显与提示符由 Windows 控制台保证；可随时输入 `powershell` 进入 PowerShell）：中文输出为 UTF-8，**客户端会话编码需设置为 UTF-8** 否则中文乱码。终端 shell 集成探测（UniTerm/WindTerm 的 `__UNITERM` 类探测）会被静默吸收。

## 能力

| 能力 | 说明 |
| --- | --- |
| SSH exec | 单命令执行，合并回传 stdout/stderr + 退出码 |
| SFTP | 标准 SFTP 子系统，任意客户端/SDK 可用（WinSCP、psftp、paramiko、go sftp.NewClient...） |
| 脚本管道 | `powershell -Command -` 从 stdin 读脚本，长脚本免上传执行 |
| 认证 | 密码 + OpenSSH 公钥（authorized_keys）双通道，互不影响 |
| 首次零配置 | 自动生成端口(58022)/用户名(`minissh-计算机名`)/16位随机密码并持久化 |
| 配置记忆 | ini 持久化，界面或记事本修改均生效 |
| 管理员模式 | 勾选后自动提权重启并记住，远程命令带管理员权限 |
| 终端兼容 | 终端 shell 集成探测（UniTerm/WindTerm 的 CWD 探测等）静默吸收，不产生噪音 |
| 交互 shell | 默认 cmd（输入回显可靠），`window-change` 实时跟随终端尺寸 |

## AI Agent 调用示例

服务器运行后（默认 `58022`，账号密码见 `mini_ssh_config.ini` 或 GUI）：

```bash
# 单命令 + 退出码（exec 模式，最稳定的通道）
ssh -p 58022 user@host "powershell -NoProfile -Command \"Get-PSDrive C\""

# PowerShell 复杂脚本：stdin 管道，免引号地狱
ssh -p 58022 user@host "powershell -NoProfile -Command -" < task.ps1

# SFTP 传文件（psftp 示例；WinSCP/paramiko 同理）
psftp -P 58022 -pw PASS user@host -b cmds.txt

# Windows 自带 OpenSSH + 密钥登录
ssh -i id_ed25519 -p 58022 user@host "hostname"
```

Agent 侧要点：
- 每条命令独立进程，exit-status 即真实退出码，stdout/stderr 合并回传
- 长脚本走 stdin 管道；参数复杂时用 `powershell -EncodedCommand <base64>` 彻底绕开转义
- 公钥放 `mini_ssh_authorized_keys`（界面按钮一键打开），改完即时生效无需重启
- 终端集成探测（`__UNITERM` 等）自动静默成功，不会污染输出

## 安装

1. 从 [Releases](https://github.com/jiqing112/minissh-gui-go/releases/latest) 下载 `MiniSSHServer.exe`（单文件）
2. 运行——首次启动自动生成随机账号密码并监听 `58022`
3. 用 config.ini / GUI 调整配置，把地址端口账号交给你的 Agent

## 从源码构建

Go 1.21+，Windows，无需 CGO：

```bash
git clone https://github.com/jiqing112/minissh-gui-go.git
cd minissh-gui-go
go build -trimpath -ldflags "-H windowsgui -s -w" -o MiniSSHServer.exe .
```

推 `v*` 标签 → GitHub Actions 自动构建并发布 Release。

## 安全须知

- `mini_ssh_config.ini` 明文保存密码；`mini_ssh_host_key.pem` 是服务身份密钥，勿删
- 管理员模式下的远程命令 = 管理员权限，密码即控制权，用强密码并限制暴露面
- 建议置于防火墙/VPN/隧道（frp、Tailscale）之后，勿将 58022 裸暴露公网

## License

[MIT](LICENSE)
