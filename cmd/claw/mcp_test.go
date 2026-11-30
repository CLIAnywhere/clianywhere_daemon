//go:build !windows

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// mcpTestPeer stands in for one MCP connection: it runs the client half of the
// SPAKE2 handshake on its own lane and talks to the daemon through the channel
// that comes out of it.
type mcpTestPeer struct {
	t       *testing.T
	d       *Daemon
	ch      chan relayMsg
	cid     string
	client  *Spake2State
	sid     []byte
	keys    *Spake2Keys
	channel *SecureChannel
}

func newMcpTestPeer(t *testing.T, d *Daemon, ch chan relayMsg, cid, code string) *mcpTestPeer {
	t.Helper()
	client, err := NewSpake2Client(scalarFromPassword(code))
	if err != nil {
		t.Fatal(err)
	}
	return &mcpTestPeer{
		t:      t,
		d:      d,
		ch:     ch,
		cid:    cid,
		client: client,
		sid:    []byte("0123456789abcdef"),
	}
}

// startHandshake sends pake_start and gets as far as the client's session keys.
// binding is what both sides fold into the transcript.
func (p *mcpTestPeer) startHandshake(binding string) {
	p.t.Helper()
	p.d.handleMessage(&Message{Cid: p.cid, Type: TypePakeStart, Sid: b64(p.sid), Pa: b64(p.client.Share())}, "TS")
	raw := nextRawFrame(p.t, p.ch)
	if want := `{"cid":"` + p.cid + `","type":"pake_reply"`; !bytes.HasPrefix(raw, []byte(want)) {
		p.t.Fatalf("pake_reply must start with %s, got %.80s", want, raw)
	}
	reply := parseLaneFrame(p.t, raw, p.cid)
	pb, err := base64.StdEncoding.DecodeString(reply.Pb)
	if err != nil {
		p.t.Fatal(err)
	}
	if err := p.client.SetPeerShare(pb); err != nil {
		p.t.Fatal(err)
	}
	p.keys, err = p.client.Finish(p.sid, binding)
	if err != nil {
		p.t.Fatal(err)
	}
}

// confirm sends sec_confirm and checks that the daemon accepts it.
func (p *mcpTestPeer) confirm() {
	p.t.Helper()
	p.d.handleMessage(&Message{Cid: p.cid, Type: TypeSecConfirm, TagA: b64(TagA(p.keys, p.client.Transcript()))}, "TS")
	ok := expectLaneFrame(p.t, p.ch, p.cid)
	if ok.Type != TypeSecOK {
		p.t.Fatalf("expected sec_ok, got %s", ok.Type)
	}
	if ok.TagB != b64(TagB(p.keys, p.client.Transcript())) {
		p.t.Fatal("the daemon's confirmation tag does not match")
	}
	if ready := expectLaneFrame(p.t, p.ch, p.cid); ready.Type != TypeSecureReady {
		p.t.Fatalf("expected secure_ready, got %s", ready.Type)
	}
	p.channel, _ = NewSecureChannel(p.keys.Kc2s, p.keys.Ks2c, dirC2S[:], dirS2C[:])
}

// connect completes the handshake the way the protocol defines it.
func (p *mcpTestPeer) connect() {
	p.t.Helper()
	p.startHandshake(p.d.accessKey + "|" + p.cid)
	p.confirm()
}

// wrap encrypts one request for the lane.
func (p *mcpTestPeer) wrap(inner *Message) *Message {
	p.t.Helper()
	wrapped, err := p.channel.WrapJSON(inner)
	if err != nil {
		p.t.Fatal(err)
	}
	wrapped.Cid = p.cid
	return wrapped
}

// call sends one encrypted request on the lane. It returns the opened reply
// and the raw frame it arrived in.
func (p *mcpTestPeer) call(inner *Message) (*Message, []byte) {
	p.t.Helper()
	p.d.handleMessage(p.wrap(inner), "TS")
	raw := nextRawFrame(p.t, p.ch)
	outer := parseLaneFrame(p.t, raw, p.cid)
	if outer.Type != TypeEncTerm {
		p.t.Fatalf("replies must be encrypted, got %s", outer.Type)
	}
	reply, err := p.channel.UnwrapJSON(outer)
	if err != nil {
		p.t.Fatalf("reply does not decrypt on this lane: %v", err)
	}
	return reply, raw
}

// lanePrefix is what every daemon -> MCP frame starts with.
func lanePrefix(cid string) string { return `{"cid":"` + cid + `",` }

func nextRawFrame(t *testing.T, ch chan relayMsg) []byte {
	t.Helper()
	select {
	case rm := <-ch:
		return rm.data
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for a daemon frame")
		return nil
	}
}

