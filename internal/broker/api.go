package broker

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Lenart12/tether-mcp/internal/auth"
	"github.com/Lenart12/tether-mcp/internal/protocol"
	"github.com/Lenart12/tether-mcp/internal/safety"
	"github.com/Lenart12/tether-mcp/internal/store"
	"github.com/Lenart12/tether-mcp/internal/version"
)

// RegisterAPIRoutes mounts authenticated web UI REST and SSE endpoints under /api/*.
func (b *Broker) RegisterAPIRoutes(mux *http.ServeMux, authSrv *auth.Server) {
	b.SetAuthServer(authSrv)
	wrap := func(h http.HandlerFunc) http.Handler {
		return authSrv.RequireAuthOrCookie(h)
	}

	mux.Handle("GET /api/me", wrap(func(w http.ResponseWriter, r *http.Request) {
		u, _ := auth.UserFromContext(r.Context())
		pubURL := strings.TrimRight(authSrv.PublicURL(), "/")
		mcpURL := ""
		if pubURL != "" {
			mcpURL = pubURL + "/mcp"
		}
		writeAPIJSON(w, http.StatusOK, map[string]any{
			"id":                     u.ID,
			"email":                  u.Email,
			"name":                   u.Name,
			"picture":                u.Picture,
			"default_config_host_id": u.DefaultConfigHostID,
			"last_selection":         u.LastSelection,
			"dev_auth":               authSrv.DevAuthEnabled(),
			"google_oidc":            authSrv.GoogleOIDCConfigured(),
			"standalone":             b.cfg.Standalone,
			"public_url":             pubURL,
			"mcp_url":                mcpURL,
		})
	}))

	updateChecker := version.NewChecker(version.Version)
	mux.Handle("GET /api/update", wrap(func(w http.ResponseWriter, r *http.Request) {
		force := r.URL.Query().Get("force") == "1"
		writeAPIJSON(w, http.StatusOK, updateChecker.Check(r.Context(), force))
	}))

	mux.Handle("GET /api/targets", wrap(b.handleAPITargets))
	mux.Handle("GET /api/hosts", wrap(b.handleAPIHosts))
	mux.Handle("POST /api/hosts/pairing-code", wrap(b.handleAPICreatePairingCode))
	mux.Handle("POST /api/hosts/{id}/approve", wrap(b.handleAPIApproveHost))
	mux.Handle("POST /api/hosts/{id}/revoke", wrap(b.handleAPIRevokeHost))
	mux.Handle("POST /api/hosts/{id}/workspaces", wrap(b.handleAPICreateHostWorkspace))
	mux.Handle("DELETE /api/hosts/{id}/workspaces", wrap(b.handleAPIRemoveHostWorkspace))
	mux.Handle("PUT /api/settings/default-config-host", wrap(b.handleAPISetDefaultConfigHost))
	mux.Handle("PUT /api/settings/last-selection", wrap(b.handleAPISetLastSelection))
	mux.Handle("GET /api/sessions", wrap(b.handleAPISessions))
	mux.Handle("GET /api/sessions/{id}/timeline", wrap(b.handleAPISessionTimeline))
	mux.Handle("GET /api/sessions/{id}/file", wrap(b.handleAPISessionFile))
	mux.Handle("POST /api/sessions/{id}/files/revert", wrap(b.handleAPIRevertSessionFile))
	mux.Handle("POST /api/sessions/{id}/notes", wrap(b.handleAPIAddNote))
	mux.Handle("POST /api/sessions/{id}/close", wrap(b.handleAPICloseSession))
	mux.Handle("POST /api/sessions/{id}/title", wrap(b.handleAPIRenameSession))
	mux.Handle("POST /api/sessions/{id}/tasks/{task_id}/input", wrap(b.handleAPITaskInput))
	mux.Handle("POST /api/sessions/{id}/tasks/{task_id}/stop", wrap(b.handleAPITaskStop))
	mux.Handle("GET /api/workspaces", wrap(b.handleAPIWorkspaces))
	mux.Handle("POST /api/workspaces", wrap(b.handleAPICreateWorkspace))
	mux.Handle("GET /api/workspaces/{name}/files", wrap(b.handleAPIWorkspaceFiles))
	mux.Handle("GET /api/workspaces/{name}/download", wrap(b.handleAPIWorkspaceDownload))
	mux.Handle("DELETE /api/workspaces/{name}", wrap(b.handleAPIDeleteWorkspace))
	mux.Handle("GET /api/handoffs", wrap(b.handleAPIHandoffs))
	mux.Handle("GET /api/approvals", wrap(b.handleAPIApprovals))
	mux.Handle("POST /api/approvals/{id}/approve", wrap(b.handleAPIApproveCommand))
	mux.Handle("POST /api/approvals/{id}/deny", wrap(b.handleAPIDenyCommand))
	mux.Handle("GET /api/events/stream", wrap(b.handleAPIEventsStream))
}

