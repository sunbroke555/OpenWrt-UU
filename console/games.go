package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

// A route is one valid game, region and server combination for a device.
// IDs are opaque. A device's ID must remain stable when its IP changes.
type gameRoute struct {
	ID     string `json:"id"`
	Game   string `json:"game"`
	Region string `json:"region"`
	Server string `json:"server"`
}

type gameAccDetail struct {
	NodeID         string  `json:"nodeId,omitempty"`
	LineID         string  `json:"lineId,omitempty"`
	NodeName       string  `json:"nodeName,omitempty"`
	LineName       string  `json:"lineName,omitempty"`
	ScoreName      string  `json:"scoreName,omitempty"`
	RTT            int     `json:"rtt"`
	Loss           float64 `json:"loss"`
	NATType        string  `json:"natType,omitempty"`
	DeviceToRouter int     `json:"deviceToRouter,omitempty"`
	RouterToAcc    int     `json:"routerToAcc,omitempty"`
	AccToGame      int     `json:"accToGame,omitempty"`
}

type gameAccNode struct {
	ID       string  `json:"id"`
	LineID   string  `json:"lineId,omitempty"`
	Name     string  `json:"name"`
	LineName string  `json:"lineName,omitempty"`
	Latency  int     `json:"latency,omitempty"`
	Loss     float64 `json:"loss,omitempty"`
}

type gameInfo struct {
	Icon     string `json:"icon,omitempty"`
	Letter   string `json:"letter,omitempty"`
	Hot      int    `json:"hot,omitempty"`
	Search   string `json:"search,omitempty"`
	UseCount int    `json:"useCount,omitempty"`
	LastUsed int64  `json:"lastUsed,omitempty"`
}

type gameUsage struct {
	UseCount int   `json:"useCount,omitempty"`
	LastUsed int64 `json:"lastUsed,omitempty"`
}

type gameDevice struct {
	ID               string               `json:"id"`
	Name             string               `json:"name"`
	IP               string               `json:"ip"`
	Platform         string               `json:"platform,omitempty"`
	DetectedPlatform string               `json:"detectedPlatform,omitempty"`
	Online           bool                 `json:"online"`
	OnlineUnknown    bool                 `json:"onlineUnknown,omitempty"`
	Active           string               `json:"active"` // empty only when idle
	ActiveRoute      *gameRoute           `json:"activeRoute,omitempty"`
	AccDetail        *gameAccDetail       `json:"accDetail,omitempty"`
	AccDuration      int64                `json:"accDuration"`
	HasDuration      bool                 `json:"hasDuration,omitempty"`
	AutoAcc          bool                 `json:"autoAcc,omitempty"`
	Favorite         bool                 `json:"favorite,omitempty"`
	RoutesError      bool                 `json:"routesError,omitempty"`
	Revision         string               `json:"revision"`
	CatalogVersion   string               `json:"catalogVersion,omitempty"`
	CatalogUnchanged bool                 `json:"catalogUnchanged,omitempty"`
	GameUsage        map[string]gameUsage `json:"gameUsage,omitempty"`
	Routes           []gameRoute          `json:"routes"`
	GameMeta         map[string]gameInfo  `json:"gameMeta,omitempty"`
}

type gameRouter struct {
	SN      string `json:"sn"`
	Name    string `json:"name"`
	Model   string `json:"model,omitempty"`
	Type    string `json:"type,omitempty"`
	Version string `json:"version,omitempty"`
	Active  bool   `json:"active"`
	Current bool   `json:"current"`
}

type gameMembership struct {
	Nickname      string `json:"nickname,omitempty"`
	Mobile        string `json:"mobile,omitempty"`
	VIP           string `json:"vip"`
	Active        bool   `json:"active"`
	ExpireTime    int64  `json:"expireTime,omitempty"`
	RemainSeconds int64  `json:"remainSeconds,omitempty"`
	MaxDevices    int    `json:"maxDevices,omitempty"`
	MaxAutoAcc    int    `json:"maxAutoAcc,omitempty"`
	MaxRouters    int    `json:"maxRouters,omitempty"`
}

