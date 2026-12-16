package mcp_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Lenart12/tether-mcp/internal/auth"
	"github.com/Lenart12/tether-mcp/internal/broker"
	"github.com/Lenart12/tether-mcp/internal/hostagent"
	"github.com/Lenart12/tether-mcp/internal/mcp"
	"github.com/Lenart12/tether-mcp/internal/protocol"
	"github.com/Lenart12/tether-mcp/internal/store"
)

func TestStandaloneEndToEndOAuthAndMCP(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	wsDir := t.TempDir()
	helloPath := filepath.Join(wsDir, "hello.txt")
	if err := os.WriteFile(helloPath, []byte("hello from standalone\n"), 0o644); err != nil {
		t.Fatalf("write hello.txt: %v", err)
	}

	var mintedCode string
	authSrv, err := auth.NewServer(ctx, st, auth.Config{
		PublicURL:      "http://127.0.0.1:8787",
		StandaloneMode: true,
		OnLocalCode: func(code string, _ time.Time) {
			mintedCode = code
		},
	})
	if err != nil {
		t.Fatalf("auth.NewServer: %v", err)
	}

	owner, err := authSrv.EnsureLocalUser(ctx)
	if err != nil {
		t.Fatalf("EnsureLocalUser: %v", err)
	}

	brk := broker.New(st, nil, broker.Config{
		DefaultWorkspace: wsDir,
		Standalone:       true,
	})
	exec := hostagent.NewExecutor(nil)
	exec.SetPolicy(hostagent.HostPolicy{
		SecurityMode:     hostagent.SecurityModeJailed,
		AllowShell:       true,
		DefaultWorkspace: wsDir,
		WorkspaceRoots:   []string{wsDir},
	})
	if err := brk.Hosts().RegisterLocal(
		"host_local_1",
		owner.ID,
		"local-box",
		"linux",
		"amd64",
		wsDir,
		[]protocol.WorkspaceInfo{{Name: "proj", Path: wsDir, Persistent: true}},
		exec,
	); err != nil {
		t.Fatalf("RegisterLocal: %v", err)
	}

	// Verify ListTargets omits "sandbox" in standalone mode.
	targets, err := brk.ListTargets(ctx, owner.ID)
	if err != nil {
		t.Fatalf("ListTargets: %v", err)
	}
	if len(targets) != 1 || targets[0].ID != "host_local_1" {
		t.Fatalf("unexpected standalone targets: %+v", targets)
	}
	for _, tgt := range targets {
		if tgt.ID == "sandbox" || tgt.Kind == protocol.TargetSandbox {
			t.Fatalf("standalone ListTargets must not include sandbox: %+v", targets)
		}
	}

	// Verify InitWorkspace rejects "sandbox" in standalone mode.
	if _, err := brk.InitWorkspace(ctx, owner, "sandbox", "", "test", ""); err == nil {
		t.Fatal("expected InitWorkspace(target=sandbox) to fail in standalone mode")
	}

	mcpHandler := mcp.NewHandler(brk, "http://127.0.0.1:8787")
	mux := http.NewServeMux()
	authSrv.RegisterRoutes(mux)
	brk.RegisterAPIRoutes(mux, authSrv)
	mux.Handle("/mcp", authSrv.RequireAuth(mcpHandler))

	// 1. Dynamic client registration (RFC 7591).
	regBody := `{"client_name":"Test MCP Client","redirect_uris":["http://127.0.0.1:9999/cb"]}`
	regReq := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(regBody))
	regReq.Header.Set("Content-Type", "application/json")
	regReq.RemoteAddr = "127.0.0.1:40000"
	regRec := httptest.NewRecorder()
	mux.ServeHTTP(regRec, regReq)
	if regRec.Code != http.StatusCreated {
		t.Fatalf("POST /oauth/register = %d: %s", regRec.Code, regRec.Body.String())
	}
	var regResp struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(regRec.Body.Bytes(), &regResp); err != nil || regResp.ClientID == "" {
		t.Fatalf("decode register resp: %v (%s)", err, regRec.Body.String())
	}

	// 2. Start OAuth 2.1 + PKCE /oauth/authorize without session -> renders local code form.
	codeVerifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk1234567890"
	sum := sha256.Sum256([]byte(codeVerifier))
	codeChallenge := base64.RawURLEncoding.EncodeToString(sum[:])

	authURL := "/oauth/authorize?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {regResp.ClientID},
		"redirect_uri":          {"http://127.0.0.1:9999/cb"},
		"scope":                 {"mcp"},
		"state":                 {"client-state-123"},
		"code_challenge":        {codeChallenge},
		"code_challenge_method": {"S256"},
	}.Encode()
	authReq := httptest.NewRequest(http.MethodGet, authURL, nil)
	authRec := httptest.NewRecorder()
	mux.ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusOK {
		t.Fatalf("GET /oauth/authorize = %d: %s", authRec.Code, authRec.Body.String())
	}
	if mintedCode == "" {
		t.Fatal("expected local approval code to be minted")
	}
	localCSRFCookie := findHTTPCookie(authRec.Result().Cookies(), "tether_local_csrf")
	if localCSRFCookie == nil {
		t.Fatal("missing tether_local_csrf cookie")
	}
	localCSRF := extractFormInput(authRec.Body.String(), "csrf_token")
	internalState := extractFormInput(authRec.Body.String(), "state")

	// 3. Submit POST /auth/local with approval code -> sets tether_session & renders consent form.
	localForm := url.Values{
		"code":       {mintedCode},
		"csrf_token": {localCSRF},
		"state":      {internalState},
	}
	localReq := httptest.NewRequest(http.MethodPost, "/auth/local", strings.NewReader(localForm.Encode()))
	localReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	localReq.RemoteAddr = "127.0.0.1:40000"
	localReq.AddCookie(localCSRFCookie)
	localRec := httptest.NewRecorder()
	mux.ServeHTTP(localRec, localReq)
	if localRec.Code != http.StatusOK {
		t.Fatalf("POST /auth/local = %d: %s", localRec.Code, localRec.Body.String())
	}
	sessCookie := findHTTPCookie(localRec.Result().Cookies(), "tether_session")
	if sessCookie == nil || sessCookie.Value == "" {
		t.Fatal("missing tether_session cookie")
	}

	// Verify GET /api/me reports standalone: true with the new session cookie.
	meReq := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	meReq.AddCookie(sessCookie)
	meRec := httptest.NewRecorder()
	mux.ServeHTTP(meRec, meReq)
	if meRec.Code != http.StatusOK {
		t.Fatalf("GET /api/me = %d: %s", meRec.Code, meRec.Body.String())
	}
	var meResp map[string]any
	if err := json.Unmarshal(meRec.Body.Bytes(), &meResp); err != nil {
		t.Fatalf("decode /api/me: %v", err)
	}
	if meResp["standalone"] != true {
		t.Fatalf("expected /api/me standalone=true, got %v", meResp["standalone"])
	}

	// 4. Submit POST /oauth/consent -> redirects with authorization code.
	consentCookie := findHTTPCookie(localRec.Result().Cookies(), "tether_oauth_consent")
	if consentCookie == nil {
		t.Fatal("missing tether_oauth_consent cookie")
	}
	consentToken := extractFormInput(localRec.Body.String(), "consent_token")
	consentCSRF := extractFormInput(localRec.Body.String(), "csrf_token")

	consentForm := url.Values{
		"consent_token": {consentToken},
		"csrf_token":    {consentCSRF},
		"action":        {"approve"},
	}
	consentReq := httptest.NewRequest(http.MethodPost, "/oauth/consent", strings.NewReader(consentForm.Encode()))
	consentReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	consentReq.AddCookie(consentCookie)
	consentRec := httptest.NewRecorder()
	mux.ServeHTTP(consentRec, consentReq)
	if consentRec.Code != http.StatusFound {
		t.Fatalf("POST /oauth/consent = %d: %s", consentRec.Code, consentRec.Body.String())
	}
	redirURL, err := url.Parse(consentRec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse consent redirect: %v", err)
	}
	authCode := redirURL.Query().Get("code")
	if authCode == "" {
		t.Fatalf("missing auth code in redirect: %s", redirURL)
	}
	if redirURL.Query().Get("state") != "client-state-123" {
		t.Fatalf("unexpected client state: %s", redirURL.Query().Get("state"))
	}

	// 5. Exchange code at POST /oauth/token with PKCE code_verifier.
	tokForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {authCode},
		"client_id":     {regResp.ClientID},
		"redirect_uri":  {"http://127.0.0.1:9999/cb"},
		"code_verifier": {codeVerifier},
	}
	tokReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(tokForm.Encode()))
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokRec := httptest.NewRecorder()
	mux.ServeHTTP(tokRec, tokReq)
	if tokRec.Code != http.StatusOK {
		t.Fatalf("POST /oauth/token = %d: %s", tokRec.Code, tokRec.Body.String())
	}
	var tokResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(tokRec.Body.Bytes(), &tokResp); err != nil || tokResp.AccessToken == "" {
		t.Fatalf("decode token resp: %v (%s)", err, tokRec.Body.String())
	}

	// 6. Call POST /mcp init_workspace + view_file using Bearer access_token against the RegisterLocal executor.
	initText := callMCPTool(t, mux, tokResp.AccessToken, 1, "init_workspace", map[string]any{
		"target":    "host_local_1",
		"workspace": wsDir,
		"title":     "Standalone test",
	})
	var snap protocol.WorkspaceSnapshot
	if err := json.Unmarshal([]byte(initText), &snap); err != nil || snap.SessionID == "" {
		t.Fatalf("decode init_workspace snapshot: %v (text=%s)", err, initText)
	}

	viewText := callMCPTool(t, mux, tokResp.AccessToken, 2, "view_file", map[string]any{
		"session_id": snap.SessionID,
		"path":       "hello.txt",
	})
	if !strings.Contains(viewText, "hello from standalone") {
		t.Fatalf("view_file output missing expected content: %s", viewText)
	}
}

