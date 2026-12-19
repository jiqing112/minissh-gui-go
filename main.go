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
	"errors"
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
	"unicode/utf16"
	"unicode/utf8"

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
	maxFailEd  *walk.NumberEdit
	lockSecsEd *walk.NumberEdit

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

const (
	defaultPort     = 58022
	defaultMaxFail  = 5  // 同一来源 IP 连续密码错误多少次后锁定; 0 = 不限制
	defaultLockSecs = 60 // 锁定时长(秒)
)

// settings 是 ini 里的配置。"以管理员身份运行"不在这里, 它单独放在 appState.adminWanted
type settings struct {
	port     int
	user     string
	pass     string
	auto     bool
	maxFail  int // 连续密码错误多少次后锁定该来源, 0 = 不限制
	lockSecs int // 锁定时长(秒)
}

func defaultSettings() settings {
	return settings{port: defaultPort, maxFail: defaultMaxFail, lockSecs: defaultLockSecs}
}

func loadIni() (s settings, admin, ok bool) {
	data, err := os.ReadFile(iniPath())
	if err != nil {
		return settings{}, false, false
	}
	s = defaultSettings()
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
				s.port, ok = n, true
			}
		case "user":
			s.user, ok = v, true
		case "pass":
			s.pass, ok = v, true
		case "autostart":
			s.auto, ok = v == "1", true
		case "admin":
			admin, ok = v == "1", true
		case "maxfail":
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				s.maxFail = n
			}
		case "locktime":
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				s.lockSecs = n
			}
		}
	}
	return s, admin, ok
}

func saveIni(s settings) {
	st.mu.Lock()
	admin := st.adminWanted
	st.mu.Unlock()
	content := fmt.Sprintf("port=%d\nuser=%s\npass=%s\nautostart=%d\nadmin=%d\nmaxfail=%d\nlocktime=%d\n",
		s.port, s.user, s.pass, b2i(s.auto), b2i(admin), s.maxFail, s.lockSecs)
	if err := os.WriteFile(iniPath(), []byte(content), 0644); err != nil {
		logf("配置保存失败: %v", err)
	}
}

// guiSettings 读取界面上的配置。只能在 UI 线程调用。
func guiSettings() settings {
	pp := 0
	fmt.Sscanf(portEd.Text(), "%d", &pp)
	return settings{
		port: pp, user: userEd.Text(), pass: passEd.Text(), auto: autoChk.Checked(),
		maxFail: int(maxFailEd.Value()), lockSecs: int(lockSecsEd.Value()),
	}
}

// ---- 登录失败限制: 同一来源 IP 连续密码错误达到阈值后, 锁一段时间内的密码登录 ----
//
// 只管密码认证。公钥认证不参与计数也不受锁定影响: 客户端通常会先逐个"询问"自己的每把公钥
// 能不能用 (x/crypto 对这种询问同样回调 PublicKeyCallback), 把它们算作失败的话,
// 带了几把钥匙的客户端还没轮到输密码就把自己锁住了; 而公钥本身也猜不了。

type failRecord struct {
	count       int
	lockedUntil time.Time
	seen        time.Time // 最近一次失败, 用于清理长期不动的记录
}

var (
	authFailMu sync.Mutex
	authFails  = map[string]*failRecord{}
)

func sourceIP(addr net.Addr) string {
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		host = addr.String()
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.String()
	}
	return host
}

// authLocked 报告来源 IP 当前是否处于锁定期
func authLocked(ip string) bool {
	authFailMu.Lock()
	defer authFailMu.Unlock()
	r := authFails[ip]
	return r != nil && time.Now().Before(r.lockedUntil)
}

