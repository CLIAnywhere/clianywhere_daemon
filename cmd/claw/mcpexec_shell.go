package main

// mcpexec_shell.go - which interpreter runs an mcp_exec (PLAN_MCP.md 5.4/5.5).
//
// The shells an MCP client can choose from are the ones the app offers for new
// terminal sessions (DetectShells), so both features always agree on what is
// installed. Nothing here starts a process. The Windows interpreter command
// lines are built as plain strings in this file, so they can be unit-tested on
// any platform; the console switch and process creation live in the platform
// files.

import (
	"os"
	"path/filepath"
	"strings"
)

// execShell is a resolved interpreter: what to start and how it takes a command.
type execShell struct {
	Name       string // as listed to the MCP client
	Path       string // program to start
	PowerShell bool   // Windows PowerShell or pwsh; see shellSpeaksPowerShell
}

// mcpShellList is the reply of mcp_shells: every shell DetectShells finds, the
// default first and flagged. def is the daemon's configured default shell
// name; when that one is not installed, the first detected shell is the default.
func mcpShellList(def string) []ShellInfo {
	shells := DetectShells()
	if len(shells) == 0 {
		return shells
	}
	def = strings.TrimSpace(def)
	at := 0
	for i, s := range shells {
		if strings.EqualFold(s.Name, def) {
			at = i
			break
		}
	}
	ordered := make([]ShellInfo, 0, len(shells))
	ordered = append(ordered, shells[at])
	ordered = append(ordered, shells[:at]...)
	ordered = append(ordered, shells[at+1:]...)
	for i := range ordered {
		ordered[i].Default = i == 0
	}
	return ordered
}

// mcpShellNames lists the shell names of an mcp_shells reply, for error texts.
func mcpShellNames(shells []ShellInfo) string {
	names := make([]string, 0, len(shells))
	for _, s := range shells {
		names = append(names, s.Name)
	}
	return strings.Join(names, ", ")
}

// mcpResolveShell maps the shell name of an mcp_exec to its interpreter. An
// empty name selects the default; listed names match case-insensitively; any
// other name is BAD_PARAMS, since the client is told the valid names.
func mcpResolveShell(name, def string) (execShell, error) {
	shells := mcpShellList(def)
	if len(shells) == 0 {
		return execShell{}, badParams("no shell is available on this device")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return shellOf(shells[0]), nil
	}
	for _, s := range shells {
		if strings.EqualFold(s.Name, name) {
			return shellOf(s), nil
		}
	}
	return execShell{}, badParams("unknown shell %q; available: %s", name, mcpShellNames(shells))
}

func shellOf(s ShellInfo) execShell {
	return execShell{Name: s.Name, Path: s.Path, PowerShell: shellSpeaksPowerShell(s.Name)}
}

// loginShellPath yields the user's login shell, "" when there is none. It is a
// variable so that tests can decide what the daemon believes about its user.
var loginShellPath = platformLoginShell

// mcpLoginShell returns the user's login shell when it can be run, else "".
func mcpLoginShell() string {
	path := strings.TrimSpace(loginShellPath())
	if !usableLoginShell(path) {
		return ""
	}
	return path
}

// usableLoginShell reports whether path can be run as a shell: an absolute
// path to a regular executable file, and not one of the placeholders that
// stand for "this user has no shell".
func usableLoginShell(path string) bool {
	if path == "" || !filepath.IsAbs(path) {
		return false
	}
	switch filepath.Base(path) {
	case "nologin", "false", "sync", "shutdown", "halt":
		return false
	}
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular() && st.Mode()&0111 != 0
}

// mcpDefaultShellName picks the name of the shell an mcp_exec runs without a
// `shell` argument: the user's login shell when a detected shell goes by the
// same name, so that commands run where the user's own configuration lives
// (.zprofile, .zshrc, nvm, Homebrew, ...) and with a shell this century - every
// Mac would otherwise default to its 2007 bash 3.2. Any other login shell (csh,
// a program that was not detected) leaves the configured default.
//
// Matching is by name only. The same file under another name is a different
// shell: /bin/sh is often a symlink to bash, and running it as sh means POSIX
// mode, which is not what a bash user asked for.
func mcpDefaultShellName(configured, login string) string {
	if login == "" {
		return configured
	}
	name := filepath.Base(login)
	for _, s := range DetectShells() {
		if strings.EqualFold(s.Name, name) {
			return s.Name
		}
	}
	return configured
}

// withLoginShell hands back sh with the user's own binary when it is the login
// shell: a Homebrew bash or zsh is then preferred over the system one of the
// same name, and the login environment is probed with it as well.
func (em *ExecManager) withLoginShell(sh execShell) execShell {
	if em.loginShell != "" && strings.EqualFold(sh.Name, filepath.Base(em.loginShell)) {
		sh.Path = em.loginShell
	}
	return sh
}

