package protocol

import (
	"encoding/json"
	"time"
)

// TunnelEnvelope is the JSON frame exchanged over the /ws/host WebSocket tunnel.
type TunnelEnvelope struct {
	Type      string          `json:"type"`
	RequestID string          `json:"request_id,omitempty"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

// Tunnel message type constants.
const (
	TunnelAuthChallenge    = "auth_challenge"
	TunnelAuthResponse     = "auth_response"
	TunnelAuthStatus       = "auth_status"
	TunnelToolRequest      = "tool_request"
	TunnelToolResponse     = "tool_response"
	TunnelTaskEvent        = "task_event"
	TunnelConfigSync       = "config_sync"
	TunnelDesktopNotify    = "desktop_notify"
	TunnelUITokenRefresh   = "ui_token_refresh"
	TunnelUITokenResponse  = "ui_token_response"
	TunnelWorkspacesUpdate = "workspaces_update"
)

// AuthChallenge is sent by the Broker immediately after WebSocket upgrade.
type AuthChallenge struct {
	Nonce string `json:"nonce"` // hex-encoded random 32-byte challenge
}

// HostAuthSigningMessage builds the domain-separated canonical byte slice signed by tether-host.
func HostAuthSigningMessage(nonceHex, hostID, pubKeyB64 string) []byte {
	return []byte("tether-host-auth-v1\n" + nonceHex + "\n" + hostID + "\n" + pubKeyB64)
}

// AuthResponse is sent by tether-host signing the challenge nonce with its Ed25519 private key.
type AuthResponse struct {
	HostID           string          `json:"host_id"`
	PairingCode      string          `json:"pairing_code,omitempty"`
	UserEmail        string          `json:"user_email,omitempty"`
	Name             string          `json:"name"`
	PublicKey        string          `json:"public_key"` // base64-encoded 32-byte Ed25519 public key
	Signature        string          `json:"signature"`  // base64-encoded Ed25519 signature over raw nonce bytes
	OS               string          `json:"os"`
	Arch             string          `json:"arch"`
	Version          string          `json:"version,omitempty"`
	DefaultWorkspace string          `json:"default_workspace"`
	Workspaces       []WorkspaceInfo `json:"workspaces,omitempty"`
}

// AuthStatus informs tether-host whether it is pending approval, approved, or rejected/revoked.
// When approved, the Broker also attaches a short-lived host-bound UI JWT for proxying /api/*.
type AuthStatus struct {
	Status           string     `json:"status"` // pending | approved | rejected | revoked
	HostID           string     `json:"host_id,omitempty"`
	Message          string     `json:"message,omitempty"`
	UIToken          string     `json:"ui_token,omitempty"`
	UITokenExpiresAt *time.Time `json:"ui_token_expires_at,omitempty"`
}

// UITokenResponse carries a refreshed short-lived host-bound UI JWT from the Broker.
type UITokenResponse struct {
	Token     string     `json:"token,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	Error     string     `json:"error,omitempty"`
}

// ToolRequest is sent by the Broker to tether-host to execute a tool or session operation locally.
type ToolRequest struct {
	SessionID string          `json:"session_id"`
	Workspace string          `json:"workspace"`
	Tool      string          `json:"tool"` // snapshot | view_file | create_file | edit_file | run_command | read_skill | manage_task | list_tasks | stop_session_tasks
	Params    json.RawMessage `json:"params,omitempty"`
}

// Image carries raw raster image bytes and metadata returned by view_file.
type Image struct {
	Data     []byte `json:"data"`
	MimeType string `json:"mime_type"`
	Width    int    `json:"width,omitempty"`
	Height   int    `json:"height,omitempty"`
	Size     int64  `json:"size,omitempty"`
}

// FileChangeBaseline carries internal pre-write baseline and post-write hash metadata
// returned by host/sandbox file mutations so the broker can persist pre-session baselines.
// It is stripped before returning responses to MCP clients.
type FileChangeBaseline struct {
	Path        string `json:"path"`
	Existed     bool   `json:"existed"`
	Content     []byte `json:"content,omitempty"`
	Mode        uint32 `json:"mode,omitempty"`
	AfterSHA256 string `json:"after_sha256,omitempty"`
	Skipped     bool   `json:"skipped,omitempty"`
	LinkedPath  string `json:"linked_path,omitempty"`
}

// RevertFileParams are internal inputs for the host/sandbox revert_file operation (UI-only).
type RevertFileParams struct {
	Path           string `json:"path"`
	Existed        bool   `json:"existed"`
	Content        []byte `json:"content,omitempty"`
	Mode           uint32 `json:"mode,omitempty"`
	ExpectedSHA256 string `json:"expected_sha256,omitempty"`
	Force          bool   `json:"force,omitempty"`
}

// ToolResponse carries the result of a ToolRequest back to the Broker.
type ToolResponse struct {
	Output    string               `json:"output,omitempty"`
	UIOutput  string               `json:"ui_output,omitempty"`
	Image     *Image               `json:"image,omitempty"`
	Baselines []FileChangeBaseline `json:"baselines,omitempty"`
	Error     string               `json:"error,omitempty"`
}

// HostTaskEvent forwards background task updates/exits from tether-host to the Broker.
type HostTaskEvent struct {
	SessionID string   `json:"session_id"`
	Kind      string   `json:"kind"` // task_started | task_updated | task_exited
	Task      TaskInfo `json:"task"`
}

// ConfigSyncFile represents a single file inside one of the synced skills & rules directories.
type ConfigSyncFile struct {
	RelPath string `json:"rel_path"`
	Content []byte `json:"content"`
}

// ConfigSyncPayload carries a full snapshot of one skills & rules directory from tether-host.
type ConfigSyncPayload struct {
	Bundle string           `json:"bundle"` // agents-skills | gemini-skills | gemini-rules | gemini-plugins
	Files  []ConfigSyncFile `json:"files"`
}

// WorkspacesUpdatePayload pushes an updated list of host workspaces to the Broker.
type WorkspacesUpdatePayload struct {
	Workspaces []WorkspaceInfo `json:"workspaces"`
}

// DesktopNotifyPayload is pushed by the Broker to tether-host to trigger an OS desktop notification.
type DesktopNotifyPayload struct {
	SessionID string `json:"session_id,omitempty"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	Level     string `json:"level,omitempty"` // info | done | attention
}
