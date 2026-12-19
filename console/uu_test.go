package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestUUControllerFlow(t *testing.T) {
	var mu sync.Mutex
	acced := false
	accPolls := 0
	gameID := "g1"
	zoneID := "z1"
	serverID := "s1"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/routers/":
			json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"routers": []map[string]any{
					{"sn": "aa:bb:cc:dd:ee:ff.1234", "type": "openwrt", "active": true},
				},
			})
		case "/api/sess":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "sess": "sess-uuid-1"})
		case "/api/login-uu-sess":
			if r.Header.Get("sess") != "sess-uuid-1" {
				http.Error(w, "missing sess", 401)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		case "/api/userinfo":
			json.NewEncoder(w).Encode(map[string]any{
				"status":         "ok",
				"vip":            "yes",
				"expire_time":    1817263343000.0,
				"remain_seconds": 19775441,
				"max_devices":    2,
				"max_routers":    4,
				"nickname":       "player",
			})
		case "/api/devices/":
			accStatus := "idle"
			if acced {
				accStatus = "acced"
			}
			json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"online": true,
				"devices": []map[string]any{{
					"acc_status": accStatus,
					"name":       "Switch",
					"deviceinfo": map[string]any{
						"hostname": "Switch (192.168.0.158)",
						"ip":       "192.168.0.158",
						"mac":      "78:81:8c:da:0b:b0",
						"type":     "switch",
						"acced":    acced,
						"acc_id":   "acc-1",
					},
				}},
				"game_mode_setting": map[string]any{
					"device_setting": map[string]any{
						"switch-78:81:8c:da:0b:b0": map[string]any{
							"acc_mode":  "game",
							"game_id":   gameID,
							"zone_id":   zoneID,
							"server_id": serverID,
						},
					},
				},
			})
		case "/api/gamelist":
			json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"gamelist": map[string]any{
					"switch": map[string]any{
						"S": []map[string]any{{"game_id": "g1", "game_name": "Splatoon"}},
					},
				},
				"zonelist": map[string]any{
					"g1": []map[string]any{
						{"zone_id": "z1", "zone_name": "日本"},
						{"zone_id": "z2", "zone_name": "智能匹配"},
					},
				},
				"serverlist": map[string]any{
					"z1": []map[string]any{{"server_id": "s1", "server_name": "所有服务器"}},
					"z2": []map[string]any{{"server_id": "s2", "server_name": "东京"}},
				},
			})
		case "/api/acc-mode-setting":
			var body struct {
				GameModeSetting []struct {
					GameID     string `json:"game_id"`
					ZoneID     string `json:"zone_id"`
					ServerID   string `json:"server_id"`
					ZoneAuto   bool   `json:"zone_auto"`
					ServerAuto bool   `json:"server_auto"`
				} `json:"game_mode_setting"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			s := body.GameModeSetting[0]
			gameID, zoneID, serverID = s.GameID, s.ZoneID, s.ServerID
			if zoneID == "z1" && !s.ServerAuto {
				t.Errorf("expected server_auto=true for 所有服务器")
			}
			if zoneID == "z2" && !s.ZoneAuto {
				t.Errorf("expected zone_auto=true for 智能匹配")
			}
			w.WriteHeader(200)
		case "/api/acc":
			accPolls++
			if accPolls == 1 {
				json.NewEncoder(w).Encode(map[string]any{"status": "stopping"})
				return
			}
			acced = true
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		case "/api/stop-acc":
			acced = false
			w.WriteHeader(200)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u := newUUController()
	u.baseURL = srv.URL
	u.configPath = filepath.Join(t.TempDir(), "uu-account.json")
	u.lanMAC = func() string { return "aa:bb:cc:dd:ee:ff" }

	// Unconfigured returns NeedsAuth=true
	st, err := u.State(t.Context())
	if err != nil || !st.NeedsAuth {
		t.Fatalf("expected NeedsAuth, got %+v, err=%v", st, err)
	}

	// Configure via /game-account
	a := auth{controller: u}
	rec := httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-account", strings.NewReader(`{"sessId":"1234567890abcdef"}`)))
	if rec.Code != 200 {
		t.Fatalf("configure failed: %d %s", rec.Code, rec.Body.String())
	}
	var got gameState
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.NeedsAuth || got.Membership == nil || !got.Membership.Active || got.Limit != 2 || len(got.Devices) != 1 || len(got.Devices[0].Routes) != 2 {
		t.Fatalf("unexpected state: %+v", got)
	}

	// Start acceleration via /game-control
	dev := got.Devices[0]
	cmdBody, _ := json.Marshal(gameCommand{Device: dev.ID, Revision: dev.Revision, Action: "start", Route: "g1|z1|s1"})
	rec = httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-control", strings.NewReader(string(cmdBody))))
	if rec.Code != 200 {
		t.Fatalf("start failed: %d %s", rec.Code, rec.Body.String())
	}
	json.Unmarshal(rec.Body.Bytes(), &got)
	if got.Devices[0].Active != "g1|z1|s1" {
		t.Fatalf("expected active g1|z1|s1, got %q", got.Devices[0].Active)
	}

	// Switch region/server
	dev = got.Devices[0]
	cmdBody, _ = json.Marshal(gameCommand{Device: dev.ID, Revision: dev.Revision, Action: "switch", Route: "g1|z2|s2"})
	rec = httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-control", strings.NewReader(string(cmdBody))))
	if rec.Code != 200 {
		t.Fatalf("switch failed: %d %s", rec.Code, rec.Body.String())
	}
	json.Unmarshal(rec.Body.Bytes(), &got)
	if got.Devices[0].Active != "g1|z2|s2" {
		t.Fatalf("expected active g1|z2|s2, got %q", got.Devices[0].Active)
	}

	// Stop acceleration
	dev = got.Devices[0]
	cmdBody, _ = json.Marshal(gameCommand{Device: dev.ID, Revision: dev.Revision, Action: "stop"})
	rec = httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-control", strings.NewReader(string(cmdBody))))
	if rec.Code != 200 {
		t.Fatalf("stop failed: %d %s", rec.Code, rec.Body.String())
	}
	json.Unmarshal(rec.Body.Bytes(), &got)
	if got.Devices[0].Active != "" {
		t.Fatalf("expected idle, got %q", got.Devices[0].Active)
	}
}

func TestUUCryptoAndSMSLoginFlow(t *testing.T) {
	// Verify signing matches captured official client vector
	if got := uuSign("", "1797487811", ""); got != "D7E5EDAF17E48791D1AC1A5249F5B9C9" {
		t.Fatalf("unexpected sign: %s", got)
	}
	if got := uuOffsetDeviceID("09azAZ"); got != "21cbCB" {
		t.Fatalf("unexpected offset device id: %s", got)
	}
	enc, err := uuEncryptBody([]byte(`{"hello":"world"}`), "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	dec, err := uuDecryptBody(enc, "0123456789abcdef")
	if err != nil || string(dec) != `{"hello":"world"}` {
		t.Fatalf("round-trip failed: %q err=%v", dec, err)
	}

	// Reverse Caesar +2 for test server to recover deviceID from EAD header
	unoffset := func(s string) string {
		out := make([]byte, len(s))
		for i := range len(s) {
			c := s[i]
			switch {
			case c >= 'a' && c <= 'z':
				c = 'a' + (c-'a'+24)%26
			case c >= 'A' && c <= 'Z':
				c = 'A' + (c-'A'+24)%26
			case c >= '0' && c <= '9':
				c = '0' + (c-'0'+8)%10
			}
			out[i] = c
		}
		return string(out)
	}

	const issuedSess = "smsSess123456789"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app/auth":
			if r.Header.Get("AppVersion") != "651" || r.Header.Get("AppVersionCode") != "6.6.1" {
				t.Errorf("unexpected version headers: %s / %s", r.Header.Get("AppVersion"), r.Header.Get("AppVersionCode"))
			}
			devID := unoffset(r.Header.Get("EAD"))
			if r.Header.Get("Sign") != uuSign("", r.Header.Get("Seed"), "") {
				http.Error(w, "bad sign", 400)
				return
			}
			encResp, _ := uuEncryptBody([]byte(`{"status":"ok","session_id":"`+issuedSess+`"}`), devID)
			w.Header().Set("Ntes-UU", issuedSess)
			w.Header().Set("Encryption", "True")
			w.Write([]byte(encResp))
		case "/app/code":
			if r.Header.Get("Ntes-UU") != issuedSess {
				http.Error(w, "missing sess", 401)
				return
			}
			devID := unoffset(r.Header.Get("EAD"))
			var raw strings.Builder
			buf := make([]byte, 4096)
			n, _ := r.Body.Read(buf)
			raw.Write(buf[:n])
			plain, err := uuDecryptBody(raw.String(), devID)
			if err != nil {
				http.Error(w, "decrypt failed", 400)
				return
			}
			if r.Header.Get("Sign") != uuSign("", r.Header.Get("Seed"), string(plain)) {
				http.Error(w, "bad body sign", 400)
				return
			}
			var body map[string]any
			json.Unmarshal(plain, &body)
			if body["mobile"] != "13800138000" || body["country_code"] != "86" {
				http.Error(w, "bad phone", 400)
				return
			}
			encResp, _ := uuEncryptBody([]byte(`{"status":"ok","message":"ok"}`), devID)
			w.Header().Set("Encryption", "True")
			w.Write([]byte(encResp))
		case "/app/account/login":
			if r.Header.Get("Ntes-UU") != issuedSess {
				http.Error(w, "missing sess", 401)
				return
			}
			devID := unoffset(r.Header.Get("EAD"))
			buf := make([]byte, 4096)
			n, _ := r.Body.Read(buf)
			plain, err := uuDecryptBody(string(buf[:n]), devID)
			if err != nil || r.Header.Get("Sign") != uuSign("", r.Header.Get("Seed"), string(plain)) {
				http.Error(w, "bad login req", 400)
				return
			}
			var body map[string]any
			json.Unmarshal(plain, &body)
			if body["code"] != "123456" {
				encResp, _ := uuEncryptBody([]byte(`{"status":"error","message":"验证码错误"}`), devID)
				w.Header().Set("Encryption", "True")
				w.Write([]byte(encResp))
				return
			}
			encResp, _ := uuEncryptBody([]byte(`{"status":"ok","message":"ok"}`), devID)
			w.Header().Set("Encryption", "True")
			w.Write([]byte(encResp))
		case "/api/routers/":
			json.NewEncoder(w).Encode(map[string]any{
				"status":  "ok",
				"routers": []map[string]any{{"sn": "aa:bb:cc:dd:ee:ff.1234", "type": "openwrt", "active": true}},
			})
		case "/api/sess":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "sess": "sess-uuid-sms"})
		case "/api/login-uu-sess":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		case "/api/userinfo":
			json.NewEncoder(w).Encode(map[string]any{
				"status": "ok", "vip": "yes", "remain_seconds": 86400, "max_devices": 2, "nickname": "sms-user",
			})
		case "/api/devices/":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "online": true, "devices": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u := newUUController()
	u.baseURL = srv.URL
	u.configPath = filepath.Join(t.TempDir(), "uu-account.json")
	u.lanMAC = func() string { return "aa:bb:cc:dd:ee:ff" }
	a := auth{controller: u}

	// 1. Send SMS code
	rec := httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-account", strings.NewReader(`{"action":"send-code","countryCode":"+86","mobile":"13800138000"}`)))
	if rec.Code != 200 {
		t.Fatalf("send-code failed: %d %s", rec.Code, rec.Body.String())
	}

	// 2. Wrong SMS code returns 400 with server message
	rec = httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-account", strings.NewReader(`{"action":"sms-login","countryCode":"+86","mobile":"13800138000","code":"999999"}`)))
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "验证码错误") {
		t.Fatalf("expected wrong code 400, got %d %s", rec.Code, rec.Body.String())
	}

	// 3. Correct SMS code logs in and returns gameState with membership
	rec = httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-account", strings.NewReader(`{"action":"sms-login","countryCode":"+86","mobile":"13800138000","code":"123456"}`)))
	if rec.Code != 200 {
		t.Fatalf("sms-login failed: %d %s", rec.Code, rec.Body.String())
	}
	var got gameState
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.NeedsAuth || got.Membership == nil || got.Membership.Nickname != "sms-user" {
		t.Fatalf("unexpected state after sms login: %+v", got)
	}
}

func TestUUEdgeCasesAndFeatures(t *testing.T) {
	var mu sync.Mutex
	autoAcc := false
	gamelistFails := true
	activeSessSN := ""

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/routers/":
			json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"routers": []map[string]any{
					{"sn": "aa:bb:cc:dd:ee:ff.1", "name": "OpenWrt", "friendly_name": "客厅旁路由", "type": "openwrt", "version": "v14.14.4", "active": true},
					{"sn": "11:22:33:44:55:66.2", "name": "Asus", "friendly_name": "书房路由器", "type": "asus", "version": "v14.14.4", "active": true},
				},
			})
		case "/api/sess":
			var req map[string]string
			json.NewDecoder(r.Body).Decode(&req)
			activeSessSN = req["sn"]
			if req["sn"] == "11:22:33:44:55:66.2" && req["type"] != "asus" {
				t.Errorf("expected router type asus, got %q", req["type"])
			}
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "sess": "sess-" + req["sn"]})
		case "/api/login-uu-sess":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		case "/api/userinfo":
			json.NewEncoder(w).Encode(map[string]any{
				"status": "ok", "vip": "vip", "remain_seconds": 86400, "max_devices": 2, "max_devices_auto_acc": 2.0, "nickname": "u1",
			})
		case "/api/status":
			json.NewEncoder(w).Encode(map[string]any{
				"status":                   "ok",
				"devices_refresh_interval": 3,
				"device_settings": map[string]any{
					"switch-aa:00:00:00:00:01": map[string]any{"auto_acc": autoAcc},
				},
			})
		case "/api/devicesetting/all-devices":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "all_devices": []any{}})
		case "/api/devicesetting/auto-acc":
			var req struct {
				AutoAcc bool `json:"auto_acc"`
			}
			json.NewDecoder(r.Body).Decode(&req)
			autoAcc = req.AutoAcc
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		case "/api/devices/":
			json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"online": true,
				"devices": []map[string]any{
					{
						"acc_status": "acced",
						"acc_period": 1234.5,
						"name":       "Switch",
						"deviceinfo": map[string]any{
							"acc_duration": 1200, "acced": true, "ip": "192.168.1.10", "mac": "aa:00:00:00:00:01", "type": "switch",
						},
					},
					{
						"acc_status": "not_acc",
						"name":       "PS5",
						"deviceinfo": map[string]any{
							"acced": false, "ip": "192.168.1.11", "mac": "aa:00:00:00:00:02", "type": "ps5",
						},
					},
				},
				"game_mode_setting": map[string]any{
					"device_setting": map[string]any{
						"switch-aa:00:00:00:00:01": map[string]any{
							"acc_mode": "game", "game_id": "g1", "game_name": "Splatoon", "zone_id": "z1", "zone_name": "日本", "server_id": "s1", "server_name": "东京",
						},
					},
				},
			})
		case "/api/gamelist":
			if gamelistFails {
				http.Error(w, "upstream error", 502)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u := newUUController()
	u.baseURL = srv.URL
	u.configPath = filepath.Join(t.TempDir(), "uu-account.json")
	u.lanMAC = func() string { return "aa:bb:cc:dd:ee:ff" }
	u.lanOnline = func(_ context.Context, _ []uuDeviceInfo) (map[string]bool, bool) {
		return map[string]bool{
			"switch-aa:00:00:00:00:01": true,
			"ps5-aa:00:00:00:00:02":    false,
		}, true
	}
	a := auth{controller: u}

	// 1. Unconfigured /game-control must serialize devices as [] (not null)
	rec := httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodGet, "/game-control", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"devices":[]`) || !strings.Contains(rec.Body.String(), `"needsAuth":true`) {
		t.Fatalf("expected non-null empty devices array when unconfigured, got %d %s", rec.Code, rec.Body.String())
	}

	// 2. Configure and verify gamelist failure still returns [] routes, ActiveRoute, AccDuration, and distinct per-device Online
	rec = httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-account", strings.NewReader(`{"sessId":"1234567890abcdef"}`)))
	if rec.Code != 200 {
		t.Fatalf("configure failed: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"routes":null`) {
		t.Fatalf("routes must never serialize as null: %s", rec.Body.String())
	}
	var got gameState
	json.Unmarshal(rec.Body.Bytes(), &got)
	if len(got.Devices) != 2 || !got.Devices[0].Online || got.Devices[1].Online {
		t.Fatalf("expected distinct per-device online state (true, false), got %+v", got.Devices)
	}
	if !got.Devices[0].RoutesError || got.Devices[0].ActiveRoute == nil || got.Devices[0].ActiveRoute.Game != "Splatoon" || got.Devices[0].AccDuration != 1200 {
		t.Fatalf("expected RoutesError + ActiveRoute + AccDuration=1200, got %+v", got.Devices[0])
	}
	if len(got.Routers) != 2 || got.RefreshInterval != 10 {
		t.Fatalf("expected 2 routers and clamped refreshInterval=10, got routers=%+v interval=%d", got.Routers, got.RefreshInterval)
	}

	// 3. Toggle auto-acc
	rec = httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-account", strings.NewReader(`{"action":"auto-acc","device":"switch-aa:00:00:00:00:01","enabled":true}`)))
	if rec.Code != 200 {
		t.Fatalf("auto-acc failed: %d %s", rec.Code, rec.Body.String())
	}
	json.Unmarshal(rec.Body.Bytes(), &got)
	if !got.Devices[0].AutoAcc {
		t.Fatalf("expected AutoAcc=true, got %+v", got.Devices[0])
	}

	// 4. Mark PS5 as local pin -> should sort to index 0, and stay router-scoped
	rec = httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-account", strings.NewReader(`{"action":"favorite","device":"ps5-aa:00:00:00:00:02","enabled":true}`)))
	if rec.Code != 200 {
		t.Fatalf("favorite failed: %d %s", rec.Code, rec.Body.String())
	}
	got = gameState{}
	json.Unmarshal(rec.Body.Bytes(), &got)
	if got.Devices[0].ID != "ps5-aa:00:00:00:00:02" || !got.Devices[0].Favorite {
		t.Fatalf("expected PS5 pinned first as local pin, got %+v", got.Devices)
	}

	// 4b. Unpin PS5 -> local pin clears cleanly without resurrecting any cloud group
	rec = httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-account", strings.NewReader(`{"action":"favorite","device":"ps5-aa:00:00:00:00:02","enabled":false}`)))
	if rec.Code != 200 {
		t.Fatalf("unpin failed: %d %s", rec.Code, rec.Body.String())
	}
	got = gameState{}
	json.Unmarshal(rec.Body.Bytes(), &got)
	for _, d := range got.Devices {
		if d.Favorite {
			t.Fatalf("expected no pinned devices after unpinning last pin, got %+v", got.Devices)
		}
	}

	// 5. Switch router to second router
	rec = httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-account", strings.NewReader(`{"action":"switch-router","routerSn":"11:22:33:44:55:66.2"}`)))
	if rec.Code != 200 {
		t.Fatalf("switch-router failed: %d %s", rec.Code, rec.Body.String())
	}
	got = gameState{}
	json.Unmarshal(rec.Body.Bytes(), &got)
	if got.RouterSN != "11:22:33:44:55:66.2" || activeSessSN != "11:22:33:44:55:66.2" {
		t.Fatalf("expected switched router, got %q / %q", got.RouterSN, activeSessSN)
	}
	// Remote router without local ARP probe must mark OnlineUnknown=true
	if len(got.Devices) == 0 || !got.Devices[0].OnlineUnknown {
		t.Fatalf("expected OnlineUnknown=true on remote router, got %+v", got.Devices)
	}
}

