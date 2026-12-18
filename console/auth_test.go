package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sergeymakinen/go-crypt/sha256"
	"github.com/sergeymakinen/go-crypt/sha512"
)

func TestSystemHashes(t *testing.T) {
	const password = "temp login for test"
	for _, generate := range []func(string, uint32) (string, error){sha256.NewHash, sha512.NewHash} {
		hash, err := generate(password, 5000)
		if err != nil {
			t.Fatal(err)
		}
		if !validPassword(hash, password) || validPassword(hash, "different") {
			t.Fatal("system password validation failed")
		}
	}
	for _, locked := range []string{"", "!", "*", "!locked"} {
		if validPassword(locked, "") {
			t.Fatal("unconfigured account accepted")
		}
	}
}

func TestSession(t *testing.T) {
	rec := httptest.NewRecorder()
	setCookie(rec, "value", 3600)
	c := rec.Result().Cookies()[0]
	if !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" {
		t.Fatal("insecure cookie")
	}
	r := httptest.NewRequest("GET", "https://example.invalid/status", nil)
	r.AddCookie(c)
	a := auth{sessions: map[string]session{"value": {"hash", time.Now().Add(time.Hour)}}}
	if !a.authorized(r, "hash", false) || a.authorized(r, "changed", false) || a.authorized(r, "hash", false) {
		t.Fatal("password change must invalidate session")
	}
	a.sessions["value"] = session{"hash", time.Now().Add(-time.Second)}
	if a.authorized(r, "hash", false) {
		t.Fatal("expired session accepted")
	}
}

func TestOrigin(t *testing.T) {
	for _, origin := range []string{"", "null", "https://unrelated.invalid"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "https://10.0.3.15/setup", nil)
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		handler("10.0.3.15").ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Fatal("unexpected origin accepted")
		}
	}
}

func TestPersistentSlidingSession(t *testing.T) {
	sessPath := filepath.Join(t.TempDir(), "sessions.json")
	shadowFile := filepath.Join(t.TempDir(), "shadow")
	hash, err := sha512.NewHash("my-strong-lan-pass", 5000)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shadowFile, []byte("root:"+hash+":0:0:99999:7:::\n"), 0600); err != nil {
		t.Fatal(err)
	}
	origShadow := shadowPath
	shadowPath = shadowFile
	t.Cleanup(func() { shadowPath = origShadow })

	a1 := auth{sessionFile: sessPath}
	rec := httptest.NewRecorder()
	a1.login(t.Context(), rec, credentials{Username: "root", Password: "my-strong-lan-pass"}, false)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("login failed: %d %s", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].MaxAge < int((29*24*time.Hour).Seconds()) {
		t.Fatalf("expected 30d persistent cookie, got %+v", cookies)
	}
	c := cookies[0]

	// New auth instance simulating process restart must accept persisted cookie.
	a2 := auth{sessionFile: sessPath}
	req := httptest.NewRequest("GET", "https://192.0.2.1/status", nil)
	req.AddCookie(c)
	w2 := httptest.NewRecorder()
	if !a2.authorizedWithRenew(w2, req, hash, false) {
		t.Fatal("persisted session rejected after restart")
	}

	// Simulate nearing renewal threshold (remaining < ttl - renewWindow): must extend & refresh Set-Cookie.
	a2.mu.Lock()
	s := a2.sessions[c.Value]
	s.Expires = time.Now().Add(ttl - 48*time.Hour)
	a2.sessions[c.Value] = s
	a2.mu.Unlock()
	w3 := httptest.NewRecorder()
	if !a2.authorizedWithRenew(w3, req, hash, false) {
		t.Fatal("session rejected during sliding renewal")
	}
	if len(w3.Result().Cookies()) != 1 {
		t.Fatalf("expected refreshed Set-Cookie on sliding renewal, got %+v", w3.Result().Cookies())
	}

	// Logout must delete session from disk so another restart rejects it.
	if a2.authorizedWithRenew(httptest.NewRecorder(), req, hash, true) {
		t.Fatal("logout must return false")
	}
	a3 := auth{sessionFile: sessPath}
	if a3.authorized(req, hash, false) {
		t.Fatal("logged-out session accepted after restart")
	}
}
