package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"image/png"
	"io"
	"io/fs"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	conns       map[net.Conn]struct{} // 正在服务的连接, 停止服务时逐个关掉
	running     bool
	port        int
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
	// 一把不在授权名单里的公钥让认证拖慢这么久。公钥猜不了, 所以不锁定; 这只是不让它毫无成本地刷。
	pubkeyFailDelay = 250 * time.Millisecond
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

// validate 检查一份设置能不能用来启动服务。启动和“保存并重启”都先过这一关:
// 不合法的设置不会先把正在跑的服务停掉。
func (s settings) validate() error {
	switch {
	case s.port <= 0 || s.port > 65535:
		return fmt.Errorf("端口无效: %d", s.port)
	case s.pass == "":
		return fmt.Errorf("请先设置登录密码")
	// ini 一行一个 key=value, 读的时候两头的空白会被去掉: 带首尾空白或换行的密码存一次就变了
	case strings.TrimSpace(s.pass) != s.pass, strings.ContainsAny(s.pass, "\r\n"):
		return fmt.Errorf("密码首尾不能有空白字符，也不能有换行")
	case strings.TrimSpace(s.user) != s.user, strings.ContainsAny(s.user, "\r\n"):
		return fmt.Errorf("用户名首尾不能有空白字符，也不能有换行")
	case s.maxFail < 0, s.lockSecs <= 0:
		return fmt.Errorf("登录保护的次数不能小于 0，锁定时长要大于 0 秒")
	}
	return nil
}

func loadIni() (s settings, admin, ok bool) {
	data, err := os.ReadFile(iniPath())
	if err != nil {
		return settings{}, false, false
	}
	return parseIni(data)
}