// authFailed 记一次密码错误。remaining > 0 表示记完之后该来源处于锁定期 (remaining 是剩余时间),
// justLocked 表示这一次正好触发了锁定。锁定期间的失败不延长锁定; 锁定期过后重新计数。
func authFailed(ip string, maxFail, lockSecs int) (remaining time.Duration, justLocked bool) {
	if maxFail <= 0 {
		return 0, false
	}
	now := time.Now()
	authFailMu.Lock()
	defer authFailMu.Unlock()
	for k, r := range authFails {
		if now.Sub(r.seen) > time.Hour && !now.Before(r.lockedUntil) {
			delete(authFails, k)
		}
	}
	r := authFails[ip]
	if r == nil {
		r = &failRecord{}
		authFails[ip] = r
	}
	r.seen = now
	if left := time.Until(r.lockedUntil); left > 0 {
		return left, false
	}
	if !r.lockedUntil.IsZero() {
		r.count, r.lockedUntil = 0, time.Time{}
	}
	r.count++
	if r.count >= maxFail {
		r.lockedUntil = now.Add(time.Duration(lockSecs) * time.Second)
		return time.Until(r.lockedUntil), true
	}
	return 0, false
}

// authOK 密码登录成功, 清零该来源的连续失败计数
func authOK(ip string) {
	authFailMu.Lock()
	delete(authFails, ip)
	authFailMu.Unlock()
}

// authDenied 处理一次被拒绝的密码认证: 拖慢在线猜密码、记数、必要时锁定并写日志, 返回给 ssh 库的错误
func authDenied(ip string, maxFail, lockSecs int, what string) error {
	if maxFail > 0 {
		time.Sleep(time.Second) // 拖慢在线猜密码
	}
	left, now := authFailed(ip, maxFail, lockSecs)
	switch {
	case now:
		logf("%s；来源 %s 连续密码错误达到 %d 次，锁定 %d 秒", what, ip, maxFail, lockSecs)
	case left > 0:
		logf("%s；来源 %s 处于锁定期，还需等待 %d 秒", what, ip, int(left.Seconds())+1)
	default:
		logf("%s (来源 %s)", what, ip)
	}
	return fmt.Errorf("auth denied")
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
		saveIni(guiSettings())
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
		saveIni(guiSettings())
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

func startServer(s settings) error {
	st.mu.Lock()
	if st.running {
		st.mu.Unlock()
		return fmt.Errorf("服务已在运行")
	}
	if s.port <= 0 || s.port > 65535 {
		dbgLog("startServer: 端口无效 %d", s.port)
		st.mu.Unlock()
		return fmt.Errorf("端口无效: %d", s.port)
	}
	if s.pass == "" {
		st.mu.Unlock()
		return fmt.Errorf("请先设置登录密码")
	}
	st.port, st.user, st.pass = s.port, s.user, s.pass
	st.mu.Unlock()

	signer, err := loadHostKey()
	if err != nil {
		return fmt.Errorf("主机密钥: %v", err)
	}

	maxFail, lockSecs := s.maxFail, s.lockSecs
	config := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			ip := sourceIP(c.RemoteAddr())
			if authLocked(ip) {
				return nil, authDenied(ip, maxFail, lockSecs, fmt.Sprintf("认证被拒绝(锁定期间不检查密码): %s@%s", c.User(), c.RemoteAddr()))
			}
			st.mu.Lock()
			u, pw := st.user, st.pass
			st.mu.Unlock()
			userOK := u == "" || subtle.ConstantTimeCompare([]byte(c.User()), []byte(u)) == 1
			passOK := subtle.ConstantTimeCompare(pass, []byte(pw)) == 1
			if userOK && passOK {
				authOK(ip)
				logf("登录成功: %s@%s", c.User(), c.RemoteAddr())
				return &ssh.Permissions{}, nil
			}
			return nil, authDenied(ip, maxFail, lockSecs, fmt.Sprintf("密码错误: %s@%s", c.User(), c.RemoteAddr()))
		},
		// 不参与登录失败限制, 行为与 v1.2.5 相同 (见文件前面对此的说明)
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

	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", s.port))
	if err != nil {
		dbgLog("startServer: 监听失败 %v", err)
		return fmt.Errorf("监听失败: %v", err)
	}
	dbgLog("startServer: 监听成功 :%d", s.port)

	st.mu.Lock()
	st.listener = ln
	st.running = true
	st.mu.Unlock()

	logf("SSH 服务已启动，监听端口 %d", s.port)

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
		// 密码/公钥错误已经写在界面日志里; 这里只记协议层面的失败, 例如客户端在认证中途重发了服务请求
		var authErr *ssh.ServerAuthError
		if !errors.As(err, &authErr) {
			dbgLog("连接未通过握手 %s: %v", c.RemoteAddr(), err)
		}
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
			// 终端(如 UniTerm)的 shell 集成探测命令: 静默成功, 不产生噪音。
			// 只认很短的命令, 正常使用中提到这个字样的长命令照常执行; 回完退出码要直接结束会话, 否则客户端会一直等
			if len(trimmed) <= 256 && (strings.Contains(trimmed, "__UNITERM") || strings.HasPrefix(trimmed, "$__uniterm")) {
				logf("忽略终端集成探测: %s", trimmed)
				ctx.ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
				return
			}
			if trimmed == scriptCommand {
				logf("脚本通道 (user=%s)", user)
				runScript(ctx.ch)
				return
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
				logf("脚本通道 (user=%s)", user)
				runScript(ch)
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
	// 命令串原样接在 cmd /C 后面, 和在 cmd 窗口里敲的效果一致: 双引号、带空格的路径、结尾的反斜杠都正常。
	// 不用 exec.Command("cmd", "/C", command): 那样 Go 会把整个命令当一个参数转义, 内层引号变成 \",
	// 带空格的命令被补上一对引号后输出末尾还会多出一个 "
	command = strings.TrimRight(command, "\r\n")
	if strings.ContainsAny(command, "\r\n") {
		// cmd 只执行第一行, 其余部分会被静默丢掉
		fmt.Fprint(ch.Stderr(), "minissh: exec 命令里不能有换行；多行脚本请走脚本通道 (ssh -T 主机 < a.ps1，或把命令写成 minissh-script)\r\n")
		ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{1}))
		return
	}
	cmd := exec.Command("cmd")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CmdLine: "cmd /C " + command}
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

