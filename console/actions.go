package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

var mutation sync.Mutex
var powerPending time.Time

func sendJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (a *auth) password(ctx context.Context, old, new string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	hash, err := shadow()
	if err != nil || !validPassword(hash, old) {
		return errors.New("当前密码不正确")
	}
	if len([]rune(new)) < 12 || len(new) > 128 || strings.TrimSpace(new) == "" || strings.ContainsAny(new, "\x00\n\r") {
		return errors.New("新密码至少 12 个字符且不超过 128 字节")
	}
	if new == old {
		return errors.New("新旧密码不能相同")
	}
	if err = changePassword(ctx, new); err != nil {
		return errors.New("密码修改失败")
	}
	clear(a.sessions)
	a.persistSessionsLocked()
	return nil
}

func (a *auth) manage(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if path == "/games" || path == "/game-control" || path == "/game-account" {
		a.games(ctx, w, r)
		return
	}
	if r.Method == "GET" {
		switch path {
		case "/stats":
			sendJSON(w, stats())
		case "/devices":
			list, ok := detect(ctx)
			sendJSON(w, map[string]any{"devices": list, "rules": ok, "gateway": gateway()})
		case "/network":
			sendJSON(w, config(ctx))
		case "/release":
			info, e := releaseImage(ctx)
			if e != nil {
				http.Error(w, e.Error(), 502)
				return
			}
			sendJSON(w, info)
		default:
			http.NotFound(w, r)
		}
		return
	}
	var input struct {
		Old, New, IP, Confirm string
		Network               networkConfig
		Image                 image
	}
	if path != "/upload" {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&input); err != nil {
			http.Error(w, "请求无效", 400)
			return
		}
	}
	if path == "/ping" {
		sendJSON(w, map[string]string{"result": ping(ctx, input.IP)})
		return
	}
	if !mutation.TryLock() {
		http.Error(w, "有其他操作正在执行", 409)
		return
	}
	defer mutation.Unlock()
	if powerPending.After(time.Now()) {
		http.Error(w, "系统正在重启", 409)
		return
	}
	if path != "/confirm" && path != "/rollback" && pending() > 0 {
		http.Error(w, "请先确认或撤销网络变更", 409)
		return
	}
	var e error
	switch path {
	case "/password":
		e = a.password(ctx, input.Old, input.New)
		if e == nil {
			setCookie(w, "", -1)
		}
	case "/network":
		e = applyNetwork(ctx, input.Network)
	case "/confirm", "/rollback":
		e = finishNetwork(path == "/confirm")
	case "/restart", "/update", "/start", "/stop":
		if err := exec.CommandContext(ctx, "uuctl", path[1:]).Run(); err != nil {
			e = errors.New("操作失败，请查看启动日志")
		}
	case "/upload":
		info := image{r.URL.Query().Get("name"), strings.ToLower(r.URL.Query().Get("sha"))}
		e = prepareImage(ctx, info, r.Body)
		if e == nil {
			sendJSON(w, info)
			return
		}
	case "/download":
		info, err := releaseImage(ctx)
		if err != nil {
			e = err
			break
		}
		if info != input.Image {
			e = errors.New("版本清单已变更，请重新检查")
			break
		}
		stream, err := fetch(ctx, info.Name)
		if err != nil {
			e = err
			break
		}
		defer stream.Close()
		e = prepareImage(ctx, info, stream)
		if e == nil {
			sendJSON(w, info)
			return
		}
	case "/reboot", "/upgrade":
		if path == "/upgrade" {
			if staged.SHA256 == "" || staged != input.Image || input.Confirm != "UPGRADE" {
				e = errors.New("请先校验固件并确认升级")
				break
			}
			if e = verifyImage(ctx, staged.SHA256); e != nil {
				break
			}
		} else if input.Confirm != "REBOOT" {
			e = errors.New("请确认重启")
			break
		}
		if e = schedule(path == "/upgrade"); e == nil {
			powerPending = time.Now().Add(2 * time.Minute)
		}
	case "/discard":
		staged = image{}
		os.Remove(imageFile)
	default:
		http.NotFound(w, r)
		return
	}
	if e != nil {
		http.Error(w, e.Error(), 400)
		return
	}
	w.WriteHeader(204)
}
