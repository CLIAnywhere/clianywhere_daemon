package main

// mcp.go - the MCP lane on the TS relay WebSocket (PLAN_MCP.md sections 3 and 5.1).
//
// One daemon serves two kinds of clients over a single relay connection:
//   - the App, on the original single channel (its frames carry no cid);
//   - MCP clients, each on a private per-cid channel.
//
// Every frame of an MCP connection carries the relay-assigned cid as its first
// JSON key, {"cid":"<cid>",...}. That cid selects a context with its own SPAKE2
// handshake state and AES-GCM keys, so MCP traffic never touches the App
// channel's state (d.secure, d.pakeServer, subscriptions) or a PTY. Frames
// without a cid take the legacy path in handleMessage and are unchanged.
//
// The cid is relay-controlled and not secret. It is validated before use and
// trusted for nothing beyond demultiplexing: data frames must decrypt under the
// keys of the context they select, and the handshake transcript binds the cid,
// so a handshake started on one lane cannot finish on another.

import (
	"encoding/base64"
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// mcpMaxClients caps the per-cid contexts kept for one relay connection.
	mcpMaxClients = 16
	// mcpCidMaxLen bounds a cid before it is embedded in a JSON prefix.
	mcpCidMaxLen = 32
)

// mcpHandshakeTimeout bounds one in-progress SPAKE2 exchange per cid. It is a
// variable so tests can shorten it.
var mcpHandshakeTimeout = 10 * time.Second

// mcpClient is the per-connection state of one MCP lane.
type mcpClient struct {
	cid       string
	accessKey string // daemon accesskey when the current handshake started
	created   time.Time
	readyAt   time.Time // when the latest handshake completed; zero until then

	mu      sync.Mutex
	pake    *Spake2State
	pakeSid []byte
	timer   *time.Timer
	secure  *SecureChannel
}

// mcpHub owns every MCP lane of a daemon.
type mcpHub struct {
	d *Daemon

	mu      sync.Mutex
	clients map[string]*mcpClient
}

// mcpLane returns the daemon's MCP hub, creating it on first use. It is lazy
// because tests build a Daemon as a bare struct literal.
func (d *Daemon) mcpLane() *mcpHub {
	d.mcpOnce.Do(func() {
		d.mcp = &mcpHub{d: d, clients: make(map[string]*mcpClient)}
	})
	return d.mcp
}

