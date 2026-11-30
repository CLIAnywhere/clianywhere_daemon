package main

// mcpexec.go - command execution for the MCP lane, without a PTY
// (PLAN_MCP.md sections 5.2-5.4).
//
// Each mcp_exec starts one fresh process: stdin is the null device, stdout and
// stderr are merged into one file under ~/.clianywhere/mcpexec/, and callers
// read that file back in UTF-8-safe chunks. Nothing is shared between calls -
// no cwd, no variables - so every request is self-contained. The output file is
// capped at mcpMaxOutput; whatever the process writes beyond it is dropped.
//
// Tasks are not bound to the MCP connection that created them: any context that
// completed a handshake may query or kill any task by query_id. Task state
// lives in memory only, so a daemon restart invalidates every id.
//
// The platform pairs (mcpexec_unix.go / mcpexec_windows.go) supply process
// start/kill, the shell to use and login-environment resolution.

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Limits of the MCP exec path (PLAN_MCP.md sections 3.4 and 5.2).
const (
	mcpMaxOutput       = 10 << 20 // per-task output cap; whatever comes after is dropped
	mcpMaxTasks        = 16       // running plus retained tasks
	mcpResultTTL       = 10 * time.Minute
	mcpSweepInterval   = 60 * time.Second
	mcpMaxCmdBytes     = 16 << 10
	mcpMaxEnvVars      = 32
	mcpMaxExecWaitMs   = 60000
	mcpMaxQueryWaitMs  = 30000
	mcpDefaultMaxBytes = 32768
	mcpMaxQueryBytes   = 131072
	mcpKillGrace       = 5 * time.Second // SIGTERM to SIGKILL
	mcpDrainGrace      = 2 * time.Second // wait for strays still holding the pipe
	mcpEnvCacheTTL     = time.Hour
	mcpResolveEnvTime  = 5 * time.Second
	mcpReplyOverhead   = 4096 // room in McpMaxTextPayload for a reply's non-data fields
	mcpCopyBufSize     = 32 * 1024
	mcpListCmdRunes    = 200
)

// Task status values.
const (
	mcpStatusRunning = "running"
	mcpStatusExited  = "exited"
	mcpStatusKilled  = "killed"
)

// Error codes returned in a failed mcp_reply.
const (
	mcpErrBadParams = "BAD_PARAMS"
	mcpErrNotFound  = "NOT_FOUND"
	mcpErrTooMany   = "TOO_MANY_TASKS"
	mcpErrInternal  = "INTERNAL"
)

// mcpExecDirName is the sub-directory of ~/.clianywhere that holds output files.
const mcpExecDirName = "mcpexec"

// mcpExecDir returns the directory that holds exec output files
// (~/.clianywhere/mcpexec). A variable so tests can point it at a temp dir.
var mcpExecDir = func() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, accessKeyDir, mcpExecDirName), nil
}

// mcpError is a request failure reported to the MCP client with a stable code.
type mcpError struct {
	code string
	msg  string
}

func (e *mcpError) Error() string { return e.msg }

func badParams(format string, args ...any) error {
	return &mcpError{code: mcpErrBadParams, msg: fmt.Sprintf(format, args...)}
}

// mcpErrorCode maps an error to the code of the mcp_reply about it.
func mcpErrorCode(err error) string {
	var me *mcpError
	if errors.As(err, &me) {
		return me.code
	}
	return mcpErrInternal
}

// execTask is one command run: its process, its output file and its result.
type execTask struct {
	id        string
	cmd       string
	shell     string // interpreter name the command runs with
	path      string
	startedAt time.Time

	file  *os.File // output file; appended by the copier, read with ReadAt
	rpipe *os.File // read end of the child's stdout/stderr pipe
	proc  *execProcess

	done       chan struct{} // closed once the process was reaped and the status set
	copierDone chan struct{} // closed once nothing more will be written to the file

	mu         sync.Mutex
	changed    chan struct{} // closed and replaced on every state change
	written    int64         // bytes stored in the file (never above mcpMaxOutput)
	totalBytes int64         // bytes the process produced, before the cap
	truncated  bool
	endedAt    time.Time // zero while running
	exitCode   int
	exitDesc   string
	status     string
	killAsked  bool
}

