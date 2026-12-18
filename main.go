package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	crand "crypto/rand"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"flag"
	"fmt"
	"image/png"
	"io"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/UserExistsError/conpty"
	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/windows"
)

type appState struct {
	mu          sync.Mutex
	listener    net.Listener
	running     bool
	port        int
	user        string
	pass        string
	adminWanted bool
}

var (
	mw         *walk.MainWindow
	logTE      *walk.TextEdit
	statusLb   *walk.Label
	startBtn   *walk.PushButton
	stopBtn    *walk.PushButton
	portEd     *walk.LineEdit
	userEd     *walk.LineEdit
	passEd     *walk.LineEdit
	autoChk    *walk.CheckBox
	adminChk   *walk.CheckBox
	restartBtn *walk.PushButton

	st appState

	dbg *os.File
)

// ---- config persistence (mini_ssh_config.ini next to the exe) ----

func iniPath() string {
	exe, err := os.Executable()
	if err != nil {
		return "mini_ssh_config.ini"
	}
	return filepath.Join(filepath.Dir(exe), "mini_ssh_config.ini")
}

func loadIni() (port int, user, pass string, auto, admin bool, ok bool) {
	data, err := os.ReadFile(iniPath())
	if err != nil {
		return 0, "", "", false, false, false
	}
	port = 58022
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		kv := strings.SplitN(line, "=", 2)
		if len(kv) != 2 {
			continue
		}
		k, v := strings.TrimSpace(kv[0]), strings.TrimSpace(kv[1])
		switch k {
		case "port":
			if n, err := strconv.Atoi(v); err == nil && n > 0 && n < 65536 {
				port, ok = n, true
			}
		case "user":
			user, ok = v, true
		case "pass":
			pass, ok = v, true
		case "autostart":
			auto = v == "1"
			ok = true
		case "admin":
			admin = v == "1"
			ok = true
		}
	}
	return port, user, pass, auto, admin, ok
}

func saveIni(port int, user, pass string, auto bool) {
	st.mu.Lock()
	admin := st.adminWanted
	st.mu.Unlock()
	content := fmt.Sprintf("port=%d\nuser=%s\npass=%s\nautostart=%d\nadmin=%d\n",
		port, user, pass, b2i(auto), b2i(admin))
	if err := os.WriteFile(iniPath(), []byte(content), 0644); err != nil {
		logf("配置保存失败: %v", err)
	}
}

func isElevated() bool {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &tok); err != nil {
		return false
	}
	defer tok.Close()
	return tok.IsElevated()
}

func relaunchElevated() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	ps := fmt.Sprintf("Start-Process -FilePath '%s' -ArgumentList '-autostart' -Verb RunAs", exe)
	cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", ps)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd.Run()
}

func onAdminChkClicked() {
	want := adminChk.Checked()
	if want {
		if !isElevated() {
			if walk.MsgBox(mw, "以管理员身份运行",
				"程序将以管理员权限重启（UAC 弹窗请点\"是\"），当前窗口会自动关闭。继续吗？",
				walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) != walk.DlgCmdYes {
				adminChk.SetChecked(false)
				return
			}
		}
		st.mu.Lock()
		st.adminWanted = true
		st.mu.Unlock()
		pp := 0
		fmt.Sscanf(portEd.Text(), "%d", &pp)
		saveIni(pp, userEd.Text(), passEd.Text(), autoChk.Checked())
		if !isElevated() {
			logf("正在以管理员权限重启...")
			if err := relaunchElevated(); err != nil {
				logf("提权重启失败（UAC 被取消）: %v", err)
				st.mu.Lock()
				st.adminWanted = false
				st.mu.Unlock()
				adminChk.SetChecked(false)
				return
			}
			walk.App().Exit(0)
		} else {
			logf("当前已以管理员权限运行")
		}
	} else {
		st.mu.Lock()
		st.adminWanted = false
		st.mu.Unlock()
		pp := 0
		fmt.Sscanf(portEd.Text(), "%d", &pp)
		saveIni(pp, userEd.Text(), passEd.Text(), autoChk.Checked())
		if isElevated() {
			logf("已取消管理员自启；当前会话仍保持管理员权限，下次普通启动将不再提权")
		} else {
			logf("已取消管理员自启")
		}
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func flagPassed(names ...string) bool {
	// Go 的 flag 包同时接受 -port 和 --port (可带 =值), 两种写法都算显式传了参数
	trim := func(s string) string { return strings.TrimLeft(s, "-") }
	for _, a := range os.Args[1:] {
		a = trim(a)
		for _, n := range names {
			n = trim(n)
			if a == n || strings.HasPrefix(a, n+"=") {
				return true
			}
		}
	}
	return false
}

func authKeysPath() string {
	exe, err := os.Executable()
	if err != nil {
		return "mini_ssh_authorized_keys"
	}
	return filepath.Join(filepath.Dir(exe), "mini_ssh_authorized_keys")
}

func loadAuthorizedKeys() ([]ssh.PublicKey, error) {
	data, err := os.ReadFile(authKeysPath())
	if err != nil {
		return nil, err
	}
	var keys []ssh.PublicKey
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line)); err == nil {
			keys = append(keys, k)
		}
	}
	return keys, nil
}