// validMcpCid accepts the relay's connection ids: lowercase hex, bounded. A
// cid is spliced into outgoing JSON, so nothing else may ever get through.
func validMcpCid(cid string) bool {
	if len(cid) == 0 || len(cid) > mcpCidMaxLen {
		return false
	}
	for i := 0; i < len(cid); i++ {
		c := cid[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// handle processes one frame of an MCP connection. It is the dispatch entry for
// messages that arrive on the TS relay with a cid; every other message goes to
// the App channel in handleMessage.
func (h *mcpHub) handle(msg *Message) {
	if !validMcpCid(msg.Cid) {
		h.d.logger.Warnf("[mcp] dropped %s frame with invalid cid", msg.Type)
		return
	}
	switch msg.Type {
	case TypePakeStart:
		h.startHandshake(msg.Cid, msg)
	case TypeSecConfirm:
		c := h.client(msg.Cid)
		if c == nil {
			h.d.logger.Infof("[mcp] sec_confirm on unknown cid %s", msg.Cid)
			return
		}
		h.confirmHandshake(c, msg)
	case TypeEncTerm:
		inner := h.decrypt(msg.Cid, msg)
		if inner == nil {
			return
		}
		// A request may block (wait_ms, long polls) and this runs on the relay's
		// only read loop: serving it inline would stall the App channel.
		go h.serve(msg.Cid, inner)
	default:
		h.d.logger.Infof("[mcp] dropped %s on cid %s: not an MCP lane message", msg.Type, msg.Cid)
	}
}

// handleSignal processes a relay-generated message that concerns the MCP lane:
// peer_offline {role:"mcp", cid} says one MCP connection went away.
func (h *mcpHub) handleSignal(raw map[string]any) {
	if t, _ := raw["type"].(string); t != TypePeerOffline {
		return
	}
	cid, _ := raw["cid"].(string)
	if !validMcpCid(cid) {
		return
	}
	if h.remove(cid) {
		h.d.logger.Infof("[mcp] cid %s went offline, channel dropped", cid)
	}
}

// resetAll drops every MCP lane. It runs when the relay connection is lost: the
// connection that carried these channels no longer exists, and returning
// clients have to handshake again. Running tasks are not affected.
func (h *mcpHub) resetAll() {
	h.mu.Lock()
	clients := h.clients
	h.clients = make(map[string]*mcpClient)
	h.mu.Unlock()
	for _, c := range clients {
		c.close()
	}
}

// startHandshake answers pake_start for cid with pake_reply. The security code
// is only ever used as the PAKE password; it never appears on the wire.
func (h *mcpHub) startHandshake(cid string, msg *Message) {
	code := LoadSecurityCode()
	if code == "" {
		code = defaultSecCode
	}

	pa, err := base64.StdEncoding.DecodeString(msg.Pa)
	if err != nil {
		h.d.logger.Infof("[mcp] cid %s pake_start: bad pa encoding", cid)
		return
	}
	sid, err := base64.StdEncoding.DecodeString(msg.Sid)
	if err != nil || len(sid) != 16 {
		h.d.logger.Infof("[mcp] cid %s pake_start: bad sid", cid)
		return
	}

	server, err := NewSpake2Server(scalarFromPassword(code))
	if err != nil {
		h.d.logger.Infof("[mcp] cid %s pake_start: %v", cid, err)
		return
	}
	if err := server.SetPeerShare(pa); err != nil {
		h.d.logger.Infof("[mcp] cid %s pake_start: peer share rejected", cid)
		return
	}

	// A pake_start on an established lane starts a fresh handshake: the old keys
	// go first, so nothing is ever sent under stale keys.
	c := h.getOrCreate(cid)
	c.mu.Lock()
	if c.secure != nil {
		c.secure.Reset()
		c.secure = nil
	}
	if c.timer != nil {
		c.timer.Stop()
	}
	c.pake = server
	c.pakeSid = sid
	c.accessKey = h.d.accessKey
	c.timer = time.AfterFunc(mcpHandshakeTimeout, func() { h.expireHandshake(cid, server) })
	c.mu.Unlock()

	h.send(cid, &Message{Type: TypePakeReply, Sid: msg.Sid, Pb: base64.StdEncoding.EncodeToString(server.Share())})
}

// expireHandshake forgets a handshake that was never confirmed.
func (h *mcpHub) expireHandshake(cid string, server *Spake2State) {
	c := h.client(cid)
	if c == nil {
		return
	}
	c.mu.Lock()
	expired := c.pake == server
	if expired {
		c.pake = nil
		c.pakeSid = nil
		c.timer = nil
	}
	c.mu.Unlock()
	if expired {
		h.d.logger.Infof("[mcp] cid %s handshake timed out", cid)
	}
}

// confirmHandshake verifies the client's key-confirmation tag and, on success,
// activates the encrypted data plane of that lane.
func (h *mcpHub) confirmHandshake(c *mcpClient, msg *Message) {
	c.mu.Lock()
	server := c.pake
	sid := c.pakeSid
	accessKey := c.accessKey
	c.pake = nil
	c.pakeSid = nil
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.mu.Unlock()

	if server == nil || sid == nil {
		h.d.logger.Infof("[mcp] cid %s sec_confirm without active handshake", c.cid)
		return
	}

	// The lane is bound into the transcript, exactly as the accesskey is.
	keys, finishErr := server.Finish(sid, accessKey+"|"+c.cid)
	tt := server.Transcript()
	tag, tagErr := base64.StdEncoding.DecodeString(msg.TagA)

	ok := false
	if finishErr == nil && tagErr == nil && len(tag) == 16 && keys != nil && tt != nil {
		ok = VerifyTag(tag, TagA(keys, tt))
	}
	if !ok {
		h.rejectHandshake(c.cid)
		return
	}

	// Daemon sends with K_s2c, receives with K_c2s, as on the App channel.
	sc, err := NewSecureChannel(keys.Ks2c, keys.Kc2s, dirS2C[:], dirC2S[:])
	if err != nil {
		h.d.logger.Infof("[mcp] cid %s channel init failed: %v", c.cid, err)
		return
	}
	c.mu.Lock()
	if c.secure != nil {
		c.secure.Reset()
	}
	c.secure = sc
	c.readyAt = time.Now()
	c.mu.Unlock()

	// Knowing the code restores the budget, as it does for the App channel.
	atomic.StoreInt32(&h.d.secCodeAttemptsLeft, MaxSecCodeAttempts)
	h.send(c.cid, &Message{Type: TypeSecOK, TagB: base64.StdEncoding.EncodeToString(TagB(keys, tt))})
	h.send(c.cid, &Message{Type: TypeSecureReady})
	h.d.logger.Infof("[mcp] cid %s handshake OK, encrypted data plane active", c.cid)
}

// rejectHandshake answers a failed sec_confirm. The attempt budget is the one
// the App channel uses: failures only count against a daemon that has a real
// code, and exhausting it shuts the daemon down like any other lockout.
func (h *mcpHub) rejectHandshake(cid string) {
	remaining := int32(MaxSecCodeAttempts)
	if atomic.LoadInt32(&h.d.secCodeEnabled) == 1 {
		remaining = atomic.AddInt32(&h.d.secCodeAttemptsLeft, -1)
		h.d.logger.Infof("[mcp] cid %s sec_confirm rejected, remaining=%d", cid, remaining)
	}
	h.send(cid, &Message{Type: TypeSecCodeError, RemainingAttempts: int(remaining)})
	if remaining <= 0 {
		go func() {
			time.Sleep(500 * time.Millisecond)
			h.d.exitWithReason("sec_code_locked", "")
		}()
	}
}

// decrypt opens an enc_term frame with the keys of its lane. It returns nil for
// anything that is not a valid encrypted frame of an established lane,
// including frames that arrive before the handshake.
func (h *mcpHub) decrypt(cid string, msg *Message) *Message {
	c := h.client(cid)
	if c == nil {
		return nil
	}
	c.mu.Lock()
	sc := c.secure
	c.mu.Unlock()
	if sc == nil {
		h.d.logger.Infof("[mcp] dropped enc_term on cid %s before handshake", cid)
		return nil
	}
	inner, err := sc.UnwrapJSON(msg)
	if err != nil {
		h.d.logger.Infof("[mcp] dropped enc_term on cid %s: %v", cid, err)
		return nil
	}
	return inner
}

// serve handles one decrypted request and replies to the lane it came from.
// Only mcp_* types exist on this lane; anything else is dropped.
func (h *mcpHub) serve(cid string, inner *Message) {
	if h.client(cid) == nil {
		return
	}
	em := h.d.mcpExec
	if em == nil {
		h.replyError(cid, inner.Rid, mcpErrInternal, "exec manager is not available")
		return
	}

	switch inner.Type {
	case TypeMcpExec:
		task, err := em.Start(inner.Cmd, inner.Cwd, inner.Env, inner.Shell)
		if err != nil {
			h.replyError(cid, inner.Rid, mcpErrorCode(err), err.Error())
			return
		}
		wait := time.Duration(clampInt(inner.WaitMs, 0, mcpMaxExecWaitMs)) * time.Millisecond
		em.Wait(task, wait)
		h.send(cid, task.snapshot(inner.Rid, "exec", 0, mcpDefaultMaxBytes))

	case TypeMcpQuery:
		if inner.Offset < 0 || inner.MaxBytes < 0 {
			h.replyError(cid, inner.Rid, mcpErrBadParams, "offset and max_bytes must not be negative")
			return
		}
		maxBytes := inner.MaxBytes
		if maxBytes == 0 {
			maxBytes = mcpDefaultMaxBytes
		}
		task, ok := em.Get(inner.QueryID)
		if !ok {
			h.replyError(cid, inner.Rid, mcpErrNotFound, "unknown query_id: "+inner.QueryID)
			return
		}
		wait := time.Duration(clampInt(inner.WaitMs, 0, mcpMaxQueryWaitMs)) * time.Millisecond
		em.WaitForOutput(task, inner.Offset, wait)
		h.send(cid, task.snapshot(inner.Rid, "query", inner.Offset, min(maxBytes, mcpMaxQueryBytes)))

	case TypeMcpKill:
		task, err := em.Kill(inner.QueryID)
		if err != nil {
			h.replyError(cid, inner.Rid, mcpErrorCode(err), err.Error())
			return
		}
		h.send(cid, &Message{Type: TypeMcpReply, Rid: inner.Rid, Ok: true, Op: "kill", QueryID: task.id, Status: task.statusString()})

	case TypeMcpList:
		h.send(cid, &Message{Type: TypeMcpReply, Rid: inner.Rid, Ok: true, Op: "list", Tasks: em.List()})

	case TypeMcpShells:
		// The same shells the app offers for new sessions, the default first.
		shells := mcpShellList(em.shell)
		reply := &Message{Type: TypeMcpReply, Rid: inner.Rid, Ok: true, Op: "shells", DefaultShell: defaultShellName()}
		if len(shells) > 0 {
			reply.DefaultShell = shells[0].Name
			reply.Shells = shells
		}
		h.send(cid, reply)

	default:
		h.d.logger.Infof("[mcp] dropped %s on cid %s: not an MCP request", inner.Type, cid)
	}
}

func (h *mcpHub) replyError(cid string, rid uint64, code, msg string) {
	h.send(cid, &Message{Type: TypeMcpReply, Rid: rid, Code: code, Error: msg})
}

// send delivers msg to the MCP connection identified by cid. Handshake and
// relay-control types go out in plaintext; everything else is encrypted with
// that lane's channel and dropped when there is none - never sent in the clear.
func (h *mcpHub) send(cid string, msg *Message) {
	payload := msg
	if !isPlaintextExempt(msg.Type) {
		c := h.client(cid)
		if c == nil {
			return
		}
		c.mu.Lock()
		sc := c.secure
		c.mu.Unlock()
		if sc == nil {
			return
		}
		wrapped, err := sc.WrapJSONLimit(msg, McpMaxTextPayload)
		if err != nil {
			h.d.logger.Errorf("[mcp] cid %s: cannot send %s: %v", cid, msg.Type, err)
			return
		}
		payload = wrapped
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}

	// The relay routes on the first key, so the cid is spliced in ahead of
	// everything else. data always starts with '{'.
	frame := make([]byte, 0, len(data)+len(cid)+10)
	frame = append(frame, `{"cid":"`...)
	frame = append(frame, cid...)
	frame = append(frame, `",`...)
	frame = append(frame, data[1:]...)
	h.d.wsSendRaw(frame)
}

// client returns the lane for cid, or nil when there is none.
func (h *mcpHub) client(cid string) *mcpClient {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.clients[cid]
}

// getOrCreate returns the lane for cid, making room when the table is full.
func (h *mcpHub) getOrCreate(cid string) *mcpClient {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.clients == nil {
		h.clients = make(map[string]*mcpClient)
	}
	if c := h.clients[cid]; c != nil {
		return c
	}
	if len(h.clients) >= mcpMaxClients {
		if victim := h.evictCandidateLocked(); victim != nil {
			delete(h.clients, victim.cid)
			go victim.close()
		}
	}
	c := &mcpClient{cid: cid, created: time.Now()}
	h.clients[cid] = c
	return c
}

// evictCandidateLocked picks the lane that has gone longest without completing
// a handshake: lanes still handshaking first, oldest first; if every lane is
// established, the one whose handshake is the oldest. Callers hold h.mu.
func (h *mcpHub) evictCandidateLocked() *mcpClient {
	var victim *mcpClient
	for _, c := range h.clients {
		if victim == nil || c.lastHandshakeAt().Before(victim.lastHandshakeAt()) {
			victim = c
		}
	}
	return victim
}

// lastHandshakeAt is when the lane's handshake completed, or when the lane was
// created if it never did - which sorts unfinished lanes first, oldest first.
func (c *mcpClient) lastHandshakeAt() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.secure != nil {
		return c.readyAt
	}
	return c.created
}

// remove drops the lane for cid and reports whether there was one.
func (h *mcpHub) remove(cid string) bool {
	h.mu.Lock()
	c := h.clients[cid]
	delete(h.clients, cid)
	h.mu.Unlock()
	if c == nil {
		return false
	}
	c.close()
	return true
}

// close wipes a lane's keys and any pending handshake.
func (c *mcpClient) close() {
	c.mu.Lock()
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	if c.secure != nil {
		c.secure.Reset()
		c.secure = nil
	}
	c.pake = nil
	c.pakeSid = nil
	c.mu.Unlock()
}

// clampInt limits v to the inclusive range [lo, hi].
func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
