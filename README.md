# Mini SSH Server

<p align="center">
  <img src="icon_256.png" width="128" alt="MiniSSH Server">
</p>

<p align="center">
  <a href="https://github.com/jiqing112/minissh-gui-go/actions/workflows/build.yml"><img src="https://github.com/jiqing112/minissh-gui-go/actions/workflows/build.yml/badge.svg" alt="Build"></a>
  <a href="https://github.com/jiqing112/minissh-gui-go/releases/latest"><img src="https://img.shields.io/github/v/release/jiqing112/minissh-gui-go?include_prereleases" alt="Release"></a>
  <img src="https://img.shields.io/badge/platform-Windows%2010%2F11-blue" alt="Platform">
  <img src="https://img.shields.io/badge/CGO-disabled-success" alt="CGO">
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-green" alt="License"></a>
</p>

一款用 **Go 编写的 Windows 单文件 SSH / SFTP 服务器**，带原生图形界面。
绿色便携、零运行时依赖、双击即用——适合给内网 Windows 机器快速开通一条远程运维通道（远程命令行 + 文件传输）。

> GUI 基于 [lxn/walk](https://github.com/lxn/walk)（纯 Go 调用 Win32 API，**无 CGO**，不需要 MinGW），
> SSH/SFTP 基于 [golang.org/x/crypto](https://github.com/golang.org/x/crypto) 与 [pkg/sftp](https://github.com/pkg/sftp)。

## 截图

| 启动后自动监听 | 待启动 |
| --- | --- |
| ![running](screenshots/gui-running.png) | ![stopped](screenshots/gui-stopped.png) |

## 功能特性

- **SSH 远程命令行**：exec 模式执行命令，回传 stdout / stderr 与退出码
- **SFTP 文件传输**：标准 SFTP 子系统，WinSCP / FileZilla / psftp / sftp 等客户端直接可用（同端口、同账号）
- **密码 + 公钥双认证**：密码登录之外，支持 OpenSSH `authorized_keys` 格式的公钥免密登录（界面一键打开授权文件，改完立即生效）
- **真 PTY 交互式 PowerShell**（Windows ConPTY）：提示符、颜色、PSReadLine 历史记录完整可用
- **首次运行零配置**：自动生成端口 / 用户名（`minissh-计算机名`）/ 16 位随机密码，并持久化到 `mini_ssh_config.ini`
- **配置记忆**：界面修改后自动保存，下次启动按上次配置直接监听
- **以管理员身份运行**：勾选后自动提权重启并记住选择，远程命令天然带管理员权限
- **保存并重启服务**：改完配置一键生效
- 主机密钥自动生成并持久化（删除后自动重建）
- 实时连接 / 执行日志

## 快速开始

1. 从 [Releases](https://github.com/jiqing112/minissh-gui-go/releases/latest) 下载 `MiniSSHServer.exe`（单文件，约 8 MB）
2. 双击运行——首次启动会自动生成随机账号密码并开始监听（默认端口 `58022`）
3. 在另一台机器上连接：

```bash
# SSH 命令行
ssh -p 58022 minissh-yourpc@<这台机器的IP>

# SFTP（任选其一）
WinSCP / FileZilla / psftp / sftp   # 地址端口同上，协议选 SFTP
```

> 想从公网访问内网机器？把它和 [frp](https://github.com/fatedier/frp) 等内网穿透工具组合即可（本仓库只包含 SSH 服务端本身）。

## 公钥登录（免密）

界面点击 **"打开授权密钥文件"** 按钮，把你的公钥（OpenSSH `authorized_keys` 格式）粘进去保存即可：

```text
# mini_ssh_authorized_keys —— 每行一个公钥，# 开头为注释
ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAA... my-laptop
ssh-rsa AAAAB3NzaC1yc2E... my-desktop
```

之后客户端带私钥连接即免密登录，无需密码。授权文件**改动即时生效**，无需重启服务；公钥认证与密码认证相互独立、可同时使用。任何用户名均可配合有效私钥登录。

## 配置

程序的所有配置保存在 exe 同目录的 `mini_ssh_config.ini`，界面修改会自动写入；也可以直接用记事本编辑后重启程序：

```ini
port=58022
user=minissh-yourpc
pass=你的密码
autostart=1
admin=0
```

| 键 | 含义 |
| --- | --- |
| `port` | SSH / SFTP 监听端口（默认 `58022`） |
| `user` | 登录用户名（留空 = 任意用户名均可，密码为准） |
| `pass` | 登录密码（与 Windows 账号无关，命令以运行程序的账号身份执行） |
| `autostart` | `1` = 打开程序即自动开始监听 |
| `admin` | `1` = 每次启动自动请求管理员权限（UAC 确认） |

命令行参数（优先级高于 ini，便于脚本调用）：

```text
MiniSSHServer.exe [-port 58022] [-user xxx] [-pass xxx] [-autostart]
```

## 从源码构建

要求 Go 1.21+（开发时使用 1.26），Windows 环境，**无需 CGO / MinGW**：

```bash
git clone https://github.com/jiqing112/minissh-gui-go.git
cd minissh-gui-go
set CGO_ENABLED=0
go build -trimpath -ldflags "-H windowsgui -s -w" -o MiniSSHServer.exe .
```

推送到 `v*` 标签时，GitHub Actions 会自动构建并通过 [Release](https://github.com/jiqing112/minissh-gui-go/releases) 发布带签名的 zip 包，见 [.github/workflows/release.yml](.github/workflows/release.yml)。

## 安全须知

- 登录密码与 Windows 账号无关，仅用于本服务；`mini_ssh_config.ini` 中**明文**保存密码与配置，请妥善保管该文件
- 生产环境建议：改掉自动生成的密码、限制监听网卡、置于防火墙/VPN 之后
- 远程命令以运行本程序的账号身份执行——用 `start.bat` / 管理员勾选启动时，远程命令即拥有管理员权限
- 主机密钥 `mini_ssh_host_key.pem` 请勿删除：删除后重新生成会导致客户端提示"主机密钥已变更"

## 常见问题

| 现象 | 处理 |
| --- | --- |
| 客户端连接被立即断开 | 确认端口未被其他进程占用；部分魔改/精简系统会对 `sshd.exe` 等进程的入站连接做拦截，本程序不受影响 |
| 连接超时 | 检查 Windows 防火墙入站规则与网络可达性 |
| 想开机自启 | 将程序快捷方式放入 `shell:startup`，或用计划任务 |

## License

[MIT](LICENSE)