func TestNeighTableMatching(t *testing.T) {
	raw := strings.Join([]string{
		"192.168.0.10 lladdr aa:bb:cc:dd:ee:01 REACHABLE",
		"192.168.0.11 lladdr aa:bb:cc:dd:ee:99 REACHABLE", // same IP taken over by a different MAC
		"192.168.0.12 lladdr aa:bb:cc:dd:ee:03 STALE",
		"192.168.0.13 FAILED",
		"192.168.0.14 lladdr aa:bb:cc:dd:ee:05 DELAY",
	}, "\n")
	nt := parseNeighOutput(raw)

	cases := []struct {
		name string
		info uuDeviceInfo
		want bool
	}{
		{"reachable exact mac", uuDeviceInfo{IP: "192.168.0.10", MAC: "AA:BB:CC:DD:EE:01"}, true},
		{"same ip different mac must be offline", uuDeviceInfo{IP: "192.168.0.11", MAC: "aa:bb:cc:dd:ee:02", Acced: true}, false},
		{"stale with old acced flag must be offline", uuDeviceInfo{IP: "192.168.0.12", MAC: "aa:bb:cc:dd:ee:03", Acced: true}, false},
		{"failed neighbor must be offline", uuDeviceInfo{IP: "192.168.0.13", MAC: "aa:bb:cc:dd:ee:04", Acced: true}, false},
		{"delay state is online", uuDeviceInfo{IP: "192.168.0.14", MAC: "aa:bb:cc:dd:ee:05"}, true},
		{"absent device is offline", uuDeviceInfo{IP: "192.168.0.99", MAC: "aa:bb:cc:dd:ee:ff", Acced: true}, false},
	}
	for _, tc := range cases {
		if got := matchNeighOnline(tc.info, nt); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}

	// Order-independence when the same MAC has multiple IP entries (one REACHABLE, one STALE).
	multi1 := parseNeighOutput("192.168.0.10 lladdr aa:bb:cc:dd:ee:01 REACHABLE\n192.168.0.20 lladdr aa:bb:cc:dd:ee:01 STALE\n")
	multi2 := parseNeighOutput("192.168.0.20 lladdr aa:bb:cc:dd:ee:01 STALE\n192.168.0.10 lladdr aa:bb:cc:dd:ee:01 REACHABLE\n")
	dev := uuDeviceInfo{IP: "192.168.0.10", MAC: "aa:bb:cc:dd:ee:01"}
	if !matchNeighOnline(dev, multi1) || !matchNeighOnline(dev, multi2) {
		t.Fatalf("same-MAC multi-IP must be order-independent: order1=%v order2=%v", matchNeighOnline(dev, multi1), matchNeighOnline(dev, multi2))
	}
}