// parseLaneFrame decodes a daemon -> MCP frame after checking that cid is its
// first key, which is what the relay routes on.
func parseLaneFrame(t *testing.T, raw []byte, cid string) *Message {
	t.Helper()
	prefix := lanePrefix(cid)
	if !bytes.HasPrefix(raw, []byte(prefix)) {
		t.Fatalf("frame must start with %s, got %.80s", prefix, raw)
	}
	var m Message
	// Put the object's opening brace back in front of what follows the cid.
	if err := json.Unmarshal(append([]byte("{"), raw[len(prefix):]...), &m); err != nil {
		t.Fatalf("decode frame %s: %v", raw, err)
	}
	return &m
}

func expectLaneFrame(t *testing.T, ch chan relayMsg, cid string) *Message {
	t.Helper()
	return parseLaneFrame(t, nextRawFrame(t, ch), cid)
}

func assertNoFrame(t *testing.T, ch chan relayMsg, what string) {
	t.Helper()
	select {
	case rm := <-ch:
		t.Fatalf("the daemon must not answer %s, sent %.80s", what, rm.data)
	case <-time.After(200 * time.Millisecond):
	}
}

// mcpTestDaemon is the secure-channel harness with an exec manager attached.
func mcpTestDaemon(t *testing.T, code string) (*Daemon, chan relayMsg) {
	t.Helper()
	d, ch, _ := testDaemonHarness(t, code)
	d.cfg = &Config{}
	d.mcpExec = newExecManagerAt(t, os.Getenv("HOME"))
	return d, ch
}

// appHandshake completes the App channel's handshake and returns its side.
func appHandshake(t *testing.T, d *Daemon, ch chan relayMsg, code string) (*SecureChannel, *Spake2Keys) {
	t.Helper()
	client, sid := appSide(t, code, d.accessKey)
	d.handleMessage(&Message{Type: TypePakeStart, Sid: b64(sid), Pa: b64(client.Share())}, "TS")
	reply := nextMsg(t, ch)
	if reply.Type != TypePakeReply {
		t.Fatalf("expected pake_reply, got %s", reply.Type)
	}
	pb, err := base64.StdEncoding.DecodeString(reply.Pb)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.SetPeerShare(pb); err != nil {
		t.Fatal(err)
	}
	keys, err := client.Finish(sid, d.accessKey)
	if err != nil {
		t.Fatal(err)
	}
	d.handleMessage(&Message{Type: TypeSecConfirm, TagA: b64(TagA(keys, client.Transcript()))}, "TS")
	if m := nextMsg(t, ch); m.Type != TypeSecOK {
		t.Fatalf("expected sec_ok, got %s", m.Type)
	}
	if m := nextMsg(t, ch); m.Type != TypeSecureReady {
		t.Fatalf("expected secure_ready, got %s", m.Type)
	}
	appCh, err := NewSecureChannel(keys.Kc2s, keys.Ks2c, dirC2S[:], dirS2C[:])
	if err != nil {
		t.Fatal(err)
	}
	return appCh, keys
}

func laneCount(h *mcpHub) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.clients)
}

func TestMcpLaneRunsAlongsideTheAppChannel(t *testing.T) {
	const code, cid = "123456", "3f9a1c2b"
	d, ch := mcpTestDaemon(t, code)
	appCh, appKeys := appHandshake(t, d, ch, code)

	peer := newMcpTestPeer(t, d, ch, cid, code)
	peer.connect()
	if !d.secureActive() || atomic.LoadInt32(&d.secCodeVerified) != 1 {
		t.Fatal("an MCP handshake must leave the App channel as it was")
	}

	reply, mcpFrame := peer.call(&Message{Type: TypeMcpExec, Rid: 42, Cmd: "printf mcp-ok", WaitMs: 5000})
	if reply.Type != TypeMcpReply || !reply.Ok || reply.Op != "exec" || reply.Rid != 42 ||
		reply.Status != mcpStatusExited || reply.Data != "mcp-ok" || !reply.Eof {
		t.Fatalf("unexpected exec reply: %+v", reply)
	}

	// The App channel still carries its own traffic under its own keys.
	d.sendJSON(&Message{Type: TypeOutput, SessionID: "s1", Data: "app still fine"})
	appFrame := nextRawFrame(t, ch)
	var appOuter Message
	if err := json.Unmarshal(appFrame, &appOuter); err != nil {
		t.Fatal(err)
	}
	inner, err := appCh.UnwrapJSON(&appOuter)
	if err != nil || inner.Data != "app still fine" {
		t.Fatalf("the App channel must keep working: %v", err)
	}
	if bytes.HasPrefix(appFrame, []byte(lanePrefix(cid))) {
		t.Fatal("App frames must not carry a cid")
	}

	// Neither lane's keys open the other lane's frames. Fresh channels are used
	// so that the replay check cannot mask the decryption failure.
	mcpSide, _ := NewSecureChannel(peer.keys.Kc2s, peer.keys.Ks2c, dirC2S[:], dirS2C[:])
	if _, err := mcpSide.UnwrapJSON(&appOuter); err == nil || !strings.Contains(err.Error(), "decrypt") {
		t.Fatalf("MCP keys must not open App frames, got %v", err)
	}
	appSideCh, _ := NewSecureChannel(appKeys.Kc2s, appKeys.Ks2c, dirC2S[:], dirS2C[:])
	if _, err := appSideCh.UnwrapJSON(parseLaneFrame(t, mcpFrame, cid)); err == nil || !strings.Contains(err.Error(), "decrypt") {
		t.Fatalf("App keys must not open MCP frames, got %v", err)
	}
}

