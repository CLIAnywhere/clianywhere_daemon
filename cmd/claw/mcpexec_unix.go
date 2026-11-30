//go:build !windows

package main

// mcpexec_unix.go - process start/kill, shell and login environment for the
// MCP exec path on Unix (PLAN_MCP.md sections 5.3 and 5.4).

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// execProcess is a running command. Every command is started in a process
// group of its own, so the group id equals the leader's pid.
type execProcess struct {
	cmd *exec.Cmd
	pid int
	// note describes a fallback taken while starting, for the daemon log.
	// Windows sets it when the console code page could not be switched; it
	// stays empty here.
	note string
}

func (p *execProcess) wait() error { return p.cmd.Wait() }

// execShellPath resolves the configured default shell for exec use.
func execShellPath(shell string) string { return ResolveShell(shell) }

// shellSpeaksPowerShell reports whether a listed shell is PowerShell. On Unix
// every shell, pwsh included, takes its command with -c, so nothing depends
// on it; it only keeps execShell honest.
func shellSpeaksPowerShell(name string) bool { return name == "pwsh" }

// startExecProcess runs cmdLine through sh as "<shell> -c <command>". stdin is
// the null device; stdout and stderr are both connected to w, which the caller
// owns.
func startExecProcess(sh execShell, cmdLine string, env []string, dir string, w *os.File) (*execProcess, error) {
	cmd := exec.Command(sh.Path, "-c", cmdLine)
	cmd.Env = env
	cmd.Dir = dir
	cmd.Stdout = w
	cmd.Stderr = w
	// Stdin stays nil: the child reads from the null device, so anything that
	// waits for a prompt fails at once instead of hanging.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &execProcess{cmd: cmd, pid: cmd.Process.Pid}, nil
}

// signalGroup signals the command's process group, which also covers the
// children it started. A group that is already gone is not an error.
func (p *execProcess) signalGroup(sig syscall.Signal) error {
	if p == nil {
		return nil
	}
	err := syscall.Kill(-p.pid, sig)
	if err == syscall.ESRCH {
		return nil
	}
	return err
}

// terminateExecProcess asks the process group to exit.
func terminateExecProcess(p *execProcess) error { return p.signalGroup(syscall.SIGTERM) }

// killExecProcess forces the process group down.
func killExecProcess(p *execProcess) error { return p.signalGroup(syscall.SIGKILL) }

// loginEnvMarker separates the environment dump from whatever the startup
// files printed before it.
const loginEnvMarker = "\n__CAW_ENV__\n"

// resolveLoginEnv captures the environment of an interactive login shell.
//
// The daemon is usually started by a launcher or a login item and inherits a
// minimal PATH. The entries that matter (nvm, Homebrew, pyenv, ...) are set in
// ~/.bashrc or ~/.zshrc, which only run for interactive shells, so a plain -l
// shell does not see them either. The user's shell is therefore run once as an
// interactive login shell and whatever it exports is kept; ExecManager caches
// the result.
func resolveLoginEnv(shellPath string, timeout time.Duration) ([]string, error) {
	const probe = `printf '\n__CAW_ENV__\n'; env -0`

	var args []string
	switch filepath.Base(shellPath) {
	case "bash":
		// The same startup file the PTY path uses: login profiles plus rc
		// files. Bash reads it only when interactive, hence -i.
		//
		// The long option has to come before the short ones: bash 5.1
		// (RHEL 9) rejects `-i --init-file FILE` with "invalid option" and
		// exits 2, which left every bash user on the daemon's own
		// environment. The PTY path has always passed --init-file first.
		initFile, err := writeBashInitFile(true)
		if err != nil {
			return nil, err
		}
		defer os.Remove(initFile)
		args = []string{"--init-file", initFile, "-i", "-c", probe}
	case "zsh":
		args = []string{"-i", "-l", "-c", probe}
	default:
		args = []string{"-l", "-c", probe}
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, shellPath, args...)
	cmd.Stdin = nil
	cmd.Stderr = io.Discard
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		// Take the whole group down: startup files may have left helpers behind.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		return cmd.Process.Kill()
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}

	// Startup files may print banners, so everything before the last marker
	// is discarded.
	idx := strings.LastIndex(string(out), loginEnvMarker)
	if idx < 0 {
		return nil, errors.New("login shell printed no environment")
	}
	var env []string
	for _, kv := range strings.Split(string(out[idx+len(loginEnvMarker):]), "\x00") {
		if i := strings.IndexByte(kv, '='); i > 0 {
			env = append(env, kv)
		}
	}
	if len(env) == 0 {
		return nil, errors.New("login shell exported no variables")
	}
	return env, nil
}
