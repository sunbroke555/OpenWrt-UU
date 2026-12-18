package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type testGames struct {
	state             gameState
	calls             []gameCommand
	fail, unconfirmed bool
}

func (g *testGames) State(context.Context) (gameState, error) { return g.state, nil }
func (g *testGames) Apply(_ context.Context, c gameCommand) error {
	g.calls = append(g.calls, c)
	if g.fail {
		return errors.New("provider failure details")
	}
	if !g.unconfirmed {
		for i, d := range g.state.Devices {
			if d.ID == c.Device {
				g.state.Devices[i].Active = c.Route
				g.state.Devices[i].Revision += "x"
			}
		}
	}
	return nil
}

func TestDeviceControl(t *testing.T) {
	tests := []struct {
		name, id, revision, action, route string
		limit, status                     int
	}{
		{"start", "B", "1", "start", "b1", 2, 200},
		{"switch at limit", "A", "1", "switch", "a2", 1, 200},
		{"stop only A", "A", "1", "stop", "", 2, 200},
		{"cannot restart for switch", "A", "1", "start", "a2", 2, 409},
		{"inactive", "B", "1", "stop", "", 2, 409},
		{"stop with route", "A", "1", "stop", "a2", 2, 409},
		{"limit", "B", "1", "start", "b1", 1, 409},
		{"wrong device catalog", "B", "1", "start", "a1", 2, 409},
		{"stale selection", "B", "0", "start", "b1", 2, 409},
		{"offline", "C", "1", "start", "c1", 2, 409},
		{"unknown device", "X", "1", "start", "a1", 2, 409},
		{"unsupported action", "B", "1", "restart", "b1", 2, 409},
		{"unconfirmed", "B", "1", "start", "b1", 2, 502},
		{"failure", "B", "1", "start", "b1", 2, 502},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := &testGames{state: gameState{Limit: tc.limit, Devices: []gameDevice{
				{ID: "A", Online: true, Revision: "1", Active: "a1", Routes: []gameRoute{{ID: "a1"}, {ID: "a2"}}},
				{ID: "B", Online: true, Revision: "1", Routes: []gameRoute{{ID: "b1"}}},
				{ID: "C", Online: false, Revision: "1", Routes: []gameRoute{{ID: "c1"}}},
			}}, fail: tc.name == "failure", unconfirmed: tc.name == "unconfirmed"}
			a := auth{controller: g}
			c := gameCommand{Device: tc.id, Revision: tc.revision, Action: tc.action, Route: tc.route}
			b, _ := json.Marshal(c)
			rec := httptest.NewRecorder()
			a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-control", strings.NewReader(string(b))))
			if rec.Code != tc.status || strings.Contains(rec.Body.String(), "provider failure details") {
				t.Fatal(rec.Code, rec.Body.String())
			}
			if tc.status == 409 {
				if len(g.calls) != 0 {
					t.Fatal(g.calls)
				}
			} else if len(g.calls) != 1 || g.calls[0] != c {
				t.Fatal(g.calls)
			}
			if tc.id != "A" && g.state.Devices[0].Active != "a1" || tc.id != "B" && g.state.Devices[1].Active != "" {
				t.Fatal("unrelated device changed")
			}
		})
	}
}

func TestGameControlUnavailable(t *testing.T) {
	a := auth{}
	for _, path := range []string{"/games", "/game-control"} {
		rec := httptest.NewRecorder()
		a.manage(t.Context(), rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != 503 {
			t.Fatal(rec.Code)
		}
	}
	a.controller = &testGames{}
	for _, input := range []string{"", "{}{}", "{\"global\":true}", strings.Repeat("x", 5000)} {
		rec := httptest.NewRecorder()
		a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-control", strings.NewReader(input)))
		if rec.Code != 400 {
			t.Fatal(rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodGet, "/games", nil))
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "mockDevice") {
		t.Fatal("unexpected preview transport")
	}
}

func TestUnauthenticatedGamesRedirect(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "shadow")
	if err := os.WriteFile(tmp, []byte("root:$6$test:0:0:99999:7:::\n"), 0600); err != nil {
		t.Fatal(err)
	}
	orig := shadowPath
	shadowPath = tmp
	t.Cleanup(func() { shadowPath = orig })

	h := handler("192.0.2.1")
	req := httptest.NewRequest(http.MethodGet, "https://192.0.2.1/games", nil)
	req.Host = "192.0.2.1"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/?next=/games" {
		t.Fatalf("expected 303 redirect to /?next=/games, got %d %q", rec.Code, rec.Header().Get("Location"))
	}

	req2 := httptest.NewRequest(http.MethodGet, "https://192.0.2.1/game-control", nil)
	req2.Host = "192.0.2.1"
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated /game-control, got %d", rec2.Code)
	}
}

func TestHTTPRedirectHandler(t *testing.T) {
	h := httpRedirectHandler("192.0.2.1")
	cases := []struct {
		name, host, url string
		wantCode        int
		wantLoc         string
	}{
		{"root", "192.0.2.1", "http://192.0.2.1/", http.StatusMovedPermanently, "https://192.0.2.1/"},
		{"explicit port 80", "192.0.2.1:80", "http://192.0.2.1:80/games", http.StatusMovedPermanently, "https://192.0.2.1/games"},
		{"with query", "192.0.2.1", "http://192.0.2.1/?next=%2Fgames", http.StatusMovedPermanently, "https://192.0.2.1/?next=%2Fgames"},
		{"double slash path", "192.0.2.1", "http://192.0.2.1//evil.com/x", http.StatusMovedPermanently, "https://192.0.2.1/evil.com/x"},
		{"foreign host rejected", "evil.example", "http://evil.example/", http.StatusForbidden, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.url, nil)
			req.Host = tc.host
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("got status %d, want %d", rec.Code, tc.wantCode)
			}
			if tc.wantLoc != "" && rec.Header().Get("Location") != tc.wantLoc {
				t.Fatalf("got Location %q, want %q", rec.Header().Get("Location"), tc.wantLoc)
			}
		})
	}
}

func TestGzipCompression(t *testing.T) {
	h := handler("192.0.2.1")

	// With Accept-Encoding: gzip -> compressed HTML with Vary header
	req := httptest.NewRequest(http.MethodGet, "https://192.0.2.1/", nil)
	req.Host = "192.0.2.1"
	req.Header.Set("Accept-Encoding", "gzip, deflate")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if rec.Header().Get("Content-Encoding") != "gzip" || !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("expected gzip headers, got %v", rec.Header())
	}
	gr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("invalid gzip body: %v", err)
	}
	plain, err := io.ReadAll(gr)
	_ = gr.Close()
	if err != nil || len(plain) != len(page) || rec.Body.Len() >= len(plain)/2 {
		t.Fatalf("unexpected gzip result: err=%v plain=%d compressed=%d", err, len(plain), rec.Body.Len())
	}

	// Without Accept-Encoding -> uncompressed plain response (smoke.py compatibility)
	reqPlain := httptest.NewRequest(http.MethodGet, "https://192.0.2.1/", nil)
	reqPlain.Host = "192.0.2.1"
	recPlain := httptest.NewRecorder()
	h.ServeHTTP(recPlain, reqPlain)
	if recPlain.Header().Get("Content-Encoding") != "" || recPlain.Body.Len() != len(page) {
		t.Fatalf("expected plain body, got enc=%q len=%d", recPlain.Header().Get("Content-Encoding"), recPlain.Body.Len())
	}
}