func callMCPTool(t *testing.T, h http.Handler, bearer string, id int, tool string, args map[string]any) string {
	t.Helper()
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      tool,
			"arguments": args,
		},
	}
	raw, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /mcp %s = %d: %s", tool, rec.Code, rec.Body.String())
	}
	var rpcResp struct {
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rpcResp); err != nil {
		t.Fatalf("decode MCP response for %s: %v (%s)", tool, err, rec.Body.String())
	}
	if rpcResp.Error != nil {
		t.Fatalf("MCP JSON-RPC error for %s: %s", tool, rpcResp.Error.Message)
	}
	if rpcResp.Result.IsError {
		t.Fatalf("MCP tool error for %s: %+v", tool, rpcResp.Result.Content)
	}
	if len(rpcResp.Result.Content) == 0 {
		t.Fatalf("empty MCP content for %s", tool)
	}
	return rpcResp.Result.Content[0].Text
}

func findHTTPCookie(cookies []*http.Cookie, name string) *http.Cookie {
	for _, c := range cookies {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func extractFormInput(htmlBody, fieldName string) string {
	re := regexp.MustCompile(`name="` + regexp.QuoteMeta(fieldName) + `" value="([^"]*)"`)
	m := re.FindStringSubmatch(htmlBody)
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

func TestStandaloneProjectListFollowsCreateAndRemove(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	authSrv, err := auth.NewServer(ctx, st, auth.Config{PublicURL: "http://127.0.0.1:8787", StandaloneMode: true})
	if err != nil {
		t.Fatalf("auth.NewServer: %v", err)
	}
	owner, err := authSrv.EnsureLocalUser(ctx)
	if err != nil {
		t.Fatalf("EnsureLocalUser: %v", err)
	}

	home := t.TempDir()
	brk := broker.New(st, nil, broker.Config{DefaultWorkspace: home, Standalone: true})
	exec := hostagent.NewExecutor(nil)
	exec.SetHomeDir(home)
	exec.SetPolicy(hostagent.HostPolicy{SecurityMode: hostagent.SecurityModeFull, AllowShell: true, HomeDir: home, WorkspaceRoots: []string{home}, DefaultWorkspace: home})
	if err := brk.Hosts().RegisterLocal("host_local_1", owner.ID, "local-box", "linux", "amd64", home, exec.ListWorkspaces(), exec); err != nil {
		t.Fatalf("RegisterLocal: %v", err)
	}

	listed := func(path string) bool {
		targets, err := brk.ListTargets(ctx, owner.ID)
		if err != nil {
			t.Fatalf("ListTargets: %v", err)
		}
		for _, w := range targets[0].Workspaces {
			if w.Path == path {
				return true
			}
		}
		return false
	}

	proj := filepath.Join(t.TempDir(), "ribica")
	if _, err := brk.CreateHostWorkspace(ctx, owner.ID, "host_local_1", "", proj); err != nil {
		t.Fatalf("CreateHostWorkspace: %v", err)
	}
	if !listed(proj) {
		t.Fatalf("expected %s to be listed after create", proj)
	}
	if err := brk.RemoveHostWorkspace(ctx, owner.ID, "host_local_1", proj); err != nil {
		t.Fatalf("RemoveHostWorkspace: %v", err)
	}
	if listed(proj) {
		t.Fatalf("expected %s to be gone after remove", proj)
	}
}