func TestMcpLaneHandshakeIsBoundToItsCid(t *testing.T) {
	const code, cid = "123456", "3f9a1c2b"
	d, ch := mcpTestDaemon(t, code)

	// A client that binds only the accesskey, as the App channel does, shares
	// no transcript with this lane and must be refused.
	stray := newMcpTestPeer(t, d, ch, cid, code)
	stray.startHandshake(d.accessKey)
	before := atomic.LoadInt32(&d.secCodeAttemptsLeft)
	d.handleMessage(&Message{Cid: cid, Type: TypeSecConfirm, TagA: b64(TagA(stray.keys, stray.client.Transcript()))}, "TS")
	refused := expectLaneFrame(t, ch, cid)
	if refused.Type != TypeSecCodeError || refused.RemainingAttempts != int(before-1) {
		t.Fatalf("a handshake bound without the cid must be refused: %+v", refused)
	}
	if d.secureActive() {
		t.Fatal("a refused MCP handshake must not touch the App channel")
	}

	// The same cid, bound the way the lane requires, is accepted.
	peer := newMcpTestPeer(t, d, ch, cid, code)
	peer.connect()
}

func TestMcpLaneWrongCodeIsCountedAndRefused(t *testing.T) {
	d, ch := mcpTestDaemon(t, "123456")
	const cid = "aa000001"
	peer := newMcpTestPeer(t, d, ch, cid, "654321") // the wrong code
	peer.startHandshake(d.accessKey + "|" + cid)
	before := atomic.LoadInt32(&d.secCodeAttemptsLeft)
	d.handleMessage(&Message{Cid: cid, Type: TypeSecConfirm, TagA: b64(TagA(peer.keys, peer.client.Transcript()))}, "TS")

	refused := expectLaneFrame(t, ch, cid)
	if refused.Type != TypeSecCodeError {
		t.Fatalf("expected sec_code_error, got %s", refused.Type)
	}
	// The budget is the App channel's: one attempt is gone.
	if refused.RemainingAttempts != int(before-1) || atomic.LoadInt32(&d.secCodeAttemptsLeft) != before-1 {
		t.Fatalf("a wrong code must cost one attempt: reply %d, left %d (was %d)",
			refused.RemainingAttempts, atomic.LoadInt32(&d.secCodeAttemptsLeft), before)
	}
	if d.secureActive() {
		t.Fatal("a refused MCP handshake must not activate the App channel")
	}

	// The lane never became ready, so its data frames are dropped.
	peer.channel, _ = NewSecureChannel(peer.keys.Kc2s, peer.keys.Ks2c, dirC2S[:], dirS2C[:])
	d.handleMessage(peer.wrap(&Message{Type: TypeMcpList, Rid: 1}), "TS")
	assertNoFrame(t, ch, "a request on a refused lane")
}

func TestMcpLaneOnADaemonWithoutACode(t *testing.T) {
	// Forced encryption: a daemon without a real code completes the handshake
	// with the public default code, exactly as it does for the App.
	d, ch := mcpTestDaemon(t, "")
	peer := newMcpTestPeer(t, d, ch, "3f9a1c2b", defaultSecCode)
	peer.connect()
	reply, _ := peer.call(&Message{Type: TypeMcpExec, Rid: 1, Cmd: "printf no-code", WaitMs: 5000})
	if reply.Data != "no-code" || reply.Status != mcpStatusExited {
		t.Fatalf("unexpected reply: %+v", reply)
	}
	if got := atomic.LoadInt32(&d.secCodeAttemptsLeft); got != MaxSecCodeAttempts {
		t.Fatalf("attempt budget must stay intact, got %d", got)
	}
}