func (b *Broker) handleAPITargets(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFromContext(r.Context())
	targets, err := b.ListTargets(r.Context(), u.ID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{"targets": targets})
}

func (b *Broker) handleAPIHosts(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFromContext(r.Context())
	hosts, err := b.ListHosts(r.Context(), u.ID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if hosts == nil {
		hosts = []store.Host{}
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{"hosts": hosts})
}

func (b *Broker) handleAPICreatePairingCode(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFromContext(r.Context())
	res, err := b.CreateHostPairingCode(r.Context(), u.ID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeAPIJSON(w, http.StatusCreated, res)
}

func (b *Broker) handleAPIApproveHost(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFromContext(r.Context())
	id := r.PathValue("id")
	if err := b.ApproveHost(r.Context(), u.ID, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "host not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id, "status": "approved"})
}

func (b *Broker) handleAPIRevokeHost(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFromContext(r.Context())
	id := r.PathValue("id")
	if err := b.RevokeHost(r.Context(), u.ID, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "host not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id, "status": "revoked"})
}

func (b *Broker) handleAPISetDefaultConfigHost(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFromContext(r.Context())
	var body struct {
		HostID string `json:"host_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if err := b.SetDefaultConfigHost(r.Context(), u.ID, body.HostID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "host not found")
			return
		}
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{"ok": true, "default_config_host_id": body.HostID})
}

func (b *Broker) handleAPISetLastSelection(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFromContext(r.Context())
	var body struct {
		Target    string  `json:"target"`
		Workspace *string `json:"workspace"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid json")
		return
	}
	sel, err := b.SetLastSelection(r.Context(), u.ID, body.Target, body.Workspace)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "target not found")
			return
		}
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{"ok": true, "last_selection": sel})
}

func (b *Broker) handleAPISessions(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFromContext(r.Context())
	sessions, err := b.ListSessions(r.Context(), u.ID, 50)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if sessions == nil {
		sessions = []protocol.SessionInfo{}
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{"sessions": sessions})
}

func (b *Broker) handleAPISessionTimeline(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFromContext(r.Context())
	id := r.PathValue("id")
	tl, err := b.GetSessionTimeline(r.Context(), u.ID, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "session not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeAPIJSON(w, http.StatusOK, tl)
}

func (b *Broker) handleAPIAddNote(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFromContext(r.Context())
	id := r.PathValue("id")
	var body struct {
		Note string `json:"note"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid json")
		return
	}
	ev, err := b.AddUserNote(r.Context(), u.ID, id, body.Note)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeAPIJSON(w, http.StatusCreated, ev)
}

func (b *Broker) handleAPICloseSession(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFromContext(r.Context())
	id := r.PathValue("id")
	sess, err := b.CloseSession(r.Context(), u.ID, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "session not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeAPIJSON(w, http.StatusOK, sess)
}

func (b *Broker) handleAPIRenameSession(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFromContext(r.Context())
	var body struct {
		Title string `json:"title"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&body); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid json")
		return
	}
	sess, err := b.RenameSession(r.Context(), u.ID, r.PathValue("id"), body.Title)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "session not found")
			return
		}
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeAPIJSON(w, http.StatusOK, sess)
}

func (b *Broker) handleAPIHandoffs(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFromContext(r.Context())
	cards, err := b.ListHandoffs(r.Context(), u.ID, 50)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{"handoffs": cards})
}

func (b *Broker) handleAPIApprovals(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFromContext(r.Context())
	approvals := b.approvals.ListPending(u.ID)
	if approvals == nil {
		approvals = []safety.PendingApproval{}
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{"approvals": approvals})
}

