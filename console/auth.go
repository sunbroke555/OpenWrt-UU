package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sergeymakinen/go-crypt/sha256"
	"github.com/sergeymakinen/go-crypt/sha512"
)

const cookieName = "__Host-uu"
const ttl = 30 * 24 * time.Hour
const renewWindow = 24 * time.Hour
const defaultSessionFile = "/etc/uu-console-sessions.json"

func token(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

var shadowPath = "/etc/shadow"

func shadow() (string, error) {
	b, err := os.ReadFile(shadowPath)
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		if strings.HasPrefix(line, "root:") {
			return strings.Split(line, ":")[1], nil
		}
	}
	return "", errors.New("missing root")
}

func validPassword(hash, password string) bool {
	switch {
	case strings.HasPrefix(hash, sha512.Prefix):
		return sha512.Check(hash, password) == nil
	case strings.HasPrefix(hash, sha256.Prefix):
		return sha256.Check(hash, password) == nil
	}
	return false
}

func changePassword(ctx context.Context, password string) error {
	cmd := exec.CommandContext(ctx, "passwd", "-a", "sha512", "root")
	cmd.Stdin = strings.NewReader(password + "\n" + password + "\n")
	if err := cmd.Run(); err != nil {
		return err
	}
	hash, err := shadow()
	if err != nil || !validPassword(hash, password) {
		return errors.New("passwd failed")
	}
	return nil
}

func enableSSH(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, "uci", "batch")
	cmd.Stdin = strings.NewReader("set dropbear.main.PasswordAuth='on'\nset dropbear.main.RootPasswordAuth='on'\ncommit dropbear\n")
	if err := cmd.Run(); err != nil {
		return err
	}
	return exec.CommandContext(ctx, "/etc/init.d/dropbear", "restart").Run()
}

type credentials struct{ Username, Password string }
type session struct {
	Hash    string    `json:"hash"`
	Expires time.Time `json:"expires"`
}
type auth struct {
	controller     gameController
	sessionFile    string
	mu             sync.Mutex
	sessions       map[string]session
	sessionsLoaded bool
	failures       int
	blocked        time.Time
}

func (a *auth) loadSessionsLocked() {
	if a.sessions == nil {
		a.sessions = make(map[string]session)
	}
	if a.sessionFile == "" || a.sessionsLoaded {
		return
	}
	a.sessionsLoaded = true
	raw, err := os.ReadFile(a.sessionFile)
	if err != nil {
		return
	}
	var saved map[string]session
	if json.Unmarshal(raw, &saved) != nil {
		return
	}
	now := time.Now()
	for id, s := range saved {
		if id != "" && s.Hash != "" && s.Expires.After(now) {
			a.sessions[id] = s
		}
	}
}

func (a *auth) persistSessionsLocked() {
	if a.sessionFile == "" {
		return
	}
	if len(a.sessions) == 0 {
		_ = os.Remove(a.sessionFile)
		return
	}
	if err := os.MkdirAll(filepath.Dir(a.sessionFile), 0755); err != nil {
		return
	}
	raw, err := json.Marshal(a.sessions)
	if err != nil {
		return
	}
	tmp := a.sessionFile + ".tmp"
	if err := os.WriteFile(tmp, raw, 0600); err != nil {
		return
	}
	if err := os.Rename(tmp, a.sessionFile); err != nil {
		_ = os.Remove(tmp)
	}
}

func (a *auth) checkSession(r *http.Request, hash string, logout bool) (bool, string) {
	c, err := r.Cookie(cookieName)
	if err != nil || hash == "" {
		return false, ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.loadSessionsLocked()
	s, ok := a.sessions[c.Value]
	now := time.Now()
	if !ok || logout || s.Hash != hash || !s.Expires.After(now) {
		if ok {
			delete(a.sessions, c.Value)
			a.persistSessionsLocked()
		}
		return false, ""
	}
	if s.Expires.Sub(now) < ttl-renewWindow {
		s.Expires = now.Add(ttl)
		a.sessions[c.Value] = s
		a.persistSessionsLocked()
		return true, c.Value
	}
	return true, ""
}

func (a *auth) authorized(r *http.Request, hash string, logout bool) bool {
	ok, _ := a.checkSession(r, hash, logout)
	return ok
}

func (a *auth) authorizedWithRenew(w http.ResponseWriter, r *http.Request, hash string, logout bool) bool {
	ok, renewed := a.checkSession(r, hash, logout)
	if ok && renewed != "" {
		setCookie(w, renewed, int(ttl.Seconds()))
	}
	return ok
}

func (a *auth) login(ctx context.Context, w http.ResponseWriter, c credentials, setup bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if now.Before(a.blocked) {
		http.Error(w, "请稍后重试", 429)
		return
	}
	hash, err := shadow()
	if err != nil {
		http.Error(w, "无法读取系统账户", 500)
		return
	}
	if setup != (hash == "") {
		http.Error(w, "账户状态已变化，请刷新页面", 409)
		return
	}
	valid := c.Username == "root" && len(c.Password) <= 128 && !strings.ContainsAny(c.Password, "\x00\r\n")
	if !setup {
		valid = valid && validPassword(hash, c.Password)
	}
	if !valid {
		a.failures++
		if a.failures >= 5 {
			a.blocked = now.Add(time.Minute)
			a.failures = 0
		}
		http.Error(w, "账户或密码无效", 401)
		return
	}
	if setup {
		if len([]rune(c.Password)) < 12 || len(bytes.TrimSpace([]byte(c.Password))) == 0 {
			http.Error(w, "请使用至少 12 个字符的密码", 400)
			return
		}
		if err := changePassword(ctx, c.Password); err != nil {
			http.Error(w, "设置失败，请检查系统账户并刷新", 500)
			return
		}
		hash, err = shadow()
		if err != nil || enableSSH(ctx) != nil {
			http.Error(w, "密码已保存，请在控制台检查 SSH 配置", 500)
			return
		}
	}
	a.failures = 0
	a.loadSessionsLocked()
	for k, s := range a.sessions {
		if !s.Expires.After(now) || s.Hash != hash {
			delete(a.sessions, k)
		}
	}
	if len(a.sessions) >= 16 {
		clear(a.sessions)
	}
	id := token(32)
	a.sessions[id] = session{Hash: hash, Expires: now.Add(ttl)}
	a.persistSessionsLocked()
	setCookie(w, id, int(ttl.Seconds()))
	w.WriteHeader(http.StatusNoContent)
}

func setCookie(w http.ResponseWriter, value string, age int) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: value, Path: "/", MaxAge: age, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
}