func TestMcpLaneDropsWhatItMustNotHandle(t *testing.T) {
	d, ch := mcpTestDaemon(t, "123456")
	const cid = "00000001"

	// Encrypted data for a lane that never completed a handshake.
	_, other := testChannels(t)
	wrapped, err := other.WrapJSON(&Message{Type: TypeMcpExec, Cmd: "echo x", WaitMs: 1000})
	if err != nil {
		t.Fatal(err)
	}
	wrapped.Cid = cid
	d.handleMessage(wrapped, "TS")
	assertNoFrame(t, ch, "data before a handshake")

	// Plaintext requests never pass on this lane.
	d.handleMessage(&Message{Cid: cid, Type: TypeMcpExec, Cmd: "echo x"}, "TS")
	d.handleMessage(&Message{Cid: cid, Type: TypeMcpReply, Ok: true}, "TS")
	assertNoFrame(t, ch, "a plaintext request")

	// cids that could break out of the JSON prefix, or are not hex. (An empty
	// cid is not an MCP frame at all: it takes the App channel.)
	peer := newMcpTestPeer(t, d, ch, cid, "123456")
	badCids := []string{`x","type":"pake_reply`, strings.Repeat("a", 33), "ABCDEF01", "3f9a1c2\""}
	for _, bad := range badCids {
		d.handleMessage(&Message{Cid: bad, Type: TypePakeStart, Sid: b64(peer.sid), Pa: b64(peer.client.Share())}, "TS")
	}
	assertNoFrame(t, ch, "a malformed cid")

	// Only the TS relay carries MCP frames.
	d.handleMessage(&Message{Cid: cid, Type: TypeMcpExec, Cmd: "echo x"}, "P2P")
	assertNoFrame(t, ch, "an MCP frame from another transport")

	// After the handshake, only mcp_* requests are served.
	peer.connect()
	for _, typ := range []string{TypeInput, TypeCreateSession, TypeSessionList, TypePakeStart, TypeFileRequest, "bogus"} {
		d.handleMessage(peer.wrap(&Message{Type: typ, SessionID: "s1", Data: "ls"}), "TS")
	}
	assertNoFrame(t, ch, "a non-MCP request")
}

func TestMcpLanePeerOfflineDropsOnlyThatLane(t *testing.T) {
	const code = "123456"
	d, ch := mcpTestDaemon(t, code)
	appHandshake(t, d, ch, code)
	a := newMcpTestPeer(t, d, ch, "aa000001", code)
	a.connect()
	b := newMcpTestPeer(t, d, ch, "bb000002", code)
	b.connect()

	d.handleRelaySignal(map[string]any{"type": "peer_offline", "role": "mcp", "cid": a.cid})
	if d.mcpLane().client(a.cid) != nil {
		t.Fatal("the dropped connection's lane must go")
	}
	if d.mcpLane().client(b.cid) == nil {
		t.Fatal("other lanes must stay")
	}
	if !d.secureActive() {
		t.Fatal("a dropped MCP connection must not touch the App channel")
	}
	// Its keys are dead, the other lane still works.
	d.handleMessage(a.wrap(&Message{Type: TypeMcpList, Rid: 1}), "TS")
	assertNoFrame(t, ch, "a dropped lane")
	if reply, _ := b.call(&Message{Type: TypeMcpList, Rid: 2}); !reply.Ok || reply.Op != "list" {
		t.Fatalf("the surviving lane must still work: %+v", reply)
	}

	// A browser going offline still resets the App channel, and only that.
	d.handleRelaySignal(map[string]any{"type": "peer_offline", "role": "browser"})
	if d.secureActive() {
		t.Fatal("peer_offline for the browser must reset the App channel")
	}
	if d.mcpLane().client(b.cid) == nil {
		t.Fatal("a browser going offline must not touch MCP lanes")
	}

	// Notices that do not name a lane are ignored.
	d.handleRelaySignal(map[string]any{"type": "peer_online", "role": "mcp", "cid": b.cid})
	d.handleRelaySignal(map[string]any{"type": "peer_offline", "role": "mcp"})
	d.handleRelaySignal(map[string]any{"type": "peer_offline", "role": "mcp", "cid": "not hex"})
	if d.mcpLane().client(b.cid) == nil {
		t.Fatal("unrelated notices must not drop a lane")
	}
}