func (b *Broker) handleAPIApproveCommand(w http.ResponseWriter, r *http.Request) {
	if auth.ViaMCPToken(r.Context()) {
		writeAPIError(w, http.StatusForbidden, "approvals must be decided from the Tether UI")
		return
	}
	u, _ := auth.UserFromContext(r.Context())
	id := r.PathValue("id")
	rec, err := b.approvals.Approve(u.ID, id)
	if err != nil {
		switch {
		case errors.Is(err, safety.ErrApprovalNotFound):
			writeAPIError(w, http.StatusNotFound, "approval not found")
		case errors.Is(err, safety.ErrForbidden):
			writeAPIError(w, http.StatusForbidden, "forbidden")
		case errors.Is(err, safety.ErrNotPending):
			writeAPIError(w, http.StatusConflict, err.Error())
		default:
			writeAPIError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	b.events.Publish(u.ID, protocol.UIStreamEvent{
		Type:      "approval_resolved",
		SessionID: rec.SessionID,
		Payload:   rec,
		Timestamp: time.Now().UTC(),
	})
	writeAPIJSON(w, http.StatusOK, rec)
}

func (b *Broker) handleAPIDenyCommand(w http.ResponseWriter, r *http.Request) {
	if auth.ViaMCPToken(r.Context()) {
		writeAPIError(w, http.StatusForbidden, "approvals must be decided from the Tether UI")
		return
	}
	u, _ := auth.UserFromContext(r.Context())
	id := r.PathValue("id")
	rec, err := b.approvals.Deny(u.ID, id)
	if err != nil {
		switch {
		case errors.Is(err, safety.ErrApprovalNotFound):
			writeAPIError(w, http.StatusNotFound, "approval not found")
		case errors.Is(err, safety.ErrForbidden):
			writeAPIError(w, http.StatusForbidden, "forbidden")
		case errors.Is(err, safety.ErrNotPending):
			writeAPIError(w, http.StatusConflict, err.Error())
		default:
			writeAPIError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	b.events.Publish(u.ID, protocol.UIStreamEvent{
		Type:      "approval_resolved",
		SessionID: rec.SessionID,
		Payload:   rec,
		Timestamp: time.Now().UTC(),
	})
	writeAPIJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (b *Broker) handleAPISessionFile(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFromContext(r.Context())
	id := r.PathValue("id")
	filePath := r.URL.Query().Get("path")
	content, err := b.ReadSessionFile(r.Context(), u.ID, id, filePath)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "file or session not found")
			return
		}
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{"path": filePath, "content": content})
}

func (b *Broker) handleAPIRevertSessionFile(w http.ResponseWriter, r *http.Request) {
	if auth.ViaMCPToken(r.Context()) {
		writeAPIError(w, http.StatusForbidden, "file reverts must be triggered from the Tether UI")
		return
	}
	u, _ := auth.UserFromContext(r.Context())
	id := r.PathValue("id")
	var body struct {
		Path  string `json:"path"`
		Force bool   `json:"force"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid json")
		return
	}
	res, err := b.RevertSessionFile(r.Context(), u.ID, id, body.Path, body.Force)
	if err != nil {
		switch {
		case errors.Is(err, ErrFileConflict):
			writeAPIJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "conflict": true})
		case errors.Is(err, store.ErrNotFound):
			writeAPIError(w, http.StatusNotFound, "baseline or session not found")
		default:
			writeAPIError(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"path":        res.Path,
		"action":      res.Action,
		"reverted_at": res.RevertedAt,
	})
}

func (b *Broker) handleAPITaskInput(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFromContext(r.Context())
	id := r.PathValue("id")
	taskID := r.PathValue("task_id")
	var body struct {
		Input string `json:"input"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid json")
		return
	}
	out, err := b.ControlTask(r.Context(), u.ID, id, taskID, "send_input", body.Input)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{"ok": true, "result": out})
}

func (b *Broker) handleAPITaskStop(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFromContext(r.Context())
	id := r.PathValue("id")
	taskID := r.PathValue("task_id")
	out, err := b.ControlTask(r.Context(), u.ID, id, taskID, "stop", "")
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{"ok": true, "result": out})
}

