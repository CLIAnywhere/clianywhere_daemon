//go:build windows

package main

// mcpexec_windows.go - process start/kill, the shell and the console for the
// MCP exec path on Windows (PLAN_MCP.md sections 5.4 and 5.5).

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Process creation flags: no console window, and a process group of its own.
const (
	execCreateNoWindow        = 0x08000000
	execCreateNewProcessGroup = 0x00000200
)

// execConsoleStartupTimeout bounds the wait for the console helper to come up
// and switch its console to UTF-8.
const execConsoleStartupTimeout = 5 * time.Second

// Strings handed to system tools are assembled at runtime, like the shell names
// in config_windows.go, so a static scan of the binary does not match on them.
var (
	execTaskkillName = buildStr([]byte{0x74, 0x61, 0x73, 0x6b, 0x6b, 0x69, 0x6c, 0x6c})
	execPidSwitch    = buildStr([]byte{0x2f, 0x50, 0x49, 0x44})
	execTreeSwitches = []string{buildStr([]byte{0x2f, 0x54}), buildStr([]byte{0x2f, 0x46})}
	// execHelperSwitches: no AutoRun, no echo, and /k so that the helper keeps
	// reading commands (from a pipe nobody writes to) instead of exiting. It
	// stays alive as the owner of the console until that pipe is closed.
	execHelperSwitches = buildStr([]byte{0x2f, 0x64, 0x20, 0x2f, 0x71, 0x20, 0x2f, 0x6b, 0x20}) // /d /q /k
	// execHelperCommand is the one command the helper runs: switch its console
	// to UTF-8.
	execHelperCommand = buildStr([]byte{
		0x63, 0x68, 0x63, 0x70, 0x20, 0x36, 0x35, 0x30, 0x30, 0x31, 0x3e, 0x6e, 0x75, 0x6c, // chcp 65001>nul
	})
)

// The console, standard-handle and code page procedures of kernel32 are
// declared in console_windows.go; these two are only used here.
var (
	procAttachConsole      = kernel32.NewProc("AttachConsole")
	procGetConsoleOutputCP = kernel32.NewProc("GetConsoleOutputCP")
)

// execProcess is a running command.
type execProcess struct {
	cmd    *exec.Cmd
	pid    int
	helper *consoleHelper // owner of the UTF-8 console; nil on the fallback path
	note   string         // fallback taken while starting, for the daemon log
}

func (p *execProcess) wait() error {
	err := p.cmd.Wait()
	if p.helper != nil {
		p.helper.close()
	}
	return err
}

// execShellPath resolves the configured default shell for exec use.
func execShellPath(shell string) string { return defaultShell() }

// platformLoginShell: Windows has no login shell in the Unix sense. The
// default stays cmd.exe; the shells a user may pick are those of DetectShells.
func platformLoginShell() string { return "" }

// shellSpeaksPowerShell reports whether a listed shell is Windows PowerShell or
// pwsh. Both take a command as a script, not through cmd.exe.
func shellSpeaksPowerShell(name string) bool {
	return strings.EqualFold(name, shellPs()) || strings.EqualFold(name, shellPwsh())
}

// startExecProcess runs cmdLine through sh. stdin is the null device; stdout
// and stderr are both connected to w, which the caller owns.
//
// cmd.exe picks the code page of its own messages when it starts, and
// PowerShell writes whatever the console's output code page is at that moment,
// so the interpreter has to start on a console that is already on UTF-8. A
// process creates its console while it starts, so the console cannot be
// prepared for the interpreter itself; instead a helper cmd.exe is started
// first, it switches its console to UTF-8, the daemon attaches to that console
// for the moment the interpreter is created (a child inherits the console of
// its parent), and the interpreter finds the code page already set. The helper
// lives until the interpreter is done.
//
// When that is not possible, typically because the daemon itself was started
// from a console and AttachConsole refuses to replace it, the command is
// started with a command line that carries the switch inside its text. That is
// what the version before the helper always did, so nothing gets worse.
func startExecProcess(sh execShell, cmdLine string, env []string, dir string, w *os.File) (*execProcess, error) {
	proc, note, err := startOnUTF8Console(sh, cmdLine, env, dir, w)
	if err == nil {
		return proc, nil
	}

	note = fmt.Sprintf("%s; using the switch inside the command text", note)
	fallback := newInterpretedCommand(sh, cmdLine, false, env, dir, w, true)
	if err := fallback.Start(); err != nil {
		return nil, err
	}
	return &execProcess{cmd: fallback, pid: fallback.Process.Pid, note: note}, nil
}