func TestMcpLaneTasksSurviveAReset(t *testing.T) {
	const code, cid = "123456", "3f9a1c2b"
	d, ch := mcpTestDaemon(t, code)
	peer := newMcpTestPeer(t, d, ch, cid, code)
	peer.connect()
	reply, _ := peer.call(&Message{Type: TypeMcpExec, Rid: 1, Cmd: "sleep 0.5; printf kept", WaitMs: 0})
	if reply.Status != mcpStatusRunning {
		t.Fatalf("the command must still be running: %+v", reply)
	}

	// The relay connection is lost and comes back: the lane is gone...
	d.mcpLane().resetAll()
	if d.mcpLane().client(cid) != nil {
		t.Fatal("resetAll must drop every lane")
	}
	d.handleMessage(peer.wrap(&Message{Type: TypeMcpList, Rid: 2}), "TS")
	assertNoFrame(t, ch, "a dropped lane")

	// ...but the task is not: a client that handshakes again can read it.
	again := newMcpTestPeer(t, d, ch, cid, code)
	again.connect()
	task, ok := d.mcpExec.Get(reply.QueryID)
	if !ok {
		t.Fatal("a reset must not disturb running tasks")
	}
	waitFinished(t, d.mcpExec, task)
	got, _ := again.call(&Message{Type: TypeMcpQuery, Rid: 3, QueryID: reply.QueryID})
	if got.Status != mcpStatusExited || got.Data != "kept" || !got.Eof {
		t.Fatalf("the task started before the reset must still be readable: %+v", got)
	}
}

func TestMcpLaneContextLimit(t *testing.T) {
	d, ch := mcpTestDaemon(t, "123456")
	lane := func(i int) string { return fmt.Sprintf("%08x", i+1) }
	for i := 0; i < mcpMaxClients; i++ {
		peer := newMcpTestPeer(t, d, ch, lane(i), "123456")
		peer.startHandshake(d.accessKey + "|" + peer.cid) // started, never confirmed
		time.Sleep(2 * time.Millisecond)                  // keep creation order unambiguous
	}
	if laneCount(d.mcpLane()) != mcpMaxClients {
		t.Fatalf("expected %d lanes, got %d", mcpMaxClients, laneCount(d.mcpLane()))
	}

	// The 17th lane evicts the one that has waited longest without a handshake.
	extra := newMcpTestPeer(t, d, ch, lane(mcpMaxClients), "123456")
	extra.startHandshake(d.accessKey + "|" + extra.cid)
	if d.mcpLane().client(lane(0)) != nil {
		t.Fatal("the oldest unfinished lane must be evicted")
	}
	if d.mcpLane().client(lane(1)) == nil || d.mcpLane().client(lane(mcpMaxClients)) == nil {
		t.Fatal("newer lanes must survive eviction")
	}
	if laneCount(d.mcpLane()) != mcpMaxClients {
		t.Fatalf("the table must stay at %d lanes, got %d", mcpMaxClients, laneCount(d.mcpLane()))
	}
}

func TestMcpLaneHandshakeTimesOut(t *testing.T) {
	old := mcpHandshakeTimeout
	mcpHandshakeTimeout = 50 * time.Millisecond
	t.Cleanup(func() { mcpHandshakeTimeout = old })

	d, ch := mcpTestDaemon(t, "123456")
	peer := newMcpTestPeer(t, d, ch, "3f9a1c2b", "123456")
	peer.startHandshake(d.accessKey + "|" + peer.cid)
	time.Sleep(150 * time.Millisecond)
	d.handleMessage(&Message{Cid: peer.cid, Type: TypeSecConfirm, TagA: b64(TagA(peer.keys, peer.client.Transcript()))}, "TS")
	assertNoFrame(t, ch, "a handshake that timed out")
	if got := atomic.LoadInt32(&d.secCodeAttemptsLeft); got != MaxSecCodeAttempts {
		t.Fatalf("an expired handshake is not a wrong code, budget was spent: %d", got)
	}
}

func TestMcpLaneReplyErrors(t *testing.T) {
	d, ch := mcpTestDaemon(t, "123456")
	peer := newMcpTestPeer(t, d, ch, "3f9a1c2b", "123456")
	peer.connect()

	cases := []struct {
		name string
		req  *Message
		code string
	}{
		{"unknown task", &Message{Type: TypeMcpQuery, QueryID: "00000000000000000000000000000000"}, mcpErrNotFound},
		{"unknown task to kill", &Message{Type: TypeMcpKill, QueryID: "nope"}, mcpErrNotFound},
		{"missing cwd", &Message{Type: TypeMcpExec, Cmd: "true", Cwd: "/no/such/dir"}, mcpErrBadParams},
		{"empty command", &Message{Type: TypeMcpExec, Cmd: "  "}, mcpErrBadParams},
		{"unknown shell", &Message{Type: TypeMcpExec, Cmd: "true", Shell: "no-such-shell"}, mcpErrBadParams},
		{"negative offset", &Message{Type: TypeMcpQuery, QueryID: "x", Offset: -1}, mcpErrBadParams},
		{"negative max_bytes", &Message{Type: TypeMcpQuery, QueryID: "x", MaxBytes: -1}, mcpErrBadParams},
	}
	for i, c := range cases {
		c.req.Rid = uint64(i + 1)
		reply, _ := peer.call(c.req)
		raw, _ := json.Marshal(reply)
		if reply.Type != TypeMcpReply || reply.Ok || reply.Code != c.code || reply.Error == "" || reply.Rid != c.req.Rid {
			t.Errorf("%s: unexpected reply %+v", c.name, reply)
		}
		if strings.Contains(string(raw), `"ok":true`) {
			t.Errorf("%s: a failed reply must not read as ok: %s", c.name, raw)
		}
	}
}