// changeLocked wakes anyone blocked in WaitForOutput. Callers hold t.mu.
func (t *execTask) changeLocked() {
	close(t.changed)
	t.changed = make(chan struct{})
}

func (t *execTask) isRunning() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.status == mcpStatusRunning
}

// ended reports whether the task finished and, if so, when.
func (t *execTask) ended() (bool, time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.status != mcpStatusRunning, t.endedAt
}

func (t *execTask) statusString() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.status
}

// requestKill records that the caller wants the task gone. It returns false
// when the task has already finished, in which case there is nothing to signal.
func (t *execTask) requestKill() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.status != mcpStatusRunning {
		return false
	}
	t.killAsked = true
	return true
}

// write stores one pipe read's worth of output, honoring the cap. The full
// length is always consumed so the child is never blocked on a full pipe.
func (t *execTask) write(p []byte) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.totalBytes += int64(len(p))
	if room := int64(mcpMaxOutput) - t.written; int64(len(p)) > room {
		t.truncated = true
		p = p[:max(room, 0)]
	}
	var err error
	if len(p) > 0 && t.file != nil { // nil once the task was discarded
		if _, err = t.file.Write(p); err == nil {
			t.written += int64(len(p))
		}
	}
	t.changeLocked()
	return err
}

// readChunkLocked returns the next block of output starting at offset, as the
// data field of a reply. Callers hold t.mu, which keeps the status and the
// bytes read consistent with each other. A task whose output file is already
// gone reads as finished with nothing left.
func (t *execTask) readChunkLocked(offset int64, maxBytes int) (data string, next int64, eof bool) {
	ended := t.status != mcpStatusRunning || t.file == nil
	if t.file == nil || offset >= t.written {
		return "", offset, ended
	}
	// Read a little past the limit so a character cut by maxBytes is visible.
	buf := make([]byte, int64(maxBytes)+utf8.UTFMax-1)
	n, _ := t.file.ReadAt(buf, offset) // io.EOF just means the end of the file
	buf = buf[:n]
	final := ended && offset+int64(n) >= t.written
	take := mcpTakeChunk(buf, final, maxBytes, McpMaxTextPayload-mcpReplyOverhead)
	next = offset + int64(take)
	return strings.ToValidUTF8(string(buf[:take]), "\ufffd"), next, ended && next >= t.written
}

// snapshot builds the exec/query reply for this task.
func (t *execTask) snapshot(rid uint64, op string, offset int64, maxBytes int) *Message {
	t.mu.Lock()
	defer t.mu.Unlock()
	data, next, eof := t.readChunkLocked(offset, maxBytes)
	m := &Message{
		Type:       TypeMcpReply,
		Rid:        rid,
		Ok:         true,
		Op:         op,
		QueryID:    t.id,
		Status:     t.status,
		ExitCode:   t.exitCode,
		ExitDesc:   t.exitDesc,
		Offset:     offset,
		NextOffset: next,
		Eof:        eof,
		Truncated:  t.truncated,
		TotalBytes: t.totalBytes,
		StartedAt:  t.startedAt.UnixMilli(),
	}
	if !t.endedAt.IsZero() {
		m.EndedAt = t.endedAt.UnixMilli()
	}
	if data != "" {
		m.Data = data
	}
	return m
}

func (t *execTask) info() McpTaskInfo {
	t.mu.Lock()
	defer t.mu.Unlock()
	info := McpTaskInfo{
		QueryID:    t.id,
		Status:     t.status,
		ExitCode:   t.exitCode,
		Cmd:        t.cmd,
		StartedAt:  t.startedAt.UnixMilli(),
		TotalBytes: t.totalBytes,
		Truncated:  t.truncated,
	}
	if !t.endedAt.IsZero() {
		info.EndedAt = t.endedAt.UnixMilli()
	}
	if r := []rune(info.Cmd); len(r) > mcpListCmdRunes {
		info.Cmd = string(r[:mcpListCmdRunes])
	}
	return info
}

// finish records the final status. Called after the process was reaped and the
// output drained.
func (t *execTask) finish(now time.Time, waitErr error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.endedAt = now
	t.exitCode, t.exitDesc = execExitInfo(waitErr)
	t.status = mcpStatusExited
	if t.killAsked {
		t.status = mcpStatusKilled
	}
	t.changeLocked()
}

