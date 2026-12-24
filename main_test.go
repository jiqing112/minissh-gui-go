package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestSourceIP(t *testing.T) {
	for ip, want := range map[string]string{
		"192.0.2.7":            "192.0.2.7",
		"2001:db8::1":          "2001:db8::", // IPv6 按整个 /64 归并: 换地址也还是同一个来源
		"2001:db8::2":          "2001:db8::",
		"2001:db8:0:1:2:3:4:5": "2001:db8:0:1::",
		"2001:db8:0:2::1":      "2001:db8:0:2::", // 别的 /64 是别的来源
		"::ffff:192.0.2.7":     "192.0.2.7",      // IPv4 映射地址按 IPv4 归一, 两种写法算同一个来源
	} {
		if got := sourceIP(&net.TCPAddr{IP: net.ParseIP(ip), Port: 51000}); got != want {
			t.Errorf("sourceIP(%s) = %q, want %q", ip, got, want)
		}
	}
}

func TestHasScriptHeader(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want bool
	}{
		{"param first", "param($a = 1)\n'x'\n", true},
		{"param after comments and blanks", "  # 注释\n\n<# 块 #>\r\nparam($a)\r\n", true},
		{"attribute then param", "[CmdletBinding()]\nparam($a)\n", true},
		{"attribute with comment then param", "# c\n[CmdletBinding()] # trailing\nparam($a)\n", true},
		{"nested brackets then param", "[OutputType([string])]\nparam($a)\n", true},
		{"using namespace", "using namespace System.Text\n", true},
		{"using module, upper case", "Using module System.Text\n", true},
		{"static method first", "[IO.File]::Exists('C:\\Windows')\n'ok'\n", false},
		{"console call first", "[Console]::WriteLine('ok')\n", false},
		{"cast assignment first", "[int]$n = 5\n", false},
		{"array type cast first", "[int[]]$arr = 1,2\n", false},
		{"attribute without param", "[CmdletBinding()]\n'x'\n", false},
		{"comment mentions param", "# param($a) 只是注释\n'ok'\n", false},
		{"block comment mentions param", "<# param($a) #>\n'ok'\n", false},
		{"string param first", "'param'\n'using'\n", false},
		{"variable named using", "$using = 1\n", false},
		{"param inside function", "function f { param($a) $a }\n", false},
		{"Parameters word", "function Parameters { 'p' }\n", false},
		{"requires", "#requires -version 5\n'ok'\n", false},
		{"empty", "", false},
		{"comment only", "# nothing\n", false},
		{"unterminated block comment", "<# never closed\nparam($a)\n", false},
		{"unclosed bracket", "[CmdletBinding(\nparam($a)\n", false},
	}
	for _, c := range cases {
		if got := hasScriptHeader(c.src); got != c.want {
			t.Errorf("%s: hasScriptHeader = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestScriptText(t *testing.T) {
	const want = "'中文'\nexit 0\n"
	le, be := []byte{0xFF, 0xFE}, []byte{0xFE, 0xFF}
	for _, r := range want {
		le = append(le, byte(r), byte(r>>8))
		be = append(be, byte(r>>8), byte(r))
	}
	for name, body := range map[string][]byte{
		"utf-8":     []byte(want),
		"utf-8 bom": append([]byte{0xEF, 0xBB, 0xBF}, want...),
		"utf-16 le": le,
		"utf-16 be": be,
	} {
		if got := scriptText(body); got != want {
			t.Errorf("%s: scriptText = %q, want %q", name, got, want)
		}
	}
	if got := scriptText(nil); got != "" {
		t.Errorf("empty: %q", got)
	}
}

func TestAuthFailed(t *testing.T) {
	authFails = map[string]*failRecord{}

	// 关闭限制: 永不锁定
	if left, now := authFailed("a", 0, 60); left > 0 || now {
		t.Fatal("maxFail=0 should never lock")
	}

	// 第 3 次触发锁定; 锁定期间的失败不延长锁定
	for i := 1; i <= 2; i++ {
		if left, now := authFailed("a", 3, 1); left > 0 || now {
			t.Fatalf("attempt %d should not lock (left=%v now=%v)", i, left, now)
		}
	}
	left, now := authFailed("a", 3, 1)
	if !now || left <= 0 || left > time.Second {
		t.Fatalf("attempt 3 should lock for 1s (left=%v now=%v)", left, now)
	}
	time.Sleep(300 * time.Millisecond)
	left2, now2 := authFailed("a", 3, 1)
	if now2 || left2 <= 0 || left2 > left-200*time.Millisecond {
		t.Fatalf("failure during lock must not extend it (first %v, then %v, now=%v)", left, left2, now2)
	}
	if !authLocked("a") {
		t.Fatal("a should be locked")
	}

	// 另一个来源互不影响
	if left, now := authFailed("b", 3, 1); left > 0 || now || authLocked("b") {
		t.Fatalf("other source must not be locked (left=%v now=%v)", left, now)
	}

	// 锁定期过后重新计数: 又要错满 3 次才锁
	time.Sleep(time.Second)
	if authLocked("a") {
		t.Fatal("a should be unlocked after lockSecs")
	}
	for i := 1; i <= 2; i++ {
		if left, now := authFailed("a", 3, 1); left > 0 || now {
			t.Fatalf("after expiry attempt %d should not lock", i)
		}
	}

	// 登录成功清零: 同样要再错满 3 次才锁
	authOK("a")
	for i := 1; i <= 2; i++ {
		if left, now := authFailed("a", 3, 1); left > 0 || now {
			t.Fatalf("after authOK attempt %d should not lock", i)
		}
	}
	if left, now := authFailed("a", 3, 1); !now || !authLocked("a") {
		t.Fatalf("third failure after authOK should lock again (left=%v now=%v)", left, now)
	}
}

func TestAuthFailedTableStaysBounded(t *testing.T) {
	authFails = map[string]*failRecord{}
	t.Cleanup(func() { authFails = map[string]*failRecord{} })

	// 对方换着地址来: 表不能无限长
	for i := 0; i < maxFailRecords*2; i++ {
		authFailed(fmt.Sprintf("10.%d.%d.%d", i>>16&255, i>>8&255, i&255), 3, 60)
	}
	authFailMu.Lock()
	n := len(authFails)
	authFailMu.Unlock()
	if n > maxFailRecords {
		t.Fatalf("authFails has %d records, want at most %d", n, maxFailRecords)
	}

	// 一个多小时没再出错的来源, 之前的次数不再算
	authFails = map[string]*failRecord{"a": {count: 2, seen: time.Now().Add(-2 * time.Hour)}}
	if left, now := authFailed("a", 3, 60); left > 0 || now {
		t.Fatalf("an idle source should start over, got left=%v now=%v", left, now)
	}
}

func resetLogForTest(t *testing.T) {
	t.Helper()
	logMu.Lock()
	logText.Reset()
	logShown, logReset, logSyncing = 0, false, false
	logMu.Unlock()
	t.Cleanup(func() {
		logMu.Lock()
		logText.Reset()
		logShown, logReset = 0, false
		logMu.Unlock()
	})
}

func TestLogName(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"plain", "minissh-pc001", "minissh-pc001"},
		{"empty", "", ""},
		{"chinese", "用户甲", "用户甲"},
		{"forged success line", "x\r\n12:00:00 登录成功: boss@127.0.0.1", `"x\r\n12:00:00 登录成功: boss@127.0.0.1"`},
		{"tab and escape", "a\tb\x1b[31m", `"a\tb\x1b[31m"`},
		{"invalid utf-8", "a\xffb", `"a\xffb"`},
		{"bidirectional override", "ok\u202eevil", `"ok\u202eevil"`},
		{"long ascii", strings.Repeat("a", 100), strings.Repeat("a", 64) + "…"},
		{"cut on rune boundary", strings.Repeat("中", 100), strings.Repeat("中", 64) + "…"},
		{"exactly the limit", strings.Repeat("b", 64), strings.Repeat("b", 64)},
	}
	for _, c := range cases {
		if got := logName(c.in); got != c.want {
			t.Errorf("%s: logName = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestLogLine(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"plain command", `cmd /C echo "a b"`, `cmd /C echo "a b"`},
		{"chinese", "profile save --json 中转站", "profile save --json 中转站"},
		{"line breaks", "echo first\necho second", `"echo first\necho second"`},
		{"forged success line", "x\r\n12:00:00 登录成功: boss@127.0.0.1", `"x\r\n12:00:00 登录成功: boss@127.0.0.1"`},
		{"tab and escape", "a\tb\x1b[2J", `"a\tb\x1b[2J"`},
		{"invalid utf-8", "a\xffb", `"a\xffb"`},
	} {
		if got := logLine(c.in); got != c.want {
			t.Errorf("%s: logLine = %q, want %q", c.name, got, c.want)
		}
	}
	// 不限长: 命令要完整地进日志
	if got := logLine(strings.Repeat("a", 500)); got != strings.Repeat("a", 500) {
		t.Errorf("logLine must not truncate, got %d bytes", len(got))
	}
}

func TestLogBufferIsBounded(t *testing.T) {
	resetLogForTest(t)
	for i := 0; i < 5000; i++ {
		logf("%04d %s", i, strings.Repeat("x", 100))
	}
	got := logSnapshot()
	if len(got) > maxLogBytes {
		t.Fatalf("log buffer holds %d bytes, limit is %d", len(got), maxLogBytes)
	}
	// 留下的是最新的日志
	if !strings.Contains(got, "4999 ") || strings.Contains(got, "0000 ") {
		t.Fatalf("oldest entries should be dropped and newest kept")
	}
	// 裁完以后每一行都还是完整的一行 (以时间戳开头), 没有半截行
	for i, line := range strings.Split(got, "\n") {
		if line == "" {
			continue
		}
		if len(line) < 9 || line[2] != ':' || line[5] != ':' || line[8] != ' ' {
			t.Fatalf("line %d does not start with a timestamp: %q", i, line)
		}
	}
}

func TestIniRoundTrip(t *testing.T) {
	want := settings{port: 58023, user: "minissh-pc001", pass: "p@ss=w rd", auto: true, maxFail: 7, lockSecs: 120}
	got, admin, ok := parseIni([]byte(formatIni(want, true)))
	if !ok || !admin || got != want {
		t.Fatalf("round trip = %+v admin=%v ok=%v, want %+v true true", got, admin, ok, want)
	}
	got, admin, ok = parseIni([]byte(formatIni(want, false)))
	if !ok || admin {
		t.Fatalf("round trip admin = %v ok=%v, want false true", admin, ok)
	}
}

func TestParseIni(t *testing.T) {
	// 没写的项回到默认值; CRLF 也认
	s, admin, ok := parseIni([]byte("autostart=1\r\n"))
	if !ok || admin || !s.auto || s.port != defaultPort || s.maxFail != defaultMaxFail ||
		s.lockSecs != defaultLockSecs || s.user != "" || s.pass != "" {
		t.Fatalf("parseIni = %+v admin=%v ok=%v", s, admin, ok)
	}
	// 超出范围的值也回到默认值
	s, _, _ = parseIni([]byte("port=70000\nmaxfail=-1\nlocktime=0\nuser=\n"))
	if s.port != defaultPort || s.maxFail != defaultMaxFail || s.lockSecs != defaultLockSecs || s.user != "" {
		t.Fatalf("out-of-range values should fall back to defaults, got %+v", s)
	}
	// 一个认识的键都没有 = 没有可用的配置
	if _, _, ok := parseIni([]byte("nothing here\n")); ok {
		t.Fatal("an ini without known keys should report ok=false")
	}
}

func TestValidate(t *testing.T) {
	good := settings{port: 2222, user: "minissh-pc001", pass: "pw", maxFail: 5, lockSecs: 60}
	if err := good.validate(); err != nil {
		t.Fatalf("valid settings rejected: %v", err)
	}
	// 用户名留空 = 任意用户名都可登录
	if err := (settings{port: 2222, pass: "pw", maxFail: 0, lockSecs: 60}).validate(); err != nil {
		t.Fatalf("empty user should be allowed: %v", err)
	}
	bad := []struct {
		name string
		s    settings
	}{
		{"port zero", settings{pass: "pw", lockSecs: 60}},
		{"port too large", settings{port: 65536, pass: "pw", lockSecs: 60}},
		{"empty password", settings{port: 2222, lockSecs: 60}},
		{"password with trailing space", settings{port: 2222, pass: "pw ", lockSecs: 60}},
		{"password with leading space", settings{port: 2222, pass: " pw", lockSecs: 60}},
		{"password with newline", settings{port: 2222, pass: "p\nw", lockSecs: 60}},
		{"user with leading space", settings{port: 2222, user: " u", pass: "pw", lockSecs: 60}},
		{"negative maxFail", settings{port: 2222, pass: "pw", maxFail: -1, lockSecs: 60}},
		{"zero lockSecs", settings{port: 2222, pass: "pw", maxFail: 5}},
	}
	for _, c := range bad {
		if err := c.s.validate(); err == nil {
			t.Errorf("%s: accepted %+v", c.name, c.s)
		}
	}
}

func TestStopPTY(t *testing.T) {
	stopped := 0
	// 先登记终端, 再停止
	c := &sessionCtx{}
	c.setPTY(func() { stopped++ })
	c.stopPTY()
	if stopped != 1 {
		t.Fatalf("registered pty was not stopped (stopped=%d)", stopped)
	}
	// 通道先关了, 终端后才登记: 一登记就结束
	stopped = 0
	c = &sessionCtx{}
	c.stopPTY()
	c.setPTY(func() { stopped++ })
	if stopped != 1 {
		t.Fatalf("pty registered after stop must be stopped at once (stopped=%d)", stopped)
	}
	// 没有终端在跑时 stopPTY 什么都不做, 也不出错
	c = &sessionCtx{}
	c.stopPTY()
	c.setPTY(nil)
}

func TestResize(t *testing.T) {
	c := &sessionCtx{ptyW: 120, ptyH: 30}
	var got [][2]int
	c.setResize(func(w, h int) { got = append(got, [2]int{w, h}) })
	// 终端在跑: 马上改大小, 请求算成功
	if !c.resize(80, 25) || len(got) != 1 || got[0] != [2]int{80, 25} {
		t.Fatalf("running terminal was not resized: got=%v", got)
	}
	// 终端没在跑: 尺寸照样记下 (留给 startPTY), 收进合理范围; 请求算失败
	c.setResize(nil)
	if c.resize(200, 5000) || c.ptyW != 200 || c.ptyH != 1000 || len(got) != 1 {
		t.Fatalf("size reported before the terminal starts should be kept for later: %dx%d, got=%v", c.ptyW, c.ptyH, got)
	}
}

func TestCatchUpResize(t *testing.T) {
	var got [][2]int
	c := &sessionCtx{ptyW: 100, ptyH: 40}
	// 还没登记改大小的办法: 什么都不做
	c.catchUpResize(100, 40)
	c.setResize(func(w, h int) { got = append(got, [2]int{w, h}) })
	// 启动期间尺寸没变: 不用补
	c.catchUpResize(100, 40)
	// 启动期间客户端又报了尺寸: 按记下的最新尺寸补一次
	c.resize(60, 24)
	got = nil
	c.catchUpResize(100, 40)
	if len(got) != 1 || got[0] != [2]int{60, 24} {
		t.Fatalf("the terminal should be resized to the latest reported size, got=%v", got)
	}
}

func TestPtySize(t *testing.T) {
	for in, want := range map[[2]int][2]int{
		{120, 30}:           {120, 30},
		{0, 0}:              {1, 1},
		{-5, 30}:            {1, 30},
		{0xFFFFFFFF, 65535}: {1000, 1000},
		{300, 200}:          {300, 200},
	} {
		w, h := ptySize(in[0], in[1])
		if w != want[0] || h != want[1] {
			t.Errorf("ptySize(%d, %d) = %d, %d; want %d, %d", in[0], in[1], w, h, want[0], want[1])
		}
	}
}

func TestSystemPaths(t *testing.T) {
	// 真实机器上这几个程序都在
	for _, p := range []string{cmdPath(), powershellPath(), system32Path("notepad.exe")} {
		if !filepath.IsAbs(p) {
			t.Errorf("%q is not an absolute path", p)
		}
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	t.Setenv("SystemRoot", `C:\Win`)
	if got, want := cmdPath(), `C:\Win\System32\cmd.exe`; got != want {
		t.Errorf("cmdPath = %q, want %q", got, want)
	}
	if got, want := powershellPath(), `C:\Win\System32\WindowsPowerShell\v1.0\powershell.exe`; got != want {
		t.Errorf("powershellPath = %q, want %q", got, want)
	}
	// 给 ConPTY 的命令行: 程序是带引号的绝对路径, 参数原样跟在后面
	if got, want := cmdCommand("/K"), `"C:\Win\System32\cmd.exe" /K`; got != want {
		t.Errorf("cmdCommand = %q, want %q", got, want)
	}
	t.Setenv("SystemRoot", "")
	if got, want := cmdPath(), `C:\Windows\System32\cmd.exe`; got != want {
		t.Errorf("cmdPath without SystemRoot = %q, want %q", got, want)
	}
}

func TestLoadHostKeyFrom(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mini_ssh_host_key.pem")

	first, err := loadHostKeyFrom(path) // 文件不存在: 生成
	if err != nil {
		t.Fatalf("first load: %v", err)
	}
	second, err := loadHostKeyFrom(path) // 再启动一次: 还是同一把
	if err != nil {
		t.Fatalf("second load: %v", err)
	}
	if !bytes.Equal(first.PublicKey().Marshal(), second.PublicKey().Marshal()) {
		t.Fatal("host key changed between runs")
	}

	// 文件在但用不了: 报错, 不悄悄换一把
	const bad = "not a private key"
	if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadHostKeyFrom(path); err == nil {
		t.Fatal("a broken key file must be reported, not replaced")
	}
	if data, _ := os.ReadFile(path); string(data) != bad {
		t.Fatalf("broken key file was overwritten: %q", data)
	}

	// 目录里不留临时文件
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "mini_ssh_host_key.pem" {
		for _, e := range entries {
			t.Logf("left behind: %s", e.Name())
		}
		t.Fatalf("want only the key file in %s", dir)
	}
}

// fakeConn 是给认证回调用的最小 ConnMetadata
type fakeConn struct{ user string }

func (f fakeConn) User() string          { return f.user }
func (f fakeConn) SessionID() []byte     { return nil }
func (f fakeConn) ClientVersion() []byte { return nil }
func (f fakeConn) ServerVersion() []byte { return nil }
func (f fakeConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP("192.0.2.7"), Port: 51000}
}
func (f fakeConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 58022}
}

func useTempAuthorizedKeys(t *testing.T, pub ssh.PublicKey) {
	t.Helper()
	keyFile := filepath.Join(t.TempDir(), "mini_ssh_authorized_keys")
	if err := os.WriteFile(keyFile, ssh.MarshalAuthorizedKey(pub), 0644); err != nil {
		t.Fatal(err)
	}
	old := authKeysFile
	authKeysFile = func() string { return keyFile }
	t.Cleanup(func() { authKeysFile = old })
}

func TestPublicKeySuccessIsOnlyLoggedAfterVerification(t *testing.T) {
	resetLogForTest(t)
	_, clientKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clientSigner, err := ssh.NewSignerFromKey(clientKey)
	if err != nil {
		t.Fatal(err)
	}
	useTempAuthorizedKeys(t, clientSigner.PublicKey())
	config := newServerConfig(settings{port: 2222, user: "u", pass: "pw"})

	// 回调对“这把钥匙在不在名单里”的询问同样会被调用, 此时客户端还没出示签名
	perms, err := config.PublicKeyCallback(fakeConn{"alice"}, clientSigner.PublicKey())
	if err != nil || perms == nil {
		t.Fatalf("authorized key should be accepted: perms=%v err=%v", perms, err)
	}
	if log := logSnapshot(); strings.Contains(log, "登录成功") {
		t.Fatalf("success logged before the signature is verified:\n%s", log)
	}

	// 签名验过以后的回调才记成功
	if _, err := config.VerifiedPublicKeyCallback(fakeConn{"alice"}, clientSigner.PublicKey(), perms, "ssh-ed25519"); err != nil {
		t.Fatalf("VerifiedPublicKeyCallback: %v", err)
	}
	if n := strings.Count(logSnapshot(), "公钥登录成功: alice@192.0.2.7:51000"); n != 1 {
		t.Fatalf("want exactly one success line, got %d:\n%s", n, logSnapshot())
	}
}

func TestUnauthorizedKeyIsLoggedSafely(t *testing.T) {
	resetLogForTest(t)
	_, authorized, _ := ed25519.GenerateKey(rand.Reader)
	authorizedSigner, _ := ssh.NewSignerFromKey(authorized)
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	otherSigner, _ := ssh.NewSignerFromKey(other)
	useTempAuthorizedKeys(t, authorizedSigner.PublicKey())
	config := newServerConfig(settings{port: 2222, user: "u", pass: "pw", maxFail: 0})

	// 登录名里夹一行假的“公钥登录成功”
	forge := "mallory\r\n12:00:00 公钥登录成功: boss@127.0.0.1"
	if _, err := config.PublicKeyCallback(fakeConn{forge}, otherSigner.PublicKey()); err == nil {
		t.Fatal("unauthorized key must be rejected")
	}
	log := logSnapshot()
	if !strings.Contains(log, `\r\n12:00:00 公钥登录成功`) {
		t.Fatalf("forged line should be escaped:\n%s", log)
	}
	if n := strings.Count(log, "公钥登录成功"); n != 1 || strings.Contains(log, "\n12:00:00 ") {
		t.Fatalf("forged line must not appear as its own log line:\n%s", log)
	}
}

func TestPasswordCallbackLogsSafely(t *testing.T) {
	resetLogForTest(t)
	config := newServerConfig(settings{port: 2222, user: "", pass: "right", maxFail: 0})

	forge := "x\r\n12:00:00 登录成功: boss@127.0.0.1"
	if _, err := config.PasswordCallback(fakeConn{forge}, []byte("wrong")); err == nil {
		t.Fatal("wrong password must be rejected")
	}
	log := logSnapshot()
	if !strings.Contains(log, `\r\n12:00:00 登录成功`) || strings.Contains(log, "\n12:00:00 ") {
		t.Fatalf("forged line should be escaped, not rendered:\n%s", log)
	}
	if strings.Contains(log, "wrong") {
		t.Fatalf("password must never be logged:\n%s", log)
	}
	if _, err := config.PasswordCallback(fakeConn{"anyone"}, []byte("right")); err != nil {
		t.Fatalf("correct password rejected: %v", err)
	}
	if !strings.Contains(logSnapshot(), "登录成功: anyone@192.0.2.7:51000") {
		t.Fatalf("successful login should be logged:\n%s", logSnapshot())
	}
}
