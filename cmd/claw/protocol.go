package main

// MaxFrameSize is the maximum allowed WebSocket frame size in bytes (both text and binary).
// The relay (turnserver_worker) accepts frames up to MAX_FRAME_BYTES = 4MB,
// so file transfer chunks can be far larger than the old 31KB Go turnserver limit.
// Keep all payloads within this limit including their headers.
const MaxFrameSize = 4 * 1024 * 1024 // 4MB

// P2PMaxMessageSize is the per-message ceiling on the WebRTC DataChannel.
//
// ⚠️ Hard limit from pion: sctp's defaultMaxMessageSize = 65536, and
// stream.go rejects anything larger with ErrOutboundPacketTooLarge — the send
// just fails silently. So file chunks sized for the TS relay (4MB) would break
// the moment a P2P channel takes over. 1KB is reserved for the E2E binary
// envelope (SecureBinaryOverhead) plus the 9-byte file header.
//
// FileTransferManager picks this instead of MaxFrameSize whenever the active
// channel is p2p; see Daemon.frameLimitForChannel().
const P2PMaxMessageSize = 64*1024 - 1024 // 64512

// Proxy tunnel read buffers, per active channel.
//
// The TCP tunnel sends raw binary (OpcodeProxyData), so it is bounded by the
// channel transport rather than by JSON/E2E text limits:
//   - p2p: pion/sctp rejects anything over 65536, so stay well under it
//   - relay: the relay accepts up to MAX_FRAME_BYTES = 4MB
//
// 512K (not 4MB) on the relay side because this buffer is pre-allocated per
// tunnel and never grown: 4MB × 30 tunnels = 120MB of resident heap on the
// daemon for a path whose throughput is usually limited by the far-end service
// anyway. 512K still cuts message counts 16x versus the old 31KB while keeping
// 30 tunnels at ~15MB.
//
// Historical note: the buffer used to be ProxyFrameChunk (31KB) on both
// channels. Frame size necessarily equals buffer size, because the tunnel must
// forward whatever it just read — batching to fill a larger frame would add
// latency to every proxied request.
const (
	// ProxyP2PChunk is the max raw payload per proxy frame on the P2P channel
	// (60KB), leaving room for the 5-byte header and the 25-byte E2E envelope.
	ProxyP2PChunk = 60 * 1024

	// ProxyRelayChunk is the max raw payload per proxy frame on the TS relay
	// channel (512KB).
	ProxyRelayChunk = 512 * 1024

	// FileRelayChunk caps a single file-transfer chunk on the TS relay channel.
	// The relay forwards whole WebSocket messages atomically (store-and-forward
	// per frame), so a chunk already in flight cannot be recalled on cancel —
	// chunk size is the granularity of that unrecoverable remainder. 1MB keeps
	// the per-frame overhead (9B header + E2E envelope + dispatch) at noise
	// while making the sliding window 4x finer than the raw 4MB relay ceiling.
	// P2P is unaffected (it uses P2PMaxMessageSize).
	FileRelayChunk = 1024 * 1024
)

// MaxSecCodeAttempts is the maximum number of consecutive failed security-code
// verification attempts before the daemon shuts down to prevent brute-force
// guessing of the 6-digit code. A successful handshake resets the counter.
// Set to 11 so the first wrong attempt is reported as "10 remaining".
const MaxSecCodeAttempts = 11

// defaultSecCode is used when the daemon has no real security code set: the
// data plane is still ALWAYS encrypted (forced encryption), with this public
// default acting as the PAKE password. It provides confidentiality against
// passive eavesdropping but, being public, no authentication barrier — which
// matches the semantics of a daemon without a code. The app only auto-tries it
// when the daemon reports no real code (sec_code_enabled=false), so it never
// burns the online-guess attempt budget on a code-protected daemon.
const defaultSecCode = "000000"