// mcpJSONStep returns how many source bytes the encoder consumes for the scalar
// starting at buf[i] and how many bytes it spends on it. encoding/json escapes
// quotes, backslashes, the HTML characters and control characters, so a block
// of output can be up to six times longer once marshalled.
func mcpJSONStep(buf []byte, i int) (size, encoded int) {
	c := buf[i]
	if c < utf8.RuneSelf {
		switch {
		case c == '"' || c == '\\':
			return 1, 2
		case c == '<' || c == '>' || c == '&':
			return 1, 6
		case c < 0x20:
			return 1, 6
		default:
			return 1, 1
		}
	}
	end := min(i+utf8.UTFMax, len(buf))
	r, size := utf8.DecodeRune(buf[i:end])
	if r == utf8.RuneError && size == 1 {
		return 1, 3 // invalid byte: encoding/json substitutes U+FFFD
	}
	if r == '\u2028' || r == '\u2029' {
		return size, 6
	}
	return size, size
}

// utf8RuneLen is the length a sequence starting with b would have if complete.
func utf8RuneLen(b byte) int {
	switch {
	case b < 0x80:
		return 1
	case b < 0xE0:
		return 2
	case b < 0xF0:
		return 3
	default:
		return 4
	}
}

// mcpTakeChunk returns how many bytes of buf to hand out as one data block.
//
// rawMax is the caller's max_bytes. encBudget bounds the marshalled size of the
// JSON string, so the reply still fits in one encrypted envelope. A multi-byte
// character cut at either boundary is left for the next block instead of being
// turned into U+FFFD. final says the output will never grow again; only then is
// an incomplete trailing sequence really invalid input. The first character is
// always returned whole, even when rawMax is smaller than it, so that a reader
// with a tiny max_bytes still makes progress.
func mcpTakeChunk(buf []byte, final bool, rawMax, encBudget int) int {
	raw, enc := 0, 0
	i := 0
	for i < len(buf) {
		exp := utf8RuneLen(buf[i])
		var size, e int
		if i+exp > len(buf) {
			if !final {
				break // more output may complete the character
			}
			size, e = 1, 3
		} else {
			size, e = mcpJSONStep(buf, i)
		}
		if enc+e > encBudget || (i > 0 && raw+size > rawMax) {
			break
		}
		raw += size
		enc += e
		i += size
	}
	return i
}

// waitTask blocks until the task is done or d elapses.
func waitTask(t *execTask, d time.Duration) bool {
	if d <= 0 {
		return false
	}
	select {
	case <-t.done:
		return true
	case <-time.After(d):
		return false
	}
}

// execExitInfo maps cmd.Wait()'s error to the reported exit code and a
// description taken from ProcessState ("exit status 1", "signal: terminated").
// A process ended by a signal reports -1.
func execExitInfo(err error) (int, string) {
	if err == nil {
		return 0, ""
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), ee.ProcessState.String()
	}
	return -1, err.Error()
}

// ExecManager owns every exec task of this daemon.
type ExecManager struct {
	logger     Logger
	dir        string // output directory
	homeDir    string // default cwd
	shell      string // default shell for exec: the user's login shell when detected, else Config.DefaultShell
	loginShell string // the user's login shell when it can be run, else ""

	// resolveEnv yields the base environment of every command. It is the
	// platform's login-shell probe, replaced in tests.
	resolveEnv func(shellPath string, timeout time.Duration) ([]string, error)

	envMu sync.Mutex
	env   []string // cached base environment
	envAt time.Time

	mu    sync.Mutex
	tasks map[string]*execTask
	now   func() time.Time // replaced in tests

	stopJanitor chan struct{}
	closeOnce   sync.Once
}