type gameState struct {
	Devices         []gameDevice    `json:"devices"`
	Limit           int             `json:"limit"` // zero when unspecified
	Membership      *gameMembership `json:"membership,omitempty"`
	NeedsAuth       bool            `json:"needsAuth,omitempty"`
	RouterSN        string          `json:"routerSn,omitempty"`
	Routers         []gameRouter    `json:"routers,omitempty"`
	RefreshInterval int             `json:"refreshInterval,omitempty"`
}

type gameCommand struct {
	Device   string `json:"device"`
	Revision string `json:"revision"`
	Action   string `json:"action"`
	Route    string `json:"route"`
}

type gameAccountInput struct {
	Action      string `json:"action,omitempty"`
	CountryCode string `json:"countryCode,omitempty"`
	Mobile      string `json:"mobile,omitempty"`
	Code        string `json:"code,omitempty"`
	SessID      string `json:"sessId,omitempty"`
	RouterSN    string `json:"routerSn,omitempty"`
	Device      string `json:"device,omitempty"`
	Enabled     bool   `json:"enabled,omitempty"`
	Clear       bool   `json:"clear,omitempty"`
	Name        string `json:"name,omitempty"`
	Platform    string `json:"platform,omitempty"`
	NodeID      string `json:"nodeId,omitempty"`
	LineID      string `json:"lineId,omitempty"`
	AutoNode    bool   `json:"autoNode,omitempty"`
	Refresh     bool   `json:"refresh,omitempty"`
}

type gameAccountStore interface {
	Configure(context.Context, gameAccountInput) error
	SendSMSCode(ctx context.Context, countryCode, mobile string) error
	LoginWithSMS(ctx context.Context, countryCode, mobile, code, routerSN string) error
	SwitchRouter(ctx context.Context, routerSN string) error
	SetAutoAcc(ctx context.Context, deviceID string, enabled bool) error
	SetFavorite(ctx context.Context, deviceID string, enabled bool) error
	RefreshLatency(ctx context.Context, deviceID string) error
	ListNodes(ctx context.Context, deviceID string, refresh bool) ([]gameAccNode, error)
	SwitchNode(ctx context.Context, deviceID, nodeID, lineID string, autoNode bool) error
	RenameDevice(ctx context.Context, deviceID, name string) error
	SetDevicePlatform(ctx context.Context, deviceID, platform string) error
}

// A controller must operate on exactly one device, honor Revision and never
// restart the plugin.
type gameController interface {
	State(context.Context) (gameState, error)
	Apply(context.Context, gameCommand) error
}

// gameStateRefresher is optionally implemented by controllers that cache
// semi-static upstream metadata and allow explicit cache bypass on manual refresh.
type gameStateRefresher interface {
	StateWithRefresh(ctx context.Context, forceRefresh bool) (gameState, error)
}

func parseCatalogVersions(values []string) map[string]string {
	if len(values) == 0 {
		return nil
	}
	have := make(map[string]string, len(values))
	for _, entry := range values {
		idx := strings.LastIndex(entry, "=")
		if idx <= 0 || idx >= len(entry)-1 {
			continue
		}
		devID := entry[:idx]
		ver := entry[idx+1:]
		if devID != "" && ver != "" {
			have[devID] = ver
		}
	}
	return have
}

func applyLiteCatalogFilter(state gameState, have map[string]string) gameState {
	if len(have) == 0 || len(state.Devices) == 0 {
		return state
	}
	devs := make([]gameDevice, len(state.Devices))
	copy(devs, state.Devices)
	for i := range devs {
		d := &devs[i]
		if d.CatalogVersion == "" || d.RoutesError || have[d.ID] != d.CatalogVersion {
			continue
		}
		if len(d.GameMeta) > 0 {
			usage := make(map[string]gameUsage)
			for gName, info := range d.GameMeta {
				if info.UseCount > 0 || info.LastUsed > 0 {
					usage[gName] = gameUsage{UseCount: info.UseCount, LastUsed: info.LastUsed}
				}
			}
			if len(usage) > 0 {
				d.GameUsage = usage
			}
		}
		d.CatalogUnchanged = true
		d.Routes = []gameRoute{}
		d.GameMeta = nil
	}
	state.Devices = devs
	return state
}

