package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/UserExistsError/conpty"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/windows"
)

// ---- 回环集成测试 ----
//
// 在 127.0.0.1 的临时端口上起一个真实的服务端: 配置和连接处理与 startServer 相同, 只是不开界面、只听回环地址。
// 客户端是 x/crypto 的 ssh 包。测试会真的启动 cmd / PowerShell / ConPTY, 只能在 Windows 上跑 (整个项目本来就如此)。

type testServer struct {
	addr    string
	hostKey ssh.Signer
	pass    string
}

func testSettings() settings {
	return settings{port: 2222, user: "tester", pass: "pw", maxFail: 0, lockSecs: 60}
}

// newTestHostKey 给测试服务端现生成一把主机密钥
func newTestHostKey(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostKey, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return hostKey
}

// testConfig 按设置构造与 startServer 相同的服务端配置, 带上一把临时主机密钥
func testConfig(t *testing.T, s settings) (*ssh.ServerConfig, ssh.Signer) {
	t.Helper()
	hostKey := newTestHostKey(t)
	config := newServerConfig(s)
	config.AddHostKey(hostKey)
	return config, hostKey
}

func startTestServer(t *testing.T, s settings) *testServer {
	t.Helper()
	config, hostKey := testConfig(t, s)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	st.mu.Lock()
	if st.running {
		st.mu.Unlock()
		ln.Close()
		t.Fatal("a previous test server is still running")
	}
	st.listener, st.conns, st.running = ln, nil, true
	st.mu.Unlock()
	go acceptLoop(ln, config)
	t.Cleanup(stopServer)

	return &testServer{addr: ln.Addr().String(), hostKey: hostKey, pass: s.pass}
}

func (ts *testServer) port() string {
	_, port, _ := net.SplitHostPort(ts.addr)
	return port
}