func TestMcpLaneKillAndList(t *testing.T) {
	d, ch := mcpTestDaemon(t, "123456")
	peer := newMcpTestPeer(t, d, ch, "3f9a1c2b", "123456")
	peer.connect()

	reply, _ := peer.call(&Message{Type: TypeMcpExec, Rid: 1, Cmd: "sleep 30", WaitMs: 0})
	if reply.Status != mcpStatusRunning || len(reply.QueryID) != 32 {
		t.Fatalf("expected a running task: %+v", reply)
	}
	list, _ := peer.call(&Message{Type: TypeMcpList, Rid: 2})
	if list.Op != "list" || len(list.Tasks) != 1 || list.Tasks[0].QueryID != reply.QueryID ||
		list.Tasks[0].Status != mcpStatusRunning || list.Tasks[0].Cmd != "sleep 30" {
		t.Fatalf("mcp_list: %+v", list)
	}
	killed, _ := peer.call(&Message{Type: TypeMcpKill, Rid: 3, QueryID: reply.QueryID})
	if killed.Op != "kill" || !killed.Ok || killed.Status != mcpStatusKilled || killed.QueryID != reply.QueryID {
		t.Fatalf("mcp_kill: %+v", killed)
	}
	// Killing again is harmless and reports the final status.
	if again, _ := peer.call(&Message{Type: TypeMcpKill, Rid: 4, QueryID: reply.QueryID}); again.Status != mcpStatusKilled {
		t.Fatalf("second kill: %+v", again)
	}
	got, _ := peer.call(&Message{Type: TypeMcpQuery, Rid: 5, QueryID: reply.QueryID})
	if got.Status != mcpStatusKilled || got.ExitCode != -1 {
		t.Fatalf("a killed task: %+v", got)
	}
}

func TestMcpLaneQueryLongPoll(t *testing.T) {
	d, ch := mcpTestDaemon(t, "123456")
	peer := newMcpTestPeer(t, d, ch, "3f9a1c2b", "123456")
	peer.connect()

	reply, _ := peer.call(&Message{Type: TypeMcpExec, Rid: 1, Cmd: "sleep 3; printf late", WaitMs: 0})
	id := reply.QueryID

	// No new output within the wait: the reply comes back when it expires.
	start := time.Now()
	idle, _ := peer.call(&Message{Type: TypeMcpQuery, Rid: 2, QueryID: id, WaitMs: 300})
	if idle.Status != mcpStatusRunning || idle.Data != "" || time.Since(start) < 250*time.Millisecond {
		t.Fatalf("idle long poll: %+v after %v", idle, time.Since(start))
	}

	// New output wakes it up well before the wait expires. At that instant the
	// task may still be reported running; it ends a moment later.
	start = time.Now()
	got, _ := peer.call(&Message{Type: TypeMcpQuery, Rid: 3, QueryID: id, WaitMs: 30000})
	if got.Data != "late" || time.Since(start) > 2900*time.Millisecond {
		t.Fatalf("long poll must return as soon as output arrives: %+v after %v", got, time.Since(start))
	}
	task, ok := d.mcpExec.Get(id)
	if !ok {
		t.Fatal("task vanished")
	}
	waitFinished(t, d.mcpExec, task)
	final, _ := peer.call(&Message{Type: TypeMcpQuery, Rid: 4, QueryID: id})
	if final.Status != mcpStatusExited || !final.Eof || final.Data != "late" {
		t.Fatalf("finished task: %+v", final)
	}
}

