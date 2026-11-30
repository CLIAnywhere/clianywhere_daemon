//go:build !windows

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// newTestExecManager builds an ExecManager on temp directories, with the
// login-shell probe replaced so that no test ever runs a real login shell or
// touches the real ~/.clianywhere.
func newTestExecManager(t *testing.T) *ExecManager {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home) // commands inherit it; nothing reaches the real home
	return newExecManagerAt(t, home)
}

// newExecManagerAt is newTestExecManager for callers that already chose the
// home directory, such as the secure-channel harness.
func newExecManagerAt(t *testing.T, home string) *ExecManager {
	t.Helper()
	// No login shell, so that "sh" is the default whatever user runs the tests.
	original := loginShellPath
	loginShellPath = func() string { return "" }
	t.Cleanup(func() { loginShellPath = original })
	em, err := newExecManager(t.TempDir(), home, "sh", nopLogger{})
	if err != nil {
		t.Fatal(err)
	}
	em.resolveEnv = func(string, time.Duration) ([]string, error) { return os.Environ(), nil }
	t.Cleanup(em.Close)
	return em
}

func waitFinished(t *testing.T, em *ExecManager, task *execTask) {
	t.Helper()
	if !em.Wait(task, 15*time.Second) {
		t.Fatalf("task %s (%q) did not finish", task.id, task.cmd)
	}
}