// ---- 脚本通道: 把 stdin 读到 EOF 为止的全部内容当成一个 PowerShell 脚本执行 ----

// 在 exec 里执行这个命令同样进入脚本通道, 客户端因此不必去申请"不带 PTY 的 shell"
const scriptCommand = "minissh-script"

// 一次脚本最多接收的字节数
const maxScriptBytes = 32 << 20

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// runScript 不走 `powershell -Command -`: 那样是逐行执行, 遇到多行代码块会从那一行起静默丢弃。
// 这里把脚本正文包进同一个临时 .ps1 的 try 块里再用 -File 跑 (不能拆成两个文件再点调用:
// 那样脚本里的 exit N 传不到进程退出码)。于是:
//   - 多行、中文、exit N 都是正常的脚本语义
//   - cmdlet 报错、最后一条语句失败、语法错误都返回 1, 报错文本是英文
//   - 输出统一 UTF-8
func runScript(ch ssh.Channel) {
	exit1 := func(msg string) {
		fmt.Fprintf(ch.Stderr(), "minissh: %s\r\n", msg)
		ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{1}))
	}

	// 先把脚本收完再执行: 客户端必须发送 EOF 表示脚本结束
	body, err := io.ReadAll(io.LimitReader(ch, maxScriptBytes+1))
	if err != nil {
		exit1(fmt.Sprintf("读取脚本失败: %v", err))
		return
	}
	if len(body) > maxScriptBytes {
		exit1(fmt.Sprintf("脚本超过 %d 字节上限", maxScriptBytes))
		return
	}
	src := scriptText(body)
	if hasScriptHeader(src) {
		exit1("脚本不能以 param() 或 using 语句开头 (包装代码必须排在脚本最前面, 而这两者只能是脚本的第一条语句), 请去掉或改写后重试")
		return
	}
	logf("执行脚本 (%d 字节)", len(body))

	file, err := os.CreateTemp("", "minissh-script-*.ps1")
	if err != nil {
		exit1(fmt.Sprintf("创建临时文件失败: %v", err))
		return
	}
	defer os.Remove(file.Name())

	var b bytes.Buffer
	b.Write(utf8BOM)
	b.WriteString("$ErrorActionPreference = 'Stop'\r\n[Console]::OutputEncoding = [Text.Encoding]::UTF8\r\ntry {\r\n")
	b.WriteString(src)
	if src != "" && !strings.HasSuffix(src, "\n") {
		b.WriteString("\r\n")
	}
	b.WriteString("if (-not $?) { exit 1 }\r\nexit 0\r\n} catch {\r\n    [Console]::Error.WriteLine('ERR: ' + $_)\r\n    exit 1\r\n}\r\n")
	if _, err := file.Write(b.Bytes()); err != nil {
		file.Close()
		exit1(fmt.Sprintf("写入脚本失败: %v", err))
		return
	}
	file.Close()

	// 先把控制台代码页切成 65001 再启动 PowerShell: 这样 PowerShell 自己的报错文本(包括语法错误)全部是英文,
	// 不会在中文 Windows 上混出一段系统代码页编码的中文。退出码经 cmd /C 原样返回。
	// 路径通过环境变量传入: 临时目录和用户名里有空格、& 之类字符也不会破坏命令行
	cmd := exec.Command("cmd")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow: true,
		CmdLine:    `/C chcp 65001>nul & "%MINISSH_POWERSHELL%" -NoProfile -NonInteractive -ExecutionPolicy Bypass -File "%MINISSH_SCRIPT%"`,
	}
	cmd.Env = append(os.Environ(),
		"MINISSH_POWERSHELL="+powershellPath(),
		"MINISSH_SCRIPT="+file.Name(),
	)
	cmd.Stdout = ch
	cmd.Stderr = ch.Stderr()
	sendExitStatus(ch, cmd.Run())
}