//go:embed games.html
var gamePage []byte

func (s gameState) validate(c gameCommand) bool {
	var target *gameDevice
	used := 0
	for i := range s.Devices {
		d := &s.Devices[i]
		if d.Active != "" {
			used++
		}
		if d.ID == c.Device {
			if target != nil {
				return false
			}
			target = d
		}
	}
	if target == nil || c.Device == "" || c.Revision == "" || c.Revision != target.Revision {
		return false
	}
	if c.Action == "stop" {
		return target.Active != "" && c.Route == ""
	}
	if !target.Online || c.Route == "" || c.Route == target.Active {
		return false
	}
	switch c.Action {
	case "start":
		if target.Active != "" || (s.Limit > 0 && used >= s.Limit) {
			return false
		}
	case "switch":
		if target.Active == "" {
			return false
		}
	default:
		return false
	}
	for _, r := range target.Routes {
		if r.ID == c.Route {
			return true
		}
	}
	return false
}

// games is reached only after the console's session and origin checks.
func (a *auth) games(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	if a.controller == nil {
		http.Error(w, "尚未接入游戏控制服务", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if r.Method == http.MethodGet && r.URL.Path == "/games" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(gamePage)
		return
	}
	if r.URL.Path == "/game-account" {
		if r.Method != http.MethodPost {
			http.Error(w, "操作不支持", 405)
			return
		}
		store, ok := a.controller.(gameAccountStore)
		if !ok {
			http.Error(w, "当前服务不支持网页配置账号", 400)
			return
		}
		var in gameAccountInput
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if dec.Decode(&in) != nil || dec.Decode(new(any)) != io.EOF {
			http.Error(w, "账号参数无效", 400)
			return
		}
		if !mutation.TryLock() {
			http.Error(w, "另有操作正在进行，请稍后刷新", 409)
			return
		}
		defer mutation.Unlock()
		switch in.Action {
		case "send-code":
			if err := store.SendSMSCode(ctx, in.CountryCode, in.Mobile); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			sendJSON(w, map[string]string{"status": "ok"})
			return
		case "sms-login":
			if err := store.LoginWithSMS(ctx, in.CountryCode, in.Mobile, in.Code, in.RouterSN); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
		case "switch-router":
			if err := store.SwitchRouter(ctx, in.RouterSN); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			state, err := a.controller.State(ctx)
			if err != nil || state.RouterSN != in.RouterSN {
				http.Error(w, "尚未确认路由器切换结果，请稍后刷新", 502)
				return
			}
			sendJSON(w, state)
			return
		case "auto-acc":
			if err := store.SetAutoAcc(ctx, in.Device, in.Enabled); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			state, err := a.controller.State(ctx)
			confirmed := false
			for _, d := range state.Devices {
				if d.ID == in.Device && d.AutoAcc == in.Enabled {
					confirmed = true
					break
				}
			}
			if err != nil || !confirmed {
				http.Error(w, "尚未确认自动加速状态变化，请稍后刷新", 502)
				return
			}
			sendJSON(w, state)
			return
		case "favorite":
			if err := store.SetFavorite(ctx, in.Device, in.Enabled); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			state, err := a.controller.State(ctx)
			confirmed := false
			for _, d := range state.Devices {
				if d.ID == in.Device && d.Favorite == in.Enabled {
					confirmed = true
					break
				}
			}
			if err != nil || !confirmed {
				http.Error(w, "尚未确认本地置顶状态变化，请稍后刷新", 502)
				return
			}
			sendJSON(w, state)
			return
		case "refresh-latency":
			if err := store.RefreshLatency(ctx, in.Device); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			state, err := a.controller.State(ctx)
			if err != nil {
				http.Error(w, "已触发测速，但无法读取最新延迟状态", 502)
				return
			}
			sendJSON(w, state)
			return
		case "list-nodes":
			nodes, err := store.ListNodes(ctx, in.Device, in.Refresh)
			if err != nil {
				http.Error(w, err.Error(), 502)
				return
			}
			sendJSON(w, map[string]any{"nodes": nodes})
			return
		case "switch-node":
			if err := store.SwitchNode(ctx, in.Device, in.NodeID, in.LineID, in.AutoNode); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			state, err := a.controller.State(ctx)
			confirmed := false
			for _, d := range state.Devices {
				if d.ID == in.Device && d.Active != "" {
					confirmed = true
					break
				}
			}
			if err != nil || !confirmed {
				http.Error(w, "已提交节点切换，但尚未确认加速恢复，请刷新核实", 502)
				return
			}
			sendJSON(w, state)
			return
		case "rename-device":
			if err := store.RenameDevice(ctx, in.Device, in.Name); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			state, err := a.controller.State(ctx)
			if err != nil {
				http.Error(w, "已提交名称修改，但无法读取最新设备状态", 502)
				return
			}
			sendJSON(w, state)
			return
		case "set-device-type":
			if err := store.SetDevicePlatform(ctx, in.Device, in.Platform); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			state, err := a.controller.State(ctx)
			if err != nil {
				http.Error(w, "已保存设备类型设置，但无法读取最新设备状态", 502)
				return
			}
			sendJSON(w, state)
			return
		default:
			if err := store.Configure(ctx, in); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
		}
		state, err := a.controller.State(ctx)
		if err != nil {
			http.Error(w, "已保存账号配置，但无法读取主机状态", 502)
			return
		}
		sendJSON(w, state)
		return
	}
	if r.URL.Path != "/game-control" {
		http.NotFound(w, r)
		return
	}
	var c gameCommand
	if r.Method == http.MethodPost {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if dec.Decode(&c) != nil || dec.Decode(new(any)) != io.EOF {
			http.Error(w, "操作参数无效", 400)
			return
		}
		if !mutation.TryLock() {
			http.Error(w, "另有操作正在进行，请稍后刷新", 409)
			return
		}
		defer mutation.Unlock()
		if pending() > 0 || powerPending.After(time.Now()) {
			http.Error(w, "系统配置正在变更", 409)
			return
		}
	} else if r.Method != http.MethodGet {
		http.Error(w, "操作不支持", 405)
		return
	}
	forceRefresh := r.Method == http.MethodGet && r.URL.Query().Get("refresh") == "1"
	var (
		state gameState
		err   error
	)
	if forceRefresh {
		if ref, ok := a.controller.(gameStateRefresher); ok {
			state, err = ref.StateWithRefresh(ctx, true)
		} else {
			state, err = a.controller.State(ctx)
		}
	} else {
		state, err = a.controller.State(ctx)
	}
	if err != nil {
		http.Error(w, "无法读取主机状态", 502)
		return
	}
	if r.Method == http.MethodPost {
		if !state.validate(c) {
			http.Error(w, "主机状态或可用区服已变化，请刷新", 409)
			return
		}
		if err = a.controller.Apply(ctx, c); err != nil {
			http.Error(w, "无法确认操作结果，请刷新核实", 502)
			return
		}
		// A successful submission alone does not prove that acceleration started.
		state, err = a.controller.State(ctx)
		confirmed := false
		for _, d := range state.Devices {
			if d.ID == c.Device && d.Active == c.Route {
				confirmed = true
			}
		}
		if err != nil || !confirmed {
			http.Error(w, "尚未确认状态变化，请稍后刷新", 502)
			return
		}
	} else if r.URL.Query().Get("lite") == "1" {
		state = applyLiteCatalogFilter(state, parseCatalogVersions(r.URL.Query()["have"]))
	}
	sendJSON(w, state)
}