func TestExecExitCodeAndMergedOutput(t *testing.T) {
	em := newTestExecManager(t)
	task, err := em.Start("printf hello; printf world >&2; exit 3", "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	waitFinished(t, em, task)

	m := task.snapshot(1, "exec", 0, mcpDefaultMaxBytes)
	if m.Type != TypeMcpReply || !m.Ok || m.Op != "exec" || m.Rid != 1 {
		t.Fatalf("unexpected reply shape: %+v", m)
	}
	if m.QueryID != task.id || len(m.QueryID) != 32 {
		t.Fatalf("query_id must be the 32-char task id, got %q", m.QueryID)
	}
	if m.Status != mcpStatusExited || m.ExitCode != 3 || m.ExitDesc != "exit status 3" {
		t.Fatalf("want exit code 3, got status=%s code=%d desc=%q", m.Status, m.ExitCode, m.ExitDesc)
	}
	// stdout of a non-tty command is buffered, so the two writes may land in
	// either order; both must be there.
	if m.Data != "helloworld" && m.Data != "worldhello" {
		t.Fatalf("stdout and stderr must both be captured, got %q", m.Data)
	}
	if !m.Eof || m.NextOffset != 10 || m.Offset != 0 || m.TotalBytes != 10 || m.Truncated {
		t.Fatalf("unexpected offsets: %+v", m)
	}
	if m.EndedAt == 0 || m.EndedAt < m.StartedAt {
		t.Fatalf("started_at/ended_at must be unix ms in order: %+v", m)
	}
}

func TestExecZeroExitOmitsZeroValues(t *testing.T) {
	em := newTestExecManager(t)
	task, err := em.Start("true", "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	waitFinished(t, em, task)

	raw, err := json.Marshal(task.snapshot(0, "query", 0, mcpDefaultMaxBytes))
	if err != nil {
		t.Fatal(err)
	}
	for _, absent := range []string{`"exit_code"`, `"exit_desc"`, `"data"`, `"rid"`, `"offset"`, `"next_offset"`} {
		if strings.Contains(string(raw), absent) {
			t.Fatalf("%s must be omitted when zero: %s", absent, raw)
		}
	}
	for _, want := range []string{`"type":"mcp_reply"`, `"ok":true`, `"op":"query"`, `"status":"exited"`, `"eof":true`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("reply must carry %s: %s", want, raw)
		}
	}
}

func TestExecWaitTimeoutReportsRunning(t *testing.T) {
	em := newTestExecManager(t)
	task, err := em.Start("sleep 1; echo done", "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if em.Wait(task, 100*time.Millisecond) {
		t.Fatal("command must still be running after 100ms")
	}
	m := task.snapshot(7, "exec", 0, mcpDefaultMaxBytes)
	if m.Status != mcpStatusRunning || m.Eof || m.Rid != 7 {
		t.Fatalf("a command that outlives wait_ms is reported running: %+v", m)
	}

	waitFinished(t, em, task)
	m = task.snapshot(7, "query", 0, mcpDefaultMaxBytes)
	if m.Status != mcpStatusExited || m.Data != "done\n" || !m.Eof || m.ExitCode != 0 {
		t.Fatalf("finished output must be readable afterwards: %+v", m)
	}
}

func TestExecOffsetReadsIncrementally(t *testing.T) {
	em := newTestExecManager(t)
	task, err := em.Start("printf 0123456789", "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	waitFinished(t, em, task)

	first := task.snapshot(1, "query", 4, 3)
	if first.Data != "456" || first.Offset != 4 || first.NextOffset != 7 || first.Eof {
		t.Fatalf("chunk at offset 4: %+v", first)
	}
	last := task.snapshot(2, "query", 7, 3)
	if last.Data != "789" || last.NextOffset != 10 || !last.Eof {
		t.Fatalf("chunk at offset 7: %+v", last)
	}
	end := task.snapshot(3, "query", 10, 3)
	if end.Data != "" || end.NextOffset != 10 || !end.Eof {
		t.Fatalf("read at end: %+v", end)
	}
}

func TestExecOutputIsCappedAndMarkedTruncated(t *testing.T) {
	em := newTestExecManager(t)
	// 11MB of 11-byte lines: one megabyte over the cap.
	task, err := em.Start("yes 0123456789 | head -c 11000000", "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	waitFinished(t, em, task)

	if !task.snapshot(1, "query", 0, 16).Truncated {
		t.Fatal("output beyond the cap must be flagged truncated")
	}
	// The cap does not fall on a line boundary: the stored output ends with
	// exactly these ten bytes.
	m := task.snapshot(2, "query", int64(mcpMaxOutput)-10, 4096)
	if m.Data != "0123456789" || m.NextOffset != int64(mcpMaxOutput) || !m.Eof {
		t.Fatalf("stored output must stop exactly at the cap: %+v", m)
	}
	if m.TotalBytes != 11000000 {
		t.Fatalf("total_bytes must count what the process wrote: %d", m.TotalBytes)
	}
	st, err := os.Stat(task.path)
	if err != nil || st.Size() != int64(mcpMaxOutput) {
		t.Fatalf("output file must hold exactly the cap: %v %v", st, err)
	}
	if !em.List()[0].Truncated {
		t.Fatal("mcp_list must report the truncation too")
	}
}

func TestExecTaskLimit(t *testing.T) {
	em := newTestExecManager(t)
	var first *execTask
	for i := 0; i < mcpMaxTasks; i++ {
		task, err := em.Start("sleep 20", "", nil, "")
		if err != nil {
			t.Fatalf("task %d: %v", i, err)
		}
		if i == 0 {
			first = task
		}
	}
	if _, err := em.Start("echo overflow", "", nil, ""); mcpErrorCode(err) != mcpErrTooMany {
		t.Fatalf("a 17th task must be refused with TOO_MANY_TASKS, got %v", err)
	}

	// A finished task gives its slot away.
	if _, err := em.Kill(first.id); err != nil {
		t.Fatal(err)
	}
	again, err := em.Start("echo again", "", nil, "")
	if err != nil {
		t.Fatalf("a freed slot must accept a new task: %v", err)
	}
	waitFinished(t, em, again)
	if m := again.snapshot(0, "query", 0, 100); m.Data != "again\n" {
		t.Fatalf("new task output: %+v", m)
	}
}

func TestExecKillTakesTheProcessGroupDown(t *testing.T) {
	em := newTestExecManager(t)
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	task, err := em.Start(fmt.Sprintf("sleep 300 & echo $! > %s; wait", pidFile), "", nil, "")
	if err != nil {
		t.Fatal(err)
	}

	child := waitForPid(t, pidFile)
	if _, err := em.Kill(task.id); err != nil {
		t.Fatal(err)
	}
	m := task.snapshot(1, "query", 0, 100)
	if m.Status != mcpStatusKilled || m.ExitCode != -1 || !strings.Contains(m.ExitDesc, "signal") {
		t.Fatalf("a killed task reports status killed: %+v", m)
	}
	// The command's own children share its process group and must go with it.
	if !waitForGone(child) {
		t.Fatalf("child %d survived the kill", child)
	}
}

func waitForPid(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(path); err == nil && len(bytes.TrimSpace(data)) > 0 {
			pid, err := strconv.Atoi(string(bytes.TrimSpace(data)))
			if err != nil {
				t.Fatalf("bad pid file %q", data)
			}
			if !processGone(pid) {
				return pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("command did not report its child pid")
	return 0
}

func waitForGone(pid int) bool {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if processGone(pid) {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

// processGone reports whether pid is no longer a live process. A zombie counts
// as gone: it has ended and only waits to be reaped.
func processGone(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	state := data[bytes.LastIndexByte(data, ')')+2]
	return state == 'Z' || state == 'X'
}

func TestExecCwdValidation(t *testing.T) {
	em := newTestExecManager(t)
	missing := filepath.Join(t.TempDir(), "nope")
	if _, err := em.Start("true", missing, nil, ""); mcpErrorCode(err) != mcpErrBadParams {
		t.Fatalf("missing cwd must be BAD_PARAMS, got %v", err)
	}
	file := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := em.Start("true", file, nil, ""); mcpErrorCode(err) != mcpErrBadParams {
		t.Fatalf("cwd pointing at a file must be BAD_PARAMS, got %v", err)
	}
	want := t.TempDir()
	task, err := em.Start("pwd", want, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	waitFinished(t, em, task)
	if m := task.snapshot(0, "query", 0, 4096); !sameDirPath(t, m.Data, want) {
		t.Fatalf("command must run in the requested cwd: %q", m.Data)
	}
}

func TestExecDefaultCwdIsHome(t *testing.T) {
	em := newTestExecManager(t)
	task, err := em.Start("pwd", "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	waitFinished(t, em, task)
	m := task.snapshot(0, "query", 0, 4096)
	if !sameDirPath(t, m.Data, em.homeDir) {
		t.Fatalf("default cwd must be the home directory: got %q want %q", m.Data, em.homeDir)
	}
}

// samePath compares two directory paths after resolving symlinks (/tmp vs
// /private/tmp). The second one has no trailing newline.
func sameDirPath(t *testing.T, printed, dir string) bool {
	t.Helper()
	a, err := filepath.EvalSymlinks(strings.TrimSuffix(printed, "\n"))
	if err != nil {
		return false
	}
	b, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	return a == b
}

func TestExecEnvOverrideAndValidation(t *testing.T) {
	em := newTestExecManager(t)
	task, err := em.Start(`printf '%s|%s' "$MCP_TEST_VAR" "$HOME"`, "", map[string]string{"MCP_TEST_VAR": "from-request"}, "")
	if err != nil {
		t.Fatal(err)
	}
	waitFinished(t, em, task)
	m := task.snapshot(0, "query", 0, 4096)
	if m.Data != "from-request|"+em.homeDir {
		t.Fatalf("env entry must apply on top of the base environment: %q", m.Data)
	}

	// An override replaces an inherited value, and the next call starts clean.
	task, err = em.Start(`printf '%s|%s' "$HOME" "$MCP_TEST_VAR"`, "", map[string]string{"HOME": "/tmp"}, "")
	if err != nil {
		t.Fatal(err)
	}
	waitFinished(t, em, task)
	if m := task.snapshot(0, "query", 0, 4096); m.Data != "/tmp|" {
		t.Fatalf("override and isolation between calls: %q", m.Data)
	}

	if _, err := em.Start("true", "", map[string]string{"BAD-NAME": "x"}, ""); mcpErrorCode(err) != mcpErrBadParams {
		t.Fatalf("invalid env name must be BAD_PARAMS, got %v", err)
	}
	tooMany := make(map[string]string)
	for i := 0; i <= mcpMaxEnvVars; i++ {
		tooMany[fmt.Sprintf("V%d", i)] = "x"
	}
	if _, err := em.Start("true", "", tooMany, ""); mcpErrorCode(err) != mcpErrBadParams {
		t.Fatalf("more than %d env entries must be BAD_PARAMS, got %v", mcpMaxEnvVars, err)
	}
}

func TestExecMultibyteOutputIsCutOnCharacterBoundaries(t *testing.T) {
	em := newTestExecManager(t)
	// Two three-byte characters (U+4E2D U+6587), written as octal escapes.
	task, err := em.Start(`printf '\344\270\255\346\226\207'`, "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	waitFinished(t, em, task)
	first := task.snapshot(1, "query", 0, 4)
	if first.Data != "\u4e2d" || first.NextOffset != 3 || first.Eof {
		t.Fatalf("a character cut by max_bytes must wait for the next block: %+v", first)
	}
	rest := task.snapshot(2, "query", first.NextOffset, 4)
	if rest.Data != "\u6587" || !rest.Eof {
		t.Fatalf("second block: %+v", rest)
	}
	// max_bytes smaller than one character still makes progress.
	whole := task.snapshot(3, "query", 0, 1)
	if whole.Data != "\u4e2d" || whole.NextOffset != 3 {
		t.Fatalf("tiny max_bytes must return the first character whole: %+v", whole)
	}
}

func TestExecInvalidUTF8IsReplaced(t *testing.T) {
	em := newTestExecManager(t)
	// Two bytes that are never valid UTF-8, then the first two bytes of a
	// three-byte character: 7 bytes in total, one run of invalid input.
	task, err := em.Start(`printf 'abc\377\376\344\270'`, "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	waitFinished(t, em, task)
	m := task.snapshot(0, "query", 0, 4096)
	if m.Data != "abc\ufffd" || m.NextOffset != 7 || !m.Eof {
		t.Fatalf("an invalid run must become one U+FFFD: %+v", m)
	}
}

func TestExecIncompleteCharacterWaitsForMoreOutput(t *testing.T) {
	em := newTestExecManager(t)
	// The first write ends in the middle of a character that the second one
	// completes; the reader must not hand out half of it.
	task, err := em.Start(`printf '\344\270'; sleep 1; printf '\255 ok'`, "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	em.WaitForOutput(task, 0, 5*time.Second)
	half := task.snapshot(1, "query", 0, mcpDefaultMaxBytes)
	if half.Data != "" || half.NextOffset != 0 || half.Eof || half.Status != mcpStatusRunning {
		t.Fatalf("an incomplete character must be held back while the task runs: %+v", half)
	}
	waitFinished(t, em, task)
	whole := task.snapshot(2, "query", 0, mcpDefaultMaxBytes)
	if whole.Data != "\u4e2d ok" || !whole.Eof {
		t.Fatalf("completed output: %+v", whole)
	}
}

func TestMcpTakeChunk(t *testing.T) {
	cases := []struct {
		name      string
		buf       string
		final     bool
		rawMax    int
		encBudget int
		want      int
	}{
		{"empty", "", true, 10, 1000, 0},
		{"within limits", "abcdef", true, 10, 1000, 6},
		{"cut by max_bytes", "abcdef", true, 4, 1000, 4},
		{"character cut by max_bytes", "\u4e2d\u6587\u4e2d\u6587", true, 4, 1000, 3},
		{"first character larger than max_bytes", "\u4e2d\u6587", true, 1, 1000, 3},
		{"incomplete tail while running", "ab\xe4\xb8", false, 10, 1000, 2},
		{"incomplete tail of a finished task", "ab\xe4\xb8", true, 10, 1000, 4},
		{"incomplete tail at offset zero while running", "\xe4\xb8", false, 10, 1000, 0},
		{"control characters cost six bytes each", strings.Repeat("\x01", 100), true, 1000, 60, 10},
		{"html characters cost six bytes each", strings.Repeat("<", 100), true, 1000, 60, 10},
		{"invalid byte costs three", strings.Repeat("\xff", 100), true, 1000, 30, 10},
	}
	for _, c := range cases {
		if got := mcpTakeChunk([]byte(c.buf), c.final, c.rawMax, c.encBudget); got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
	}
}

func TestExecLargeReplyFitsOneEnvelope(t *testing.T) {
	em := newTestExecManager(t)
	task, err := em.Start("head -c 300000 /dev/zero | tr '\\0' '<'", "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	waitFinished(t, em, task)

	// Each of these characters marshals to six bytes, so a block is sized by
	// its encoded length and the reply stays inside McpMaxTextPayload.
	for offset := int64(0); ; {
		m := task.snapshot(1, "query", offset, mcpMaxQueryBytes)
		raw, err := json.Marshal(m)
		if err != nil || len(raw) > McpMaxTextPayload {
			t.Fatalf("reply of %d bytes does not fit one envelope: %v", len(raw), err)
		}
		if int64(len(m.Data)) > mcpMaxQueryBytes {
			t.Fatalf("block of %d bytes exceeds max_bytes", len(m.Data))
		}
		if m.Eof {
			if m.NextOffset != 300000 {
				t.Fatalf("all output must be readable: %+v", m)
			}
			break
		}
		if m.NextOffset <= offset {
			t.Fatal("reader does not make progress")
		}
		offset = m.NextOffset
	}

	// Plain text fills max_bytes in a single block.
	plain, err := em.Start("head -c 200000 /dev/zero | tr '\\0' x", "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	waitFinished(t, em, plain)
	m := plain.snapshot(1, "query", 0, mcpMaxQueryBytes)
	if int64(len(m.Data)) != mcpMaxQueryBytes || m.Eof {
		t.Fatalf("plain text must fill max_bytes: %d bytes, eof=%v", len(m.Data), m.Eof)
	}
}

func TestExecResultExpires(t *testing.T) {
	em := newTestExecManager(t)
	base := time.Unix(1700000000, 0)
	em.now = func() time.Time { return base }
	task, err := em.Start("true", "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	waitFinished(t, em, task)

	em.now = func() time.Time { return base.Add(mcpResultTTL - time.Second) }
	em.sweep()
	if _, ok := em.Get(task.id); !ok {
		t.Fatal("a result must be kept for the whole TTL")
	}

	em.now = func() time.Time { return base.Add(mcpResultTTL + time.Second) }
	em.sweep()
	if _, ok := em.Get(task.id); ok {
		t.Fatal("an expired result must be dropped")
	}
	if _, err := os.Stat(task.path); !os.IsNotExist(err) {
		t.Fatalf("the output file must be removed with the result: %v", err)
	}
}

func TestExecStdinIsClosed(t *testing.T) {
	em := newTestExecManager(t)
	// With no stdin, cat sees EOF at once instead of waiting forever.
	task, err := em.Start("cat", "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	waitFinished(t, em, task)
	if m := task.snapshot(0, "query", 0, 16); m.Status != mcpStatusExited || m.ExitCode != 0 {
		t.Fatalf("cat must end cleanly on EOF: %+v", m)
	}
}

func TestExecStrayChildDoesNotKeepTaskRunning(t *testing.T) {
	em := newTestExecManager(t)
	// The shell exits at once; the background sleep it leaves behind still
	// holds the output pipe open for several seconds.
	start := time.Now()
	task, err := em.Start("echo hi; sleep 5 &", "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	waitFinished(t, em, task)
	if elapsed := time.Since(start); elapsed > mcpDrainGrace+3*time.Second {
		t.Fatalf("a stray child must not hold the task open: %v", elapsed)
	}
	m := task.snapshot(0, "query", 0, 16)
	if m.Status != mcpStatusExited || m.ExitCode != 0 || m.Data != "hi\n" || !m.Eof {
		t.Fatalf("task must end with its main process: %+v", m)
	}
}

func TestExecListAndStartRejections(t *testing.T) {
	em := newTestExecManager(t)
	for _, cmd := range []string{"", "   ", strings.Repeat("x", mcpMaxCmdBytes+1)} {
		if _, err := em.Start(cmd, "", nil, ""); mcpErrorCode(err) != mcpErrBadParams {
			t.Fatalf("cmd of %d bytes must be BAD_PARAMS, got %v", len(cmd), err)
		}
	}
	if len(em.List()) != 0 {
		t.Fatal("a rejected command must not register a task")
	}

	// A long command is still accepted; mcp_list shows only its first 200
	// characters.
	long := "echo " + strings.Repeat("x", 300)
	task, err := em.Start(long, "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	waitFinished(t, em, task)
	list := em.List()
	if len(list) != 1 || list[0].QueryID != task.id || list[0].Status != mcpStatusExited ||
		list[0].Cmd != long[:mcpListCmdRunes] || list[0].TotalBytes != 301 || list[0].EndedAt == 0 {
		t.Fatalf("mcp_list entry: %+v", list)
	}
}

func TestExecCloseKillsRunningTasks(t *testing.T) {
	em := newTestExecManager(t)
	task, err := em.Start("sleep 300", "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	em.Close()
	em.Close() // must be safe to repeat

	if !waitTask(task, 10*time.Second) {
		t.Fatal("running task must end when the manager closes")
	}
	if m := task.snapshot(0, "query", 0, 16); m.Status != mcpStatusKilled {
		t.Fatalf("task must report killed: %+v", m)
	}
	if _, ok := em.Get(task.id); ok {
		t.Fatal("closed manager must not keep tasks")
	}
	if _, err := os.Stat(task.path); !os.IsNotExist(err) {
		t.Fatalf("output file must be removed: %v", err)
	}
}

func TestExecSignalsTolerateAMissingProcess(t *testing.T) {
	// Defensive: a task must never be signalled before it has a process.
	if err := terminateExecProcess(nil); err != nil {
		t.Fatalf("terminate without a process: %v", err)
	}
	if err := killExecProcess(nil); err != nil {
		t.Fatalf("kill without a process: %v", err)
	}
}

func TestExecOutputFilesArePrivate(t *testing.T) {
	em := newTestExecManager(t)
	task, err := em.Start("echo secret", "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	waitFinished(t, em, task)
	dir, err := os.Stat(em.dir)
	if err != nil || dir.Mode().Perm() != 0700 {
		t.Fatalf("output directory must be 0700: %v %v", dir, err)
	}
	file, err := os.Stat(task.path)
	if err != nil || file.Mode().Perm() != 0600 {
		t.Fatalf("output file must be 0600: %v %v", file, err)
	}
}

func TestExecManagerWipesLeftoverOutput(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// The default output directory lives under the (here temporary) home.
	want := filepath.Join(home, accessKeyDir, mcpExecDirName)
	if got, err := mcpExecDir(); err != nil || got != want {
		t.Fatalf("mcpExecDir: got %q, %v; want %q", got, err, want)
	}

	dir := t.TempDir()
	leftover := filepath.Join(dir, "deadbeef.out")
	if err := os.WriteFile(leftover, []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}
	em, err := newExecManager(dir, home, "sh", nopLogger{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(em.Close)
	em.resolveEnv = func(string, time.Duration) ([]string, error) { return os.Environ(), nil }
	if _, err := os.Stat(leftover); !os.IsNotExist(err) {
		t.Fatalf("output of a previous run must be wiped on start: %v", err)
	}
}

func TestResolveLoginEnv(t *testing.T) {
	// The probe reads startup files, so keep it away from the real home.
	t.Setenv("HOME", t.TempDir())
	// Every shell the daemon may probe, each with its own option syntax.
	for _, shell := range []string{"/bin/sh", "/bin/bash", "/bin/zsh"} {
		if _, err := os.Stat(shell); err != nil {
			continue
		}
		env, err := resolveLoginEnv(shell, mcpResolveEnvTime)
		if err != nil {
			t.Fatalf("%s: login environment probe: %v", shell, err)
		}
		want := "HOME=" + os.Getenv("HOME")
		found := false
		for _, kv := range env {
			if kv == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s: resolved environment must contain %s, got %d entries", shell, want, len(env))
		}
	}
}

func TestMcpShellListPutsTheDefaultFirst(t *testing.T) {
	detected := DetectShells()
	if len(detected) == 0 {
		t.Skip("no shell detected")
	}
	got := mcpShellList("sh")
	if len(got) != len(detected) || got[0].Name != "sh" || !got[0].Default {
		t.Fatalf("the configured default must lead the list: %+v", got)
	}
	seen := make(map[string]bool, len(got))
	for i, s := range got {
		if seen[s.Name] {
			t.Errorf("%s listed twice", s.Name)
		}
		seen[s.Name] = true
		if s.Default != (i == 0) {
			t.Errorf("only the first entry may be the default, got %+v", s)
		}
	}
	for _, d := range detected {
		if !seen[d.Name] {
			t.Errorf("%s is installed but not listed", d.Name)
		}
	}

	// A configured default that is not installed falls back to the first one found.
	got = mcpShellList("no-such-shell")
	if len(got) == 0 || !got[0].Default || got[0].Name != detected[0].Name {
		t.Fatalf("an unknown default must fall back to the first detected shell: %+v", got)
	}

	// Names are the ones the client may send; anything else is refused with them.
	listed := mcpShellList("sh")[0]
	for _, name := range []string{"", "sh", " SH "} {
		sh, err := mcpResolveShell(name, "sh")
		if err != nil || sh.Name != listed.Name || sh.Path != listed.Path {
			t.Errorf("mcpResolveShell(%q) = %+v, %v", name, sh, err)
		}
	}
	_, err := mcpResolveShell("tcsh", "sh")
	if mcpErrorCode(err) != mcpErrBadParams || !strings.Contains(err.Error(), `unknown shell "tcsh"; available: `) || !strings.Contains(err.Error(), "sh") {
		t.Errorf("an unknown shell must be BAD_PARAMS naming the valid ones, got %v", err)
	}
}

func TestMcpShellsReplyJSON(t *testing.T) {
	shells := mcpShellList("sh")
	if len(shells) == 0 {
		t.Skip("no shell detected")
	}
	raw, err := json.Marshal(&Message{Type: TypeMcpReply, Rid: 3, Ok: true, Op: "shells", DefaultShell: shells[0].Name, Shells: shells})
	if err != nil {
		t.Fatal(err)
	}
	var back Message
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.DefaultShell != shells[0].Name || len(back.Shells) != len(shells) || !back.Shells[0].Default || back.Shells[0].Name != back.DefaultShell {
		t.Fatalf("reply does not round-trip: %s", raw)
	}
	if strings.Contains(string(raw), `"default":false`) {
		t.Errorf("a non-default entry must not carry the default key: %s", raw)
	}
	// session_info sends the same slice type and must not have changed.
	info, err := json.Marshal(&Message{Type: "session_info", Shells: DetectShells()})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(info), "default") {
		t.Errorf("session_info must not carry the new field: %s", info)
	}
}

func TestExecShellSelection(t *testing.T) {
	em := newTestExecManager(t)
	for _, name := range []string{"", "sh", " SH "} {
		task, err := em.Start("printf shell-ok", "", nil, name)
		if err != nil {
			t.Fatalf("shell %q: %v", name, err)
		}
		waitFinished(t, em, task)
		if m := task.snapshot(1, "exec", 0, mcpDefaultMaxBytes); m.Status != mcpStatusExited || m.Data != "shell-ok" {
			t.Fatalf("shell %q: unexpected result %+v", name, m)
		}
		if task.shell != "sh" {
			t.Errorf("shell %q: task must record the listed name, got %q", name, task.shell)
		}
	}

	// An unknown name is refused before anything is started or registered.
	_, err := em.Start("true", "", nil, "no-such-shell")
	if mcpErrorCode(err) != mcpErrBadParams || !strings.Contains(err.Error(), `unknown shell "no-such-shell"`) {
		t.Fatalf("an unknown shell must be BAD_PARAMS, got %v", err)
	}
	if infos := em.List(); len(infos) != 3 {
		t.Errorf("a refused start must not register a task, got %d tasks", len(infos))
	}
}

func TestExecShellPickRunsThatShell(t *testing.T) {
	em := newTestExecManager(t)
	installed := ""
	for _, s := range mcpShellList("sh") {
		if s.Name == "bash" {
			installed = s.Path
		}
	}
	if installed == "" {
		t.Skip("bash is not installed")
	}
	// Every shell reports the path it was started as in $0.
	underBash, err := em.Start(`printf '%s' "$0"`, "", nil, "bash")
	if err != nil {
		t.Fatal(err)
	}
	waitFinished(t, em, underBash)
	if m := underBash.snapshot(1, "query", 0, mcpDefaultMaxBytes); m.Data != installed {
		t.Fatalf("the command did not run under %s: %+v", installed, m)
	}
	underSh, err := em.Start(`printf '%s' "$0"`, "", nil, "sh")
	if err != nil {
		t.Fatal(err)
	}
	waitFinished(t, em, underSh)
	// /bin/sh may be bash in POSIX mode; the path still tells them apart.
	if m := underSh.snapshot(2, "query", 0, mcpDefaultMaxBytes); m.Data == "" || m.Data == installed {
		t.Fatalf("the command must run under its own shell, got %q", m.Data)
	}
	if !shellSpeaksPowerShell("pwsh") || shellSpeaksPowerShell("bash") || shellSpeaksPowerShell("sh") {
		t.Error("on Unix only pwsh is PowerShell")
	}
}

func TestPlatformLoginShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no login shell on Windows")
	}
	t.Setenv("SHELL", "/bin/sh")
	if got := platformLoginShell(); got != "/bin/sh" {
		t.Fatalf("SHELL must be used when it is usable, got %q", got)
	}
	t.Setenv("SHELL", "nologin")
	if got := platformLoginShell(); got == "nologin" {
		t.Fatalf("a placeholder is not a login shell, got %q", got)
	}
	t.Setenv("SHELL", "")
	// Whatever the system directory says, it has to be usable or nothing.
	if got := platformLoginShell(); got != "" && !usableLoginShell(got) {
		t.Fatalf("login shell from the directory must be usable or empty, got %q", got)
	}
}

func TestExecDefaultFollowsLoginShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no login shell on Windows")
	}
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("/bin/sh not available")
	}
	original := loginShellPath
	t.Cleanup(func() { loginShellPath = original })
	loginShellPath = func() string { return "/bin/sh" }

	home := t.TempDir()
	t.Setenv("HOME", home)
	em, err := newExecManager(t.TempDir(), home, "bash", nopLogger{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(em.Close)
	var probed string
	em.resolveEnv = func(shellPath string, _ time.Duration) ([]string, error) {
		probed = shellPath
		return os.Environ(), nil
	}

	// Without a shell argument the command runs in the login shell, not in the
	// configured default.
	if em.shell != "sh" {
		t.Fatalf("the login shell must be the default, got %q", em.shell)
	}
	task, err := em.Start(`printf 'shell=%s' "$0"`, "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	waitFinished(t, em, task)
	m := task.snapshot(1, "query", 0, 4096)
	if m.Status != mcpStatusExited || !strings.Contains(m.Data, "/bin/sh") || task.shell != "sh" {
		t.Fatalf("the default must run the command with the login shell: %+v shell=%q", m, task.shell)
	}

	// And the login environment is resolved with that shell as well.
	if _, err := em.baseEnv(); err != nil {
		t.Fatal(err)
	}
	if probed != "/bin/sh" {
		t.Fatalf("the environment must be probed with the login shell, got %q", probed)
	}
}
