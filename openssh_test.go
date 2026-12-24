package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// 用一个真实的 OpenSSH 客户端 (ssh / sftp / scp) 对回环上的服务端走一遍, 弥补 x/crypto 客户端覆盖不到的真实客户端行为。
// 默认跳过; 把 MINISSH_TEST_SSH 设成 ssh.exe 的路径就会跑, 例如:
//
//	set MINISSH_TEST_SSH=C:\Windows\System32\OpenSSH\ssh.exe&& go test -run TestOpenSSH -v
func TestOpenSSHClient(t *testing.T) {
	sshExe := os.Getenv("MINISSH_TEST_SSH")
	if sshExe == "" {
		t.Skip("set MINISSH_TEST_SSH to the path of ssh.exe to run this test")
	}
	if _, err := os.Stat(sshExe); err != nil {
		t.Skipf("%s: %v", sshExe, err)
	}
	binDir := filepath.Dir(sshExe)
	resetLogForTest(t)

	dir := t.TempDir()
	key := filepath.Join(dir, "id_ed25519")
	if out, err := exec.Command(filepath.Join(binDir, "ssh-keygen.exe"), "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
		t.Skipf("ssh-keygen failed: %v\n%s", err, out)
	}
	pubBytes, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	pub, _, _, _, err := ssh.ParseAuthorizedKey(pubBytes)
	if err != nil {
		t.Fatal(err)
	}
	useTempAuthorizedKeys(t, pub)

	ts := startTestServer(t, testSettings())

	// 不读使用者自己的配置和 known_hosts: 空配置文件 + 临时目录
	configFile := filepath.Join(dir, "ssh_config")
	if err := os.WriteFile(configFile, nil, 0644); err != nil {
		t.Fatal(err)
	}
	knownHosts := filepath.Join(dir, "known_hosts")
	opts := []string{
		"-F", configFile, "-i", key,
		"-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=" + knownHosts,
		"-o", "ConnectTimeout=10",
	}
	host := "tester@127.0.0.1"

	// runClient 跑 binDir 下的一个 OpenSSH 程序, 返回它的输出和退出码
	runClient := func(prog, stdin string, args []string) (stdout, stderr string, code int) {
		t.Helper()
		cmd := exec.Command(filepath.Join(binDir, prog), args...)
		cmd.Stdin = strings.NewReader(stdin)
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		err := cmd.Run()
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatalf("%s: %v\n%s", prog, err, errOut.String())
		}
		return out.String(), errOut.String(), code
	}
	// sshRun = ssh [选项] -p 端口 [pre 里的选项] tester@127.0.0.1 [命令]
	sshRun := func(stdin string, pre []string, command string) (stdout, stderr string, code int) {
		t.Helper()
		args := append(append([]string{}, opts...), "-p", ts.port())
		args = append(args, pre...)
		args = append(args, host)
		if command != "" {
			args = append(args, command)
		}
		return runClient("ssh.exe", stdin, args)
	}

	// ① exec: 一行 cmd 命令, 双引号照常
	if out, errOut, code := sshRun("", nil, `cmd /C echo "a b"`); code != 0 || strings.TrimSpace(out) != `"a b"` {
		t.Fatalf("exec with quotes: code=%d out=%q err=%q", code, out, errOut)
	}
	// ② exec: 退出码原样回传
	if _, _, code := sshRun("", nil, `cmd /C exit 3`); code != 3 {
		t.Fatalf("exit 3 came back as %d", code)
	}
	// ③ 脚本通道: 不带命令、不申请终端, 脚本从 stdin 送进去
	if out, errOut, code := sshRun("'共 ' + (1 + 2) + ' 个'\nexit 3\n", []string{"-T"}, ""); code != 3 || out != "共 3 个\r\n" {
		t.Fatalf("script channel: code=%d out=%q err=%q", code, out, errOut)
	}
	// ④ 交互终端: 申请了 PTY 的远程命令, 最后一段输出不能丢, 退出码原样回传
	if out, errOut, code := sshRun("", []string{"-tt"}, `cmd /C echo tail-marker & cmd /C exit 3`); code != 3 || !strings.Contains(out, "tail-marker") {
		t.Fatalf("pty exec: code=%d out=%q err=%q", code, out, errOut)
	}
	// ④b 带终端的 exec 命令里有换行: 直接拒绝, 第一行也不执行 (以前 cmd 悄悄只执行第一行, 退出码 0)
	if out, errOut, code := sshRun("", []string{"-tt"}, "echo first\necho second"); code != 1 || strings.Contains(out, "first") ||
		!strings.Contains(out+errOut, "minissh: exec") {
		t.Fatalf("pty exec with a line break: code=%d out=%q err=%q", code, out, errOut)
	}

	// README「给远程程序传参数和数据」的三条路, 用真实客户端各走一遍
	exe := helperExe(t) // 路径带空格和括号的“远程程序”: 把收到的参数和 stdin 原样打印出来
	// ⑤ exec 直接调用: 参数里有中文、空格、双引号
	args := []string{`profile`, `save`, `--json`, quotingJSON}
	if out, errOut, code := sshRun("", nil, helperCommand(exe, quoted(args[0]), quoted(args[1]), quoted(args[2]), quoted(args[3]))); code != len(args) || out != helperLines(args...) {
		t.Fatalf("direct call with a JSON argument: code=%d out=%q err=%q", code, out, errOut)
	}
	// ⑥ exec 用 < 把文件交给程序的 stdin: 字节原样
	cfg := filepath.Join(dir, "cfg.json")
	body := quotingJSON + "\n"
	if err := os.WriteFile(cfg, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	if out, errOut, code := sshRun("", nil, helperCommand(exe, `-`)+` < "`+cfg+`"`); code != 1 || out != helperLines("-")+body {
		t.Fatalf("stdin redirect: code=%d out=%q err=%q", code, out, errOut)
	}
	// ⑦ 脚本通道里把文件内容经管道喂给程序: 中文原样到达, 不带 BOM (PowerShell 5.1 默认会用 ASCII 把它变成问号)
	script := "Get-Content -Raw -Encoding UTF8 '" + cfg + "' | & '" + exe + "' '-test.run=TestHelperProcess' -\nexit $LASTEXITCODE\n"
	if out, errOut, code := sshRun(script, []string{"-T"}, ""); code != 1 || out != helperLines("-")+body+"\r\n" {
		t.Fatalf("pipe in the script channel: code=%d out=%q err=%q", code, out, errOut)
	}

	// ⑧ SFTP: 上传一个文件
	local := filepath.Join(dir, "local.txt")
	const content = "hello from sftp\n"
	if err := os.WriteFile(local, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "dest.txt")
	batch := filepath.Join(dir, "sftp-batch")
	// 远端绝对路径写成 /C:/... 的形式
	if err := os.WriteFile(batch, []byte("put "+filepath.ToSlash(local)+" /"+filepath.ToSlash(dest)+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	_, errOut, code := runClient("sftp.exe", "", []string{
		"-F", configFile, "-i", key, "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=" + knownHosts,
		"-b", batch, "-P", ts.port(), host,
	})
	if code != 0 {
		t.Fatalf("sftp put: code=%d\n%s", code, errOut)
	}
	if got, _ := os.ReadFile(dest); string(got) != content {
		t.Fatalf("uploaded file = %q, want %q", got, content)
	}
	// ⑨ scp (OpenSSH 9 起走 SFTP): 再传一个
	dest2 := filepath.Join(dir, "dest-scp.txt")
	_, errOut, code = runClient("scp.exe", "", []string{
		"-F", configFile, "-i", key, "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=" + knownHosts,
		"-P", ts.port(), local, host + ":/" + filepath.ToSlash(dest2),
	})
	if code != 0 {
		t.Fatalf("scp: code=%d\n%s", code, errOut)
	}
	if got, _ := os.ReadFile(dest2); string(got) != content {
		t.Fatalf("scp'd file = %q, want %q", got, content)
	}

	// 十个连接各自认证通过一次, 成功日志恰好十条
	if n := strings.Count(logSnapshot(), "公钥登录成功"); n != 10 {
		t.Fatalf("want 10 success lines (one per connection), got %d:\n%s", n, logSnapshot())
	}
}