// NewExecManager prepares the output directory and starts the result sweeper.
// The directory is wiped on every daemon start, like the file-transfer staging
// directory. A nil result leaves the daemon running without the exec path.
func NewExecManager(logger Logger, shell string) (*ExecManager, error) {
	dir, err := mcpExecDir()
	if err != nil {
		return nil, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	return newExecManager(dir, home, shell, logger)
}

func newExecManager(dir, home, shell string, logger Logger) (*ExecManager, error) {
	// Leftovers of a previous run may be held open by orphaned processes on
	// Windows, where an open file cannot be removed. Clear what can be cleared;
	// the next start clears the rest.
	_ = os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".out") {
				_ = os.RemoveAll(filepath.Join(dir, e.Name()))
			}
		}
	}
	login := mcpLoginShell()
	em := &ExecManager{
		logger:      logger,
		dir:         dir,
		homeDir:     home,
		shell:       mcpDefaultShellName(shell, login),
		loginShell:  login,
		resolveEnv:  resolveLoginEnv,
		tasks:       make(map[string]*execTask),
		now:         time.Now,
		stopJanitor: make(chan struct{}),
	}
	go em.sweepLoop()
	return em, nil
}

// Start launches one command and returns its task. cwd empty means the user's
// home directory; env entries override the resolved base environment. shell is
// the interpreter name as listed by mcp_shells, empty for the default; an
// unknown name is BAD_PARAMS. The base environment always comes from the
// daemon's own default shell, whichever interpreter runs the command.
func (em *ExecManager) Start(cmdLine, cwd string, env map[string]string, shell string) (*execTask, error) {
	if strings.TrimSpace(cmdLine) == "" {
		return nil, badParams("cmd is empty")
	}
	if len(cmdLine) > mcpMaxCmdBytes {
		return nil, badParams("cmd exceeds %d bytes", mcpMaxCmdBytes)
	}
	if len(env) > mcpMaxEnvVars {
		return nil, badParams("env exceeds %d entries", mcpMaxEnvVars)
	}
	sh, err := mcpResolveShell(shell, em.shell)
	if err == nil {
		sh = em.withLoginShell(sh)
	}
	if err != nil {
		return nil, err
	}
	dir := cwd
	if dir == "" {
		dir = em.homeDir
	} else if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return nil, badParams("cwd does not exist: %s", cwd)
	}
	envList, err := em.buildEnv(env)
	if err != nil {
		return nil, err
	}

	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return nil, &mcpError{code: mcpErrInternal, msg: "id generation failed"}
	}
	id := hex.EncodeToString(raw)
	t := &execTask{
		id:         id,
		cmd:        cmdLine,
		shell:      sh.Name,
		path:       filepath.Join(em.dir, id+".out"),
		startedAt:  em.now(),
		status:     mcpStatusRunning,
		changed:    make(chan struct{}),
		done:       make(chan struct{}),
		copierDone: make(chan struct{}),
	}

	// The environment was resolved above without holding the task table, since
	// that can take seconds on first use; capacity is checked here instead.
	// The process is started under the same lock as the registration, so no
	// other goroutine ever sees a task before it has a process to signal.
	em.mu.Lock()
	defer em.mu.Unlock()
	if len(em.tasks) >= mcpMaxTasks && !em.makeRoomLocked() {
		return nil, &mcpError{code: mcpErrTooMany, msg: "too many running tasks"}
	}
	if err := em.launchLocked(t, sh, cmdLine, envList, dir); err != nil {
		var me *mcpError
		if errors.As(err, &me) {
			return nil, err
		}
		return nil, badParams("%v", err)
	}
	em.tasks[t.id] = t
	return t, nil
}

// launchLocked opens the output file, starts the process and spawns its
// goroutines. On failure everything opened here is closed again. Callers hold
// em.mu.
func (em *ExecManager) launchLocked(t *execTask, sh execShell, cmdLine string, env []string, dir string) error {
	f, err := os.OpenFile(t.path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return &mcpError{code: mcpErrInternal, msg: err.Error()}
	}
	t.file = f
	r, w, err := os.Pipe()
	if err != nil {
		em.removeLocked(t)
		return &mcpError{code: mcpErrInternal, msg: err.Error()}
	}
	t.rpipe = r
	proc, err := startExecProcess(sh, cmdLine, env, dir, w)
	w.Close() // the child owns its own copy from now on
	if err != nil {
		r.Close()
		t.rpipe = nil
		em.removeLocked(t)
		return err
	}
	if proc.note != "" {
		em.logger.Warnf("[mcp] task %s (%s): %s", t.id, sh.Name, proc.note)
	}
	t.proc = proc
	go em.copyLoop(t, r)
	go em.run(t)
	return nil
}