func genPassword(n int) string {
	const set = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghjkmnpqrstuvwxyz23456789"
	b := make([]byte, n)
	for i := range b {
		idx, err := crand.Int(crand.Reader, big.NewInt(int64(len(set))))
		if err != nil {
			b[i] = set[i%len(set)]
			continue
		}
		b[i] = set[idx.Int64()]
	}
	return string(b)
}

func defaultUsername() string {
	cn := strings.ToLower(os.Getenv("COMPUTERNAME"))
	var b strings.Builder
	for _, r := range cn {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	name := b.String()
	if name == "" {
		name = genPassword(5)
	}
	return "minissh-" + name
}

func dbgLog(f string, a ...interface{}) {
	if dbg != nil {
		fmt.Fprintf(dbg, time.Now().Format("15:04:05 ")+f+"\n", a...)
	}
}

func loadAppIcon() (*walk.Icon, error) {
	raw, err := base64.StdEncoding.DecodeString(iconPNGb64)
	if err != nil {
		return nil, err
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	return walk.NewIconFromImage(img)
}

func logf(format string, a ...interface{}) {
	line := time.Now().Format("15:04:05 ") + fmt.Sprintf(format, a...) + "\r\n"
	if mw == nil {
		return
	}
	mw.Synchronize(func() {
		if logTE != nil {
			logTE.AppendText(line)
		}
	})
}

// ---- host key: load or create next to the exe ----

func loadHostKey() (ssh.Signer, error) {
	exePath, err := os.Executable()
	if err != nil {
		return nil, err
	}
	keyPath := filepath.Join(filepath.Dir(exePath), "mini_ssh_host_key.pem")
	if data, err := os.ReadFile(keyPath); err == nil {
		if signer, err := ssh.ParsePrivateKey(data); err == nil {
			logf("已加载主机密钥 %s", filepath.Base(keyPath))
			return signer, nil
		}
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, err
	}
	pemData := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if err := os.WriteFile(keyPath, pemData, 0600); err != nil {
		return nil, err
	}
	signer, err := ssh.ParsePrivateKey(pemData)
	if err != nil {
		return nil, err
	}
	_ = pub
	logf("已生成新主机密钥 %s", filepath.Base(keyPath))
	return signer, nil
}

// ---- ssh server ----

func startServer() error {
	st.mu.Lock()
	if st.running {
		st.mu.Unlock()
		return fmt.Errorf("服务已在运行")
	}
	p := 0
	fmt.Sscanf(portEd.Text(), "%d", &p)
	if p <= 0 || p > 65535 {
		dbgLog("startServer: 端口无效 %q", portEd.Text())
		st.mu.Unlock()
		return fmt.Errorf("端口无效: %s", portEd.Text())
	}
	st.port = p
	st.user = userEd.Text()
	st.pass = passEd.Text()
	if st.pass == "" {
		st.mu.Unlock()
		return fmt.Errorf("请先设置登录密码")
	}
	st.mu.Unlock()

	signer, err := loadHostKey()
	if err != nil {
		return fmt.Errorf("主机密钥: %v", err)
	}

	config := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			st.mu.Lock()
			u, pw := st.user, st.pass
			st.mu.Unlock()
			userOK := u == "" || subtle.ConstantTimeCompare([]byte(c.User()), []byte(u)) == 1
			passOK := subtle.ConstantTimeCompare(pass, []byte(pw)) == 1
			if userOK && passOK {
				logf("登录成功: %s@%s", c.User(), c.RemoteAddr())
				return &ssh.Permissions{}, nil
			}
			logf("认证失败: %s@%s", c.User(), c.RemoteAddr())
			return nil, fmt.Errorf("auth denied")
		},
		PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			keys, err := loadAuthorizedKeys()
			if err != nil || len(keys) == 0 {
				return nil, fmt.Errorf("no authorized keys")
			}
			fp := ssh.FingerprintSHA256(key)
			mine := key.Marshal()
			for _, k := range keys {
				if k.Type() == key.Type() && bytes.Equal(k.Marshal(), mine) {
					logf("公钥登录成功: %s@%s (指纹 %s)", c.User(), c.RemoteAddr(), fp)
					return &ssh.Permissions{}, nil
				}
			}
			logf("公钥认证失败(未授权): %s@%s (指纹 %s)", c.User(), c.RemoteAddr(), fp)
			return nil, fmt.Errorf("key not authorized")
		},
	}
	config.AddHostKey(signer)

	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", st.port))
	if err != nil {
		dbgLog("startServer: 监听失败 %v", err)
		return fmt.Errorf("监听失败: %v", err)
	}
	dbgLog("startServer: 监听成功 :%d", st.port)

	st.mu.Lock()
	st.listener = ln
	st.running = true
	st.mu.Unlock()

	logf("SSH 服务已启动，监听端口 %d", st.port)

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				break
			}
			go handleConn(conn, config)
		}
	}()
	return nil
}