func TestUUDurationMissingVsExplicitZero(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/routers/":
			json.NewEncoder(w).Encode(map[string]any{
				"status":  "ok",
				"routers": []map[string]any{{"sn": "aa:bb:cc:dd:ee:ff.1", "type": "openwrt", "active": true}},
			})
		case "/api/sess":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "sess": "s1"})
		case "/api/login-uu-sess":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		case "/api/userinfo":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "vip": "vip", "remain_seconds": 86400, "max_devices": 2})
		case "/api/status", "/api/devicesetting/all-devices":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		case "/api/devices/":
			json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"online": true,
				"devices": []map[string]any{
					{
						"acc_status": "acced",
						"name":       "SwitchZero",
						"deviceinfo": map[string]any{"acc_duration": 0, "acced": true, "ip": "192.168.1.10", "mac": "aa:00:00:00:00:01", "type": "switch"},
					},
					{
						"acc_status": "acced",
						"name":       "SwitchMissing",
						"deviceinfo": map[string]any{"acced": true, "ip": "192.168.1.11", "mac": "aa:00:00:00:00:02", "type": "switch"},
					},
				},
			})
		case "/api/gamelist":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u := newUUController()
	u.baseURL = srv.URL
	u.configPath = filepath.Join(t.TempDir(), "uu-account.json")
	u.lanMAC = func() string { return "aa:bb:cc:dd:ee:ff" }
	u.lanOnline = func(_ context.Context, _ []uuDeviceInfo) (map[string]bool, bool) {
		return map[string]bool{"switch-aa:00:00:00:00:01": true, "switch-aa:00:00:00:00:02": true}, true
	}
	if err := u.Configure(t.Context(), gameAccountInput{SessID: "1234567890abcdef"}); err != nil {
		t.Fatal(err)
	}
	st, err := u.State(t.Context())
	if err != nil || len(st.Devices) != 2 {
		t.Fatalf("unexpected state: %+v err=%v", st, err)
	}
	if !st.Devices[0].HasDuration || st.Devices[0].AccDuration != 0 {
		t.Fatalf("expected explicit 0 duration (HasDuration=true, AccDuration=0), got %+v", st.Devices[0])
	}
	if st.Devices[1].HasDuration || st.Devices[1].AccDuration != 0 {
		t.Fatalf("expected missing duration (HasDuration=false), got %+v", st.Devices[1])
	}
	// Verify actual wire JSON preserves accDuration=0 alongside hasDuration=true
	rawZero, _ := json.Marshal(st.Devices[0])
	if !strings.Contains(string(rawZero), `"accDuration":0`) || !strings.Contains(string(rawZero), `"hasDuration":true`) {
		t.Fatalf("wire JSON for explicit 0s missing expected fields: %s", rawZero)
	}
	rawMissing, _ := json.Marshal(st.Devices[1])
	if strings.Contains(string(rawMissing), `"hasDuration":true`) {
		t.Fatalf("wire JSON for missing duration must not set hasDuration:true: %s", rawMissing)
	}
}