// copyLoop drains the child's merged stdout/stderr into the output file.
func (em *ExecManager) copyLoop(t *execTask, r *os.File) {
	defer close(t.copierDone)
	defer r.Close()
	buf := make([]byte, mcpCopyBufSize)
	logged := false
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if werr := t.write(buf[:n]); werr != nil && !logged {
				// The output file is unusable. Keep draining so the child is
				// never blocked on a full pipe; say so only once.
				logged = true
				em.logger.Errorf("[mcp] task %s: cannot store output: %v", t.id, werr)
			}
		}
		if err != nil {
			return // EOF, or the read end was closed by the drain grace
		}
	}
}

// run waits for the process, then for the last of its output, and records the
// result.
func (em *ExecManager) run(t *execTask) {
	defer close(t.done)
	waitErr := t.proc.wait()
	// The process is gone, but a background child it left in the process group
	// may still hold the pipe open. Give the writers a moment to finish, then
	// stop reading: a task lasts as long as its main process, not as long as
	// whatever that process left behind.
	select {
	case <-t.copierDone:
	case <-time.After(mcpDrainGrace):
		t.rpipe.Close()
		<-t.copierDone
	}
	t.finish(em.now(), waitErr)
}

// Wait blocks until the task ends or d elapses and reports whether it ended.
// It is the wait_ms of mcp_exec.
func (em *ExecManager) Wait(t *execTask, d time.Duration) bool {
	return waitTask(t, d)
}

// WaitForOutput blocks until the task ends, until the output grows past
// offset, or until d elapses. It is the optional long poll of mcp_query.
func (em *ExecManager) WaitForOutput(t *execTask, offset int64, d time.Duration) {
	if d <= 0 {
		return
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		t.mu.Lock()
		changed := t.changed
		ready := t.status != mcpStatusRunning || t.written > offset
		t.mu.Unlock()
		if ready {
			return
		}
		select {
		case <-changed:
		case <-timer.C:
			return
		}
	}
}

// Get returns a task by query_id.
func (em *ExecManager) Get(id string) (*execTask, bool) {
	em.mu.Lock()
	defer em.mu.Unlock()
	t, ok := em.tasks[id]
	return t, ok
}

// Kill terminates a task: a polite signal first, then a forced one. It returns
// once the task is gone, so the reported status is final.
func (em *ExecManager) Kill(id string) (*execTask, error) {
	em.mu.Lock()
	t := em.tasks[id]
	em.mu.Unlock()
	if t == nil {
		return nil, notFound(id)
	}
	if !t.requestKill() {
		return t, nil // already finished; the caller reports its final status
	}
	if err := terminateExecProcess(t.proc); err != nil {
		em.logger.Warnf("[mcp] task %s: terminate: %v", id, err)
	}
	if waitTask(t, mcpKillGrace) {
		return t, nil
	}
	if err := killExecProcess(t.proc); err != nil {
		em.logger.Warnf("[mcp] task %s: kill: %v", id, err)
	}
	waitTask(t, 3*time.Second)
	return t, nil
}

// List returns every task, oldest first.
func (em *ExecManager) List() []McpTaskInfo {
	em.mu.Lock()
	tasks := make([]*execTask, 0, len(em.tasks))
	for _, t := range em.tasks {
		tasks = append(tasks, t)
	}
	em.mu.Unlock()
	infos := make([]McpTaskInfo, 0, len(tasks))
	for _, t := range tasks {
		infos = append(infos, t.info())
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].StartedAt < infos[j].StartedAt })
	return infos
}

// Close kills every running task and stops the sweeper. It is called before the
// daemon exits. Idempotent.
func (em *ExecManager) Close() {
	em.closeOnce.Do(func() {
		close(em.stopJanitor)
		em.mu.Lock()
		tasks := make([]*execTask, 0, len(em.tasks))
		for _, t := range em.tasks {
			tasks = append(tasks, t)
		}
		em.tasks = make(map[string]*execTask)
		em.mu.Unlock()
		for _, t := range tasks {
			if t.requestKill() {
				if err := killExecProcess(t.proc); err != nil {
					em.logger.Warnf("[mcp] task %s: kill: %v", t.id, err)
				}
			}
			em.mu.Lock()
			em.removeLocked(t)
			em.mu.Unlock()
		}
	})
}