// dial 用给定的认证方式连上去; 主机密钥只认这个测试服务端自己的那把
func (ts *testServer) dial(t *testing.T, auth ...ssh.AuthMethod) *ssh.Client {
	t.Helper()
	conn, err := ssh.Dial("tcp", ts.addr, &ssh.ClientConfig{
		User:            "tester",
		Auth:            auth,
		HostKeyCallback: ssh.FixedHostKey(ts.hostKey.PublicKey()),
		Timeout:         10 * time.Second,
	})
	if err != nil {
		t.Fatalf("dial %s: %v", ts.addr, err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// outputPump 在后台把一条输出一直读进缓冲。终端测试必须有人持续读: 没人读的时候输出管道一写满, 终端就被憋住了。
type outputPump struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func startOutputPump(r io.Reader) *outputPump {
	p := &outputPump{}
	go func() { _, _ = io.Copy(p, r) }()
	return p
}

func (p *outputPump) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.buf.Write(b)
}

// text 返回到目前为止读到的全部输出
func (p *outputPump) text() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.buf.String()
}

// waitUntil 等到从 from 往后第 count 个 want 出现, 返回它的结束位置
func (p *outputPump) waitUntil(t *testing.T, from int, want string, count int, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		s := p.text()
		if i := indexOfNth(s[from:], want, count); i >= 0 {
			return from + i + len(want)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %q x%d; output so far:\n%q", want, count, s)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// indexOfNth 返回第 count 个 sub 的位置
func indexOfNth(s, sub string, count int) int {
	i := -len(sub)
	for ; count > 0; count-- {
		j := strings.Index(s[i+len(sub):], sub)
		if j < 0 {
			return -1
		}
		i += len(sub) + j
	}
	return i
}

func TestServerExecChannel(t *testing.T) {
	resetLogForTest(t)
	ts := startTestServer(t, testSettings())
	client := ts.dial(t, ssh.Password(ts.pass))

	run := func(command string) (stdout, stderr string, code int) {
		t.Helper()
		sess, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		var out, errOut bytes.Buffer
		sess.Stdout, sess.Stderr = &out, &errOut
		err = sess.Run(command)
		if ee, ok := err.(*ssh.ExitError); ok {
			code = ee.ExitStatus()
		} else if err != nil {
			t.Fatalf("run %q: %v", command, err)
		}
		return out.String(), errOut.String(), code
	}

	// 命令原样交给 cmd /C: 双引号照常 (v1.3.0 的行为不能因为换了启动方式而变)
	if out, errOut, code := run(`cmd /C echo "a b"`); code != 0 || strings.TrimSpace(out) != `"a b"` || errOut != "" {
		t.Fatalf(`echo "a b": code=%d out=%q err=%q`, code, out, errOut)
	}
	// 退出码原样回传
	if _, _, code := run(`cmd /C exit 3`); code != 3 {
		t.Fatalf("exit 3 came back as %d", code)
	}
	// stdout / stderr 分流
	if out, errOut, code := run(`cmd /C "echo to-stdout & echo to-stderr 1>&2"`); code != 0 ||
		strings.TrimSpace(out) != "to-stdout" || strings.TrimSpace(errOut) != "to-stderr" {
		t.Fatalf("stream separation: code=%d out=%q err=%q", code, out, errOut)
	}
	// 多行命令直接拒绝, 第一行也不执行
	if out, errOut, code := run("echo first\necho second"); code != 1 || out != "" || !strings.Contains(errOut, "exec 命令里不能有换行") {
		t.Fatalf("multi-line exec: code=%d out=%q err=%q", code, out, errOut)
	}
	// 每条命令都记进了日志, 登录名是转义过的; 被拒绝的那条也在, 命令里的换行同样转义过 ——
	// 否则一条带换行的命令就能在日志里插进一行假的“登录成功”
	if log := logSnapshot(); !strings.Contains(log, "登录成功: tester@") || !strings.Contains(log, `执行: cmd /C exit 3 (user=tester)`) ||
		!strings.Contains(log, `拒绝执行 (命令含换行): "echo first\necho second" (user=tester)`) {
		t.Fatalf("unexpected log:\n%s", log)
	}
}

// 带终端的 exec 命令里有换行时同样直接拒绝。以前只有不带终端的路径拒绝; 带终端时命令原样交给 cmd,
// cmd 悄悄只执行第一行, 退出码还是 0。
func TestServerPTYExecRejectsNewlines(t *testing.T) {
	if !conpty.IsConPtyAvailable() {
		t.Skip("ConPTY is not available on this system")
	}
	resetLogForTest(t)
	ts := startTestServer(t, testSettings())
	sess, err := ts.dial(t, ssh.Password(ts.pass)).NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := sess.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err != nil {
		t.Fatalf("pty-req: %v", err)
	}
	var out, errOut bytes.Buffer
	sess.Stdout, sess.Stderr = &out, &errOut

	err = sess.Run("echo first\necho second")
	if ee, ok := err.(*ssh.ExitError); !ok || ee.ExitStatus() != 1 {
		t.Fatalf("want exit status 1, got %v (output %q)", err, out.String())
	}
	// 第一行也没有执行; 带终端的会话输出是合在一起的, 说明写在同一个流里
	if strings.Contains(out.String(), "first") || !strings.Contains(out.String(), "exec 命令里不能有换行") {
		t.Fatalf("the first line must not run and the reason must reach the client: out=%q err=%q", out.String(), errOut.String())
	}
}

func TestServerScriptChannel(t *testing.T) {
	resetLogForTest(t)
	ts := startTestServer(t, testSettings())
	sess, err := ts.dial(t, ssh.Password(ts.pass)).NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	sess.Stdin = strings.NewReader("'共 ' + (1 + 2) + ' 个'\nexit 3\n")
	var out, errOut bytes.Buffer
	sess.Stdout, sess.Stderr = &out, &errOut

	err = sess.Run(scriptCommand)
	if ee, ok := err.(*ssh.ExitError); !ok || ee.ExitStatus() != 3 {
		t.Fatalf("script: want exit 3, got %v (stderr %q)", err, errOut.String())
	}
	// 脚本通道的输出是 UTF-8
	if got, want := out.String(), "共 3 个\r\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
}

func TestServerPublicKeyAuth(t *testing.T) {
	resetLogForTest(t)
	_, authorized, _ := ed25519.GenerateKey(rand.Reader)
	authorizedSigner, err := ssh.NewSignerFromKey(authorized)
	if err != nil {
		t.Fatal(err)
	}
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	otherSigner, err := ssh.NewSignerFromKey(other)
	if err != nil {
		t.Fatal(err)
	}
	useTempAuthorizedKeys(t, authorizedSigner.PublicKey())
	ts := startTestServer(t, testSettings())

	// 不在授权名单里的钥匙进不来, 日志里也绝不能出现“登录成功”
	conn, err := ssh.Dial("tcp", ts.addr, &ssh.ClientConfig{
		User: "tester", Auth: []ssh.AuthMethod{ssh.PublicKeys(otherSigner)},
		HostKeyCallback: ssh.FixedHostKey(ts.hostKey.PublicKey()), Timeout: 10 * time.Second,
	})
	if err == nil {
		conn.Close()
		t.Fatal("an unauthorized key was accepted")
	}
	if log := logSnapshot(); !strings.Contains(log, "公钥认证失败(未授权)") || strings.Contains(log, "登录成功") {
		t.Fatalf("unexpected log after an unauthorized key:\n%s", log)
	}

	// 授权的钥匙进得来, 成功日志恰好一条
	ts.dial(t, ssh.PublicKeys(authorizedSigner))
	if n := strings.Count(logSnapshot(), "公钥登录成功: tester@"); n != 1 {
		t.Fatalf("want exactly one success line, got %d:\n%s", n, logSnapshot())
	}
}

func TestStopServerClosesConnections(t *testing.T) {
	resetLogForTest(t)
	ts := startTestServer(t, testSettings())
	client := ts.dial(t, ssh.Password(ts.pass))
	sess, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}

	// 一条跑着的命令 (exec 启动的进程按设计不随会话结束, 这里只让它跑几秒)
	done := make(chan error, 1)
	go func() { done <- sess.Run(`cmd /C ping -n 4 127.0.0.1 >nul`) }()
	time.Sleep(300 * time.Millisecond)

	stopServer()

	// 已登录的会话随连接一起结束
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the session survived stopServer")
	}
	// 也不再接受新连接
	if c, err := net.DialTimeout("tcp", ts.addr, 500*time.Millisecond); err == nil {
		c.Close()
		t.Fatal("the listener still accepts connections after stopServer")
	}
}

func TestHandshakeTimeout(t *testing.T) {
	ts := startTestServer(t, testSettings())
	old := handshakeTimeout
	handshakeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { handshakeTimeout = old })

	// 连上来什么都不说: 到时间就被断开 (服务端一连上会先发自己的版本横幅, 之后就没有了)
	conn, err := net.Dial("tcp", ts.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	// io.ReadAll 读到 EOF (连接被对端关闭) 时返回 nil 错误
	if data, err := io.ReadAll(conn); err != nil {
		t.Fatalf("an idle connection should be dropped at the handshake timeout, got %q, %v", data, err)
	}
}

func TestHandshakeLimit(t *testing.T) {
	ts := startTestServer(t, testSettings())
	oldTimeout, oldMax := handshakeTimeout, maxHandshakes
	handshakeTimeout, maxHandshakes = 10*time.Second, 2
	t.Cleanup(func() { handshakeTimeout, maxHandshakes = oldTimeout, oldMax })

	var idle []net.Conn
	t.Cleanup(func() {
		for _, c := range idle {
			c.Close()
		}
	})
	for i := 0; i < 2; i++ {
		c, err := net.Dial("tcp", ts.addr)
		if err != nil {
			t.Fatal(err)
		}
		idle = append(idle, c)
	}
	time.Sleep(300 * time.Millisecond) // 等服务端把这两条登记成“正在握手”

	// 第三条: 不排队, 一连上就被关掉 (连版本横幅都来不及发)
	extra, err := net.Dial("tcp", ts.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer extra.Close()
	_ = extra.SetReadDeadline(time.Now().Add(5 * time.Second))
	data, err := io.ReadAll(extra)
	if err != nil || len(data) != 0 {
		t.Fatalf("a connection beyond the handshake limit should be closed at once, got %q, %v", data, err)
	}
	// 前两条不受影响, 还开着: 收到横幅之后一直等到读超时
	for i, c := range idle {
		_ = c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		data, err := io.ReadAll(c)
		if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
			t.Errorf("idle connection %d: want a read timeout (still open), got %q, %v", i, data, err)
		}
	}
}

// recordingConn 记下服务端在连接上设置过的读截止时间
type recordingConn struct {
	net.Conn
	deadlines []time.Time
}

func (r *recordingConn) SetReadDeadline(tm time.Time) error {
	r.deadlines = append(r.deadlines, tm)
	return r.Conn.SetReadDeadline(tm)
}

func TestReadDeadlineClearedAfterAuth(t *testing.T) {
	s := testSettings()
	config, hostKey := testConfig(t, s)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	st.listener, st.conns, st.running = ln, nil, true
	st.mu.Unlock()
	t.Cleanup(stopServer)
	ts := &testServer{addr: ln.Addr().String(), hostKey: hostKey, pass: s.pass}

	// 自己接连接, 好把它包一层记录截止时间的壳
	accepted := make(chan *recordingConn, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		rc := &recordingConn{Conn: c}
		accepted <- rc
		go handleConn(rc, config, ln)
	}()

	client := ts.dial(t, ssh.Password(ts.pass))
	sess, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Run(`cmd /C echo ok`); err != nil {
		t.Fatalf("exec after auth: %v", err)
	}

	rc := <-accepted
	if len(rc.deadlines) < 2 || rc.deadlines[0].IsZero() || !rc.deadlines[len(rc.deadlines)-1].IsZero() {
		t.Fatalf("want a read deadline during the handshake and none afterwards, got %v", rc.deadlines)
	}
}

// ---- 进程表: 用来确认终端里的进程真的结束了 ----

type procInfo struct {
	ppid uint32
	name string
}

func processTable(t *testing.T) map[uint32]procInfo {
	t.Helper()
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(snap)
	table := map[uint32]procInfo{}
	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	for err := windows.Process32First(snap, &pe); err == nil; err = windows.Process32Next(snap, &pe) {
		table[pe.ProcessID] = procInfo{ppid: pe.ParentProcessID, name: windows.UTF16ToString(pe.ExeFile[:])}
	}
	return table
}

func namedChildren(table map[uint32]procInfo, parent uint32, name string) map[uint32]bool {
	set := map[uint32]bool{}
	for pid, info := range table {
		if info.ppid == parent && strings.EqualFold(info.name, name) {
			set[pid] = true
		}
	}
	return set
}

func stillAlive(table map[uint32]procInfo, pids []uint32) []uint32 {
	var alive []uint32
	for _, pid := range pids {
		if _, ok := table[pid]; ok {
			alive = append(alive, pid)
		}
	}
	return alive
}

func keys(set map[uint32]bool) []uint32 {
	var out []uint32
	for pid := range set {
		out = append(out, pid)
	}
	return out
}

// consoleWidth 让终端里的程序把它看到的终端宽度打印出来 (字母 W 加数字), 不受代码页和系统语言影响
const consoleWidth = `powershell -NoProfile -Command "'W'+$Host.UI.RawUI.BufferSize.Width"`

// openTestShell 开一个带终端的交互 shell, 返回会话、它的输入端和持续读取输出的泵
func openTestShell(t *testing.T, ts *testServer, rows, cols int) (*ssh.Session, io.WriteCloser, *outputPump) {
	t.Helper()
	sess, err := ts.dial(t, ssh.Password(ts.pass)).NewSession()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sess.Close() })
	stdin, err := sess.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.RequestPty("xterm", rows, cols, ssh.TerminalModes{}); err != nil { // (term, 行, 列)
		t.Fatalf("pty-req: %v", err)
	}
	if err := sess.Shell(); err != nil {
		t.Fatalf("shell: %v", err)
	}
	return sess, stdin, startOutputPump(stdout)
}