func TestMcpLaneLargeReply(t *testing.T) {
	d, ch := mcpTestDaemon(t, "123456")
	peer := newMcpTestPeer(t, d, ch, "3f9a1c2b", "123456")
	peer.connect()

	// A reply carries at most the default block; the rest is read by offset.
	reply, _ := peer.call(&Message{Type: TypeMcpExec, Rid: 1, Cmd: `head -c 100000 /dev/zero | tr '\0' x`, WaitMs: 5000})
	if reply.Status != mcpStatusExited || len(reply.Data) != mcpDefaultMaxBytes || reply.NextOffset != mcpDefaultMaxBytes || reply.Eof {
		t.Fatalf("exec reply: %d bytes, %+v", len(reply.Data), reply)
	}
	rest, _ := peer.call(&Message{Type: TypeMcpQuery, Rid: 2, QueryID: reply.QueryID, Offset: reply.NextOffset, MaxBytes: 65536})
	if len(rest.Data) != 65536 || rest.Eof {
		t.Fatalf("query with max_bytes: %d bytes", len(rest.Data))
	}
	// max_bytes above the cap is clamped, and the tail completes the output.
	last, _ := peer.call(&Message{Type: TypeMcpQuery, Rid: 3, QueryID: reply.QueryID, Offset: rest.NextOffset, MaxBytes: 9999999})
	if len(last.Data) != 100000-32768-65536 || !last.Eof {
		t.Fatalf("tail: %d bytes, eof=%v", len(last.Data), last.Eof)
	}
}

func TestMcpLaneRequestDoesNotBlockTheRelayLoop(t *testing.T) {
	d, ch := mcpTestDaemon(t, "123456")
	peer := newMcpTestPeer(t, d, ch, "3f9a1c2b", "123456")
	peer.connect()

	// A request that waits for its command must not hold up the caller, which
	// in production is the relay's only read loop.
	start := time.Now()
	d.handleMessage(peer.wrap(&Message{Type: TypeMcpExec, Rid: 1, Cmd: "sleep 2", WaitMs: 3000}), "TS")
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("dispatch must not wait for the command: %v", elapsed)
	}
	// The request is served on its own goroutine, so give it a moment to start
	// the command.
	deadline := time.Now().Add(5 * time.Second)
	for len(d.mcpExec.List()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	// Meanwhile the App channel is served as usual.
	d.handleMessage(&Message{Type: TypePing}, "TS")
	if m := nextMsg(t, ch); m.Type != TypePong {
		t.Fatalf("the App channel must be served while a command runs, got %s", m.Type)
	}
	reply, _ := peer.call(&Message{Type: TypeMcpList, Rid: 2})
	if reply.Op != "list" || len(reply.Tasks) != 1 || reply.Tasks[0].Status != mcpStatusRunning {
		t.Fatalf("the command should still be running: %+v", reply)
	}
	expectLaneFrame(t, ch, peer.cid) // its own reply, once the wait is over
}

func TestMcpLaneSuccessRestoresTheAttemptBudget(t *testing.T) {
	d, ch := mcpTestDaemon(t, "123456")
	atomic.StoreInt32(&d.secCodeAttemptsLeft, 3)
	peer := newMcpTestPeer(t, d, ch, "3f9a1c2b", "123456")
	peer.connect()
	if got := atomic.LoadInt32(&d.secCodeAttemptsLeft); got != MaxSecCodeAttempts {
		t.Fatalf("a successful handshake must restore the budget, got %d", got)
	}
}

func TestRelayLoginAdvertisesMcp(t *testing.T) {
	var login map[string]any
	if err := json.Unmarshal(relayLoginMessage("KEY", true, true), &login); err != nil {
		t.Fatal(err)
	}
	if login["type"] != "login" || login["accesskey"] != "KEY" || login["version"] != Version {
		t.Fatalf("login frame: %v", login)
	}
	if login["mcp_cap"] != true {
		t.Fatal("the relay must be told that this daemon speaks the MCP lane")
	}
}