func (em *ExecManager) sweepLoop() {
	ticker := time.NewTicker(mcpSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-em.stopJanitor:
			return
		case <-ticker.C:
			em.sweep()
		}
	}
}

// sweep drops finished tasks whose result has outlived mcpResultTTL.
func (em *ExecManager) sweep() {
	em.mu.Lock()
	defer em.mu.Unlock()
	em.sweepLocked()
}

// sweepLocked is sweep without taking em.mu. Callers hold em.mu.
func (em *ExecManager) sweepLocked() {
	now := em.now()
	for _, t := range em.tasks {
		if ended, at := t.ended(); ended && now.Sub(at) >= mcpResultTTL {
			em.removeLocked(t)
		}
	}
}

// makeRoomLocked frees a slot for a new task when the table is full: expired
// results go first, then the oldest finished one. It returns false when every
// slot is taken by a running task.
func (em *ExecManager) makeRoomLocked() bool {
	em.sweepLocked()
	if len(em.tasks) < mcpMaxTasks {
		return true
	}
	var victim *execTask
	var victimAt time.Time
	for _, t := range em.tasks {
		ended, at := t.ended()
		if ended && (victim == nil || at.Before(victimAt)) {
			victim, victimAt = t, at
		}
	}
	if victim == nil {
		return false // every slot is taken by a running task
	}
	em.removeLocked(victim)
	return true
}

// removeLocked deletes a task and its output file. Callers hold em.mu.
func (em *ExecManager) removeLocked(t *execTask) {
	delete(em.tasks, t.id)
	// t.mu serializes this with the copier's writes and the readers' ReadAt.
	t.mu.Lock()
	if t.file != nil {
		t.file.Close()
		t.file = nil
	}
	t.mu.Unlock()
	_ = os.Remove(t.path)
}

// buildEnv returns the environment of a command: the resolved base environment
// followed by the request's overrides (later entries win in os/exec).
func (em *ExecManager) buildEnv(env map[string]string) ([]string, error) {
	base, err := em.baseEnv()
	if err != nil {
		return nil, err
	}
	extra := make([]string, 0, len(env))
	for k, v := range env {
		if !validEnvName(k) {
			return nil, badParams("invalid env name %q", k)
		}
		if strings.ContainsRune(v, 0) {
			return nil, badParams("env %s contains a NUL byte", k)
		}
		extra = append(extra, k+"="+v)
	}
	sort.Strings(extra) // map order is random; keep the result deterministic
	// A fresh slice: appending to the cached base would write into its spare
	// capacity, which concurrent starts would share.
	out := make([]string, 0, len(base)+len(extra))
	out = append(out, base...)
	return append(out, extra...), nil
}

// baseEnv returns the cached login environment, resolving it when stale. A
// failed resolution falls back to the daemon's own environment, as the protocol
// promises, and that fallback is cached too so a broken profile does not cost
// every single command a timeout.
func (em *ExecManager) baseEnv() ([]string, error) {
	em.envMu.Lock()
	defer em.envMu.Unlock()
	if em.env != nil && time.Since(em.envAt) < mcpEnvCacheTTL {
		return em.env, nil
	}
	// Probed with the default shell, which is the user's login shell when there
	// is one: that is where PATH and the like are configured.
	defaultShell := execShell{Name: em.shell, Path: execShellPath(em.shell)}
	env, err := em.resolveEnv(em.withLoginShell(defaultShell).Path, mcpResolveEnvTime)
	if err != nil {
		em.logger.Warnf("[mcp] login environment unavailable, using the daemon's own: %v", err)
		env = os.Environ()
	}
	em.env = append([]string(nil), env...)
	em.envAt = time.Now()
	return em.env, nil
}

// validEnvName accepts POSIX portable names: [A-Za-z_][A-Za-z0-9_]*.
func validEnvName(k string) bool {
	for i, r := range k {
		switch {
		case r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
		case r >= '0' && r <= '9':
			if i == 0 {
				return false
			}
		default:
			return false
		}
	}
	return k != ""
}

func notFound(id string) error {
	return &mcpError{code: mcpErrNotFound, msg: "unknown query_id: " + id}
}