func parseIni(data []byte) (s settings, admin, ok bool) {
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

func formatIni(s settings, admin bool) string {
	return fmt.Sprintf("port=%d\nuser=%s\npass=%s\nautostart=%d\nadmin=%d\nmaxfail=%d\nlocktime=%d\n",
		s.port, s.user, s.pass, b2i(s.auto), b2i(admin), s.maxFail, s.lockSecs)
}

func saveIni(s settings) {
	st.mu.Lock()
	admin := st.adminWanted
	st.mu.Unlock()
	// 此时窗口可能还没建出来, 界面日志会丢; 调试日志里也记一份
	if err := writeFileAtomic(iniPath(), []byte(formatIni(s, admin)), 0644); err != nil {
		logf("配置保存失败: %v", err)
		dbgLog("配置保存失败: %v", err)
	}
}

// writeFileAtomic 先写同目录下的临时文件, 再改名覆盖。写到一半断电或被强杀, 留不下一个截断的文件。
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // 改名成功以后这一步什么也不做
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// CreateTemp 固定用 0600 创建, 这里改成调用方要的权限
	if err := os.Chmod(tmpName, perm); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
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

// 失败记录最多留这么多条。记录按来源存放, 对方换着地址来就能把这张表撑大; 到了上限先清过期的, 还满就挤掉最久没动过的。
const maxFailRecords = 4096

func sourceIP(addr net.Addr) string {
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		host = addr.String()
	}
	if ip := net.ParseIP(host); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			return v4.String()
		}
		// 一个 IPv6 接入默认就分到一整个 /64, 地址可以随便换。按 /64 归并, 同一个来源换地址也逃不掉锁定。
		return ip.Mask(net.CIDRMask(64, 128)).String()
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
	r := authFails[ip]
	if r == nil {
		if len(authFails) >= maxFailRecords {
			sweepAuthFails(now)
		}
		if len(authFails) >= maxFailRecords {
			evictStalestAuthFail()
		}
		r = &failRecord{}
		authFails[ip] = r
	} else if r.lockedUntil.IsZero() && now.Sub(r.seen) > time.Hour {
		// 一个多小时没再出错, 之前的次数不再算
		r.count = 0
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

// sweepAuthFails 清掉过期的失败记录: 一小时没再出错, 并且不在锁定期里。表满了才调用, 不用每次失败都扫全表。
func sweepAuthFails(now time.Time) {
	for k, r := range authFails {
		if now.Sub(r.seen) > time.Hour && !now.Before(r.lockedUntil) {
			delete(authFails, k)
		}
	}
}

// evictStalestAuthFail 在清完还是满的时候挤掉最久没动静的一条。宁可少算一次失败, 也不让表无限长。
func evictStalestAuthFail() {
	var oldestKey string
	var oldest time.Time
	for k, r := range authFails {
		if oldestKey == "" || r.seen.Before(oldest) {
			oldestKey, oldest = k, r.seen
		}
	}
	delete(authFails, oldestKey)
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

// windowsDir 返回 Windows 目录, 不依赖大小写不一的环境变量写法
func windowsDir() string {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	return root
}

// system32Path 返回 System32 下一个系统程序的绝对路径。不去 PATH 里找, 更不在命令行里写不带路径的 cmd:
// 经 PATH 找, 排在前面的人人可写目录里的同名程序会被当成系统程序执行; 不带路径的命令行交给 CreateProcess,
// 它还会先搜 exe 所在目录和当前目录。
func system32Path(name string) string {
	return filepath.Join(windowsDir(), "System32", name)
}

func cmdPath() string { return system32Path("cmd.exe") }

// cmdCommand 给 ConPTY 的命令行: 程序是带引号的绝对路径, 后面照常是给 cmd 的参数
func cmdCommand(args string) string {
	return `"` + cmdPath() + `" ` + args
}

func relaunchElevated() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	// 不带 -autostart: 提权后的实例和平时一样读 ini 里的 autostart, 否则勾了管理员就再也关不掉自动监听。
	// 路径放进单引号里, 里面如果有单引号要写成两个。
	ps := fmt.Sprintf("Start-Process -FilePath '%s' -Verb RunAs", strings.ReplaceAll(exe, "'", "''"))
	cmd := exec.Command(powershellPath(), "-NoProfile", "-NonInteractive", "-Command", ps)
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

// 授权文件的路径。做成变量是为了能在测试里指到临时文件。
var authKeysFile = authKeysPath

func loadAuthorizedKeys() ([]ssh.PublicKey, error) {
	data, err := os.ReadFile(authKeysFile())
	if err != nil {
		return nil, err
	}
	return parseAuthorizedKeys(data), nil
}

func parseAuthorizedKeys(data []byte) []ssh.PublicKey {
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
	return keys
}

// genPassword 生成 n 位随机密码。随机源出错时直接崩溃: 退回成可预测的密码比不启动危险得多。
func genPassword(n int) string {
	const set = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghjkmnpqrstuvwxyz23456789"
	b := make([]byte, n)
	for i := range b {
		idx, err := rand.Int(rand.Reader, big.NewInt(int64(len(set))))
		if err != nil {
			panic("crypto/rand 不可用: " + err.Error())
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

// ---- 日志 ----
//
// 日志先进一个有上限的缓冲, 界面上的日志框只是这个缓冲的显示, 不能反过来拿它当存储:
// 编辑控件自己有字符上限, 写满以后继续追加的内容会被悄悄丢掉, 日志看上去就停住了。
// 另外, 没登录的客户端也能让日志多出一行 (登录失败), 所以写进日志的客户端数据都要先过 logName。

// 缓冲里最多留这么多字节的日志, 超过就丢掉最旧的一段。不要随手调大: 裁剪要整体重设日志框,
// 实测上限 64KB 时界面线程停约 40ms, 256KB 要停约 160ms。
const maxLogBytes = 64 << 10

var (
	logMu      sync.Mutex
	logText    bytes.Buffer
	logShown   int         // 日志框里已经有了 logText 的前多少字节
	logReset   bool        // 上次刷新以后缓冲被裁过, 下次要整体重设日志框
	logSyncing bool        // 界面线程上已经排了一次刷新
	uiReady    atomic.Bool // 窗口建好以后才能往界面里刷
)

func logf(format string, a ...interface{}) {
	line := time.Now().Format("15:04:05 ") + fmt.Sprintf(format, a...) + "\r\n"
	logMu.Lock()
	logText.WriteString(line)
	if logText.Len() > maxLogBytes {
		trimLogLocked()
		logReset = true
	}
	// 排了一次刷新以后再来多少行都不用再排: 那一次会把它们合成一批带上 (往日志框追加一次约 0.3ms, 和带多少行无关)
	needSync := uiReady.Load() && !logSyncing
	logSyncing = logSyncing || needSync
	logMu.Unlock()
	if needSync {
		mw.Synchronize(syncLogWidget)
	}
}

// syncLogWidget 把缓冲里的新内容刷到日志框上。只在界面线程上执行。
func syncLogWidget() {
	logMu.Lock()
	var add []byte
	var all string
	if logReset {
		all = logText.String()
		logReset, logShown = false, len(all)
	} else if logText.Len() > logShown {
		add = append([]byte(nil), logText.Bytes()[logShown:]...)
		logShown = logText.Len()
	}
	logSyncing = false
	logMu.Unlock()
	if logTE == nil {
		return
	}
	if all != "" {
		logTE.SetText(all)
	} else if len(add) > 0 {
		logTE.AppendText(string(add))
	}
}

// trimLogLocked 丢掉最旧的日志, 留下最近不超过上限一半的内容, 从一行的开头开始
func trimLogLocked() {
	b := logText.Bytes()
	keep := len(b) - maxLogBytes/2
	if i := bytes.IndexByte(b[keep:], '\n'); i >= 0 {
		keep += i + 1
	} else {
		keep = len(b)
	}
	rest := append([]byte(nil), b[keep:]...)
	logText.Reset()
	logText.Write(rest)
}

// logSnapshot 返回缓冲里现有的全部日志
func logSnapshot() string {
	logMu.Lock()
	defer logMu.Unlock()
	return logText.String()
}

// logName 把客户端报上来的登录名变成可以安全写进日志的文本。它来自还没通过认证的一方:
// 限长, 含换行或别的不可打印字符时整体转义。否则任何人不登录就能往日志里塞一行假的“登录成功”。
func logName(s string) string {
	return logLine(truncateRunes(s, 64))
}

// logLine 把客户端来的一段文本变成可以安全写进日志的内容: 含换行或别的不可打印字符时整体转义, 不限长。
// exec 命令是登录后发来的, 同样不能原样进日志: 带换行的命令能插进一行假的“登录成功”。
func logLine(s string) string {
	if !utf8.ValidString(s) {
		return strconv.Quote(s)
	}
	for _, r := range s {
		if !strconv.IsPrint(r) {
			return strconv.Quote(s)
		}
	}
	return s
}

// truncateRunes 把 s 截到最多 n 个字符, 从字符边界处截断
func truncateRunes(s string, n int) string {
	count := 0
	for i := range s {
		if count == n {
			return s[:i] + "…"
		}
		count++
	}
	return s
}

// ---- host key: load or create next to the exe ----

func hostKeyPath() string {
	exePath, err := os.Executable()
	if err != nil {
		return "mini_ssh_host_key.pem"
	}
	return filepath.Join(filepath.Dir(exePath), "mini_ssh_host_key.pem")
}

func loadHostKey() (ssh.Signer, error) {
	return loadHostKeyFrom(hostKeyPath())
}

// loadHostKeyFrom 读 keyPath 处的主机密钥, 没有这个文件就生成一把新的写进去。
// 文件在却用不了的时候返回错误, 不悄悄换一把: 换了以后所有客户端都会报“主机密钥已变更”。
func loadHostKeyFrom(keyPath string) (ssh.Signer, error) {
	data, err := os.ReadFile(keyPath)
	switch {
	case err == nil:
		signer, perr := ssh.ParsePrivateKey(data)
		if perr != nil {
			return nil, fmt.Errorf("%s 不是一把能用的私钥 (%v)；请删除它让程序重新生成，或者换成一个未加密的私钥文件",
				filepath.Base(keyPath), perr)
		}
		logf("已加载主机密钥 %s", filepath.Base(keyPath))
		return signer, nil
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, err
	}
	pemData := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if err := writeFileAtomic(keyPath, pemData, 0600); err != nil {
		return nil, err
	}
	signer, err := ssh.ParsePrivateKey(pemData)
	if err != nil {
		return nil, err
	}
	logf("已生成新主机密钥 %s", filepath.Base(keyPath))
	return signer, nil
}

// ---- ssh server ----

// 未认证连接的限制。没有这两条, 谁都能开一堆连接停在握手中间, 每条白占一个协程和一份缓冲。
// 时长与 OpenSSH 的 LoginGraceTime 默认值一致: 客户端输密码、解密私钥的时间都算在里面, 不能太短。
var (
	handshakeTimeout = 2 * time.Minute
	maxHandshakes    = 64
)

var handshakeMu sync.Mutex
var handshakeCount int // 正在握手的连接数

// beginHandshake 记下一条开始握手的连接; 同时进行的握手已经到上限时返回 false
func beginHandshake() bool {
	handshakeMu.Lock()
	defer handshakeMu.Unlock()
	if handshakeCount >= maxHandshakes {
		return false
	}
	handshakeCount++
	return true
}

func endHandshake() {
	handshakeMu.Lock()
	handshakeCount--
	handshakeMu.Unlock()
}

// newServerConfig 按一份设置构造服务端配置 (不含主机密钥)。账号和密码在启动时定格, 之后改界面不影响正在跑的服务。
func newServerConfig(s settings) *ssh.ServerConfig {
	maxFail, lockSecs := s.maxFail, s.lockSecs
	return &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			ip := sourceIP(c.RemoteAddr())
			if authLocked(ip) {
				return nil, authDenied(ip, maxFail, lockSecs, fmt.Sprintf("认证被拒绝(锁定期间不检查密码): %s@%s", logName(c.User()), c.RemoteAddr()))
			}
			userOK := s.user == "" || subtle.ConstantTimeCompare([]byte(c.User()), []byte(s.user)) == 1
			passOK := subtle.ConstantTimeCompare(pass, []byte(s.pass)) == 1
			if userOK && passOK {
				authOK(ip)
				logf("登录成功: %s@%s", logName(c.User()), c.RemoteAddr())
				return &ssh.Permissions{}, nil
			}
			return nil, authDenied(ip, maxFail, lockSecs, fmt.Sprintf("密码错误: %s@%s", logName(c.User()), c.RemoteAddr()))
		},
		// 只回答“这把钥匙在不在授权名单里”。客户端此时多半只是来询问, 还没出示签名, 所以这里不记成功日志;
		// 也不参与登录失败限制 (见文件前面对此的说明)。
		PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			keys, err := loadAuthorizedKeys()
			if err != nil || len(keys) == 0 {
				return nil, fmt.Errorf("no authorized keys")
			}
			mine := key.Marshal()
			for _, k := range keys {
				if k.Type() == key.Type() && bytes.Equal(k.Marshal(), mine) {
					return &ssh.Permissions{}, nil
				}
			}
			logf("公钥认证失败(未授权): %s@%s (指纹 %s)", logName(c.User()), c.RemoteAddr(), ssh.FingerprintSHA256(key))
			// 公钥猜不了, 所以不计数也不锁定; 但也不让它毫无成本地刷日志、反复读授权文件
			time.Sleep(pubkeyFailDelay)
			return nil, fmt.Errorf("key not authorized")
		},
		// 能走到这里说明签名已经验过, 这才是真正的公钥登录成功
		VerifiedPublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey, perms *ssh.Permissions, _ string) (*ssh.Permissions, error) {
			logf("公钥登录成功: %s@%s (指纹 %s)", logName(c.User()), c.RemoteAddr(), ssh.FingerprintSHA256(key))
			return perms, nil
		},
	}
}

func startServer(s settings) error {
	if err := s.validate(); err != nil {
		return err
	}
	st.mu.Lock()
	if st.running {
		st.mu.Unlock()
		return fmt.Errorf("服务已在运行")
	}
	st.mu.Unlock()

	signer, err := loadHostKey()
	if err != nil {
		return fmt.Errorf("主机密钥: %v", err)
	}
	config := newServerConfig(s)
	config.AddHostKey(signer)

	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", s.port))
	if err != nil {
		dbgLog("startServer: 监听失败 %v", err)
		return fmt.Errorf("监听失败: %v", err)
	}
	dbgLog("startServer: 监听成功 :%d", s.port)

	st.mu.Lock()
	st.port = s.port // 监听成功才更新, 失败时状态里不留一个没生效的端口
	st.listener = ln
	st.running = true
	st.mu.Unlock()

	logf("SSH 服务已启动，监听端口 %d", s.port)

	go acceptLoop(ln, config)
	return nil
}

func acceptLoop(ln net.Listener, config *ssh.ServerConfig) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go handleConn(conn, config, ln)
	}
}