// Secure-channel (E2E encryption) limits. The TurnServer disconnects any frame
// larger than 32KB, so encrypted payloads must stay comfortably under it.
const (
	// SecureMaxTextPayload is the max size of the *inner* JSON message body
	// (before encryption). Base64 (×4/3) + AES-GCM tag (16B) + envelope JSON
	// (~50B) must fit inside 32KB:
	//   floor((32768-50)/4*3) - 16 ≈ 24537 → keep margin → 24000.
	// Producers that can exceed this (e.g. dir_list of huge directories) must
	// chunk their output (see sendDirList / sendHistoryChunks); the assert in
	// SecureChannel.WrapJSON surfaces any regression loudly instead of silently
	// disconnecting.
	SecureMaxTextPayload = 24000

	// SecureBinaryOverhead is added to every binary frame when encryption is
	// active: 1B opcode + 8B seq + 1B innerOpcode + 16B GCM tag.
	SecureBinaryOverhead = 26

	// McpMaxTextPayload is the SecureMaxTextPayload counterpart for the MCP
	// lane (mcp.go). That lane only ever rides the TS relay (MAX_FRAME_BYTES =
	// 4MB) and never the 64KB P2P DataChannel, so its inner JSON may be larger.
	// It is passed per wrap (WrapJSONLimit); the App channel keeps 24000.
	McpMaxTextPayload = 192 * 1024
)

// Binary frame Opcodes (first byte)
const (
	OpcodeFileTransfer = 0x01 // file transfer: [0x01][4B fileId][4B chunkIdx][data...] (9-byte header)
	// Reserved: 0x02 image, 0x03 clipboard, 0x04 port forwarding, etc.
	OpcodeProxyData = 0x05 // proxy tunnel data: [0x05][4B connId BE][payload...] (5-byte header)

	// proxyFrameHeaderSize is the fixed prefix of every OpcodeProxyData frame
	// (1B opcode + 4B big-endian connId).
	proxyFrameHeaderSize = 5

	// OpcodeSecureBinary wraps an encrypted frame when the secure channel is
	// active: [0x07][8B seq BE][1B innerOpcode][AES-GCM ciphertext of the
	// original frame including its own opcode byte]. Stays a binary frame so
	// the relay's free-plan binary policy is preserved.
	//
	// The innerOpcode byte mirrors the first byte of the encrypted payload in
	// the clear: the P2P layer routes bulk frames (OpcodeFileTransfer) onto a
	// dedicated "file" DataChannel and needs to know the opcode without
	// decrypting — see P2P_DATACHANNEL_FIX.md. It is routing metadata only;
	// the authoritative opcode is the first byte of the decrypted plaintext.
	OpcodeSecureBinary = 0x07

	// DataChannel labels. The app (offerer) creates both channels up front; the
	// daemon (answerer) dispatches incoming channels by label. "file" is the
	// independent SCTP stream for bulk binary — cancelling a transfer closes
	// it (stream reset discards the queued chunks) without ever blocking the
	// "terminal" stream (head-of-line blocking fix).
	dcLabelTerminal = "terminal"
	dcLabelFile     = "file"
)

// Fatal error flag — TS attaches this field to any "permanent, non-retryable"
// error response:
//
//	{ "type": "<error_type>", "msg": "...", "fatal": true }
//
// On fatal==true the daemon stops the reconnect loop immediately (without
// exiting the process); the user can switch to a valid accesskey and retry.
// Current fatal scenarios: invalid accesskey signature, accesskey not present
// in globalserver (404). Future fatal cases can reuse this field without
// adding new message types.
const FatalField = "fatal"