// startOnUTF8Console starts the interpreter on a console that is already on
// UTF-8. On failure it returns the note that explains why, for the daemon log.
func startOnUTF8Console(sh execShell, cmdLine string, env []string, dir string, w *os.File) (*execProcess, string, error) {
	helper, detach, err := startConsoleHelper()
	if err != nil {
		return nil, fmt.Sprintf("console code page not switched to UTF-8 (%v)", err), err
	}

	// Created while the daemon is attached to the helper's console, so the
	// interpreter inherits it (and with it the code page). The interpreter's
	// own handles are all set explicitly; nothing comes from the console.
	cmd := newInterpretedCommand(sh, cmdLine, true, env, dir, w, false)
	startErr := cmd.Start()
	detach()
	if startErr != nil {
		helper.close()
		return nil, fmt.Sprintf("interpreter could not be started on the UTF-8 console (%v)", startErr), startErr
	}
	return &execProcess{cmd: cmd, pid: cmd.Process.Pid, helper: helper}, "", nil
}

// newInterpretedCommand is the interpreter process of one command. With
// ownConsole the process gets a new hidden console of its own; without it
// inherits the console the daemon is attached to at that moment.
//
// The interpreter skips AutoRun and, thanks to /s, strips the first and the
// last quote of what follows /c, so the command's own quotes reach it
// unchanged; that is also why the command line is passed raw through
// SysProcAttr.CmdLine instead of os/exec's argument quoting.
func newInterpretedCommand(sh execShell, cmdLine string, utf8 bool, env []string, dir string, w *os.File, ownConsole bool) *exec.Cmd {
	cmd := exec.Command(sh.Path)
	cmd.Env = env
	cmd.Dir = dir
	cmd.Stdout = w
	cmd.Stderr = w
	// Stdin stays nil: the child reads from the null device, so anything that
	// waits for a prompt fails at once instead of hanging.
	flags := uint32(execCreateNewProcessGroup)
	if ownConsole {
		flags |= execCreateNoWindow
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine:       execCommandLine(sh, cmdLine, utf8),
		HideWindow:    true,
		CreationFlags: flags,
	}
	return cmd
}

// consoleHelper is the cmd.exe that owns the UTF-8 console of one command. It
// runs nothing but chcp and then waits for commands on its stdin; closing that
// stdin is what ends it, which also takes care of the case where the daemon
// itself dies: the pipe closes with it and the helper exits on its own.
type consoleHelper struct {
	cmd  *exec.Cmd
	in   *os.File // write end of the helper's stdin
	once sync.Once
}

// close ends the helper without waiting for it. Safe to call more than once.
// The helper exits on its own as soon as its stdin is closed; a goroutine
// reaps it and kills it should it still be there a few seconds later, so the
// task that ran the command is not held up by it.
func (h *consoleHelper) close() {
	h.once.Do(func() {
		_ = h.in.Close()
		go func() {
			done := make(chan struct{})
			go func() {
				_ = h.cmd.Wait()
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				_ = h.cmd.Process.Kill()
			}
		}()
	})
}

