package main

import (
	"net/http"
	"net/http/httptest"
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
