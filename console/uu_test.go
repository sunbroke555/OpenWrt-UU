package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