// Message type constants — must match daemon_node/protocol.js and frontend terminal.html
const (
	TypeAuth            = "auth"
	TypeAuthOK          = "auth_ok"
	TypeAuthError       = "auth_error"
	TypePing            = "ping"
	TypePong            = "pong"
	TypeCreateSession   = "create_session"
	TypeSessionCreated  = "session_created"
	TypeDestroySession  = "destroy_session"
	TypeSessionExited   = "session_exit"
	TypeInput           = "input"
	TypeOutput          = "output"
	TypeResize          = "resize"
	TypeError           = "error"
	TypeSessionList     = "session_list"
	TypeSessionInfo     = "session_info"
	TypeRequestHistory  = "request_history"
	TypeHistoryData     = "history_data"
	TypeHistoryStart    = "history_start"
	TypeHistoryChunk    = "history_chunk"
	TypeHistoryEnd      = "history_end"
	TypeChannelSelect   = "channel_select"
	TypeChannelSelected = "channel_selected"
	TypeChannelFailed   = "channel_failed"

	// TypePushPause asks the daemon to stop pushing output for one session
	// (SessionID set) or every subscribed session (SessionID empty — the
	// "user walked away" state). The relay bills per WS message, so a
	// foreground app with no user present keeps paying for output nobody
	// reads. Muted sessions keep accumulating history on the daemon side;
	// request_history lifts the mute and returns the full state, so resume
	// needs no separate message type.
	TypePushPause   = "push_pause"
	TypeKicked      = "kicked"
	TypePeerOnline  = "peer_online"
	TypePeerOffline = "peer_offline"

	// file transfer
	TypeFileSendBegin   = "file_send_begin"
	TypeFileSendEnd     = "file_send_end"
	TypeFileSendCancel  = "file_send_cancel"
	TypeFileSendError   = "file_send_error"
	TypeFileList        = "file_list"         // Daemon→App: staged file list
	TypeFileListRequest = "file_list_request" // App->Daemon: request staged file list
	TypeFileRequest     = "file_request"      // App→Daemon: request file transfer
	TypeFileAck         = "file_ack"          // App→Daemon: flow control, chunks consumed so far
	TypeFileDelete      = "file_delete"       // App

	// Remote file browsing
	TypeDirListRequest = "dir_list_request" // App→Daemon: request directory listing
	TypeDirList        = "dir_list"         // Daemon→App: return directory content
	TypeReqPending     = "req_pending"      // App→Daemon: request add to pending

	// HTTP proxy tunnel
	TypeProxyConnect   = "proxy_connect"   // App→Daemon: request TCP connection
	TypeProxyConnected = "proxy_connected" // Daemon→App: connection successful
	TypeProxyError     = "proxy_error"     // Daemon→App: connection failed
	TypeProxyClose     = "proxy_close"     // Bidirectional: close notification

	// HTTP proxy fetch (Web app: SW-based proxy)
	TypeProxyHttpFetch    = "proxy_http_fetch"    // App→Daemon: HTTP-level fetch request
	TypeProxyHttpResponse = "proxy_http_response" // Daemon→App: HTTP fetch response

	// WebSocket proxy (Web app: SW-based proxy)
	TypeProxyWsConnect   = "proxy_ws_connect"   // App→Daemon: request WS connection
	TypeProxyWsConnected = "proxy_ws_connected" // Daemon→App: WS connection established
	TypeProxyWsMessage   = "proxy_ws_message"   // Bidirectional: WS data frame
	TypeProxyWsClose     = "proxy_ws_close"     // Bidirectional: WS close
	TypeProxyWsError     = "proxy_ws_error"     // Daemon→App: WS connection error

	// Local Attach
	TypeAttach        = "attach"         // Client→LocalServer: request attach session
	TypeDetach        = "detach"         // Client→LocalServer: detach session
	TypeAttachOK      = "attach_ok"      // LocalServer→Client: attach success confirmation
	TypeLocalTakeover = "local_takeover" // Client→LocalServer: local takeover, kick app
	TypeStatus        = "status"         // Client→LocalServer: query daemon connection status
	TypeStop          = "stop"           // Client→LocalServer: stop daemon process

	// Security Code (remote connection verification)
	TypeSecCodeVerify = "sec_code_verify" // App→Daemon: verify security code
	TypeSecCodeOK     = "sec_code_ok"     // Daemon→App: verification passed
	TypeSecCodeError  = "sec_code_error"  // Daemon→App: verification failed (also used for unauthorized operations)

	// Security Code Management (local connection)
	TypeSetSecCode         = "set_sec_code"          // LocalWeb/CLI→Daemon: set security code
	TypeSetSecCodeResult   = "set_sec_code_result"   // Daemon→Local: set result
	TypeUnsetSecCode       = "unset_sec_code"        // LocalWeb/CLI→Daemon: clear security code
	TypeUnsetSecCodeResult = "unset_sec_code_result" // Daemon→Local: clear result
	TypeGetSecCodeStatus   = "get_sec_code_status"   // LocalWeb→Daemon: query security code state
	TypeSecCodeStatus      = "sec_code_status"       // Daemon→Local: return whether code is set

	// Server Manager (Local Attach extension for web UI)
	TypeGetServerStatus   = "get_server_status"  // Client→LocalServer: query daemon state + accesskey
	TypeServerStatus      = "server_status"      // LocalServer→Client: return state + masked accesskey
	TypeSetAccessKey      = "set_accesskey"      // Client→LocalServer: set accesskey and start remote
	TypeAccessKeyResult   = "accesskey_result"   // LocalServer→Client: set accesskey result
	TypeRequestBindCode   = "request_bindcode"   // Client→LocalServer: request QR binding flow
	TypeBindCodeResult    = "bindcode_result"    // LocalServer→Client: return QR payload
	TypeBindCodeAccessKey = "bindcode_accesskey" // LocalServer→Client: push accesskey from QR scan
	TypeConfirmBindCode   = "confirm_bindcode"   // Client→LocalServer: confirm and save QR accesskey
	TypeSubscribeLogs     = "subscribe_logs"     // Client→LocalServer: subscribe to log stream
	TypeUnsubscribeLogs   = "unsubscribe_logs"   // Client→LocalServer: unsubscribe from log stream
	TypeLogData           = "log_data"           // LocalServer→Client: log entry push

	// Desktop Shortcut & Auto Run (local web settings + first-connection ask)
	TypeAskShortcut       = "ask_shortcut"        // Daemon→App: recommend shortcut + auto run, confirm opens Settings
	TypeShortcutResponse  = "shortcut_response"   // App→Daemon: dialog dismissed; daemon marks asked (no create)
	TypeGetStartupStatus  = "get_startup_status"  // LocalWeb→Daemon: query shortcut + autorun state
	TypeStartupStatus     = "startup_status"      // Daemon→LocalWeb: {shortcut, autorun, autorun_supported}
	TypeSetShortcut       = "set_shortcut"        // LocalWeb→Daemon: {enable} create/remove desktop shortcut
	TypeSetShortcutResult = "set_shortcut_result" // Daemon→LocalWeb: result + refreshed shortcut state
	TypeSetAutoRun        = "set_autorun"         // LocalWeb→Daemon: {enable} register/remove OS autostart
	TypeSetAutoRunResult  = "set_autorun_result"  // Daemon→LocalWeb: result + refreshed autorun state

	// Self update (checkupdate, local web UI)
	TypeCheckUpdate       = "check_update"        // LocalWeb→Daemon: query latest release version
	TypeCheckUpdateResult = "check_update_result" // Daemon→LocalWeb: {current_version, latest_version, update_available}
	TypeApplyUpdate       = "apply_update"        // LocalWeb→Daemon: download + apply update (daemon may exit)
	TypeApplyUpdateResult = "apply_update_result" // Daemon→LocalWeb: progress / final result

	// E2E secure channel (SPAKE2 handshake + encrypted data plane).
	// Handshake messages are PLAINTEXT (the relay sees only these + the outer
	// enc_* envelopes); the security code itself is never transmitted.
	TypePakeStart   = "pake_start"   // App→Daemon: {sid, pa} begin SPAKE2
	TypePakeReply   = "pake_reply"   // Daemon→App: {sid, pb} reply with server share
	TypeSecConfirm  = "sec_confirm"  // App→Daemon: {tag_a} key confirmation
	TypeSecOK       = "sec_ok"       // Daemon→App: {tag_b} handshake accepted
	TypeSecureReady = "secure_ready" // Daemon→App: data plane now encrypted
	TypeSecStatus   = "sec_status"   // TS→App: push daemon sec_code_enabled status

	// Outer encrypted envelopes (type visible to the relay for policy/rate-limit).
	// Inner payload = base64(AES-256-GCM(original JSON message)).
	TypeEncTerm  = "enc_term"  // terminal I/O + generic data
	TypeEncFile  = "enc_file"  // file transfer control + remote file browsing
	TypeEncProxy = "enc_proxy" // proxy tunnel / HTTP fetch / WS proxy

	// MCP lane (PLAN_MCP.md section 3.4). These travel inside enc_term
	// envelopes on a per-cid channel and are only ever handled by mcp.go.
	TypeMcpExec   = "mcp_exec"   // MCP->Daemon: {rid, cmd, cwd?, env?, wait_ms?, shell?}
	TypeMcpQuery  = "mcp_query"  // MCP->Daemon: {rid, query_id, offset?, max_bytes?, wait_ms?}
	TypeMcpKill   = "mcp_kill"   // MCP->Daemon: {rid, query_id}
	TypeMcpList   = "mcp_list"   // MCP->Daemon: {rid}
	TypeMcpShells = "mcp_shells" // MCP->Daemon: {rid}
	TypeMcpReply  = "mcp_reply"  // Daemon->MCP: {rid, ok, op, ...}
)