// TestAppChannelFramesAreUnchanged pins the exact bytes of App-channel frames.
// The MCP fields of Message are all omitted when zero, so a daemon with the
// MCP lane must put exactly what it did before on the wire.
func TestAppChannelFramesAreUnchanged(t *testing.T) {
	cases := []struct {
		msg  *Message
		want string
	}{
		{&Message{Type: "output", SessionID: "s1", Data: "hello \"q\" <&>", Seq: 42, Outputs: 1},
			`{"type":"output","session_id":"s1","data":"hello \"q\" \u003c\u0026\u003e","seq":42,"total_chunks":0,"chunk_index":0,"n":1}`},
		{&Message{Type: "enc_term", Data: "AAAA"},
			`{"type":"enc_term","data":"AAAA","seq":0,"total_chunks":0,"chunk_index":0,"n":0}`},
		{&Message{Type: "session_exit", SessionID: "abc"},
			`{"type":"session_exit","session_id":"abc","seq":0,"total_chunks":0,"chunk_index":0,"n":0}`},
		{&Message{Type: "session_info", SessionInfos: []SessionInfo{{ID: "x", PID: 1, Shell: "sh", CreatedAt: 2, Name: "n"}},
			SystemInfo: "Linux", Shells: []ShellInfo{{Name: "bash", Path: "/bin/bash"}}, SecCodeRequired: true},
			`{"type":"session_info","session_infos":[{"id":"x","pid":1,"shell":"sh","created_at":2,"name":"n"}],"shells":[{"name":"bash","path":"/bin/bash"}],"seq":0,"total_chunks":0,"chunk_index":0,"n":0,"system_info":"Linux","sec_code_required":true}`},
		{&Message{Type: "history_chunk", SessionID: "s", Data: "x", Seq: 3, TotalChunks: 2, ChunkIndex: 1},
			`{"type":"history_chunk","session_id":"s","data":"x","seq":3,"total_chunks":2,"chunk_index":1,"n":0}`},
		{&Message{Type: "pake_reply", Sid: "s", Pb: "p"},
			`{"type":"pake_reply","seq":0,"total_chunks":0,"chunk_index":0,"n":0,"sid":"s","pb":"p"}`},
		{&Message{Type: "error", Error: "boom"},
			`{"type":"error","error":"boom","seq":0,"total_chunks":0,"chunk_index":0,"n":0}`},
		{&Message{Type: "file_ack", FileID: 7, Received: 3},
			`{"type":"file_ack","seq":0,"total_chunks":0,"chunk_index":0,"n":0,"file_id":7,"received":3}`},
		{&Message{Type: "sec_code_error", RemainingAttempts: 10},
			`{"type":"sec_code_error","seq":0,"total_chunks":0,"chunk_index":0,"n":0,"remaining_attempts":10}`},
		{&Message{Type: "channel_selected", Data: "ts"},
			`{"type":"channel_selected","data":"ts","seq":0,"total_chunks":0,"chunk_index":0,"n":0}`},
	}
	for i, c := range cases {
		got, err := json.Marshal(c.msg)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != c.want {
			t.Errorf("frame %d changed on the wire:\n got %s\nwant %s", i, got, c.want)
		}
	}
}

func TestMcpLaneShells(t *testing.T) {
	d, ch := mcpTestDaemon(t, "123456")
	peer := newMcpTestPeer(t, d, ch, "3f9a1c2b", "123456")
	peer.connect()

	// The list is the one the app offers for new sessions, default first.
	want := mcpShellList(d.mcpExec.shell)
	if len(want) == 0 {
		t.Skip("no shell detected")
	}
	reply, raw := peer.call(&Message{Type: TypeMcpShells, Rid: 7})
	if reply.Type != TypeMcpReply || !reply.Ok || reply.Op != "shells" || reply.Rid != 7 {
		t.Fatalf("unexpected mcp_shells reply: %+v", reply)
	}
	if reply.DefaultShell != want[0].Name || len(reply.Shells) != len(want) || !reply.Shells[0].Default {
		t.Fatalf("reply must name and flag the default first: %+v", reply)
	}
	for i := range want {
		if reply.Shells[i] != want[i] {
			t.Errorf("entry %d = %+v, want %+v", i, reply.Shells[i], want[i])
		}
	}
	// The frame on the wire is encrypted; check the opened reply's JSON form.
	opened, _ := json.Marshal(reply)
	if !bytes.Contains(opened, []byte(`"op":"shells"`)) || !bytes.Contains(opened, []byte(`"default":"`+want[0].Name+`"`)) || !bytes.Contains(opened, []byte(`"shells":[{"name":"`+want[0].Name+`","path":`)) {
		t.Errorf("the reply must carry op, the default's name and the list: %s", opened)
	}
	if bytes.Contains(raw, []byte("shells")) {
		t.Errorf("an mcp_shells reply must never travel in the clear: %s", raw)
	}

	// A listed name runs the command, whatever its case; an unknown one is
	// BAD_PARAMS that names the valid ones.
	first, _ := peer.call(&Message{Type: TypeMcpExec, Rid: 1, Cmd: "printf shell-ok", WaitMs: 5000, Shell: strings.ToUpper(want[0].Name)})
	if !first.Ok || first.Data != "shell-ok" {
		t.Fatalf("a listed shell must run the command: %+v", first)
	}
	bad, _ := peer.call(&Message{Type: TypeMcpExec, Rid: 2, Cmd: "true", Shell: "no-such-shell"})
	if bad.Ok || bad.Code != mcpErrBadParams || !strings.Contains(bad.Error, `unknown shell "no-such-shell"`) || !strings.Contains(bad.Error, want[0].Name) {
		t.Fatalf("an unknown shell must be BAD_PARAMS naming the valid ones: %+v", bad)
	}
}