// Interpreter command-line fragments for Windows, assembled at run time like
// every other shell-related string (see buildStr).
var (
	// execCmdSwitches: skip AutoRun, turn command echo off (cmd otherwise
	// echoes the body of every for loop it runs from /c), then the /s /c
	// pair that hands the command over with its own quotes intact.
	execCmdSwitches = buildStr([]byte{
		0x2f, 0x64, 0x20, 0x2f, 0x71, 0x20, 0x2f, 0x73, 0x20, 0x2f, 0x63, // /d /q /s /c
	})
	// execCodepageFix switches the console to UTF-8 and then runs what follows.
	// Only the fallback command line needs it, see execCommandLine.
	execCodepageFix = buildStr([]byte{
		0x63, 0x68, 0x63, 0x70, 0x20, 0x36, 0x35, 0x30, 0x30, 0x31, 0x3e, 0x6e, 0x75, 0x6c, 0x20, 0x26, 0x26, 0x20, // chcp 65001>nul &&
	})
	// execPsSwitches: no profile, no prompts, and the command that follows as
	// the script to run.
	execPsSwitches = buildStr([]byte{
		0x20, 0x2d, 0x4e, 0x6f, 0x50, 0x72, 0x6f, 0x66, 0x69, 0x6c, 0x65, // -NoProfile
		0x20, 0x2d, 0x4e, 0x6f, 0x6e, 0x49, 0x6e, 0x74, 0x65, 0x72, 0x61, 0x63, 0x74, 0x69, 0x76, 0x65, // -NonInteractive
		0x20, 0x2d, 0x43, 0x6f, 0x6d, 0x6d, 0x61, 0x6e, 0x64, 0x20, // -Command
	})
	// execPsEncodingPrefix makes PowerShell write UTF-8 to a console that is
	// still on the system code page. Fallback only, like execCodepageFix.
	execPsEncodingPrefix = buildStr([]byte{
		0x5b, 0x43, 0x6f, 0x6e, 0x73, 0x6f, 0x6c, 0x65, 0x5d, 0x3a, 0x3a, // [Console]::
		0x4f, 0x75, 0x74, 0x70, 0x75, 0x74, 0x45, 0x6e, 0x63, 0x6f, 0x64, 0x69, 0x6e, 0x67, 0x3d, // OutputEncoding=
		0x5b, 0x54, 0x65, 0x78, 0x74, 0x2e, 0x45, 0x6e, 0x63, 0x6f, 0x64, 0x69, 0x6e, 0x67, 0x5d, 0x3a, 0x3a, // [Text.Encoding]::
		0x55, 0x54, 0x46, 0x38, 0x3b, 0x20, // UTF8;
	})
)

// execUTF8CodePage is the Windows code page for UTF-8.
const execUTF8CodePage = 65001

// execCommandLine builds the command line of an interpreter process on Windows.
//
// cmd.exe gets the command verbatim between the quotes after /s /c: with /s
// the interpreter strips only those outer quotes, so the command's own quotes
// reach it unchanged. That is also why the command is handed over raw through
// SysProcAttr.CmdLine instead of os/exec's argument quoting.
//
// PowerShell gets the whole command as one quoted -Command argument, so the
// script arrives with every quote and line break exactly as the client sent
// it and no cmd.exe escaping is needed.
//
// utf8 says whether the console was switched to UTF-8 before the interpreter
// started. When it was not, the command text carries the switch itself: that
// is the fallback for a daemon that has a console of its own (see
// mcpexec_windows.go), and it behaves like the version before the switch
// existed.
func execCommandLine(sh execShell, cmdLine string, utf8 bool) string {
	if sh.PowerShell {
		if !utf8 {
			cmdLine = execPsEncodingPrefix + cmdLine
		}
		return mcpQuoteArg(sh.Path) + execPsSwitches + mcpQuoteArg(cmdLine)
	}
	if !utf8 {
		cmdLine = execCodepageFix + cmdLine
	}
	return mcpQuoteArg(sh.Path) + " " + execCmdSwitches + ` "` + cmdLine + `"`
}

// mcpQuoteArg writes s as one argument for the Microsoft C runtime command
// line, which is how cmd.exe, PowerShell and Go's SysProcAttr.CmdLine are
// read: always between double quotes, a backslash only counts when it runs
// into a double quote (then the run is doubled and the quote escaped), and a
// run at the very end is doubled because the closing quote follows. Unlike
// syscall.EscapeArg the quotes are never omitted, since PowerShell only
// applies this parsing to a -Command value that starts with a quote.
func mcpQuoteArg(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	slashes := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '\\':
			slashes++
		case '"':
			b.WriteString(strings.Repeat(`\`, slashes*2+1))
			b.WriteByte('"')
			slashes = 0
		default:
			b.WriteString(strings.Repeat(`\`, slashes))
			b.WriteByte(c)
			slashes = 0
		}
	}
	b.WriteString(strings.Repeat(`\`, slashes*2))
	b.WriteByte('"')
	return b.String()
}