// DataChannel JSON message envelope
type Message struct {
	Type         string        `json:"type"`
	Reason       string        `json:"reason,omitempty"`
	SessionID    string        `json:"session_id,omitempty"`
	Data         string        `json:"data,omitempty"`
	Shell        string        `json:"shell,omitempty"`
	LoginShell   *bool         `json:"login_shell,omitempty"` // nil → use default (true)
	Cols         int           `json:"cols,omitempty"`
	Rows         int           `json:"rows,omitempty"`
	PID          int           `json:"pid,omitempty"`
	ExitCode     int           `json:"exit_code,omitempty"`
	Error        string        `json:"error,omitempty"`
	Sessions     []string      `json:"sessions,omitempty"`
	SessionInfos []SessionInfo `json:"session_infos,omitempty"`
	Shells       []ShellInfo   `json:"shells,omitempty"`
	DefaultShell string        `json:"default,omitempty"` // mcp_shells reply: name of the default shell
	Seq          uint64        `json:"seq"`
	TotalChunks  int           `json:"total_chunks"`
	ChunkIndex   int           `json:"chunk_index"`

	// Outputs ("n") is the number of PTY writes merged into an output
	// message; Seq is the LAST write's seq, so the writes covered are
	// [Seq-Outputs+1, Seq]. The value 0 marks a continuation fragment: a
	// single write whose marshalled form exceeds the secure payload budget
	// (ANSI-dense output) is split, and the tail pieces carry n=0 with the
	// same Seq — the app writes them without advancing its dedup watermark.
	// Deliberately NOT omitempty: "n":0 must be distinguishable from a
	// missing field, which readers interpret as 1 (unbatched single write).
	Outputs int            `json:"n"`
	Extra   map[string]any `json:"-"`

	// file transfer
	FileID          uint32       `json:"file_id,omitempty"`
	FileName        string       `json:"file_name,omitempty"`
	FileSize        int64        `json:"file_size,omitempty"`
	Checksum        string       `json:"checksum,omitempty"`
	OriginalName    string       `json:"original_name,omitempty"`
	FileTime        string       `json:"file_time,omitempty"`
	Files           []StagedFile `json:"files,omitempty"`
	Received        int          `json:"received,omitempty"` // file_ack: chunks the app has consumed (flow control)
	Path            string       `json:"path,omitempty"`
	Entries         *DirEntries  `json:"entries,omitempty"`
	Name            string       `json:"name,omitempty"`
	SystemInfo      string       `json:"system_info,omitempty"`
	SecCodeRequired bool         `json:"sec_code_required,omitempty"`

	// security code verification: remaining attempts after a failed verify (0 = daemon shutting down)
	RemainingAttempts int `json:"remaining_attempts,omitempty"`

	// E2E secure channel:
	// - SecCodeEnabled/SecureCap: daemon→TS in login, TS→App in login_ok/sec_status
	// - Sid/Pa/Pb/TagA/TagB: SPAKE2 handshake fields (plaintext)
	SecCodeEnabled bool   `json:"sec_code_enabled,omitempty"`
	SecureCap      bool   `json:"secure_cap,omitempty"`
	Sid            string `json:"sid,omitempty"`
	Pa             string `json:"pa,omitempty"`
	Pb             string `json:"pb,omitempty"`
	TagA           string `json:"tag_a,omitempty"`
	TagB           string `json:"tag_b,omitempty"`

	// server manager
	AccessKey  string     `json:"accesskey,omitempty"`
	DeviceName string     `json:"device_name,omitempty"`
	QRPayload  string     `json:"qr_payload,omitempty"`
	BindCode   string     `json:"bindcode,omitempty"`
	Success    bool       `json:"success,omitempty"`
	LogEntries []LogEntry `json:"log_entries,omitempty"`

	// startup settings (desktop shortcut + auto run)
	Enable           bool `json:"enable,omitempty"`
	Shortcut         bool `json:"shortcut,omitempty"`
	AutoRun          bool `json:"autorun,omitempty"`
	AutoRunSupported bool `json:"autorun_supported,omitempty"`

	// self update (checkupdate)
	CurrentVersion  string `json:"current_version,omitempty"`
	LatestVersion   string `json:"latest_version,omitempty"`
	UpdateAvailable bool   `json:"update_available,omitempty"`

	// HTTP proxy fetch (Web SW proxy)
	StatusCode  int    `json:"status_code,omitempty"`
	StatusText  string `json:"status_text,omitempty"`
	HeadersJSON string `json:"headers_json,omitempty"`
	Method      string `json:"method,omitempty"`
	BodyBase64  string `json:"body_base64,omitempty"`

	// WebSocket proxy
	IsBinary bool `json:"is_binary,omitempty"` // WS message is binary (vs text)

	// MCP lane. Cid is set by the relay on every frame of an MCP connection and
	// routes it to a per-connection context (mcp.go); it is always empty on
	// App-channel messages. The remaining fields carry the exec protocol of
	// PLAN_MCP.md section 3.4 inside enc_term envelopes. Zero values are
	// omitted, which is what the protocol specifies for every one of them
	// (exit_code 0, eof false, wait_ms 0, ...), so existing App-channel
	// messages are unchanged on the wire.
	Cid    string            `json:"cid,omitempty"`
	Rid    uint64            `json:"rid,omitempty"`
	Op     string            `json:"op,omitempty"`
	Ok     bool              `json:"ok,omitempty"`
	Code   string            `json:"code,omitempty"`
	Cmd    string            `json:"cmd,omitempty"`
	Cwd    string            `json:"cwd,omitempty"`
	Env    map[string]string `json:"env,omitempty"`
	WaitMs int               `json:"wait_ms,omitempty"`

	QueryID    string        `json:"query_id,omitempty"`
	Status     string        `json:"status,omitempty"`
	ExitDesc   string        `json:"exit_desc,omitempty"`
	Offset     int64         `json:"offset,omitempty"`
	MaxBytes   int           `json:"max_bytes,omitempty"`
	NextOffset int64         `json:"next_offset,omitempty"`
	Eof        bool          `json:"eof,omitempty"`
	Truncated  bool          `json:"truncated,omitempty"`
	TotalBytes int64         `json:"total_bytes,omitempty"`
	StartedAt  int64         `json:"started_at,omitempty"`
	EndedAt    int64         `json:"ended_at,omitempty"`
	Tasks      []McpTaskInfo `json:"tasks,omitempty"`
}