// powershellPath 返回 Windows PowerShell 5.1 的绝对路径, 不依赖 PATH
func powershellPath() string {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	return filepath.Join(root, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
}

// scriptText 把收到的脚本规范成不带 BOM 的 UTF-8 文本 (写临时文件时再统一加 UTF-8 BOM)。
// Windows PowerShell 5.1 读不带 BOM 的文件时按系统代码页解码, 中文会乱码;
// 所以没有 BOM 又不是合法 UTF-8 的内容, 按系统代码页(中文 Windows 是 GBK)解码。
func scriptText(body []byte) string {
	switch {
	case bytes.HasPrefix(body, utf8BOM):
		return string(body[len(utf8BOM):])
	case bytes.HasPrefix(body, []byte{0xFF, 0xFE}):
		return utf16Decode(body[2:], false)
	case bytes.HasPrefix(body, []byte{0xFE, 0xFF}):
		return utf16Decode(body[2:], true)
	case utf8.Valid(body):
		return string(body)
	default:
		return decodeACP(body)
	}
}

// utf16Decode 解码不带 BOM 的 UTF-16 文本
func utf16Decode(b []byte, bigEndian bool) string {
	units := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		lo, hi := b[i], b[i+1]
		if bigEndian {
			lo, hi = hi, lo
		}
		units = append(units, uint16(hi)<<8|uint16(lo))
	}
	return string(utf16.Decode(units))
}

// decodeACP 按系统 ANSI 代码页把字节解码成 UTF-8 文本
func decodeACP(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	n, err := windows.MultiByteToWideChar(windows.GetACP(), 0, &b[0], int32(len(b)), nil, 0)
	if err != nil || n == 0 {
		return string(b)
	}
	w := make([]uint16, n)
	if _, err := windows.MultiByteToWideChar(windows.GetACP(), 0, &b[0], int32(len(b)), &w[0], int32(n)); err != nil {
		return string(b)
	}
	return windows.UTF16ToString(w)
}

