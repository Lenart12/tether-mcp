package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Lenart12/tether-mcp/internal/store"
)

func TestStandaloneGoogleOIDCRequiresAllowedEmails(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	_, err = NewServer(context.Background(), st, Config{
		PublicURL:          "http://127.0.0.1:8787",
		GoogleClientID:     "client-id",
		GoogleClientSecret: "client-secret",
		StandaloneMode:     true,
	})
	if err == nil {
		t.Fatal("expected error when StandaloneMode=true with Google OIDC and empty AllowedEmails")
	}

	srv, err := NewServer(context.Background(), st, Config{
		PublicURL:          "http://127.0.0.1:8787",
		GoogleClientID:     "client-id",
		GoogleClientSecret: "client-secret",
		AllowedEmails:      []string{"owner@example.com"},
		StandaloneMode:     true,
	})
	if err != nil {
		t.Fatalf("expected success with AllowedEmails set, got: %v", err)
	}
	if srv.LocalAuthEnabled() {
		t.Fatal("expected LocalAuthEnabled=false when Google OIDC is configured")
	}
}

func TestStandaloneLocalApprovalCodeFlow(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	var mintedCode string
	srv, err := NewServer(context.Background(), st, Config{
		PublicURL:      "http://127.0.0.1:8787",
		StandaloneMode: true,
		OnLocalCode: func(code string, expiresAt time.Time) {
			mintedCode = code
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if !srv.LocalAuthEnabled() {
		t.Fatal("expected LocalAuthEnabled=true")
	}

	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)

	// 1. Hit /login without session -> renders approval code form and mints XXXX-XXXX code.
	req := httptest.NewRequest(http.MethodGet, "/login?next=/dashboard", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /login status = %d, want 200", rec.Code)
	}
	if !regexp.MustCompile(`^[A-Z0-9]{4}-[A-Z0-9]{4}$`).MatchString(mintedCode) {
		t.Fatalf("unexpected minted local code format: %q", mintedCode)
	}

	csrfCookie := findCookie(rec.Result().Cookies(), localCSRFCookieName)
	if csrfCookie == nil || csrfCookie.Value == "" {
		t.Fatal("missing local CSRF cookie")
	}
	csrfField := extractInputValue(rec.Body.String(), "csrf_token")
	if csrfField != csrfCookie.Value {
		t.Fatalf("csrf mismatch: form=%q cookie=%q", csrfField, csrfCookie.Value)
	}

	// 2. Wrong code returns 401 and does not set session cookie.
	badForm := url.Values{
		"code":       {"ZZZZ-ZZZZ"},
		"csrf_token": {csrfField},
		"next":       {"/dashboard"},
	}
	badReq := httptest.NewRequest(http.MethodPost, "/auth/local", strings.NewReader(badForm.Encode()))
	badReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badReq.RemoteAddr = "127.0.0.1:12345"
	badReq.AddCookie(csrfCookie)
	badRec := httptest.NewRecorder()
	mux.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("POST /auth/local with wrong code = %d, want 401", badRec.Code)
	}
	if findCookie(badRec.Result().Cookies(), sessionCookieName) != nil {
		t.Fatal("session cookie must not be set on invalid code")
	}

	// Refresh CSRF cookie/token from the 401 response for retry.
	csrfCookie2 := findCookie(badRec.Result().Cookies(), localCSRFCookieName)
	csrfField2 := extractInputValue(badRec.Body.String(), "csrf_token")

	// 3. Correct code succeeds, sets tether_session cookie, and redirects to /dashboard.
	goodForm := url.Values{
		"code":       {strings.ToLower(mintedCode)},
		"csrf_token": {csrfField2},
		"next":       {"/dashboard"},
	}
	goodReq := httptest.NewRequest(http.MethodPost, "/auth/local", strings.NewReader(goodForm.Encode()))
	goodReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	goodReq.RemoteAddr = "127.0.0.1:12345"
	goodReq.AddCookie(csrfCookie2)
	goodRec := httptest.NewRecorder()
	mux.ServeHTTP(goodRec, goodReq)
	if goodRec.Code != http.StatusFound {
		t.Fatalf("POST /auth/local valid code status = %d, want 302 (body=%s)", goodRec.Code, goodRec.Body.String())
	}
	if loc := goodRec.Header().Get("Location"); loc != "/dashboard" {
		t.Fatalf("Location = %q, want /dashboard", loc)
	}
	sessCookie := findCookie(goodRec.Result().Cookies(), sessionCookieName)
	if sessCookie == nil || sessCookie.Value == "" {
		t.Fatal("missing tether_session cookie after valid local code")
	}

	// 4. Reusing the same single-use code fails.
	if srv.verifyAndConsumeLocalCode(mintedCode) {
		t.Fatal("expected single-use local code to be rejected on second use")
	}
}

func findCookie(cookies []*http.Cookie, name string) *http.Cookie {
	for _, c := range cookies {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func extractInputValue(htmlBody, fieldName string) string {
	re := regexp.MustCompile(`name="` + regexp.QuoteMeta(fieldName) + `" value="([^"]*)"`)
	m := re.FindStringSubmatch(htmlBody)
	if len(m) < 2 {
		return ""
	}
	return m[1]
}
