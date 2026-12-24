package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/UserExistsError/conpty"
	"golang.org/x/crypto/ssh"
)

// ---- 给远程程序传参数和数据: 中文、空格、引号 ----
//
// 这些测试用一个“把收到的参数和 stdin 原样打印出来”的辅助进程 (就是测试程序自己, 复制到一个路径带空格和括号的目录里),
// 来看远程程序到底收到了什么。输出一律是 ASCII (中文打成 \uXXXX 转义), 不受控制台代码页影响。
// README「给远程程序传参数和数据」里的每一条说法都以这里的实测为准。

// TestHelperProcess 不是测试: 带着环境变量 MINISSH_HELPER_PROCESS=1 运行时, 它把测试参数 (-test.…) 之后的每个参数打印成一行,
// 参数里有 - 时再把 stdin 原样抄到 stdout, 退出码 = 参数个数。平时直接跳过。
// 参数前面有没有 -- 都认: PowerShell 会把它吃掉, 不传给程序。
func TestHelperProcess(t *testing.T) {
	if os.Getenv("MINISSH_HELPER_PROCESS") != "1" {
		t.Skip("not a helper process")
	}
	args := os.Args[1:]
	if n := slices.IndexFunc(args, func(a string) bool { return !strings.HasPrefix(a, "-test.") }); n >= 0 {
		args = args[n:]
	} else {
		args = nil
	}
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	for n, a := range args {
		fmt.Printf("ARG%d=%s\n", n, strconv.QuoteToASCII(a))
	}
	if slices.Contains(args, "-") {
		_, _ = io.Copy(os.Stdout, os.Stdin)
	}
	os.Exit(len(args) % 250)
}

// helperExe 把测试程序复制到一个路径带空格和括号的目录里, 当作“远程程序”用
func helperExe(t *testing.T) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(t.TempDir(), "Mini SSH Tools (x86)", "argdump.exe")
	if err := os.MkdirAll(filepath.Dir(exe), 0755); err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(self)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.Create(exe)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		t.Fatal(err)
	}
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MINISSH_HELPER_PROCESS", "1") // 远程程序继承服务端的环境变量
	return exe
}

// helperCommand 是“直接调用这个远程程序”的命令行: 程序路径用双引号包住, 后面照常跟已经包好引号的参数
func helperCommand(exe string, args ...string) string {
	return `"` + exe + `" -test.run=TestHelperProcess -- ` + strings.Join(args, " ")
}