func (b *Broker) handleAPIWorkspaces(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFromContext(r.Context())
	ws, err := b.ListUserWorkspaces(u.ID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{"workspaces": ws})
}

func (b *Broker) handleAPICreateWorkspace(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFromContext(r.Context())
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	ws, err := b.CreateUserWorkspace(u.ID, body.Name)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			writeAPIError(w, http.StatusConflict, "a project with that name already exists")
			return
		}
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeAPIJSON(w, http.StatusCreated, ws)
}

func (b *Broker) handleAPICreateHostWorkspace(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFromContext(r.Context())
	hostID := r.PathValue("id")
	var body struct {
		Name string `json:"name"`
		Path string `json:"path"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	ws, err := b.CreateHostWorkspace(r.Context(), u.ID, hostID, body.Name, body.Path)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "host not found")
			return
		}
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeAPIJSON(w, http.StatusCreated, ws)
}

func (b *Broker) handleAPIRemoveHostWorkspace(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFromContext(r.Context())
	hostID := r.PathValue("id")
	wsPath := r.URL.Query().Get("path")
	if err := b.RemoveHostWorkspace(r.Context(), u.ID, hostID, wsPath); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "host not found")
			return
		}
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (b *Broker) handleAPIWorkspaceFiles(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFromContext(r.Context())
	name := r.PathValue("name")
	subPath := r.URL.Query().Get("path")
	entries, err := b.ListWorkspaceFiles(u.ID, name, subPath)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "workspace or directory not found")
			return
		}
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{"workspace": name, "path": subPath, "entries": entries})
}

func (b *Broker) handleAPIWorkspaceDownload(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFromContext(r.Context())
	name := r.PathValue("name")
	relPath := r.URL.Query().Get("path")
	if relPath == "" {
		b.writeWorkspaceZip(w, u.ID, name)
		return
	}
	f, info, cleanup, err := b.OpenWorkspaceFile(u.ID, name, relPath)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "file or workspace not found")
			return
		}
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	defer cleanup()
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filepath.Base(info.Name())))
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
}

// writeWorkspaceZip streams a whole workspace as a zip, skipping symlinks and other non-regular files.
func (b *Broker) writeWorkspaceZip(w http.ResponseWriter, userID, name string) {
	baseDir, err := b.workspaceBaseDir(userID, name)
	if err != nil {
		writeAPIError(w, http.StatusNotFound, "workspace not found")
		return
	}
	root, err := os.OpenRoot(baseDir)
	if err != nil {
		writeAPIError(w, http.StatusNotFound, "workspace not found")
		return
	}
	defer root.Close()
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name+".zip"))
	zw := zip.NewWriter(w)
	fsys := root.FS()
	_ = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		src, err := fsys.Open(p)
		if err != nil {
			return nil
		}
		defer src.Close()
		dst, err := zw.Create(p)
		if err != nil {
			return err
		}
		_, err = io.Copy(dst, src)
		return err
	})
	_ = zw.Close()
}

func (b *Broker) handleAPIDeleteWorkspace(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFromContext(r.Context())
	name := r.PathValue("name")
	if err := b.DeleteWorkspace(u.ID, name); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "workspace not found")
			return
		}
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": name})
}

func (b *Broker) handleAPIEventsStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	u, _ := auth.UserFromContext(r.Context())

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch, unsub := b.events.Subscribe(u.ID)
	defer unsub()

	rc := http.NewResponseController(w)
	writeFrame := func(format string, args ...any) error {
		_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if _, err := fmt.Fprintf(w, format, args...); err != nil {
			return err
		}
		flusher.Flush()
		return nil
	}

	// Send initial hello comment/event so clients immediately know SSE is open.
	if err := writeFrame("event: connected\ndata: {\"user_id\":%q}\n\n", u.ID); err != nil {
		return
	}

	heartbeat := time.NewTicker(25 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			if err := writeFrame(": ping\n\n"); err != nil {
				return
			}
		case ev := <-ch:
			data, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			if err := writeFrame("event: %s\ndata: %s\n\n", ev.Type, string(data)); err != nil {
				return
			}
		}
	}
}

func writeAPIJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAPIError(w http.ResponseWriter, status int, msg string) {
	writeAPIJSON(w, status, map[string]string{"error": msg})
}