func stopServer() {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.listener != nil {
		st.listener.Close()
	}
	st.running = false
	logf("SSH 服务已停止")
}

func handleConn(c net.Conn, config *ssh.ServerConfig) {
	defer c.Close()
	sconn, chans, reqs, err := ssh.NewServerConn(c, config)
	if err != nil {
		return
	}
	defer sconn.Close()
	go ssh.DiscardRequests(reqs)
	for newChan := range chans {
		if newChan.ChannelType() != "session" {
			newChan.Reject(ssh.UnknownChannelType, "unsupported")
			continue
		}
		ch, inReqs, err := newChan.Accept()
		if err != nil {
			continue
		}
		go handleSession(ch, inReqs, sconn.User())
	}
}

func handleSession(ch ssh.Channel, inReqs <-chan *ssh.Request, user string) {
	defer ch.Close()
	ctx := &sessionCtx{ch: ch, user: user, ptyW: 120, ptyH: 30}
	for req := range inReqs {
		switch req.Type {
		case "pty-req":
			var p struct {
				Term       string
				Cols, Rows uint32
				PixW, PixH uint32
				Modes      string
			}
			if err := ssh.Unmarshal(req.Payload, &p); err == nil && p.Cols > 0 && p.Rows > 0 {
				ctx.mu.Lock()
				ctx.ptyW, ctx.ptyH = int(p.Cols), int(p.Rows)
				ctx.mu.Unlock()
			}
			ctx.mu.Lock()
			ctx.hasPty = true
			ctx.mu.Unlock()
			req.Reply(true, nil)
		case "window-change":
			var p struct {
				Cols, Rows, PixW, PixH uint32
			}
			if err := ssh.Unmarshal(req.Payload, &p); err == nil {
				ctx.doResize(int(p.Cols), int(p.Rows))
			}
		case "exec":
			var p struct {
				Command string
			}
			if err := ssh.Unmarshal(req.Payload, &p); err != nil {
				req.Reply(false, nil)
				continue
			}
			req.Reply(true, nil)
			trimmed := strings.TrimSpace(p.Command)
			// 终端(如 UniTerm)的 shell 集成探测命令: 静默成功, 不产生噪音
			if strings.Contains(trimmed, "__UNITERM") || strings.HasPrefix(trimmed, "$__uniterm") {
				logf("忽略终端集成探测: %s", trimmed)
				ctx.ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
				continue
			}
			logf("执行: %s (user=%s)", trimmed, user)
			ctx.mu.Lock()
			hasPty := ctx.hasPty
			ctx.mu.Unlock()
			if hasPty {
				runPTY(ctx, "cmd /C "+trimmed, false)
			} else {
				runExec(ctx.ch, trimmed)
			}
			return
		case "shell":
			req.Reply(true, nil)
			ctx.mu.Lock()
			hasPty, pw, ph := ctx.hasPty, ctx.ptyW, ctx.ptyH
			ctx.mu.Unlock()
			if hasPty {
				logf("打开 PTY 交互 shell (user=%s)", user)
				runPTY(ctx, "cmd /C chcp 65001>nul & echo [MiniSSH session ready - type exit to disconnect] & cmd /K", false, pw, ph)
			} else {
				logf("打开 shell (user=%s)", user)
				runShell(ch)
			}
			return
		case "subsystem":
			var p struct {
				Name string
			}
			if err := ssh.Unmarshal(req.Payload, &p); err != nil || p.Name != "sftp" {
				req.Reply(false, nil)
				continue
			}
			req.Reply(true, nil)
			logf("SFTP 会话开始 (user=%s)", user)
			srv, err := sftp.NewServer(ch)
			if err != nil {
				logf("SFTP 初始化失败: %v", err)
				ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{1}))
				return
			}
			serveErr := srv.Serve()
			// 正常结束也必须回传 exit-status: scp(SFTP 模式)等客户端收不到它会把成功当成失败。
			// 必须发在 srv.Close() 之前 —— 它会连底层 SSH 通道一起关掉。
			status := uint32(0)
			if serveErr != nil && serveErr != io.EOF {
				logf("SFTP 结束: %v", serveErr)
				status = 1
			}
			ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
			srv.Close()
			return
		case "env":
			req.Reply(true, nil)
		case "signal":
			req.Reply(true, nil)
		default:
			if req.WantReply {
				req.Reply(false, nil)
			}
		}
	}
}