// quoted 把一个字符串原样交给 Windows 程序: 两端加引号, 引号前加反斜杠, 紧挨引号的反斜杠要翻倍
// (CommandLineToArgvW 的规则; 只把 " 换成 \" 在反斜杠挨着引号时会出错, 见 TestServerExecArgumentLimits)
func quoted(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	backslashes := 0
	for _, r := range s {
		switch r {
		case '\\':
			backslashes++
		case '"':
			b.WriteString(strings.Repeat(`\`, backslashes*2+1))
			b.WriteByte('"')
			backslashes = 0
		default:
			b.WriteString(strings.Repeat(`\`, backslashes))
			b.WriteRune(r)
			backslashes = 0
		}
	}
	b.WriteString(strings.Repeat(`\`, backslashes*2))
	b.WriteByte('"')
	return b.String()
}

// naiveQuoted 是只把 " 换成 \" 的写法: 反斜杠不挨着引号时够用
func naiveQuoted(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}

// helperLines 是辅助进程收到这些参数时打印的内容 (stdin 的部分另算)
func helperLines(args ...string) string {
	var b strings.Builder
	for n, a := range args {
		fmt.Fprintf(&b, "ARG%d=%s\n", n, strconv.QuoteToASCII(a))
	}
	return b.String()
}

// sshRun 在 exec 通道里跑一条命令, 返回 stdout、stderr 和退出码
func sshRun(t *testing.T, client *ssh.Client, command, stdin string) (stdout, stderr string, code int) {
	t.Helper()
	sess, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	sess.Stdin = strings.NewReader(stdin)
	var out, errOut bytes.Buffer
	sess.Stdout, sess.Stderr = &out, &errOut
	err = sess.Run(command)
	if ee, ok := err.(*ssh.ExitError); ok {
		code = ee.ExitStatus()
	} else if err != nil {
		t.Fatalf("run %q: %v\nstderr: %s", command, err, errOut.String())
	}
	return out.String(), errOut.String(), code
}

const quotingJSON = `{"name":"NewAPI 中转","k":"a b"}`

func TestServerExecPassesArgumentsVerbatim(t *testing.T) {
	resetLogForTest(t)
	exe := helperExe(t)
	ts := startTestServer(t, testSettings())
	client := ts.dial(t, ssh.Password(ts.pass))

	// 直接调用程序, 每个参数按 Windows 的通用规则包好引号。
	// 这条命令以引号开头、引号又远不止两个: 服务端不包外层引号的话 (v1.3.0 及以前), cmd 会把第一个和最后一个引号剥掉,
	// 带空格的路径就断了。
	args := []string{`profile`, `save`, `--json`, quotingJSON, ``, `a b`, `"quoted"`, `{"dir":"c:\\"}`}
	quotedArgs := make([]string, len(args))
	for i, a := range args {
		quotedArgs[i] = quoted(a)
	}
	command := helperCommand(exe, quotedArgs...)
	out, errOut, code := sshRun(t, client, command, "")
	if code != len(args) || errOut != "" || out != helperLines(args...) {
		t.Fatalf("arguments arrived damaged\n command: %s\n code=%d out=%q\n err=%q\nwant: code=%d out=%q", command, code, out, errOut, len(args), helperLines(args...))
	}

	// stdin 原样转发: 数据走 stdin 不经过任何引号解析和转码, 中文、引号、空格都保持原样
	out, _, code = sshRun(t, client, helperCommand(exe, `-`), quotingJSON+"\n")
	if code != 1 || out != helperLines("-")+quotingJSON+"\n" {
		t.Fatalf("stdin arrived damaged: code=%d out=%q", code, out)
	}
}

// cmd 的 < 重定向: 文件里的字节一个不动地成为程序的 stdin, 连 cmd 自己的 & | ^ % < > 都原样进去。
// 这是给远程程序送 JSON / 配置这类数据最稳的办法。
func TestServerExecStdinRedirectIsVerbatim(t *testing.T) {
	resetLogForTest(t)
	exe := helperExe(t)
	ts := startTestServer(t, testSettings())
	client := ts.dial(t, ssh.Password(ts.pass))

	for _, content := range []string{
		"{\"n\":\"a & b | c ^ d %PATH% <x>\"}\n",
		quotingJSON,
		"\ufeff{\"n\":\"bom\"}\r\n", // 文件带 BOM 时 BOM 也原样进去, 要不要带由上传的文件决定
	} {
		path := filepath.Join(t.TempDir(), "cfg.json")
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		command := helperCommand(exe, `-`) + ` < "` + path + `"`
		out, errOut, code := sshRun(t, client, command, "")
		if code != 1 || errOut != "" || out != helperLines("-")+content {
			t.Errorf("redirect: code=%d err=%q out=%q, want stdin %q verbatim", code, errOut, out, content)
		}
	}
}

func TestServerExecCmdSyntaxStillWorks(t *testing.T) {
	resetLogForTest(t)
	exe := helperExe(t)
	t.Setenv("MINISSH_QUOTING_VAR", "expanded")
	ts := startTestServer(t, testSettings())
	client := ts.dial(t, ssh.Password(ts.pass))

	crlf := "\r\n"
	cases := []struct {
		name, command, want string
		code                int
	}{
		{"plain", `echo hi`, "hi" + crlf, 0},
		{"quoted argument", `cmd /C echo "a b"`, `"a b"` + crlf, 0},
		{"trailing backslash", `cmd /C echo "dir\"`, `"dir\"` + crlf, 0},
		{"operator outside quotes", `cmd /C echo a & cmd /C echo b`, "a " + crlf + "b" + crlf, 0},
		{"caret escape", `echo a ^& b`, "a & b" + crlf, 0},
		{"pipe", `echo x a b y | findstr /C:"a b"`, "x a b y " + crlf, 0},
		{"environment variable", `echo %MINISSH_QUOTING_VAR%`, "expanded" + crlf, 0},
		// 只有首尾两个引号、中间没有特殊字符: 这是 cmd 不包外层引号时也保留引号的那种命令, 行为不能变
		{"quoted path with exactly two quotes", helperCommand(exe, `save`), helperLines("save"), 1},
		// 客户端自己包一层外层引号: v1.3.0 的 exe 上要这么写带空格的路径才不断, 现在照样可用
		{"client-side outer quotes", `cmd /S /C "` + helperCommand(exe, `save`, quoted(quotingJSON)) + `"`, helperLines("save", quotingJSON), 2},
	}
	for _, c := range cases {
		out, errOut, code := sshRun(t, client, c.command, "")
		if code != c.code || out != c.want {
			t.Errorf("%s: code=%d out=%q err=%q, want code=%d out=%q", c.name, code, out, errOut, c.code, c.want)
		}
	}
	// PowerShell 的 -Command "…" 照常
	out, errOut, code := sshRun(t, client, `powershell -NoProfile -Command "Get-Date -Format s"`, "")
	if code != 0 || !regexp.MustCompile(`(?m)^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d`).MatchString(out) {
		t.Errorf("powershell -Command: code=%d out=%q err=%q", code, out, errOut)
	}
}

// exec 的命令行终究由 cmd 解析: 参数里写成 \" 的引号照样让 cmd 翻转它的引号状态。
// 所以当参数传的数据里不能有 & | < > ^ 和 %变量%, 否则命令被截断、字符被吃掉 —— 这种数据走 stdin。
func TestServerExecArgumentLimits(t *testing.T) {
	resetLogForTest(t)
	exe := helperExe(t)
	t.Setenv("MINISSH_QUOTING_VAR", "expanded")
	ts := startTestServer(t, testSettings())
	client := ts.dial(t, ssh.Password(ts.pass))

	head := helperCommand(exe, `save`, `--json`) + ` `
	for _, name := range []string{"&", "|", ">"} {
		data := `{"n":"a ` + name + ` b"}`
		out, _, code := sshRun(t, client, head+quoted(data), "")
		// & 和 > 把命令截成两段 (> 那段只是重定向, 程序照常跑完); | 把程序接到了一个不存在的命令上, 输出全丢
		if strings.Contains(out, strconv.QuoteToASCII(data)) || (name != ">" && code == 3) {
			t.Errorf("%q inside an argument: it should not survive cmd as-is, got code=%d out=%q", name, code, out)
		}
	}
	// 脱字符被 cmd 吃掉, 环境变量被展开: 命令没断, 数据却不是原来的样子
	for _, c := range []struct{ data, got string }{
		{`{"n":"x^y"}`, `{"n":"xy"}`},
		{`{"n":"%MINISSH_QUOTING_VAR%"}`, `{"n":"expanded"}`},
		{`{"n":"100%"}`, `{"n":"100%"}`}, // 单个百分号没事
	} {
		out, _, code := sshRun(t, client, head+quoted(c.data), "")
		if code != 3 || out != helperLines("save", "--json", c.got) {
			t.Errorf("argument %s: code=%d out=%q, want %q", c.data, code, out, helperLines("save", "--json", c.got))
		}
	}
	// 反斜杠挨着引号 (以反斜杠结尾的路径): 只把 " 换成 \" 不够, 程序收到的是 c:\" —— 对 JSON 来说就是字符串没闭合。
	// 正确的写法要把引号前的反斜杠翻倍 (quoted), 但手写很容易错: 这种数据走 stdin。
	const trailingBackslash = `{"dir":"c:\\"}`
	out, _, code := sshRun(t, client, head+naiveQuoted(trailingBackslash), "")
	if code != 3 || out != helperLines("save", "--json", `{"dir":"c:\"}`) {
		t.Errorf("backslash before a quote, naive escaping: code=%d out=%q", code, out)
	}
	out, _, code = sshRun(t, client, head+quoted(trailingBackslash), "")
	if code != 3 || out != helperLines("save", "--json", trailingBackslash) {
		t.Errorf("backslash before a quote, doubled backslashes: code=%d out=%q", code, out)
	}
}

func TestServerPTYExecPassesArgumentsVerbatim(t *testing.T) {
	if !conpty.IsConPtyAvailable() {
		t.Skip("ConPTY is not available on this system")
	}
	resetLogForTest(t)
	exe := helperExe(t)
	ts := startTestServer(t, testSettings())
	sess, err := ts.dial(t, ssh.Password(ts.pass)).NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := sess.RequestPty("xterm", 30, 500, ssh.TerminalModes{}); err != nil { // (term, 行, 列)
		t.Fatalf("pty-req: %v", err)
	}
	var out bytes.Buffer
	sess.Stdout = &out

	args := []string{`profile`, `save`, `--json`, `{"name":"NewAPI 中转"}`}
	command := helperCommand(exe, quoted(args[0]), quoted(args[1]), quoted(args[2]), quoted(args[3]))
	err = sess.Run(command)
	if ee, ok := err.(*ssh.ExitError); !ok || ee.ExitStatus() != len(args) {
		t.Fatalf("want exit status %d (number of arguments), got %v\noutput: %q", len(args), err, out.String())
	}
	// 终端会把长行折断, 逐个参数看
	for _, line := range strings.Split(helperLines(args...), "\n") {
		if line != "" && !strings.Contains(out.String(), line) {
			t.Errorf("argument lost on the way: want %q in output %q", line, out.String())
		}
	}
}

// PowerShell 5.1 把参数交给原生程序 (exe) 的规矩, 文档里的说法以此为准:
//   - 带空格、里面没有 \" 的参数: PowerShell 替它加一对引号, 程序收到的双引号全丢
//   - 带空格、里面又有 \": PowerShell 不再加引号, 程序在空格处把它拆成几个参数
//   - --% 之后的参数 PowerShell 不再插手, 按 cmd 的写法原样交给程序
//
// 喂 stdin 的管道没有这些问题: 脚本通道的包装已经把编码设成不带 BOM 的 UTF-8。
func TestServerScriptChannelPowerShellRules(t *testing.T) {
	resetLogForTest(t)
	exe := helperExe(t)
	cfg := filepath.Join(t.TempDir(), "cfg.json")
	if err := os.WriteFile(cfg, []byte(quotingJSON+"\r\n"), 0644); err != nil {
		t.Fatal(err)
	}
	ts := startTestServer(t, testSettings())
	client := ts.dial(t, ssh.Password(ts.pass))

	// $json 是单引号字符串, 里面的内容 PowerShell 原样保留
	script := `$json = '` + quotingJSON + `'
$exe = '` + exe + `'
'--- pipe ---'
$json | & $exe '-test.run=TestHelperProcess' -
'--- file ---'
Get-Content -Raw -Encoding UTF8 '` + cfg + `' | & $exe '-test.run=TestHelperProcess' -
'--- raw argument ---'
& $exe '-test.run=TestHelperProcess' save --json $json
'--- escaped argument ---'
& $exe '-test.run=TestHelperProcess' save --json ($json -replace '"','\"')
'--- stop-parsing ---'
& $exe '-test.run=TestHelperProcess' --% save --json "{\"name\":\"NewAPI x\"}"
exit $LASTEXITCODE
`
	// PowerShell 自己输出的行以 CRLF 结尾, 管道每送一个字符串也补一个 CRLF; 辅助进程直接往继承来的句柄里写, 行尾是 LF
	want := "--- pipe ---\r\n" + helperLines("-") + quotingJSON + "\r\n" +
		"--- file ---\r\n" + helperLines("-") + quotingJSON + "\r\n\r\n" +
		"--- raw argument ---\r\n" + helperLines("save", "--json", `{name:NewAPI 中转,k:a b}`) +
		"--- escaped argument ---\r\n" + helperLines("save", "--json", `{"name":"NewAPI`, `中转","k":"a`, `b"}`) +
		"--- stop-parsing ---\r\n" + helperLines("save", "--json", `{"name":"NewAPI x"}`)
	sess, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	sess.Stdin = strings.NewReader(script)
	var out, errOut bytes.Buffer
	sess.Stdout, sess.Stderr = &out, &errOut
	err = sess.Run(scriptCommand)
	if ee, ok := err.(*ssh.ExitError); !ok || ee.ExitStatus() != 3 {
		t.Fatalf("want exit 3, got %v\nstderr: %s", err, errOut.String())
	}
	if out.String() != want {
		t.Fatalf("unexpected output:\n got: %q\nwant: %q", out.String(), want)
	}
}

// 在 exec 里经 powershell -Command 用管道喂程序时包装帮不上忙, 要自己把编码设好:
// $OutputEncoding 管 PowerShell 用什么编码写管道 (默认 ASCII); [Console]::InputEncoding 管 .NET 给程序 stdin 建的写入器
// (控制台代码页是 65001 时它默认带 BOM, 数据开头会多出 3 个字节)。
func TestServerExecPowerShellPipeEncoding(t *testing.T) {
	resetLogForTest(t)
	exe := helperExe(t)
	ts := startTestServer(t, testSettings())
	client := ts.dial(t, ssh.Password(ts.pass))

	cfg := filepath.Join(t.TempDir(), "cfg.json")
	body := quotingJSON + "\n"
	if err := os.WriteFile(cfg, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	pipe := `'NewAPI 中转' | & '` + exe + `' '-test.run=TestHelperProcess' -`
	filePipe := `Get-Content -Raw -Encoding UTF8 '` + cfg + `' | & '` + exe + `' '-test.run=TestHelperProcess' -`
	recipe := `$OutputEncoding = New-Object System.Text.UTF8Encoding($false); [Console]::InputEncoding = $OutputEncoding; `
	for _, cp := range []string{"936", "65001"} {
		// PowerShell 启动时的控制台代码页: 中文 Windows 的默认值是 936; 开了系统级 UTF-8 之类的情况是 65001
		want := helperLines("-") + "NewAPI ??\r\n" // 默认用 ASCII, 中文变问号
		if cp == "65001" {
			want = helperLines("-") + "\ufeff" + "NewAPI ??\r\n"
		}
		out, errOut, _ := sshRun(t, client, `chcp `+cp+`>nul & powershell -NoProfile -Command "`+pipe+`"`, "")
		if out != want {
			t.Errorf("cp=%s, default settings: out=%q err=%q, want %q", cp, out, errOut, want)
		}
		out, errOut, _ = sshRun(t, client, `chcp `+cp+`>nul & powershell -NoProfile -Command "`+recipe+pipe+`"`, "")
		if want := helperLines("-") + "NewAPI 中转\r\n"; out != want {
			t.Errorf("cp=%s, with the recipe: out=%q err=%q, want %q", cp, out, errOut, want)
		}
		// README 里的写法: 文件内容经管道喂给程序
		out, errOut, _ = sshRun(t, client, `chcp `+cp+`>nul & powershell -NoProfile -Command "`+recipe+filePipe+`"`, "")
		if want := helperLines("-") + body + "\r\n"; out != want {
			t.Errorf("cp=%s, recipe with Get-Content: out=%q err=%q, want %q", cp, out, errOut, want)
		}
	}
}