func stopServer() {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.listener != nil {
		st.listener.Close()
		st.listener = nil
	}
	// 只关监听器的话, 已经登录的连接和它们的会话还会继续可用。停止 = 全部断开。
	for c := range st.conns {
		c.Close()
	}
	st.running = false
	logf("SSH 服务已停止")
}

func handleConn(c net.Conn, config *ssh.ServerConfig, ln net.Listener) {
	defer c.Close()

	// 登记下来, 停止服务时才能把已经在服务的连接一起关掉。
	// 接到连接和登记之间服务可能刚好被停了 (监听器已经关掉), 这样的连接直接关掉。
	st.mu.Lock()
	if st.listener != ln {
		st.mu.Unlock()
		return
	}
	if st.conns == nil {
		st.conns = map[net.Conn]struct{}{}
	}
	st.conns[c] = struct{}{}
	st.mu.Unlock()
	defer func() {
		st.mu.Lock()
		delete(st.conns, c)
		st.mu.Unlock()
	}()

	if !beginHandshake() {
		// 正在进行的握手已经到上限。新连接不在门口排队, 直接关掉: 排队的那些同样没人认证。
		dbgLog("handleConn: 同时进行的握手已达上限, 关闭 %s", c.RemoteAddr())
		return
	}
	// 握手阶段限时: 到时间还没认证通过, 读操作出错, 握手随之失败
	_ = c.SetReadDeadline(time.Now().Add(handshakeTimeout))
	sconn, chans, reqs, err := ssh.NewServerConn(c, config)
	endHandshake()
	if err != nil {
		// 密码/公钥错误已经写在界面日志里; 这里只记协议层面的失败, 例如客户端在认证中途重发了服务请求
		var authErr *ssh.ServerAuthError
		if !errors.As(err, &authErr) {
			dbgLog("连接未通过握手 %s: %v", c.RemoteAddr(), err)
		}
		return
	}
	// 认证通过以后不再限时: 空闲的会话 (比如开着的交互终端) 想挂多久挂多久
	_ = c.SetReadDeadline(time.Time{})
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
	user = logName(user)
	var ptyDone <-chan struct{} // 终端会话在后台跑着时, 它一结束就关闭
	for {
		// 终端会话放到后台跑, 这个循环接着收请求: window-change 得有人处理, 而且这些请求没人收的话
		// 攒满缓冲以后整条连接都会卡住 (见 x/crypto 往 incomingRequests 里的阻塞发送)。
		// 非终端的 exec / 脚本 / SFTP 仍然在这里原地跑完就结束会话。
		var req *ssh.Request
		select {
		case <-ptyDone:
			// 终端里的程序退出了
			return
		case r, ok := <-inReqs:
			if !ok {
				// 通道被客户端关了, 或者连接断了。终端会话没法重新接上, 连同里面的程序一起结束。
				ctx.stopPTY()
				if ptyDone != nil {
					<-ptyDone
				}
				return
			}
			req = r
		}
		switch req.Type {
		case "pty-req":
			if ptyDone != nil {
				// 终端已经在跑: 一条会话只分配一个终端, 改尺寸用 window-change
				req.Reply(false, nil)
				continue
			}
			var p struct {
				Term       string
				Cols, Rows uint32
				PixW, PixH uint32
				Modes      string
			}
			if err := ssh.Unmarshal(req.Payload, &p); err != nil {
				// 报文解不开就按失败回, 不能让客户端以为终端分配成功了
				req.Reply(false, nil)
				continue
			}
			if p.Cols > 0 && p.Rows > 0 {
				ctx.mu.Lock()
				ctx.ptyW, ctx.ptyH = ptySize(int(p.Cols), int(p.Rows))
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
			applied := false
			if err := ssh.Unmarshal(req.Payload, &p); err == nil {
				applied = ctx.resize(int(p.Cols), int(p.Rows))
			}
			if req.WantReply {
				req.Reply(applied, nil)
			}
		case "exec":
			var p struct {
				Command string
			}
			if err := ssh.Unmarshal(req.Payload, &p); err != nil {
				req.Reply(false, nil)
				continue
			}
			if ptyDone != nil {
				// 这条会话上已经有终端在跑; 协议里一条会话只跑一个程序
				req.Reply(false, nil)
				continue
			}
			ctx.mu.Lock()
			hasPty := ctx.hasPty
			ctx.mu.Unlock()
			req.Reply(true, nil)
			trimmed := strings.TrimSpace(p.Command)
			if strings.ContainsAny(trimmed, "\r\n") {
				// cmd 只执行第一行, 其余部分静默丢掉 (带终端时退出码还是 0), 所以直接拒绝, 不“帮你执行第一行”。
				// 带不带终端都在这里拦下, 两条路径的规矩要一样。
				logf("拒绝执行 (命令含换行): %s (user=%s)", logLine(trimmed), user)
				if hasPty {
					// 带终端的会话里输出本来就是合在一起的, 说明写到同一个流里 (和下面 pty error 一样)
					fmt.Fprint(ch, execNewlineError+"\r\n")
				} else {
					fmt.Fprint(ch.Stderr(), execNewlineError+"\r\n")
				}
				ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{1}))
				return
			}
			// 终端(如 UniTerm)的 shell 集成探测命令: 静默成功, 不产生噪音。
			// 只认很短的命令, 正常使用中提到这个字样的长命令照常执行; 回完退出码要直接结束会话, 否则客户端会一直等
			if len(trimmed) <= 256 && (strings.Contains(trimmed, "__UNITERM") || strings.HasPrefix(trimmed, "$__uniterm")) {
				logf("忽略终端集成探测: %s", logLine(trimmed))
				ctx.ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
				return
			}
			if trimmed == scriptCommand {
				logf("脚本通道 (user=%s)", user)
				runScript(ctx.ch)
				return
			}
			logf("执行: %s (user=%s)", logLine(trimmed), user)
			if hasPty {
				// 终端在后台跑, 这个循环接着收请求, 直到它结束或者通道被关
				ptyDone = startPTY(ctx, cmdCommandLine(trimmed))
				continue
			}
			runExec(ctx.ch, trimmed)
			return
		case "shell":
			if ptyDone != nil {
				req.Reply(false, nil)
				continue
			}
			req.Reply(true, nil)
			ctx.mu.Lock()
			hasPty := ctx.hasPty
			ctx.mu.Unlock()
			if hasPty {
				logf("打开 PTY 交互 shell (user=%s)", user)
				ptyDone = startPTY(ctx, cmdCommand(`/C chcp 65001>nul & echo [MiniSSH session ready - type exit to disconnect] & "`+cmdPath()+`" /K`))
				continue
			}
			logf("脚本通道 (user=%s)", user)
			runScript(ch)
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
			// 不转发环境变量, 进程用系统默认环境; 按实际行为回拒绝, 不对客户端撒谎
			req.Reply(false, nil)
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
	abortPTY func() // 结束当前终端会话的办法; nil = 没有终端在跑
	ptyStop  bool   // 通道已经关了: 终端一登记上来就结束
}

func (c *sessionCtx) setResize(fn func(w, h int)) {
	c.mu.Lock()
	c.resizeFn = fn
	c.mu.Unlock()
}

// catchUpResize 在刚登记了改大小的办法之后调用一次: 伪终端是按 startW x startH 启动的, 启动花的那几十毫秒里
// 客户端可能又报过尺寸, 那时办法还没登记, 没能马上应用。现在按记下的最新尺寸补一次 (重复应用没有副作用)。
func (c *sessionCtx) catchUpResize(startW, startH int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.resizeFn != nil && (c.ptyW != startW || c.ptyH != startH) {
		c.resizeFn(c.ptyW, c.ptyH)
	}
}

// resize 记下客户端报来的终端尺寸, 终端在跑就马上改大小。返回终端是不是真的在跑:
// 没在跑 (还没到 exec / shell) 时尺寸留给 startPTY 用, 要求回复的请求按失败回。
// 改大小在锁里面做: runPTY 收尾时先经 setResize(nil) 拿到锁才去关伪终端, 所以不会有改大小落在关闭之后
// (对着已经关掉的伪终端调 ResizePseudoConsole 是用已释放的内存)。
func (c *sessionCtx) resize(w, h int) bool {
	w, h = ptySize(w, h)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ptyW, c.ptyH = w, h
	if c.resizeFn == nil {
		return false
	}
	c.resizeFn(w, h)
	return true
}

// setPTY 登记“怎么结束当前终端” (nil = 终端已经结束)。登记之前通道可能已经关了, 这时要马上结束。
func (c *sessionCtx) setPTY(abort func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.abortPTY = abort
	if abort != nil && c.ptyStop {
		abort()
	}
}

// stopPTY 请求结束当前终端会话。终端还没登记上来时先记下, 等它一登记就结束。
func (c *sessionCtx) stopPTY() {
	c.mu.Lock()
	c.ptyStop = true
	abort := c.abortPTY
	c.mu.Unlock()
	if abort != nil {
		abort()
	}
}

// startPTY 把 runPTY 放到后台跑, 让会话的请求循环接着处理 window-change, 返回它在结束时关闭的通道。
func startPTY(ctx *sessionCtx, commandLine string) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		runPTY(ctx, commandLine)
	}()
	return done
}