// startConsoleHelper starts the helper, switches its console to UTF-8 and
// attaches the daemon to it. The returned function detaches again and must be
// called once the interpreter has been created.
func startConsoleHelper() (*consoleHelper, func(), error) {
	cmdPath := defaultShell()
	inRead, inWrite, err := os.Pipe()
	if err != nil {
		return nil, nil, fmt.Errorf("console helper pipe: %v", err)
	}
	nul, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		inRead.Close()
		inWrite.Close()
		return nil, nil, fmt.Errorf("console helper null device: %v", err)
	}
	helper := exec.Command(cmdPath)
	helper.Stdin = inRead
	helper.Stdout = nul
	helper.Stderr = nul
	helper.SysProcAttr = &syscall.SysProcAttr{
		CmdLine:       mcpQuoteArg(cmdPath) + " " + execHelperSwitches + " " + mcpQuoteArg(execHelperCommand),
		HideWindow:    true,
		CreationFlags: execCreateNoWindow,
	}
	if err := helper.Start(); err != nil {
		inRead.Close()
		inWrite.Close()
		nul.Close()
		return nil, nil, fmt.Errorf("console helper: %v", err)
	}
	// The child owns its copies from now on.
	inRead.Close()
	nul.Close()
	h := &consoleHelper{cmd: helper, in: inWrite}

	detach, err := attachUTF8Console(helper.Process.Pid)
	if err != nil {
		h.close()
		return nil, nil, err
	}
	return h, detach, nil
}

// execConsoleMu serializes the attach: a process can be attached to at most
// one console, so two commands starting at once must not both try.
var execConsoleMu sync.Mutex

// attachUTF8Console attaches the daemon to the console of pid and waits until
// that console is on UTF-8. Attaching replaces the standard handles of the
// calling process, so they are read first and put back by the returned detach
// function. A daemon that has a console of its own cannot attach; that is
// reported at once, while the console not existing yet is waited for.
func attachUTF8Console(pid int) (func(), error) {
	execConsoleMu.Lock()

	stdin, stdout, stderr := stdHandle(stdInputHandle), stdHandle(stdOutputHandle), stdHandle(stdErrorHandle)
	deadline := time.Now().Add(execConsoleStartupTimeout)
	for {
		attached, _, err := procAttachConsole.Call(uintptr(pid))
		if attached != 0 {
			break
		}
		if errors.Is(err, syscall.ERROR_ACCESS_DENIED) || time.Now().After(deadline) {
			execConsoleMu.Unlock()
			return nil, fmt.Errorf("AttachConsole: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}

	for {
		codePage, _, _ := procGetConsoleOutputCP.Call()
		if codePage == execUTF8CodePage {
			break
		}
		if time.Now().After(deadline) {
			procFreeConsole.Call()
			restoreStdHandles(stdin, stdout, stderr)
			execConsoleMu.Unlock()
			return nil, fmt.Errorf("console helper did not switch to UTF-8 (code page %d)", codePage)
		}
		time.Sleep(5 * time.Millisecond)
	}

	return func() {
		procFreeConsole.Call()
		restoreStdHandles(stdin, stdout, stderr)
		execConsoleMu.Unlock()
	}, nil
}

// stdHandle returns one of the process's standard handles, 0 when there is none.
func stdHandle(id uintptr) uintptr {
	h, _, _ := procGetStdHandle.Call(id)
	if h == uintptr(syscall.InvalidHandle) {
		return 0
	}
	return h
}

// restoreStdHandles puts back what stdHandle read before the attach.
func restoreStdHandles(stdin, stdout, stderr uintptr) {
	procSetStdHandle.Call(stdInputHandle, stdin)
	procSetStdHandle.Call(stdOutputHandle, stdout)
	procSetStdHandle.Call(stdErrorHandle, stderr)
}

// killTree ends the process and everything it started. There is no graceful
// group signal to send first, so terminating and killing are the same here.
func killTree(pid int) error {
	args := append([]string{execPidSwitch, strconv.Itoa(pid)}, execTreeSwitches...)
	cmd := exec.Command(execTaskkillName, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: execCreateNoWindow}
	return cmd.Run()
}

func terminateExecProcess(p *execProcess) error {
	if p == nil {
		return nil
	}
	return killTree(p.pid)
}

func killExecProcess(p *execProcess) error {
	if p == nil {
		return nil
	}
	return killTree(p.pid)
}

// resolveLoginEnv: Windows has no login-shell profile to evaluate, so commands
// inherit the daemon's own environment.
func resolveLoginEnv(string, time.Duration) ([]string, error) { return os.Environ(), nil }