func sendExitStatus(ch ssh.Channel, err error) {
	code := uint32(0)
	if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() > 0 {
		code = uint32(ee.ExitCode())
	} else if err != nil {
		code = 1
	}
	ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{code}))
}

type sessionCtx struct {
	mu       sync.Mutex
	ch       ssh.Channel
	user     string
	ptyW     int
	ptyH     int
	hasPty   bool
	resizeFn func(w, h int)
}

func (c *sessionCtx) setResize(fn func(w, h int)) {
	c.mu.Lock()
	c.resizeFn = fn
	c.mu.Unlock()
}

func (c *sessionCtx) doResize(w, h int) {
	c.mu.Lock()
	fn := c.resizeFn
	c.mu.Unlock()
	if fn != nil {
		fn(w, h)
	}
}

// runPTY 在 ConPTY 伪终端中运行命令行, 提供真实的交互式终端体验
// echoInput=true 时由服务端回显用户输入 (ConPTY 不回显, 回显是终端的职责)
func runPTY(ctx *sessionCtx, commandLine string, echoInput bool, dims ...int) {
	w, h := ctx.ptyW, ctx.ptyH
	if len(dims) == 2 {
		w, h = dims[0], dims[1]
	}
	opts := []conpty.ConPtyOption{conpty.ConPtyDimensions(w, h)}
	if wd := os.Getenv("USERPROFILE"); wd != "" {
		opts = append(opts, conpty.ConPtyWorkDir(wd))
	}
	cpt, err := conpty.Start(commandLine, opts...)
	if err != nil {
		logf("ConPTY 启动失败: %v", err)
		fmt.Fprintf(ctx.ch, "pty error: %v\r\n", err)
		ctx.ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{1}))
		return
	}
	defer cpt.Close()

	ctx.setResize(func(width, height int) {
		_ = cpt.Resize(width, height)
	})

	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(ctx.ch, cpt)
		close(done)
	}()
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := ctx.ch.Read(buf)
			if n > 0 {
				_, _ = cpt.Write(buf[:n])
				if echoInput {
					_, _ = ctx.ch.Write(buf[:n])
				}
			}
			if err != nil {
				return
			}
		}
	}()

	exitCode, werr := cpt.Wait(context.Background())
	ctx.setResize(nil)

	// 真实退出码原样回传, 与 exec 通道一致; 等待本身出错才记为 1
	code := exitCode
	if werr != nil {
		code = 1
	}
	ctx.ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{code}))
}