// ptySize 把客户端报来的终端尺寸收进合理范围。库内部按 int16 截断, 0xFFFFFFFF 这样的值会变成 65535。
func ptySize(w, h int) (int, int) {
	return clampDim(w), clampDim(h)
}

func clampDim(n int) int {
	if n < 1 {
		return 1
	}
	if n > 1000 {
		return 1000
	}
	return n
}

// 进程退出以后, 输出管道这么久没有新内容就当它送完了; 连续有新内容时最多再等这么久
const (
	ptyDrainIdle = 100 * time.Millisecond
	ptyDrainMax  = 5 * time.Second
)

// flowReader 每读到数据就往 flow 里放一个信号 (里面已经有一个时不重复放), 用来看输出管道是不是还在往外吐东西
type flowReader struct {
	r    io.Reader
	flow chan<- struct{}
}

func (f *flowReader) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if n > 0 {
		select {
		case f.flow <- struct{}{}:
		default:
		}
	}
	return n, err
}

// runPTY 在 ConPTY 伪终端中运行命令行, 提供真实的交互式终端体验
func runPTY(ctx *sessionCtx, commandLine string) {
	// 尺寸只认 ctx 里记着的: pty-req 和之后的 window-change 都更新它, 启动时就不会用到过期的尺寸
	ctx.mu.Lock()
	w, h := ctx.ptyW, ctx.ptyH
	ctx.mu.Unlock()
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

	// 结束终端只走取消: 由本协程在 Wait 返回以后调用 cpt.Close() (它会结束整个伪终端和里面的进程),
	// 不让别的协程在 Wait 还握着进程句柄的时候去关它。
	wctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx.setPTY(cancel)
	defer ctx.setPTY(nil)

	ctx.setResize(func(width, height int) {
		_ = cpt.Resize(width, height)
	})
	defer ctx.setResize(nil)
	ctx.catchUpResize(w, h)

	flow := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(ctx.ch, &flowReader{r: cpt, flow: flow})
		close(done)
	}()
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := ctx.ch.Read(buf)
			if n > 0 {
				_, _ = cpt.Write(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()

	// 进程一退出 Wait 立刻返回; 取消则要等它下一次醒来 (库每秒查一次 ctx), 所以断开以后终端里的进程最多再活 1 秒
	exitCode, werr := cpt.Wait(wctx)
	ctx.setResize(nil)
	ctx.setPTY(nil)
	if wctx.Err() != nil || drainPTY(done, flow) {
		// 输出已经没人看了 (客户端断开) 或者送不动了。关伪终端之前把管道交给一个没人看的读者:
		// 伪终端关闭前还会往外吐最后一段输出, 没人读的话 ClosePseudoConsole 会被憋住。
		go func() { _, _ = io.Copy(io.Discard, cpt) }()
	}

	// 真实退出码原样回传, 与 exec 通道一致; 等待本身出错 (包括会话被取消) 才记为 1
	code := exitCode
	if werr != nil {
		code = 1
	}
	ctx.ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{code}))
}