// McpTaskInfo is one entry of an mcp_list reply (PLAN_MCP.md section 3.4).
type McpTaskInfo struct {
	QueryID    string `json:"query_id"`
	Status     string `json:"status"`
	ExitCode   int    `json:"exit_code,omitempty"`
	Cmd        string `json:"cmd"` // first 200 characters of the command
	StartedAt  int64  `json:"started_at"`
	EndedAt    int64  `json:"ended_at,omitempty"`
	TotalBytes int64  `json:"total_bytes"`
	Truncated  bool   `json:"truncated,omitempty"`
}

// SessionInfo session summary information
type SessionInfo struct {
	ID        string `json:"id"`
	PID       int    `json:"pid"`
	Shell     string `json:"shell"`
	CreatedAt int64  `json:"created_at"`
	Name      string `json:"name"`
}

// ShellInfo available shell entry
type ShellInfo struct {
	Name string `json:"name"` // display name: "bash", "zsh", "cmd", "pwsh", etc.
	Path string `json:"path"` // absolute path: "/bin/bash", resolved at runtime on Windows
	// Default marks the interpreter an mcp_exec without a shell name uses.
	// Only the mcp_shells reply sets it, so session_info frames are unchanged.
	Default bool `json:"default,omitempty"`
}

// StagedFile staged file entry for transfer
type StagedFile struct {
	ID           uint32 `json:"id"`
	FileName     string `json:"file_name"`     // filename with timestamp
	OriginalName string `json:"original_name"` // original filename
	Size         int64  `json:"size"`
	Time         string `json:"time"` // format: yyyyMMddHHmmss
}

// DirEntry directory entry (file or subdirectory)
type DirEntry struct {
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"mod_time"` // modification time, unix milliseconds
}

// DirEntries directory content (dirs first, then files)
type DirEntries struct {
	Dirs  []DirEntry `json:"dirs"`
	Files []DirEntry `json:"files"`
}