func TestUUAccDetailAndAreaDisplay(t *testing.T) {
	if got := uuAreaDisplay("na"); got != "美国" {
		t.Fatalf("expected na -> 美国, got %q", got)
	}
	if got := uuAreaDisplay("jp"); got != "日本" {
		t.Fatalf("expected jp -> 日本, got %q", got)
	}

	refreshed := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/routers/":
			json.NewEncoder(w).Encode(map[string]any{
				"status":  "ok",
				"routers": []map[string]any{{"sn": "aa:bb:cc:dd:ee:ff.1", "type": "openwrt", "active": true}},
			})
		case "/api/sess":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "sess": "s1"})
		case "/api/login-uu-sess":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		case "/api/userinfo":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "vip": "vip", "remain_seconds": 86400, "max_devices": 2})
		case "/api/status", "/api/devicesetting/all-devices":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		case "/api/devices/":
			json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"online": true,
				"devices": []map[string]any{{
					"acc_status": "acced",
					"name":       "Switch",
					"deviceinfo": map[string]any{"acc_duration": 6400, "acced": true, "hostname": "192.168.0.158", "ip": "192.168.0.158", "mac": "aa:00:00:00:00:01", "type": "switch"},
				}},
				"game_mode_setting": map[string]any{
					"device_setting": map[string]any{
						"switch-aa:00:00:00:00:01": map[string]any{"acc_mode": "area", "area_name": "na"},
					},
				},
			})
		case "/api/acc-detail":
			rtt := 165
			if refreshed {
				rtt = 148
			}
			json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"detail": map[string]any{
					"nat_type": "A",
					"acc_node": map[string]any{
						"name": "北美移动690", "line_name": "华东-美西专线", "display_score_name": "最优",
						"latency": 144, "router2acc": 17, "acc2game": 127, "loss": 0,
					},
					"latency": map[string]any{
						"display":       map[string]any{"rtt": rtt, "loss": 0},
						"device2router": map[string]any{"rtt": 22543},
						"router2acc":    map[string]any{"rtt": 16196},
						"acc2game":      map[string]any{"rtt": 127000},
					},
				},
			})
		case "/api/node/latency/refresh":
			refreshed = true
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		case "/api/gamelist":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u := newUUController()
	u.baseURL = srv.URL
	u.configPath = filepath.Join(t.TempDir(), "uu-account.json")
	u.lanMAC = func() string { return "aa:bb:cc:dd:ee:ff" }
	u.lanOnline = func(_ context.Context, _ []uuDeviceInfo) (map[string]bool, bool) {
		return map[string]bool{"switch-aa:00:00:00:00:01": true}, true
	}
	a := auth{controller: u}

	rec := httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-account", strings.NewReader(`{"sessId":"1234567890abcdef"}`)))
	if rec.Code != 200 {
		t.Fatalf("configure failed: %d %s", rec.Code, rec.Body.String())
	}
	var got gameState
	json.Unmarshal(rec.Body.Bytes(), &got)
	d := got.Devices[0]
	if d.ActiveRoute == nil || d.ActiveRoute.Region != "美国" {
		t.Fatalf("expected area na -> 美国, got %+v", d.ActiveRoute)
	}
	if d.AccDetail == nil || d.AccDetail.RTT != 165 || d.AccDetail.NATType != "A" || d.AccDetail.NodeName != "北美移动690" || d.AccDetail.DeviceToRouter != 23 || d.AccDetail.RouterToAcc != 16 || d.AccDetail.AccToGame != 127 {
		t.Fatalf("unexpected AccDetail: %+v", d.AccDetail)
	}

	// Trigger refresh-latency
	rec = httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-account", strings.NewReader(`{"action":"refresh-latency","device":"switch-aa:00:00:00:00:01"}`)))
	if rec.Code != 200 {
		t.Fatalf("refresh-latency failed: %d %s", rec.Code, rec.Body.String())
	}
	got = gameState{}
	json.Unmarshal(rec.Body.Bytes(), &got)
	if !refreshed || got.Devices[0].AccDetail == nil || got.Devices[0].AccDetail.RTT != 148 {
		t.Fatalf("expected refreshed RTT=148, got %+v", got.Devices[0].AccDetail)
	}
}

func TestUUGameMetaAndIconSanitization(t *testing.T) {
	if got := sanitizeUUIconURL("https://uu.fp.ps.netease.com/file/abc.png?fop=imageView/1/w/144/h/144"); got == "" {
		t.Fatal("expected valid uu.fp.ps.netease.com icon URL to pass")
	}
	if got := sanitizeUUIconURL("https://uum.fp.ps.netease.com/file/abc.png"); got == "" {
		t.Fatal("expected valid uum.fp.ps.netease.com icon URL to pass")
	}
	for _, bad := range []string{
		"http://uu.fp.ps.netease.com/file/abc.png",
		"https://evil.example.com/file/abc.png",
		"javascript:alert(1)",
		"https://user:pass@uu.fp.ps.netease.com/file/abc.png",
	} {
		if got := sanitizeUUIconURL(bad); got != "" {
			t.Fatalf("expected %q to be rejected, got %q", bad, got)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/gamelist":
			json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"gamelist": map[string]any{
					"switch": map[string]any{
						"S": []map[string]any{{
							"game_id":           "g1",
							"game_name":         "斯普拉遁 3",
							"icon_url":          "https://uu.fp.ps.netease.com/file/splat3.png?fop=imageView/1/w/144/h/144/q/99",
							"is_hot":            true,
							"router_hot_weight": 95,
							"search_string":     "Splatoon 3;splt3",
						}},
						"B": []map[string]any{{
							"game_id":       "g2",
							"game_name":     "恶意测试",
							"icon_url":      "https://evil.example.com/x.png",
							"is_hot":        true,
							"search_string": "BadIcon",
						}},
					},
				},
				"zonelist": map[string]any{
					"g1": []map[string]any{{"zone_id": "z1", "zone_name": "日本"}},
					"g2": []map[string]any{{"zone_id": "z2", "zone_name": "日本"}},
				},
				"serverlist": map[string]any{
					"z1": []map[string]any{{"server_id": "s1", "server_name": "东京"}},
					"z2": []map[string]any{{"server_id": "s2", "server_name": "东京"}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u := newUUController()
	u.baseURL = srv.URL
	cat, err := u.fetchCatalogLocked(t.Context(), "switch")
	if err != nil {
		t.Fatalf("fetchCatalogLocked failed: %v", err)
	}
	m1 := cat.meta["斯普拉遁 3"]
	if m1.Icon == "" || m1.Letter != "S" || m1.Hot != 95 || !strings.Contains(m1.Search, "splatoon 3") {
		t.Fatalf("unexpected gameMeta for 斯普拉遁 3: %+v", m1)
	}
	m2 := cat.meta["恶意测试"]
	if m2.Icon != "" || m2.Letter != "B" || m2.Hot != 1 {
		t.Fatalf("unexpected gameMeta for 恶意测试: %+v", m2)
	}
}

func TestUUAreaModeCatalogAndApply(t *testing.T) {
	activeArea := "na"
	var gotModeReq map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/routers/":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "routers": []map[string]any{{"sn": "aa:bb:cc:dd:ee:ff.test", "type": "openwrt", "active": true}}})
		case "/api/sess":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "sess": "s-area"})
		case "/api/login-uu-sess", "/api/status", "/api/devicesetting/all-devices", "/api/stop-acc", "/api/acc":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		case "/api/userinfo":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "vip": "yes", "max_devices": 2})
		case "/api/devices/":
			json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"online": true,
				"devices": []map[string]any{{
					"acc_status": "acced",
					"name":       "Switch",
					"deviceinfo": map[string]any{"acc_duration": 100, "acced": true, "ip": "192.168.0.158", "mac": "aa:00:00:00:00:01", "type": "switch"},
				}},
				"game_mode_setting": map[string]any{
					"device_setting": map[string]any{
						"switch-aa:00:00:00:00:01": map[string]any{"acc_mode": "area", "area_name": activeArea},
					},
				},
			})
		case "/api/areas/":
			json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"areas": []map[string]any{
					{"name": "auto", "display": "自动", "large_icon": "https://uu.fp.ps.netease.com/file/auto.png"},
					{"name": "jp", "display": "日本", "large_icon": "https://uu.fp.ps.netease.com/file/jp.png"},
					{"name": "na", "display": "美国", "large_icon": "https://uu.fp.ps.netease.com/file/na.png"},
				},
			})
		case "/api/gamelist":
			json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"gamelist": map[string]any{"switch": map[string]any{"S": []map[string]any{{"game_id": "g1", "game_name": "斯普拉遁"}}}},
				"zonelist": map[string]any{"g1": []map[string]any{{"zone_id": "z1", "zone_name": "日本"}}},
				"serverlist": map[string]any{"z1": []map[string]any{{"server_id": "s1", "server_name": "东京"}}},
			})
		case "/api/acc-mode-setting":
			json.NewDecoder(r.Body).Decode(&gotModeReq)
			if arr, ok := gotModeReq["game_mode_setting"].([]any); ok && len(arr) == 1 {
				if item, ok := arr[0].(map[string]any); ok {
					if an, ok := item["area_name"].(string); ok {
						activeArea = an
					}
				}
			}
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u := newUUController()
	u.baseURL = srv.URL
	u.configPath = filepath.Join(t.TempDir(), "uu-account.json")
	u.lanMAC = func() string { return "aa:bb:cc:dd:ee:ff" }
	u.lanOnline = func(_ context.Context, _ []uuDeviceInfo) (map[string]bool, bool) {
		return map[string]bool{"switch-aa:00:00:00:00:01": true}, true
	}
	a := auth{controller: u}

	rec := httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-account", strings.NewReader(`{"sessId":"1234567890abcdef"}`)))
	if rec.Code != 200 {
		t.Fatalf("configure failed: %d %s", rec.Code, rec.Body.String())
	}
	var st gameState
	json.Unmarshal(rec.Body.Bytes(), &st)
	d := st.Devices[0]
	if len(d.Routes) != 4 || d.Routes[0].ID != "area|auto" || d.Routes[0].Game != "全区服加速" || d.Routes[2].ID != "area|na" {
		t.Fatalf("expected area routes prepended, got %+v", d.Routes)
	}
	if d.GameMeta["全区服加速"].Hot != 1000 || d.GameMeta["全区服加速"].Icon == "" {
		t.Fatalf("unexpected area gameMeta: %+v", d.GameMeta["全区服加速"])
	}

	// Switch from area|na to area|jp
	cmdBody, _ := json.Marshal(gameCommand{Device: d.ID, Revision: d.Revision, Action: "switch", Route: "area|jp"})
	rec = httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-control", strings.NewReader(string(cmdBody))))
	if rec.Code != 200 {
		t.Fatalf("area switch failed: %d %s", rec.Code, rec.Body.String())
	}
	if gotModeReq["acc_mode"] != "game" {
		t.Fatalf("outer acc_mode must be game for per-device area setting, got %+v", gotModeReq)
	}
	arr := gotModeReq["game_mode_setting"].([]any)
	item := arr[0].(map[string]any)
	if item["acc_mode"] != "area" || item["area_name"] != "jp" || item["key"] != d.ID {
		t.Fatalf("unexpected area setting payload: %+v", item)
	}
	st = gameState{}
	json.Unmarshal(rec.Body.Bytes(), &st)
	if st.Devices[0].Active != "area|jp" {
		t.Fatalf("expected active=area|jp, got %q", st.Devices[0].Active)
	}
}