// drainPTY 在进程退出以后等输出管道里剩下的内容送完: 一小段时间内没有新数据就算完。
// 返回 true 表示等不下去了 (输出已经送不出去, 或者一直有新数据)。
func drainPTY(done <-chan struct{}, flow <-chan struct{}) bool {
	idle := time.NewTimer(ptyDrainIdle)
	defer idle.Stop()
	maxWait := time.NewTimer(ptyDrainMax)
	defer maxWait.Stop()
	for {
		select {
		case <-done:
			return true
		case <-flow:
			idle.Reset(ptyDrainIdle)
		case <-idle.C:
			return false
		case <-maxWait.C:
			return true
		}
	}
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

// cmdCommandLine 返回“在 cmd 里原样执行这条命令”的命令行: 整条命令外面再包一对引号, 交给 cmd /S /C。
// cmd 对 /C 后面的内容有一条老规矩: 不满足保留条件时 (比如引号不止两个), 就把第一个和最后一个引号剥掉。
// 于是 "C:\Program Files (x86)\app.exe" a "b" 会被拆成 C:\Program Files (x86)\app.exe" a "b —— 带空格的路径断了,
// 或者首尾的引号没了。包一层外层引号以后 cmd 只剥这一对, 里面的内容一个字符不动。
func cmdCommandLine(command string) string {
	return cmdCommand(`/S /C "` + command + `"`)
}

// execNewlineError 是拒绝多行 exec 命令时写给客户端的那一行 (命令里的换行在 handleSession 里就拦下了)
const execNewlineError = "minissh: exec 命令里不能有换行；多行脚本请走脚本通道 (ssh -T 主机 < a.ps1，或把命令写成 minissh-script)"

func runExec(ch ssh.Channel, command string) {
	// 命令串原样交给 cmd (cmdCommandLine), 和在 cmd 窗口里敲的效果一致: 双引号、带空格的路径、结尾的反斜杠都正常。
	// 不用 exec.Command("cmd", "/C", command): 那样 Go 会把整个命令当一个参数转义, 内层引号变成 \",
	// 带空格的命令被补上一对引号后输出末尾还会多出一个 "
	cmd := exec.Command(cmdPath())
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CmdLine: cmdCommandLine(command)}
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
	// $OutputEncoding 管的是“从管道喂给原生程序 (exe) 的文本用什么编码”, PowerShell 5.1 里默认是 ASCII:
	// 不设的话 '{"name":"中文"}' | app.exe - 到了程序那里中文全变成问号。用不带 BOM 的 UTF-8。
	// [Console]::OutputEncoding 管的是另一个方向 (程序输出怎么解码)。
	// [Console]::InputEncoding 也要设成不带 BOM 的 UTF-8: 前面 chcp 65001 以后它默认是带 BOM 的 UTF-8,
	// .NET 给原生程序 stdin 建的写入器用的是它, 不改的话管道里的数据开头会多出 3 个 BOM 字节 (JSON 解析器会报错)。
	b.WriteString("$ErrorActionPreference = 'Stop'\r\n[Console]::OutputEncoding = [Text.Encoding]::UTF8\r\n[Console]::InputEncoding = New-Object System.Text.UTF8Encoding($false)\r\n$OutputEncoding = New-Object System.Text.UTF8Encoding($false)\r\ntry {\r\n")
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
	cmd := exec.Command(cmdPath())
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
	return filepath.Join(windowsDir(), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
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
	// 先校验再停: 不合法的设置 (密码为空、端口不对) 不该把正在跑的服务先停掉
	s := guiSettings()
	if err := s.validate(); err != nil {
		logf("未重启: %v", err)
		walk.MsgBox(mw, "设置无效", err.Error(), walk.MsgBoxIconWarning)
		return
	}
	if st.running {
		stopServer()
	}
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
	if err := exec.Command(system32Path("notepad.exe"), p).Start(); err != nil {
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
		// 显式传了 -autostart (包括 -autostart=false) 就听参数的, 不默认打开
		if !flagPassed("-autostart") {
			as = true
		}
		dbgLog("首次运行，已生成默认配置: port=%d user=%s", p, u)
	}
	// “想不想提权”只看 ini 和界面。当前进程恰好是提权运行的 (比如从管理员终端里启动) 不代表以后每次都要提权,
	// 否则这样启动一次之后, 每次打开都会弹 UAC。
	st.adminWanted = adminWanted

	// user asked for admin but we are not elevated: relange self with UAC
	if !elevated && st.adminWanted {
		saveIni(settings{port: p, user: u, pass: pw, auto: as, maxFail: adv.maxFail, lockSecs: adv.lockSecs})
		dbgLog("管理员自启: 尝试提权重启...")
		if relaunchElevatedErr := relaunchElevated(); relaunchElevatedErr != nil {
			dbgLog("提权重启失败(用户取消或出错), 继续以普通权限运行: %v", relaunchElevatedErr)
			// UAC 被拒就不再看成"想提权", 否则关窗时又把 admin=1 存回 ini, 下次启动再弹一次 UAC。
			// 和 onAdminChkClicked 里提权失败的处理保持一致。
			st.adminWanted = false
			adminWanted = false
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

	// 编辑控件默认只装得下 30000 个字符, 写满以后再追加的内容会被悄悄丢掉; 放宽到日志缓冲的容量
	logTE.SetMaxLength(maxLogBytes + 1)
	uiReady.Store(true)
	syncLogWidget() // 窗口建好之前记下的日志这时补上

	mw.Closing().Attach(func(cancelled *bool, reason walk.CloseReason) {
		// 先校验再保存, 和「保存并重启服务」同一套规矩: 不合法的设置不写进 ini。
		// parseIni 读的时候会把不合法的值静默忽略、首尾空白会被去掉, 照界面原样存一份,
		// 下次读出来就变了样 (密码带尾随空格存一次就登不上), 界面显示的和实际生效的对不上。
		s := guiSettings()
		if err := s.validate(); err != nil {
			dbgLog("关闭窗口时设置无效, 未保存: %v", err)
			if walk.MsgBox(mw, "设置无效",
				err.Error()+"\n\n点「是」不保存设置直接关闭，点「否」留下修改设置。",
				walk.MsgBoxYesNo|walk.MsgBoxIconWarning) != walk.DlgCmdYes {
				*cancelled = true
				return
			}
			return
		}
		saveIni(s)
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