// hasScriptHeader 判断脚本的第一条语句是不是 param 块或 using 语句。这两者只能是脚本的第一条语句,
// 而包装代码必须排在脚本最前面, 两者冲突 (param 冲突时 PowerShell 只返回 1, 不输出任何内容), 所以提前拦下来。
// 开头的 [Type]::Method(...) 是普通语句, 不能当成 param 前面的属性: 属性只有后面紧跟 param 才算数。
func hasScriptHeader(src string) bool {
	i := skipBlank(src, 0)
	if hasKeyword(src[i:], "using") {
		return true
	}
	// 跳过贴在 param 前面的属性, 如 [CmdletBinding()] / [Parameter(Mandatory)] / [OutputType([string])]
	for i < len(src) && src[i] == '[' {
		j := skipBrackets(src, i)
		if j < 0 {
			return false
		}
		i = skipBlank(src, j)
	}
	return hasKeyword(src[i:], "param")
}

// skipBlank 跳过从 i 开始的空白和注释, 返回第一条实际内容的位置
func skipBlank(src string, i int) int {
	for i < len(src) {
		switch {
		case strings.ContainsRune(" \t\r\n\f\v", rune(src[i])):
			i++
		case strings.HasPrefix(src[i:], "<#"): // 块注释
			j := strings.Index(src[i+2:], "#>")
			if j < 0 {
				return len(src)
			}
			i += j + 4
		case src[i] == '#': // 行注释
			j := strings.IndexByte(src[i:], '\n')
			if j < 0 {
				return len(src)
			}
			i += j + 1
		default:
			return i
		}
	}
	return i
}

// skipBrackets 返回与 src[i] 处 '[' 配对的 ']' 之后的位置, 括号不配对返回 -1
func skipBrackets(src string, i int) int {
	depth := 0
	for ; i < len(src); i++ {
		switch src[i] {
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return -1
}

// hasKeyword 判断 s 是否以关键字 word 开头 (后面不能再跟字母、数字、下划线)
func hasKeyword(s, word string) bool {
	return len(s) > len(word) && strings.EqualFold(s[:len(word)], word) && !isWordByte(s[len(word)])
}

func isWordByte(c byte) bool {
	return isLetter(c) || (c >= '0' && c <= '9') || c == '_'
}

func isLetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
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
	s := guiSettings()
	if err := startServer(s); err == nil {
		saveIni(s)
	} else {
		logf("启动失败: %v", err)
		walk.MsgBox(mw, "启动失败", err.Error(), walk.MsgBoxIconWarning)
	}
	refreshButtons()
}

func onSaveRestartClicked() {
	if st.running {
		stopServer()
	}
	s := guiSettings()
	if err := startServer(s); err == nil {
		saveIni(s)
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
	adv := defaultSettings()
	if s, cAdmin, ok := loadIni(); ok {
		adv = s
		dbgLog("读取配置文件: port=%d user=%s autostart=%v admin=%v maxfail=%d elevated=%v", s.port, s.user, s.auto, cAdmin, s.maxFail, elevated)
		if !flagPassed("-port") {
			p = s.port
		}
		if !flagPassed("-user") {
			u = s.user
		}
		if !flagPassed("-pass") {
			pw = s.pass
		}
		if !flagPassed("-autostart") {
			as = s.auto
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
		saveIni(settings{port: p, user: u, pass: pw, auto: as, maxFail: adv.maxFail, lockSecs: adv.lockSecs})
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
		MinSize:  Size{Width: 520, Height: 494},
		Size:     Size{Width: 520, Height: 494},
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
					Label{Text: "登录保护:"},
					Composite{
						Layout:  HBox{MarginsZero: true, Spacing: 6},
						MaxSize: Size{Height: 24},
						Children: []Widget{
							NumberEdit{AssignTo: &maxFailEd, Value: float64(adv.maxFail), MinValue: 0, MaxValue: 100000, Decimals: 0, Increment: 1, MaxSize: Size{Width: 64}},
							Label{Text: "次密码错误后锁定"},
							NumberEdit{AssignTo: &lockSecsEd, Value: float64(adv.lockSecs), MinValue: 1, MaxValue: 86400, Decimals: 0, Increment: 1, MaxSize: Size{Width: 64}},
							Label{Text: "秒（次数填 0 = 不限制）"},
							VSpacer{},
						},
					},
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
		saveIni(guiSettings())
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
