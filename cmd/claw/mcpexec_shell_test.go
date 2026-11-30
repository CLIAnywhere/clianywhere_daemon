package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMcpQuoteArg(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", `""`},
		{"abc", `"abc"`},
		{"a b", `"a b"`},
		{`a"b`, `"a\"b"`},
		{`a\"b`, `"a\\\"b"`},                           // one backslash and a literal quote
		{`a\\"b`, `"a\\\\\"b"`},                        // two backslashes and a literal quote
		{`C:\tmp\`, `"C:\tmp\\"`},                      // trailing backslash
		{`C:\tmp\new`, `"C:\tmp\new"`},                 // a backslash that is just a path separator
		{"line1\nline2\tend", "\"line1\nline2\tend\""}, // a real line break and tab stay as they are
		{"\u4e2d\u6587\u8f93\u51fa", "\"\u4e2d\u6587\u8f93\u51fa\""},
	}
	for _, c := range cases {
		if got := mcpQuoteArg(c.in); got != c.want {
			t.Errorf("mcpQuoteArg(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// msCRTArg decodes one argument the way the Microsoft C runtime reads a command
// line. It is the independent half of the round trip below: a run of n
// backslashes before a double quote is n/2 backslashes, plus a literal quote
// when n is odd; an even run before the quote means the quote closes the
// argument.
func msCRTArg(s string) string {
	if len(s) < 2 || s[0] != '"' {
		return s
	}
	s = s[1:]
	var out strings.Builder
	for len(s) > 0 {
		switch s[0] {
		case '\\':
			n := 0
			for n < len(s) && s[n] == '\\' {
				n++
			}
			if n < len(s) && s[n] == '"' {
				s = s[n+1:]
				out.WriteString(strings.Repeat(`\`, n/2))
				if n%2 == 1 {
					out.WriteByte('"')
					continue
				}
				// An even run means the quote closes the argument; nothing
				// follows it in this encoding.
			} else {
				s = s[n:]
				out.WriteString(strings.Repeat(`\`, n))
			}
		case '"':
			s = s[1:]
		default:
			out.WriteByte(s[0])
			s = s[1:]
		}
	}
	return out.String()
}

func TestMcpQuoteArgRoundTripsThroughTheCRTParser(t *testing.T) {
	inputs := []string{
		"Write-Output 'plain'",
		`Write-Output "a b"`,
		`Get-ChildItem "C:\Program Files\"`,
		`Write-Output "ends with a quote\""`,
		`"leading quote`,
		`trailing quote"`,
		`back\\slash`,
		`mixed \\" and \" runs \\\"`,
		`C:\temp\\\""`,
		"line1\nline2\r\n\tline3",
		"\u4e2d\u6587\u8f93\u51fa-\u00e9-\u2713",
		strings.Repeat(`\`, 7) + `"` + strings.Repeat(`\`, 5),
	}
	for _, in := range inputs {
		if got := msCRTArg(mcpQuoteArg(in)); got != in {
			t.Errorf("round trip failed:\n in  %q\n out %q", in, got)
		}
	}
}

func TestExecCommandLineFragments(t *testing.T) {
	cases := []struct {
		got  string
		want string
	}{
		{execCmdSwitches, "/d /q /s /c"},
		{execCodepageFix, "chcp 65001>nul && "},
		{execPsSwitches, " -NoProfile -NonInteractive -Command "},
		{execPsEncodingPrefix, "[Console]::OutputEncoding=[Text.Encoding]::UTF8; "},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("fragment %q, want %q", c.got, c.want)
		}
	}
}