// sshStdinPipe 把 SSH 通道的读端接到子进程的 stdin, 返回给子进程用的读端和启动后要调用的清理函数。
// 不直接写 cmd.Stdin = ch: 那样 cmd.Wait 会一直等到客户端发来 EOF,
// 远程命令明明已经退出, exit-status 却发不出去。
func sshStdinPipe(ch ssh.Channel) (*os.File, func()) {
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, func() {}
	}
	go func() {
		defer pw.Close()
		_, _ = io.Copy(pw, ch)
	}()
	// 父进程启动子进程后必须关掉读端: 子进程退出后, 拷贝协程的写入才会收到断管而退出
	return pr, func() { _ = pr.Close() }
}

func runExec(ch ssh.Channel, command string) {
	cmd := exec.Command("cmd", "/C", command)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	stdin, closeStdin := sshStdinPipe(ch)
	cmd.Stdin = stdin
	cmd.Stdout = ch
	cmd.Stderr = ch.Stderr()
	err := cmd.Start()
	closeStdin()
	if err != nil {
		sendExitStatus(ch, err)
		return
	}
	sendExitStatus(ch, cmd.Wait())
}

func runShell(ch ssh.Channel) {
	// -NonInteractive: stdin 是脚本不是人在敲, 顺便压掉部分机器上的 PSReadLine "屏幕阅读器" 提示
	cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", "-")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	stdin, closeStdin := sshStdinPipe(ch)
	cmd.Stdin = stdin
	cmd.Stdout = ch
	cmd.Stderr = ch.Stderr()
	err := cmd.Start()
	closeStdin()
	if err != nil {
		sendExitStatus(ch, err)
		return
	}
	sendExitStatus(ch, cmd.Wait())
}

// ---- gui ----

func refreshButtons() {
	st.mu.Lock()
	running, port := st.running, st.port
	st.mu.Unlock()
	if running {
		statusLb.SetText("● 运行中  端口 " + fmt.Sprint(port))
		statusLb.SetTextColor(walk.RGB(34, 170, 90))
		startBtn.SetEnabled(false)
		stopBtn.SetEnabled(true)
	} else {
		statusLb.SetText("○ 已停止")
		statusLb.SetTextColor(walk.RGB(204, 61, 61))
		startBtn.SetEnabled(true)
		stopBtn.SetEnabled(false)
	}
}

func onStartClicked() {
	err := startServer()
	if err == nil {
		pp := 0
		fmt.Sscanf(portEd.Text(), "%d", &pp)
		saveIni(pp, userEd.Text(), passEd.Text(), autoChk.Checked())
	} else {
		logf("启动失败: %v", err)
		walk.MsgBox(mw, "启动失败", err.Error(), walk.MsgBoxIconWarning)
	}
	refreshButtons()
}

func onSaveRestartClicked() {
	wasRunning := st.running
	if wasRunning {
		stopServer()
	}
	err := startServer()
	if err == nil {
		pp := 0
		fmt.Sscanf(portEd.Text(), "%d", &pp)
		saveIni(pp, userEd.Text(), passEd.Text(), autoChk.Checked())
		logf("配置已保存，服务已重启")
	} else {
		logf("启动失败: %v", err)
		walk.MsgBox(mw, "启动失败", err.Error(), walk.MsgBoxIconWarning)
	}
	refreshButtons()
}