// seeConsoleWidth 在终端里跑一次 consoleWidth, 等到终端里的程序报出 want 这个宽度
func seeConsoleWidth(t *testing.T, stdin io.Writer, out *outputPump, pos int, want string) int {
	t.Helper()
	if _, err := io.WriteString(stdin, consoleWidth+"\r"); err != nil {
		t.Fatal(err)
	}
	return out.waitUntil(t, pos, "W"+want, 1, 30*time.Second)
}

func resizeRequest(cols, rows uint32) []byte {
	return ssh.Marshal(struct{ Cols, Rows, PixW, PixH uint32 }{cols, rows, 0, 0})
}

func TestServerPTYSession(t *testing.T) {
	if !conpty.IsConPtyAvailable() {
		t.Skip("ConPTY is not available on this system")
	}
	resetLogForTest(t)
	ts := startTestServer(t, testSettings())
	self := uint32(os.Getpid())

	// 本进程直接拉起的 cmd.exe 先记下来, 别的测试留下的进程不算在这次头上
	before := namedChildren(processTable(t), self, "cmd.exe")

	sess, stdin, out := openTestShell(t, ts, 40, 100)
	pos := out.waitUntil(t, 0, "[MiniSSH session ready", 1, 20*time.Second)
	// 终端已经在跑: 再来一个 pty-req 按失败回 (一条会话只分配一个终端, 改尺寸用 window-change)
	ok, err := sess.SendRequest("pty-req", true, ssh.Marshal(struct {
		Term                   string
		Cols, Rows, PixW, PixH uint32
		Modes                  string
	}{"xterm", 7, 7, 0, 0, ""}))
	if err != nil || ok {
		t.Fatalf("a second pty-req on a running terminal should be refused: ok=%v err=%v", ok, err)
	}
	// 终端里的程序看到的宽度就是 pty-req 报来的列数
	pos = seeConsoleWidth(t, stdin, out, pos, "100")

	// 终端活着的时候连发一批没人回复的请求, 它们必须被收走。以前请求循环阻塞在等终端结束上,
	// 攒满 16 条以后 x/crypto 的读取循环就卡住, 整条连接再也不动。
	for i := 0; i < 40; i++ {
		if _, err := sess.SendRequest("window-change", false, resizeRequest(100, 40+uint32(i))); err != nil {
			t.Fatalf("window-change %d: %v", i, err)
		}
	}
	// 之后终端照样能用 (回显一次, 输出一次), 宽度没变
	if _, err := io.WriteString(stdin, "echo alive-marker\r"); err != nil {
		t.Fatal(err)
	}
	pos = out.waitUntil(t, pos, "alive-marker", 2, 10*time.Second)
	pos = seeConsoleWidth(t, stdin, out, pos, "100")

	// 窗口变了: 终端里的程序看到的宽度跟着变
	if _, err := sess.SendRequest("window-change", false, resizeRequest(40, 40)); err != nil {
		t.Fatal(err)
	}
	seeConsoleWidth(t, stdin, out, pos, "40")

	// 这个终端里的两级 cmd: 外层 cmd /C 是本进程拉起的, 内层 cmd /K 是它的子进程
	table := processTable(t)
	roots := map[uint32]bool{}
	for pid := range namedChildren(table, self, "cmd.exe") {
		if !before[pid] {
			roots[pid] = true
		}
	}
	if len(roots) == 0 {
		t.Fatal("the pty root cmd.exe is not a child of this process")
	}
	owned := keys(roots)
	for root := range roots {
		owned = append(owned, keys(namedChildren(table, root, "cmd.exe"))...)
	}

	// 关掉通道: 终端没法重新接上, 应当连同里面的进程一起结束
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		left := stillAlive(processTable(t), owned)
		if len(left) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("processes %v survived the closed channel", left)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// pty-req 之后、shell 之前报来的尺寸不能丢: 客户端只在这个时候报一次, 不会重发
func TestServerPTYResizeBeforeShell(t *testing.T) {
	if !conpty.IsConPtyAvailable() {
		t.Skip("ConPTY is not available on this system")
	}
	resetLogForTest(t)
	ts := startTestServer(t, testSettings())
	sess, err := ts.dial(t, ssh.Password(ts.pass)).NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	stdin, err := sess.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.RequestPty("xterm", 24, 100, ssh.TerminalModes{}); err != nil {
		t.Fatalf("pty-req: %v", err)
	}
	// 终端还没起来: 要求回复的 window-change 按失败回, 尺寸记下来
	ok, err := sess.SendRequest("window-change", true, resizeRequest(40, 24))
	if err != nil || ok {
		t.Fatalf("no terminal is running yet, the reply should be a failure; ok=%v err=%v", ok, err)
	}
	if err := sess.Shell(); err != nil {
		t.Fatalf("shell: %v", err)
	}
	out := startOutputPump(stdout)
	pos := out.waitUntil(t, 0, "[MiniSSH session ready", 1, 20*time.Second)
	pos = seeConsoleWidth(t, stdin, out, pos, "40")

	// 终端跑起来以后: 按成功回
	ok, err = sess.SendRequest("window-change", true, resizeRequest(60, 24))
	if err != nil || !ok {
		t.Fatalf("window-change on a running terminal: ok=%v err=%v", ok, err)
	}
	seeConsoleWidth(t, stdin, out, pos, "60")
}

func TestServerPTYExecKeepsTailOutput(t *testing.T) {
	if !conpty.IsConPtyAvailable() {
		t.Skip("ConPTY is not available on this system")
	}
	ts := startTestServer(t, testSettings())
	sess, err := ts.dial(t, ssh.Password(ts.pass)).NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := sess.RequestPty("xterm", 30, 120, ssh.TerminalModes{}); err != nil { // (term, 行, 列)
		t.Fatalf("pty-req: %v", err)
	}
	var out bytes.Buffer
	sess.Stdout = &out

	// 最后一段输出紧跟在退出之前: 不能因为进程退了就丢掉; 退出码原样回传
	err = sess.Run(`cmd /C echo tail-marker & cmd /C exit 3`)
	if ee, ok := err.(*ssh.ExitError); !ok || ee.ExitStatus() != 3 {
		t.Fatalf("want exit status 3, got %v", err)
	}
	if !strings.Contains(out.String(), "tail-marker") {
		t.Fatalf("tail output was lost: %q", out.String())
	}
}
