package main

import (
	"net"
	"testing"
	"time"
)

func TestSourceIP(t *testing.T) {
	for ip, want := range map[string]string{
		"192.0.2.7":        "192.0.2.7",
		"2001:db8::1":      "2001:db8::1",
		"::ffff:192.0.2.7": "192.0.2.7", // IPv4 映射地址按 IPv4 归一, 两种写法算同一个来源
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