func onStopClicked() {
	stopServer()
	refreshButtons()
}

func onOpenAuthKeysClicked() {
	p := authKeysPath()
	if _, err := os.Stat(p); os.IsNotExist(err) {
		header := "# 公钥登录授权文件：每行一个 OpenSSH 公钥，例如\n" +
			"# ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAA... my-laptop\n" +
			"# 修改后立即生效，无需重启服务\n"
		if err := os.WriteFile(p, []byte(header), 0644); err != nil {
			logf("创建授权文件失败: %v", err)
			return
		}
	}
	if err := exec.Command("notepad.exe", p).Start(); err != nil {
		logf("打开记事本失败: %v", err)
	}
	logf("已打开授权密钥文件: %s", filepath.Base(p))
}

func main() {
	port := flag.Int("port", 58022, "监听端口")
	user := flag.String("user", "", "登录用户名（留空=自动生成 minissh-计算机名）")
	pass := flag.String("pass", "", "登录密码（留空=首次运行自动随机生成）")
	autostart := flag.Bool("autostart", false, "启动后自动开始监听")
	flag.Parse()

	dbgPath := filepath.Join(os.TempDir(), "minissh_debug.log")
	dbg, _ = os.OpenFile(dbgPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0666)
	defer dbg.Close()
	dbgLog("=== 程序启动 port=%d user=%s autostart=%v ===", *port, *user, *autostart)

	// baseline from saved ini; explicit command-line flags override it
	elevated := isElevated()
	p, u, pw, as := *port, *user, *pass, *autostart
	adminWanted := false
	if cPort, cUser, cPass, cAuto, cAdmin, ok := loadIni(); ok {
		dbgLog("读取配置文件: port=%d user=%s autostart=%v admin=%v elevated=%v", cPort, cUser, cAuto, cAdmin, elevated)
		if !flagPassed("-port") {
			p = cPort
		}
		if !flagPassed("-user") {
			u = cUser
		}
		if !flagPassed("-pass") {
			pw = cPass
		}
		if !flagPassed("-autostart") {
			as = cAuto
		}
		adminWanted = cAdmin
	} else {
		// first run: generate default credentials and persist them
		if u == "" {
			u = defaultUsername()
		}
		if pw == "" {
			pw = genPassword(16)
		}
		as = true
		dbgLog("首次运行，已生成默认配置: port=%d user=%s", p, u)
	}
	if elevated {
		adminWanted = true
	}
	st.adminWanted = adminWanted

	// user asked for admin but we are not elevated: relange self with UAC
	if !elevated && st.adminWanted {
		saveIni(p, u, pw, as)
		dbgLog("管理员自启: 尝试提权重启...")
		if relaunchElevatedErr := relaunchElevated(); relaunchElevatedErr != nil {
			dbgLog("提权重启失败(用户取消或出错), 继续以普通权限运行: %v", relaunchElevatedErr)
		} else {
			dbgLog("提权重启成功，退出当前实例")
			return
		}
	}

	st.running = false

	appIcon, iconErr := loadAppIcon()
	if iconErr != nil {
		dbgLog("加载窗口图标失败(忽略): %v", iconErr)
		appIcon = nil
	}

	mwDecl := MainWindow{
		AssignTo: &mw,
		Title:    "Mini SSH Server",
		MinSize:  Size{Width: 520, Height: 460},
		Size:     Size{Width: 520, Height: 460},
		Font:     Font{Family: "Segoe UI", PointSize: 9},
		Layout:   VBox{Margins: Margins{Left: 14, Top: 12, Right: 14, Bottom: 12}, Spacing: 8},
		Children: []Widget{
			GroupBox{
				Title:  "设置",
				Layout: Grid{Columns: 2, Spacing: 10},
				Children: []Widget{
					Label{Text: "监听端口:"},
					Composite{
						Layout:  HBox{MarginsZero: true, Spacing: 8},
						MaxSize: Size{Height: 24},
						Children: []Widget{
							LineEdit{AssignTo: &portEd, Text: fmt.Sprint(p), MaxSize: Size{Width: 220}},
							Label{AssignTo: &statusLb, Text: "○ 未运行", TextColor: walk.RGB(204, 61, 61)},
							VSpacer{},
						},
					},
					Label{Text: "用户名:"},
					Composite{
						Layout:  HBox{MarginsZero: true},
						MaxSize: Size{Height: 24},
						Children: []Widget{
							LineEdit{AssignTo: &userEd, Text: u, MaxSize: Size{Width: 220}},
							VSpacer{},
						},
					},
					Label{Text: "密码:"},
					Composite{
						Layout:  HBox{MarginsZero: true},
						MaxSize: Size{Height: 24},
						Children: []Widget{
							LineEdit{AssignTo: &passEd, Text: pw, MaxSize: Size{Width: 220}},
							VSpacer{},
						},
					},
					// 服务控制按钮行(启动/停止/保存并重启): 用户要求紧跟密码行之后
					Composite{
						Layout:     HBox{MarginsZero: true, Spacing: 8},
						ColumnSpan: 2,
						Children: []Widget{
							PushButton{AssignTo: &startBtn, Text: "启动服务", MinSize: Size{Width: 96}, OnClicked: onStartClicked},
							PushButton{AssignTo: &stopBtn, Text: "停止服务", MinSize: Size{Width: 96}, OnClicked: onStopClicked, Enabled: false},
							PushButton{AssignTo: &restartBtn, Text: "保存并重启服务", MinSize: Size{Width: 120}, OnClicked: onSaveRestartClicked},
							HSpacer{},
						},
					},
					CheckBox{AssignTo: &autoChk, Text: "启动程序后自动开始监听（记住配置）", Checked: as, ColumnSpan: 2},
					CheckBox{AssignTo: &adminChk, Text: "以管理员身份运行（勾选后自动提权重启，每次启动需 UAC 确认）", Checked: adminWanted, ColumnSpan: 2, OnClicked: onAdminChkClicked},
					Label{Text: "密钥:"},
					Composite{
						Layout:  HBox{MarginsZero: true, Spacing: 8},
						MaxSize: Size{Height: 24},
						Children: []Widget{
							PushButton{Text: "授权密钥", MinSize: Size{Width: 90}, OnClicked: onOpenAuthKeysClicked},
							VSpacer{},
						},
					},
					Label{Text: "功能: SSH 远程命令行 + SFTP 文件传输（同端口同账号，WinSCP/psftp 可连）", ColumnSpan: 2},
				},
			},
			GroupBox{
				Title:  "日志",
				Layout: VBox{},
				Children: []Widget{
					TextEdit{AssignTo: &logTE, ReadOnly: true, VScroll: true},
				},
			},
		},
	}
	if appIcon != nil {
		// set icon only when loaded, walk panics on nil icons
		mwDecl.Icon = appIcon
	}
	if err := mwDecl.Create(); err != nil {
		dbgLog("窗口创建失败: %v", err)
		walk.MsgBox(nil, "错误", err.Error(), walk.MsgBoxIconError)
		return
	}
	dbgLog("窗口创建成功")

	mw.Closing().Attach(func(cancelled *bool, reason walk.CloseReason) {
		pp := 0
		fmt.Sscanf(portEd.Text(), "%d", &pp)
		saveIni(pp, userEd.Text(), passEd.Text(), autoChk.Checked())
		dbgLog("窗口关闭，配置已保存")
	})

	if as {
		dbgLog("自动启动中...")
		onStartClicked()
		dbgLog("自动启动完成")
	}

	// 在消息循环运行后于 UI 线程上再刷新一次状态颜色:
	// 窗口显示前设置的颜色会被首帧绘制丢弃
	mw.Synchronize(refreshButtons)

	mw.Run()
}
