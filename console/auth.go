package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/sergeymakinen/go-crypt/sha256"
	"github.com/sergeymakinen/go-crypt/sha512"
)

const cookieName = "__Host-uu"
const pinFile = "/var/run/uu-setup"
const ttl = time.Hour

func token(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func shadow() (string, error) {
	b, err := os.ReadFile("/etc/shadow")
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

type credentials struct{ Username, Password, Code string }
type session struct {
	hash    string
	expires time.Time
}
type auth struct {
	mu       sync.Mutex
	sessions map[string]session
	failures int
	blocked  time.Time
}

func (a *auth) authorized(r *http.Request, hash string, logout bool) bool {
	c, err := r.Cookie(cookieName)
	if err != nil || hash == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.sessions[c.Value]
	if logout || s.hash != hash || !s.expires.After(time.Now()) {
		delete(a.sessions, c.Value)
	}
	return ok && s.hash == hash && s.expires.After(time.Now())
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
	if setup {
		pin, err := os.ReadFile(pinFile)
		st, statErr := os.Stat(pinFile)
		valid = valid && err == nil && statErr == nil && len(pin) == 16 && time.Since(st.ModTime()) >= 0 && time.Since(st.ModTime()) < 10*time.Minute && subtle.ConstantTimeCompare(pin, []byte(strings.TrimSpace(c.Code))) == 1
	} else {
		valid = valid && validPassword(hash, c.Password)
	}
	if !valid {
		a.failures++
		if a.failures >= 5 {
			a.blocked = now.Add(time.Minute)
			a.failures = 0
		}
		http.Error(w, "账户、密码或配对码无效", 401)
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
		os.Remove(pinFile)
		hash, err = shadow()
		if err != nil || enableSSH(ctx) != nil {
			http.Error(w, "密码已保存，请在控制台检查 SSH 配置", 500)
			return
		}
	}
	a.failures = 0
	for k, s := range a.sessions {
		if !s.expires.After(now) || s.hash != hash {
			delete(a.sessions, k)
		}
	}
	if len(a.sessions) >= 16 {
		clear(a.sessions)
	}
	id := token(32)
	a.sessions[id] = session{hash, now.Add(ttl)}
	setCookie(w, id, int(ttl.Seconds()))
	w.WriteHeader(http.StatusNoContent)
}

func setCookie(w http.ResponseWriter, value string, age int) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: value, Path: "/", MaxAge: age, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
}