func TestUUNodeSwitchAndDeviceEdit(t *testing.T) {
	devName := "Switch"
	var lastAccReq map[string]any
	var lastRenameReq map[string]any
	refreshedLines := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/routers/":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "routers": []map[string]any{{"sn": "aa:bb:cc:dd:ee:ff.test", "type": "openwrt", "active": true}}})
		case "/api/sess":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "sess": "s-node"})
		case "/api/login-uu-sess", "/api/status", "/api/devicesetting/all-devices", "/api/stop-acc":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		case "/api/userinfo":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "vip": "yes", "max_devices": 2})
		case "/api/devices/":
			json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"online": true,
				"devices": []map[string]any{{
					"acc_status": "acced",
					"name":       devName,
					"deviceinfo": map[string]any{"acc_duration": 200, "acced": true, "ip": "192.168.0.158", "mac": "aa:00:00:00:00:01", "type": "switch"},
				}},
				"game_mode_setting": map[string]any{
					"device_setting": map[string]any{
						"switch-aa:00:00:00:00:01": map[string]any{"acc_mode": "area", "area_name": "jp"},
					},
				},
			})
		case "/api/acc-detail":
			json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"detail": map[string]any{
					"nat_type": "A",
					"acc_node": map[string]any{"id": "635e325f966d4e5e1ea1aeee", "line_id": 37, "name": "东京移动6369", "line_name": "华东-日本专线", "latency": 15},
				},
			})
		case "/api/node/acc-line-latency/refresh":
			refreshedLines = true
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		case "/api/node/list-acc-line":
			json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"acc_line_list": []map[string]any{
					{"id": 37, "display_name": "华东-日本专线", "latency": 14, "loss": 0, "tags": []string{}},
					{"id": 51, "display_name": "华东-日本专线B", "latency": 12, "loss": 0, "tags": []string{"优于当前节点"}},
				},
			})
		case "/api/acc":
			lastAccReq = nil
			json.NewDecoder(r.Body).Decode(&lastAccReq)
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		case "/api/devicesetting/set-name":
			lastRenameReq = nil
			json.NewDecoder(r.Body).Decode(&lastRenameReq)
			if n, ok := lastRenameReq["name"].(string); ok {
				devName = n
			}
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		case "/api/areas/":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "areas": []map[string]any{}})
		case "/api/gamelist":
			plat := r.URL.Query().Get("platform")
			gname := "Switch独占"
			if plat == "ps5" {
				gname = "PS5独占"
			}
			json.NewEncoder(w).Encode(map[string]any{
				"status":   "ok",
				"gamelist": map[string]any{plat: map[string]any{"G": []map[string]any{{"game_id": "g-" + plat, "game_name": gname}}}},
				"zonelist": map[string]any{"g-" + plat: []map[string]any{{"zone_id": "z1", "zone_name": "日本"}}},
				"serverlist": map[string]any{"z1": []map[string]any{{"server_id": "s1", "server_name": "东京"}}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u := newUUController()
	u.baseURL = srv.URL
	u.configPath = filepath.Join(t.TempDir(), "uu-account.json")
	u.lanMAC = func() string { return "aa:bb:cc:dd:ee:ff" }
	u.lanOnline = func(_ context.Context, _ []uuDeviceInfo) (map[string]bool, bool) {
		return map[string]bool{"switch-aa:00:00:00:00:01": true}, true
	}
	a := auth{controller: u}

	// Configure session
	rec := httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-account", strings.NewReader(`{"sessId":"1234567890abcdef"}`)))
	if rec.Code != 200 {
		t.Fatalf("configure failed: %d %s", rec.Code, rec.Body.String())
	}

	// 1. List nodes with latency refresh (exact NetEase integer line id schema)
	rec = httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-account", strings.NewReader(`{"action":"list-nodes","device":"switch-aa:00:00:00:00:01","refresh":true}`)))
	if rec.Code != 200 {
		t.Fatalf("list-nodes failed: %d %s", rec.Code, rec.Body.String())
	}
	var nodeRes struct {
		Nodes []gameAccNode `json:"nodes"`
	}
	json.Unmarshal(rec.Body.Bytes(), &nodeRes)
	if !refreshedLines || len(nodeRes.Nodes) != 2 || nodeRes.Nodes[0].LineID != "51" || nodeRes.Nodes[0].Name != "华东-日本专线B" || nodeRes.Nodes[0].Latency != 12 || nodeRes.Nodes[1].LineID != "37" {
		t.Fatalf("unexpected sorted lines: refreshed=%v nodes=%+v", refreshedLines, nodeRes.Nodes)
	}

	// 2. Switch to specific acceleration line (integer line_id: 51)
	rec = httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-account", strings.NewReader(`{"action":"switch-node","device":"switch-aa:00:00:00:00:01","lineId":"51"}`)))
	if rec.Code != 200 {
		t.Fatalf("switch-node failed: %d %s", rec.Code, rec.Body.String())
	}
	accNode, ok := lastAccReq["acc_node"].(map[string]any)
	if !ok || accNode["line_id"] != float64(51) {
		t.Fatalf("expected acc_node={line_id:51}, got %+v", lastAccReq)
	}

	// 3. Switch back to auto node
	rec = httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-account", strings.NewReader(`{"action":"switch-node","device":"switch-aa:00:00:00:00:01","autoNode":true}`)))
	if rec.Code != 200 {
		t.Fatalf("auto switch-node failed: %d %s", rec.Code, rec.Body.String())
	}
	if _, hasNode := lastAccReq["acc_node"]; hasNode {
		t.Fatalf("expected acc_node omitted on autoNode=true, got %+v", lastAccReq)
	}

	// 4. Rename device on cloud
	rec = httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-account", strings.NewReader(`{"action":"rename-device","device":"switch-aa:00:00:00:00:01","name":"客厅 Switch"}`)))
	if rec.Code != 200 {
		t.Fatalf("rename-device failed: %d %s", rec.Code, rec.Body.String())
	}
	var st gameState
	json.Unmarshal(rec.Body.Bytes(), &st)
	if lastRenameReq["name"] != "客厅 Switch" || st.Devices[0].Name != "客厅 Switch" {
		t.Fatalf("rename mismatch: req=%+v dev=%+v", lastRenameReq, st.Devices[0].Name)
	}

	// 5. Override device platform type -> ps5 catalog
	rec = httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-account", strings.NewReader(`{"action":"set-device-type","device":"switch-aa:00:00:00:00:01","platform":"ps5"}`)))
	if rec.Code != 200 {
		t.Fatalf("set-device-type failed: %d %s", rec.Code, rec.Body.String())
	}
	st = gameState{}
	json.Unmarshal(rec.Body.Bytes(), &st)
	if st.Devices[0].Platform != "ps5" || st.Devices[0].DetectedPlatform != "switch" || len(st.Devices[0].Routes) != 1 || st.Devices[0].Routes[0].Game != "PS5独占" {
		t.Fatalf("unexpected platform override result: %+v", st.Devices[0])
	}

	// 6. Reset platform back to auto
	rec = httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-account", strings.NewReader(`{"action":"set-device-type","device":"switch-aa:00:00:00:00:01","platform":"auto"}`)))
	if rec.Code != 200 {
		t.Fatalf("reset device-type failed: %d %s", rec.Code, rec.Body.String())
	}
	st = gameState{}
	json.Unmarshal(rec.Body.Bytes(), &st)
	if st.Devices[0].Platform != "switch" || st.Devices[0].Routes[0].Game != "Switch独占" {
		t.Fatalf("unexpected reset platform result: %+v", st.Devices[0])
	}
}

func TestUUAuthExpiredReturnsNeedsAuth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/routers/":
			json.NewEncoder(w).Encode(map[string]any{"status": "uu_sess_logged_out"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u := newUUController()
	u.baseURL = srv.URL
	u.configPath = filepath.Join(t.TempDir(), "uu-account.json")
	if err := os.WriteFile(u.configPath, []byte(`{"uu_sess_id":"1234567890abcdef"}`), 0600); err != nil {
		t.Fatal(err)
	}
	a := auth{controller: u}

	rec := httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodGet, "/game-control", nil))
	if rec.Code != 200 {
		t.Fatalf("expected 200 with needsAuth on uu_sess_logged_out, got %d %s", rec.Code, rec.Body.String())
	}
	var st gameState
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if !st.NeedsAuth {
		t.Fatalf("expected NeedsAuth=true, got %+v", st)
	}
}

func TestUUGameUsageFrequencyAndRecentList(t *testing.T) {
	activeGameID, activeZoneID, activeServerID := "", "", ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/routers/":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "routers": []map[string]any{{"sn": "aa:bb:cc:dd:ee:ff.test", "type": "openwrt", "active": true}}})
		case "/api/sess":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "sess": "s-freq"})
		case "/api/login-uu-sess", "/api/status", "/api/devicesetting/all-devices", "/api/stop-acc", "/api/acc":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		case "/api/userinfo":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "vip": "yes", "max_devices": 2})
		case "/api/devices/":
			acced := activeGameID != ""
			accStatus := "not_acc"
			if acced {
				accStatus = "acced"
			}
			ds := map[string]any{}
			if acced {
				ds["switch-aa:00:00:00:00:01"] = map[string]any{
					"acc_mode": "game", "game_id": activeGameID, "zone_id": activeZoneID, "server_id": activeServerID,
				}
			}
			json.NewEncoder(w).Encode(map[string]any{
				"status": "ok", "online": true,
				"devices": []map[string]any{{
					"acc_status": accStatus, "name": "Switch",
					"deviceinfo": map[string]any{"acced": acced, "ip": "192.168.0.158", "mac": "aa:00:00:00:00:01", "type": "switch"},
				}},
				"game_mode_setting": map[string]any{"device_setting": ds},
			})
		case "/api/areas/":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "areas": []map[string]any{}})
		case "/api/gamelist":
			json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"gamelist": map[string]any{"switch": map[string]any{
					"M": []map[string]any{{"game_id": "g1", "game_name": "马力欧卡丁车"}},
					"S": []map[string]any{{"game_id": "g2", "game_name": "斯普拉遁"}},
				}},
				"zonelist": map[string]any{
					"g1": []map[string]any{{"zone_id": "z1", "zone_name": "日本"}},
					"g2": []map[string]any{{"zone_id": "z2", "zone_name": "日本"}},
				},
				"serverlist": map[string]any{
					"z1": []map[string]any{{"server_id": "s1", "server_name": "东京"}},
					"z2": []map[string]any{{"server_id": "s2", "server_name": "东京"}},
				},
			})
		case "/api/recent-acc-gamelist":
			json.NewEncoder(w).Encode(map[string]any{
				"status":   "ok",
				"gamelist": []map[string]any{{"game_name": "斯普拉遁"}},
			})
		case "/api/acc-mode-setting":
			var body struct {
				GameModeSetting []struct {
					GameID   string `json:"game_id"`
					ZoneID   string `json:"zone_id"`
					ServerID string `json:"server_id"`
				} `json:"game_mode_setting"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			if len(body.GameModeSetting) == 1 {
				activeGameID = body.GameModeSetting[0].GameID
				activeZoneID = body.GameModeSetting[0].ZoneID
				activeServerID = body.GameModeSetting[0].ServerID
			}
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfgPath := filepath.Join(t.TempDir(), "uu-account.json")
	makeCtrl := func() auth {
		u := newUUController()
		u.baseURL = srv.URL
		u.configPath = cfgPath
		u.lanMAC = func() string { return "aa:bb:cc:dd:ee:ff" }
		u.lanOnline = func(_ context.Context, _ []uuDeviceInfo) (map[string]bool, bool) {
			return map[string]bool{"switch-aa:00:00:00:00:01": true}, true
		}
		return auth{controller: u}
	}

	a := makeCtrl()
	rec := httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-account", strings.NewReader(`{"sessId":"1234567890abcdef"}`)))
	if rec.Code != 200 {
		t.Fatalf("configure failed: %d %s", rec.Code, rec.Body.String())
	}
	var st gameState
	json.Unmarshal(rec.Body.Bytes(), &st)
	// Cloud recent game "斯普拉遁" seeded with useCount=1
	if st.Devices[0].GameMeta["斯普拉遁"].UseCount != 1 {
		t.Fatalf("expected cloud recent useCount=1, got %+v", st.Devices[0].GameMeta["斯普拉遁"])
	}

	// Start 马力欧卡丁车, switch to 斯普拉遁, switch back to 马力欧卡丁车 -> 马力欧卡丁车 useCount=2
	for _, step := range []struct{ action, route string }{
		{"start", "g1|z1|s1"},
		{"switch", "g2|z2|s2"},
		{"switch", "g1|z1|s1"},
	} {
		cmdBody, _ := json.Marshal(gameCommand{Device: st.Devices[0].ID, Revision: st.Devices[0].Revision, Action: step.action, Route: step.route})
		rec = httptest.NewRecorder()
		a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-control", strings.NewReader(string(cmdBody))))
		if rec.Code != 200 {
			t.Fatalf("%s %s failed: %d %s", step.action, step.route, rec.Code, rec.Body.String())
		}
		st = gameState{}
		json.Unmarshal(rec.Body.Bytes(), &st)
	}

	// Reload fresh controller to verify persistence across restarts
	a2 := makeCtrl()
	rec = httptest.NewRecorder()
	a2.manage(t.Context(), rec, httptest.NewRequest(http.MethodGet, "/game-control", nil))
	if rec.Code != 200 {
		t.Fatalf("reload failed: %d %s", rec.Code, rec.Body.String())
	}
	st2 := gameState{}
	json.Unmarshal(rec.Body.Bytes(), &st2)
	if st2.Devices[0].GameMeta["马力欧卡丁车"].UseCount < 2 || st2.Devices[0].GameMeta["斯普拉遁"].UseCount < 1 {
		t.Fatalf("expected persisted frequency counts, got %+v", st2.Devices[0].GameMeta)
	}
}

func TestUUTieredCachingAndLitePolling(t *testing.T) {
	var hitsMu sync.Mutex
	hits := make(map[string]int)
	autoAcc := false
	rtt := 28
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsMu.Lock()
		hits[r.URL.Path]++
		curAuto := autoAcc
		curRTT := rtt
		hitsMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/routers/":
			w.Write([]byte(`{"status":"ok","routers":[{"sn":"aa:bb:cc:dd:ee:ff.1","friendly_name":"客厅","type":"openwrt","version":"v14.14.4","active":true}]}`))
		case "/api/sess":
			w.Write([]byte(`{"status":"ok","sess":"sess-cache-1"}`))
		case "/api/login-uu-sess":
			w.Write([]byte(`{"status":"ok"}`))
		case "/api/userinfo":
			w.Write([]byte(`{"status":"ok","vip":"yes","remain_seconds":86400,"max_devices":2,"max_devices_auto_acc":2}`))
		case "/api/status":
			fmt.Fprintf(w, `{"status":"ok","devices_refresh_interval":3,"device_settings":{"switch-aa:00:00:00:00:01":{"auto_acc":%t}}}`, curAuto)
		case "/api/devicesetting/all-devices":
			fmt.Fprintf(w, `{"status":"ok","all_devices":[{"router_name":"客厅","devices":[{"custom":{"auto_acc":%t},"deviceinfo":{"type":"switch","mac":"aa:00:00:00:00:01"}}]}]}`, curAuto)
		case "/api/devicesetting/auto-acc":
			var body struct {
				AutoAcc bool `json:"auto_acc"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			hitsMu.Lock()
			autoAcc = body.AutoAcc
			hitsMu.Unlock()
			w.Write([]byte(`{"status":"ok"}`))
		case "/api/node/latency/refresh":
			hitsMu.Lock()
			rtt = 19
			hitsMu.Unlock()
			w.Write([]byte(`{"status":"ok"}`))
		case "/api/acc-detail":
			fmt.Fprintf(w, `{"status":"ok","detail":{"acc_node":{"id":"n1","name":"东京01","line_name":"华东专线","latency":%d,"loss":0},"latency":{"display":{"rtt":%d,"loss":0}},"nat_type":"A"}}`, curRTT, curRTT)
		case "/api/devices/":
			w.Write([]byte(`{"status":"ok","online":true,"devices":[{"acc_status":"acced","name":"Switch","deviceinfo":{"type":"switch","mac":"aa:00:00:00:00:01","ip":"192.168.0.10","hostname":"Switch","acced":true,"acc_duration":120}}],"game_mode_setting":{"device_setting":{"switch-aa:00:00:00:00:01":{"acc_mode":"game","game_id":"g1","game_name":"斯普拉遁3","zone_id":"z1","zone_name":"智能匹配","server_id":"s1","server_name":"所有服务器"}}}}`))
		case "/api/areas/":
			w.Write([]byte(`{"status":"ok","areas":[{"name":"auto","display":"自动"},{"name":"jp","display":"日本"}]}`))
		case "/api/gamelist":
			w.Write([]byte(`{"status":"ok","gamelist":{"switch":{"S":[{"game_id":"g1","game_name":"斯普拉遁3","is_hot":true,"router_hot_weight":100,"search_string":"splatoon3"}],"M":[{"game_id":"g2","game_name":"马力欧卡丁车","search_string":"mk8"}]}},"zonelist":{"g1":[{"zone_id":"z1","zone_name":"智能匹配"}],"g2":[{"zone_id":"z2","zone_name":"智能匹配"}]},"serverlist":{"z1":[{"server_id":"s1","server_name":"所有服务器"}],"z2":[{"server_id":"s2","server_name":"所有服务器"}]}}`))
		case "/api/recent-acc-gamelist":
			w.Write([]byte(`{"status":"ok","gamelist":[{"game_name":"斯普拉遁3"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u := newUUController()
	u.baseURL = srv.URL
	u.configPath = filepath.Join(t.TempDir(), "uu-account.json")
	u.lanMAC = func() string { return "aa:bb:cc:dd:ee:ff" }
	u.lanOnline = func(_ context.Context, _ []uuDeviceInfo) (map[string]bool, bool) {
		return map[string]bool{"switch-aa:00:00:00:00:01": true}, true
	}
	a := auth{controller: u}

	// Configure account (1st State call)
	rec := httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-account", strings.NewReader(`{"sessId":"1234567890abcdef"}`)))
	if rec.Code != 200 {
		t.Fatalf("configure failed: %d %s", rec.Code, rec.Body.String())
	}
	fullSize := len(rec.Body.Bytes())
	var st gameState
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Devices) != 1 || st.Devices[0].CatalogVersion == "" || st.Devices[0].CatalogUnchanged {
		t.Fatalf("expected catalogVersion on initial full state, got %+v", st.Devices)
	}
	ver := st.Devices[0].CatalogVersion

	// 4 more lite polls with matching catalogVersion
	var liteBody []byte
	for i := range 4 {
		rec = httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/game-control?lite=1&have="+st.Devices[0].ID+"="+ver, nil)
		a.manage(t.Context(), rec, req)
		if rec.Code != 200 {
			t.Fatalf("lite poll %d failed: %d %s", i, rec.Code, rec.Body.String())
		}
		liteBody = rec.Body.Bytes()
	}

	// Verify steady-state caching: 5 total State calls -> only /api/devices/ hit 5 times; all cached endpoints hit ONCE!
	for ep, want := range map[string]int{
		"/api/devices/":                  5,
		"/api/userinfo":                  1,
		"/api/status":                    1,
		"/api/devicesetting/all-devices": 1,
		"/api/acc-detail":                1,
		"/api/gamelist":                  1,
		"/api/areas/":                    1,
		"/api/recent-acc-gamelist":       1,
	} {
		if hits[ep] != want {
			t.Fatalf("endpoint %s: got %d hits, want %d (all hits=%v)", ep, hits[ep], want, hits)
		}
	}

	// Verify lite payload omits routes & gameMeta, keeps catalogUnchanged + gameUsage
	var liteSt gameState
	if err := json.Unmarshal(liteBody, &liteSt); err != nil {
		t.Fatal(err)
	}
	if !liteSt.Devices[0].CatalogUnchanged || len(liteSt.Devices[0].Routes) != 0 || len(liteSt.Devices[0].GameMeta) != 0 {
		t.Fatalf("expected lite catalogUnchanged=true with empty routes/gameMeta, got %+v", liteSt.Devices[0])
	}
	if liteSt.Devices[0].GameUsage["斯普拉遁3"].UseCount < 1 {
		t.Fatalf("expected compact gameUsage delta preserved in lite poll, got %+v", liteSt.Devices[0].GameUsage)
	}
	if len(liteBody) >= fullSize {
		t.Fatalf("expected lite payload (%d B) < full payload (%d B)", len(liteBody), fullSize)
	}

	// Manual refresh (?refresh=1) must bypass short caches but preserve 6h catalog cache
	rec = httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodGet, "/game-control?refresh=1", nil))
	if rec.Code != 200 {
		t.Fatalf("refresh=1 failed: %d %s", rec.Code, rec.Body.String())
	}
	for ep, want := range map[string]int{
		"/api/devices/":                  6,
		"/api/userinfo":                  2,
		"/api/status":                    2,
		"/api/devicesetting/all-devices": 2,
		"/api/acc-detail":                2,
		"/api/recent-acc-gamelist":       2,
		"/api/gamelist":                  1,
		"/api/areas/":                    1,
	} {
		if hits[ep] != want {
			t.Fatalf("after refresh=1 endpoint %s: got %d hits, want %d (all hits=%v)", ep, hits[ep], want, hits)
		}
	}

	// SetAutoAcc invalidates status + all-devices so read-back confirms true immediately
	rec = httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-account", strings.NewReader(`{"action":"auto-acc","device":"switch-aa:00:00:00:00:01","enabled":true}`)))
	if rec.Code != 200 {
		t.Fatalf("auto-acc failed: %d %s", rec.Code, rec.Body.String())
	}
	var autoSt gameState
	_ = json.Unmarshal(rec.Body.Bytes(), &autoSt)
	if !autoSt.Devices[0].AutoAcc {
		t.Fatalf("expected AutoAcc=true after cache invalidation, got %+v", autoSt.Devices[0])
	}

	// RefreshLatency invalidates acc-detail so new RTT=19 is returned immediately
	rec = httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-account", strings.NewReader(`{"action":"refresh-latency","device":"switch-aa:00:00:00:00:01"}`)))
	if rec.Code != 200 {
		t.Fatalf("refresh-latency failed: %d %s", rec.Code, rec.Body.String())
	}
	var latSt gameState
	_ = json.Unmarshal(rec.Body.Bytes(), &latSt)
	if latSt.Devices[0].AccDetail == nil || latSt.Devices[0].AccDetail.RTT != 19 {
		t.Fatalf("expected fresh RTT=19 after refresh-latency invalidation, got %+v", latSt.Devices[0].AccDetail)
	}
}

func TestUUReloginPreservesLocalPreferences(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/app/auth":
			w.Header().Set("Encryption", "false")
			w.Header().Set("Ntes-UU", "sms-sess-new-001")
			w.Write([]byte(`{"status":"ok"}`))
		case "/app/code", "/app/account/login":
			w.Header().Set("Encryption", "false")
			w.Write([]byte(`{"status":"ok"}`))
		case "/api/routers/":
			w.Write([]byte(`{"status":"ok","routers":[{"sn":"aa:bb:cc:dd:ee:ff.1","friendly_name":"客厅","type":"openwrt","active":true}]}`))
		case "/api/sess":
			w.Write([]byte(`{"status":"ok","sess":"sess-relogin"}`))
		case "/api/login-uu-sess", "/api/status", "/api/devicesetting/all-devices":
			w.Write([]byte(`{"status":"ok"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfgPath := filepath.Join(t.TempDir(), "uu-account.json")
	seed := uuAccountConfig{
		UUSessID: "old-expired-sess-1234",
		RouterSN: "aa:bb:cc:dd:ee:ff.1",
		Pinned:   map[string][]string{"aa:bb:cc:dd:ee:ff.1": {"switch-aa:00:00:00:00:01"}},
		DeviceTypes: map[string]map[string]string{
			"aa:bb:cc:dd:ee:ff.1": {"switch-aa:00:00:00:00:01": "ps5"},
		},
		GameUsage: map[string]map[string]uuGameUsage{
			"aa:bb:cc:dd:ee:ff.1|switch-aa:00:00:00:00:01": {"斯普拉遁3": {Count: 7, LastUsed: 1700000000}},
		},
	}
	raw, _ := json.Marshal(seed)
	if err := os.WriteFile(cfgPath, raw, 0600); err != nil {
		t.Fatal(err)
	}

	// 1. Fresh controller re-logins via Configure (manual uu_sess_id) -> must preserve Pinned, DeviceTypes, GameUsage
	u1 := newUUController()
	u1.baseURL = srv.URL
	u1.configPath = cfgPath
	u1.lanMAC = func() string { return "aa:bb:cc:dd:ee:ff" }
	if err := u1.Configure(t.Context(), gameAccountInput{SessID: "manual-new-sess-9999"}); err != nil {
		t.Fatalf("Configure failed: %v", err)
	}
	if len(u1.cfg.Pinned["aa:bb:cc:dd:ee:ff.1"]) != 1 || u1.cfg.DeviceTypes["aa:bb:cc:dd:ee:ff.1"]["switch-aa:00:00:00:00:01"] != "ps5" || u1.cfg.GameUsage["aa:bb:cc:dd:ee:ff.1|switch-aa:00:00:00:00:01"]["斯普拉遁3"].Count != 7 {
		t.Fatalf("Configure lost local preferences: %+v", u1.cfg)
	}

	// 2. Another fresh controller re-logins via SMS -> must also preserve Pinned, DeviceTypes, GameUsage
	u2 := newUUController()
	u2.baseURL = srv.URL
	u2.configPath = cfgPath
	u2.lanMAC = func() string { return "aa:bb:cc:dd:ee:ff" }
	if err := u2.SendSMSCode(t.Context(), "+86", "13800138000"); err != nil {
		t.Fatalf("SendSMSCode failed: %v", err)
	}
	if err := u2.LoginWithSMS(t.Context(), "+86", "13800138000", "123456", ""); err != nil {
		t.Fatalf("LoginWithSMS failed: %v", err)
	}
	if len(u2.cfg.Pinned["aa:bb:cc:dd:ee:ff.1"]) != 1 || u2.cfg.DeviceTypes["aa:bb:cc:dd:ee:ff.1"]["switch-aa:00:00:00:00:01"] != "ps5" || u2.cfg.GameUsage["aa:bb:cc:dd:ee:ff.1|switch-aa:00:00:00:00:01"]["斯普拉遁3"].Count != 7 {
		t.Fatalf("LoginWithSMS lost local preferences: %+v", u2.cfg)
	}
}

func TestUUDuplicateMACDevicesOnIPChange(t *testing.T) {
	var mu sync.Mutex
	oldAcced := true
	newAcced := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/routers/":
			json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"routers": []map[string]any{
					{"sn": "aa:bb:cc:dd:ee:ff.1", "type": "openwrt", "active": true},
				},
			})
		case "/api/sess":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "sess": "sess-1"})
		case "/api/login-uu-sess":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		case "/api/userinfo":
			json.NewEncoder(w).Encode(map[string]any{
				"status":      "ok",
				"vip":         "yes",
				"max_devices": 2,
			})
		case "/api/status":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "online": true})
		case "/api/devicesetting/all-devices":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		case "/api/areas/":
			json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"areas":  []map[string]any{{"name": "auto", "display": "自动"}},
			})
		case "/api/gamelist":
			json.NewEncoder(w).Encode(map[string]any{
				"status":   "ok",
				"gamelist": map[string]any{"switch": map[string]any{}},
			})
		case "/api/recent-acc-gamelist":
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "gamelist": []any{}})
		case "/api/devices/":
			oldStatus := "idle"
			if oldAcced {
				oldStatus = "acced"
			}
			newStatus := "idle"
			if newAcced {
				newStatus = "acced"
			}
			json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"online": true,
				"devices": []map[string]any{
					{
						"acc_status": oldStatus,
						"name":       "Switch",
						"deviceinfo": map[string]any{
							"hostname": "Switch (192.168.0.158)",
							"ip":       "192.168.0.158",
							"mac":      "78:81:8c:da:0b:b0",
							"type":     "switch",
							"acced":    oldAcced,
						},
					},
					{
						"acc_status": newStatus,
						"name":       "Switch",
						"deviceinfo": map[string]any{
							"hostname": "Switch (192.168.0.159)",
							"ip":       "192.168.0.159",
							"mac":      "78:81:8c:da:0b:b0",
							"type":     "switch",
							"acced":    newAcced,
						},
					},
				},
				"game_mode_setting": map[string]any{
					"device_setting": map[string]any{
						"switch-78:81:8c:da:0b:b0": map[string]any{
							"acc_mode":  "area",
							"area_name": "auto",
						},
					},
				},
			})
		case "/api/stop-acc":
			oldAcced = false
			newAcced = false
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		case "/api/acc-mode-setting":
			w.WriteHeader(200)
		case "/api/acc":
			var body struct {
				DeviceInfo uuDeviceInfo `json:"deviceinfo"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			if body.DeviceInfo.IP == "192.168.0.159" {
				newAcced = true
			} else {
				oldAcced = true
			}
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u := newUUController()
	u.baseURL = srv.URL
	u.configPath = filepath.Join(t.TempDir(), "uu-account.json")
	u.lanMAC = func() string { return "aa:bb:cc:dd:ee:ff" }
	u.lanOnline = func(_ context.Context, infos []uuDeviceInfo) (map[string]bool, bool) {
		out := make(map[string]bool, len(infos))
		for _, info := range infos {
			out[uuDeviceKey(info)] = true
		}
		return out, true
	}
	if err := u.Configure(t.Context(), gameAccountInput{SessID: "1234567890abcdef"}); err != nil {
		t.Fatal(err)
	}

	a := auth{controller: u}
	// Initial state: deduplicated to 1 device, keeping the accelerating .158 entry.
	rec := httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodGet, "/game-control", nil))
	if rec.Code != 200 {
		t.Fatalf("GET /game-control failed: %d %s", rec.Code, rec.Body.String())
	}
	var st gameState
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Devices) != 1 || st.Devices[0].IP != "192.168.0.158" || st.Devices[0].Active != "area|auto" {
		t.Fatalf("expected single active .158 device, got %+v", st.Devices)
	}

	// Stop acceleration on the deduplicated device must succeed (not 409).
	cmdBody, _ := json.Marshal(gameCommand{Device: st.Devices[0].ID, Revision: st.Devices[0].Revision, Action: "stop"})
	rec = httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-control", strings.NewReader(string(cmdBody))))
	if rec.Code != 200 {
		t.Fatalf("stop failed: %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Devices) != 1 || st.Devices[0].IP != "192.168.0.159" || st.Devices[0].Active != "" {
		t.Fatalf("expected single idle .159 device after stop, got %+v", st.Devices)
	}

	// Start acceleration now targets the new .159 IP.
	cmdBody, _ = json.Marshal(gameCommand{Device: st.Devices[0].ID, Revision: st.Devices[0].Revision, Action: "start", Route: "area|auto"})
	rec = httptest.NewRecorder()
	a.manage(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/game-control", strings.NewReader(string(cmdBody))))
	if rec.Code != 200 {
		t.Fatalf("start failed: %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Devices) != 1 || st.Devices[0].IP != "192.168.0.159" || st.Devices[0].Active != "area|auto" {
		t.Fatalf("expected single active .159 device after start, got %+v", st.Devices)
	}
}