func TestExecCommandLine(t *testing.T) {
	cmd := execShell{Name: "cmd", Path: `C:\Windows\system32\cmd.exe`}
	powershell := execShell{Name: "powershell", Path: `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`, PowerShell: true}
	pwsh := execShell{Name: "pwsh", Path: `C:\Program Files\PowerShell\7\pwsh.exe`, PowerShell: true}

	// cmd.exe: the command verbatim, with nothing in front of it once the
	// console is UTF-8; /q keeps for-loop bodies from being echoed.
	if got, want := execCommandLine(cmd, `echo hi & echo "q"`, true),
		`"C:\Windows\system32\cmd.exe" /d /q /s /c "echo hi & echo "q""`; got != want {
		t.Errorf("cmd, UTF-8 console:\n got  %s\n want %s", got, want)
	}
	// Without the switch, the command text carries chcp, as before.
	if got, want := execCommandLine(cmd, "echo hi", false),
		`"C:\Windows\system32\cmd.exe" /d /q /s /c "chcp 65001>nul && echo hi"`; got != want {
		t.Errorf("cmd, fallback:\n got  %s\n want %s", got, want)
	}

	// PowerShell: the whole script is one -Command argument, quotes included.
	const script = `Write-Output "a b"`
	if got, want := execCommandLine(powershell, script, true),
		`"C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe" -NoProfile -NonInteractive -Command "Write-Output \"a b\""`; got != want {
		t.Errorf("powershell, UTF-8 console:\n got  %s\n want %s", got, want)
	}
	if got, want := execCommandLine(pwsh, "Get-Date", false),
		`"C:\Program Files\PowerShell\7\pwsh.exe" -NoProfile -NonInteractive -Command "[Console]::OutputEncoding=[Text.Encoding]::UTF8; Get-Date"`; got != want {
		t.Errorf("pwsh, fallback:\n got  %s\n want %s", got, want)
	}

	// A multi-line script with nested quotes arrives as it was sent.
	multi := "Get-Date\nGet-ChildItem \"C:\\temp\\\" | ForEach-Object { $_.Name }\nWrite-Output 'done'"
	line := execCommandLine(pwsh, multi, true)
	_, after, found := strings.Cut(line, "-Command ")
	if !found {
		t.Fatalf("no -Command in %q", line)
	}
	if got := msCRTArg(after); got != multi {
		t.Errorf("multi-line script changed:\n got  %q\n want %q", got, multi)
	}
}
func TestMcpDefaultShellName(t *testing.T) {
	detected := DetectShells()
	if len(detected) == 0 {
		t.Skip("no shell detected")
	}
	original := loginShellPath
	t.Cleanup(func() { loginShellPath = original })

	// A link to a detected shell under another name: the same file, but a
	// different shell as far as the user is concerned.
	target := detected[0].Path
	link := filepath.Join(t.TempDir(), "not-a-shell-name")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("cannot create a symlink: %v", err)
	}
	// The same program under another path with the same name: what a package
	// manager installs next to the system copy.
	own := filepath.Join(t.TempDir(), "bin", detected[0].Name)
	if err := os.MkdirAll(filepath.Dir(own), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, own); err != nil {
		t.Skipf("cannot create a symlink: %v", err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Skip("cannot locate the test binary")
	}
	cases := []struct{ name, login, want string }{
		{"no login shell keeps the configured default", "", "configured-default"},
		{"a missing file", "/no/such/shell", "configured-default"},
		{"a relative path", "sh", "configured-default"},
		{"a placeholder that means no shell", "/usr/sbin/nologin", "configured-default"},
		{"a program that is not a shell", self, "configured-default"},
		{"the same file under another name is another shell", link, "configured-default"},
		{"a detected shell, by path", detected[0].Path, detected[0].Name},
		{"the same program under another path", own, detected[0].Name},
	}
	for _, c := range cases {
		loginShellPath = func() string { return c.login }
		login := mcpLoginShell()
		if got := mcpDefaultShellName("configured-default", login); got != c.want {
			t.Errorf("%s: login shell %q (usable: %q) gives %q, want %q", c.name, c.login, login, got, c.want)
		}
	}

	// With a login shell of the same name, the user's own binary is the one run.
	em := &ExecManager{loginShell: own}
	if got := em.withLoginShell(execShell{Name: detected[0].Name, Path: detected[0].Path}); got.Path != own {
		t.Errorf("the login shell's own path must be preferred: got %q, want %q", got.Path, own)
	}
	em = &ExecManager{loginShell: "/bin/other"}
	if got := em.withLoginShell(execShell{Name: detected[0].Name, Path: detected[0].Path}); got.Path != detected[0].Path {
		t.Errorf("a differently named login shell must not change the path: got %q", got.Path)
	}
}
