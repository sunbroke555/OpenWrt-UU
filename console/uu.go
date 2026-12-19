package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	uuDefaultBaseURL    = "https://router.uu.163.com"
	uuAccountConfigPath = "/etc/uu-account.json"
	uuCatalogTTL        = 6 * time.Hour
	uuUserInfoTTL       = 30 * time.Minute
	uuAllDevicesTTL     = 10 * time.Minute
	uuStatusTTL         = 2 * time.Minute
	uuRecentTTL         = 15 * time.Minute
	uuAccDetailTTL      = 30 * time.Second
	uuAppSignKey        = "60c3ccbe5ad4748a579fa80fef7161a6"
)

var errUUAuthExpired = errors.New("网易 UU 登录已失效，请重新登录")

func uuIsAuthExpiredStatus(status string) bool {
	s := strings.ToLower(strings.TrimSpace(status))
	if s == "" || s == "ok" {
		return false
	}
	return strings.Contains(s, "logged_out") ||
		strings.Contains(s, "invalid_uu_sess") ||
		strings.Contains(s, "invalid_session") ||
		strings.Contains(s, "session_expired") ||
		s == "unauthorized" || s == "need_login" || s == "not_login"
}

type uuGameUsage struct {
	Count    int   `json:"count"`
	LastUsed int64 `json:"last_used,omitempty"`
}

type uuAccountConfig struct {
	UUSessID    string                            `json:"uu_sess_id"`
	DeviceID    string                            `json:"device_id,omitempty"`
	RouterSN    string                            `json:"router_sn,omitempty"`
	Pinned      map[string][]string               `json:"pinned,omitempty"`
	DeviceTypes map[string]map[string]string      `json:"device_types,omitempty"`
	GameUsage   map[string]map[string]uuGameUsage `json:"game_usage,omitempty"`
}

type uuRouterInfo struct {
	SN           string `json:"sn"`
	Name         string `json:"name"`
	FriendlyName string `json:"friendly_name"`
	Model        string `json:"model"`
	Type         string `json:"type"`
	Version      string `json:"version"`
	Active       bool   `json:"active"`
}

type uuCatalogCache struct {
	version    string
	routes     []gameRoute
	meta       map[string]gameInfo
	zoneAuto   map[string]bool
	serverAuto map[string]bool
	fetchedAt  time.Time
}

type uuRecentCache struct {
	games     []string
	fetchedAt time.Time
}

type uuAccDetailCache struct {
	detail    *gameAccDetail
	fetchedAt time.Time
}

type uuController struct {
	baseURL    string
	configPath string
	client     *http.Client
	lanMAC     func() string
	lanOnline  func(ctx context.Context, infos []uuDeviceInfo) (map[string]bool, bool)

	mu              sync.Mutex
	loaded          bool
	cfg             uuAccountConfig
	routerSN        string
	routerType      string
	routers         []uuRouterInfo
	sess            string
	catalog         map[string]uuCatalogCache
	recent          map[string]uuRecentCache
	accDetails      map[string]uuAccDetailCache
	lastObserved    map[string]string
	cachedUser      uuUserInfoResp
	userFetchedAt   time.Time
	cachedStatus    uuStatusResp
	statusFetchedAt time.Time
	cachedAutoAcc   map[string]bool
	allDevFetchedAt time.Time
	pendingDeviceID string
	pendingSessID   string
	pendingMobile   string
	pendingTimes    int
}

func newUUController() *uuController {
	return &uuController{
		baseURL:    uuDefaultBaseURL,
		configPath: uuAccountConfigPath,
		client:     &http.Client{Timeout: 15 * time.Second},
		lanMAC: func() string {
			_, mac := address("br-lan")
			return mac
		},
		lanOnline:    probeLANOnline,
		catalog:      make(map[string]uuCatalogCache),
		recent:       make(map[string]uuRecentCache),
		accDetails:   make(map[string]uuAccDetailCache),
		lastObserved: make(map[string]string),
	}
}

func (u *uuController) loadConfigLocked() error {
	if u.loaded {
		return nil
	}
	data, err := os.ReadFile(u.configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			u.loaded = true
			return nil
		}
		return err
	}
	var cfg uuAccountConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return err
	}
	cfg.UUSessID = strings.TrimSpace(cfg.UUSessID)
	cfg.DeviceID = strings.TrimSpace(cfg.DeviceID)
	cfg.RouterSN = strings.TrimSpace(cfg.RouterSN)
	u.cfg = cfg
	u.loaded = true
	return nil
}

func (u *uuController) clearDynamicCachesLocked(clearUser bool) {
	u.statusFetchedAt = time.Time{}
	u.cachedStatus = uuStatusResp{}
	u.allDevFetchedAt = time.Time{}
	u.cachedAutoAcc = nil
	clear(u.accDetails)
	clear(u.recent)
	clear(u.lastObserved)
	if clearUser {
		u.userFetchedAt = time.Time{}
		u.cachedUser = uuUserInfoResp{}
	}
}

func (u *uuController) saveConfigLocked(cfg uuAccountConfig, clearCfg bool) error {
	if err := os.MkdirAll(filepath.Dir(u.configPath), 0755); err != nil {
		return errors.New("无法创建配置目录")
	}
	if clearCfg {
		if err := os.Remove(u.configPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return errors.New("清除配置失败")
		}
	} else {
		raw, _ := json.MarshalIndent(cfg, "", "  ")
		tmp := u.configPath + ".tmp"
		if err := os.WriteFile(tmp, raw, 0600); err != nil {
			return errors.New("保存配置失败")
		}
		if err := os.Rename(tmp, u.configPath); err != nil {
			os.Remove(tmp)
			return errors.New("保存配置失败")
		}
	}
	u.cfg = cfg
	u.loaded = true
	u.routerSN = ""
	u.routerType = ""
	u.routers = nil
	u.sess = ""
	clear(u.catalog)
	u.clearDynamicCachesLocked(true)
	return nil
}

func (u *uuController) writeConfigKeepSessionLocked(cfg uuAccountConfig) error {
	if err := os.MkdirAll(filepath.Dir(u.configPath), 0755); err != nil {
		return errors.New("无法创建配置目录")
	}
	raw, _ := json.MarshalIndent(cfg, "", "  ")
	tmp := u.configPath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0600); err != nil {
		return errors.New("保存配置失败")
	}
	if err := os.Rename(tmp, u.configPath); err != nil {
		os.Remove(tmp)
		return errors.New("保存配置失败")
	}
	u.cfg = cfg
	u.loaded = true
	return nil
}

type neighEntry struct {
	ip    string
	state string
}

type neighTable struct {
	byMAC   map[string][]neighEntry
	byIP    map[string]string
	ipToMAC map[string]string
}

func parseNeighOutput(out string) neighTable {
	t := neighTable{
		byMAC:   make(map[string][]neighEntry),
		byIP:    make(map[string]string),
		ipToMAC: make(map[string]string),
	}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		ip := f[0]
		state := strings.ToUpper(f[len(f)-1])
		if prev, ok := t.byIP[ip]; !ok || (!isNeighFresh(prev) && isNeighFresh(state)) {
			t.byIP[ip] = state
		}
		for i := 1; i+1 < len(f); i++ {
			if f[i] == "lladdr" {
				mac := strings.ToLower(f[i+1])
				t.byMAC[mac] = append(t.byMAC[mac], neighEntry{ip: ip, state: state})
				if prevMAC, ok := t.ipToMAC[ip]; !ok || (isNeighFresh(state) && prevMAC != mac) {
					t.ipToMAC[ip] = mac
				}
				break
			}
		}
	}
	return t
}

func isNeighFresh(state string) bool {
	switch state {
	case "REACHABLE", "DELAY", "PROBE", "PERMANENT":
		return true
	}
	return false
}

// matchNeighOnline matches a device against a parsed br-lan neighbor table.
// Order-independent across multiple IPs for the same MAC; never matches an IP owned by a different MAC.
func matchNeighOnline(info uuDeviceInfo, nt neighTable) bool {
	mac := strings.ToLower(strings.TrimSpace(info.MAC))
	ip := strings.TrimSpace(info.IP)
	if mac != "" {
		if entries := nt.byMAC[mac]; len(entries) > 0 {
			if ip != "" {
				hasExact := false
				for _, e := range entries {
					if e.ip == ip {
						hasExact = true
						if isNeighFresh(e.state) {
							return true
						}
					}
				}
				if hasExact {
					// If the exact (ip, mac) entry exists and is not fresh, still check
					// whether any other entry for this exact MAC is currently fresh.
				}
			}
			for _, e := range entries {
				if isNeighFresh(e.state) {
					return true
				}
			}
			return false
		}
		// Only fall back to IP if the neighbor table has no conflicting MAC for that IP.
		if ip != "" {
			if ownerMAC := nt.ipToMAC[ip]; ownerMAC == "" || ownerMAC == mac {
				if st, found := nt.byIP[ip]; found {
					return isNeighFresh(st)
				}
			}
		}
		return false
	}
	if ip != "" {
		if st, found := nt.byIP[ip]; found {
			return isNeighFresh(st)
		}
	}
	return false
}

// probeLANOnline determines per-device online state on the local br-lan bridge
// using `ip -4 neigh show dev br-lan` plus a brief UDP trigger so live hosts
// that drop ICMP still answer kernel ARP resolution.
func probeLANOnline(ctx context.Context, infos []uuDeviceInfo) (map[string]bool, bool) {
	if len(infos) == 0 {
		return map[string]bool{}, true
	}
	readNeigh := func() (neighTable, bool) {
		out, err := exec.CommandContext(ctx, "ip", "-4", "neigh", "show", "dev", "br-lan").Output()
		if err != nil {
			return neighTable{}, false
		}
		return parseNeighOutput(string(out)), true
	}

	nt, ok := readNeigh()
	if !ok {
		return nil, false
	}

	result := make(map[string]bool, len(infos))
	var needProbe []uuDeviceInfo
	for _, info := range infos {
		key := uuDeviceKey(info)
		if matchNeighOnline(info, nt) {
			result[key] = true
			continue
		}
		if strings.TrimSpace(info.IP) == "" {
			result[key] = false
			continue
		}
		needProbe = append(needProbe, info)
	}

	if len(needProbe) > 0 {
		// Trigger kernel ARP Who-Has on br-lan via a 1-byte UDP datagram to port 9 (discard).
		for _, info := range needProbe {
			ip := net.ParseIP(strings.TrimSpace(info.IP))
			if ip == nil || ip.To4() == nil {
				continue
			}
			if conn, err := net.DialTimeout("udp4", net.JoinHostPort(ip.String(), "9"), 80*time.Millisecond); err == nil {
				_, _ = conn.Write([]byte{0})
				_ = conn.Close()
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(250 * time.Millisecond):
		}
		if nt2, ok2 := readNeigh(); ok2 {
			nt = nt2
		}
		for _, info := range needProbe {
			key := uuDeviceKey(info)
			result[key] = matchNeighOnline(info, nt)
		}
	}
	return result, true
}

func uuRandomDeviceID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		sum := sha256.Sum256([]byte(strconv.FormatInt(time.Now().UnixNano(), 10)))
		return hex.EncodeToString(sum[:8])
	}
	return hex.EncodeToString(b[:])
}

// uuOffsetDeviceID applies the +2 Caesar shift expected in the EAD header
// (DeviceId.getOffsetDeviceId in the official client).
func uuOffsetDeviceID(s string) string {
	out := make([]byte, len(s))
	for i := range len(s) {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z':
			c = 'a' + (c-'a'+2)%26
		case c >= 'A' && c <= 'Z':
			c = 'A' + (c-'A'+2)%26
		case c >= '0' && c <= '9':
			c = '0' + (c-'0'+2)%10
		}
		out[i] = c
	}
	return string(out)
}

func uuAESKey(deviceID string) []byte {
	raw := []byte(deviceID)
	if len(raw) >= 16 {
		return raw[:16]
	}
	sum := md5.Sum(raw)
	return sum[:]
}

func uuEncryptBody(plain []byte, deviceID string) (string, error) {
	blk, err := aes.NewCipher(uuAESKey(deviceID))
	if err != nil {
		return "", err
	}
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	buf := make([]byte, len(plain)+pad)
	copy(buf, plain)
	for i := len(plain); i < len(buf); i++ {
		buf[i] = byte(pad)
	}
	out := make([]byte, len(buf))
	for off := 0; off < len(buf); off += aes.BlockSize {
		blk.Encrypt(out[off:off+aes.BlockSize], buf[off:off+aes.BlockSize])
	}
	return base64.StdEncoding.EncodeToString(out), nil
}

func uuDecryptBody(b64 string, deviceID string) ([]byte, error) {
	ct, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, err
	}
	if len(ct) == 0 || len(ct)%aes.BlockSize != 0 {
		return nil, errors.New("响应密文长度无效")
	}
	blk, err := aes.NewCipher(uuAESKey(deviceID))
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(ct))
	for off := 0; off < len(ct); off += aes.BlockSize {
		blk.Decrypt(out[off:off+aes.BlockSize], ct[off:off+aes.BlockSize])
	}
	pad := int(out[len(out)-1])
	if pad < 1 || pad > aes.BlockSize || pad > len(out) {
		return nil, errors.New("响应密文填充无效")
	}
	for i := len(out) - pad; i < len(out); i++ {
		if int(out[i]) != pad {
			return nil, errors.New("响应密文填充无效")
		}
	}
	return out[:len(out)-pad], nil
}

// uuEncodePostContent matches the client's URL encoding before MD5 signing:
// unescaped set is [A-Za-z0-9._-~/], all other bytes are %XX uppercase.
func uuEncodePostContent(s string) string {
	var b strings.Builder
	b.Grow(len(s) * 2)
	const hexDigits = "0123456789ABCDEF"
	for i := range len(s) {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' || c == '/' {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0x0f])
		}
	}
	return b.String()
}

func uuSign(query, seed, plainBody string) string {
	var b strings.Builder
	if query != "" {
		b.WriteString(query)
		b.WriteString("&seed=")
	} else {
		b.WriteString("seed=")
	}
	b.WriteString(seed)
	b.WriteString("&key=")
	b.WriteString(uuAppSignKey)
	if plainBody != "" {
		b.WriteString("&post_content=")
		b.WriteString(uuEncodePostContent(plainBody))
	}
	sum := md5.Sum([]byte(b.String()))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

func (u *uuController) doApp(ctx context.Context, path string, body any, deviceID, uuSessID string, out any) (string, error) {
	seed := strconv.FormatInt(time.Now().Unix(), 10)
	var plain string
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return "", err
		}
		plain = string(raw)
		enc, err := uuEncryptBody(raw, deviceID)
		if err != nil {
			return "", err
		}
		rdr = strings.NewReader(enc)
	}
	sign := uuSign("", seed, plain)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.baseURL+path, rdr)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	req.Header.Set("SystemType", "android")
	req.Header.Set("SystemVersion", "33")
	req.Header.Set("AppVersion", "651")
	req.Header.Set("AppVersionCode", "6.6.1")
	req.Header.Set("BundleId", "com.netease.uurouter")
	req.Header.Set("Channel", "official")
	req.Header.Set("Locale", "zh_CN")
	req.Header.Set("ConnectMode", "domain")
	req.Header.Set("RN-Version", "254")
	req.Header.Set("Abi", "arm64-v8a")
	req.Header.Set("UUBarCommit", "2fc0906")
	req.Header.Set("EAD", uuOffsetDeviceID(deviceID))
	req.Header.Set("Seed", seed)
	req.Header.Set("Sign", sign)
	if uuSessID != "" {
		req.Header.Set("Ntes-UU", uuSessID)
	}
	resp, err := u.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("uu app %s: http %d", path, resp.StatusCode)
	}
	respSess := strings.TrimSpace(resp.Header.Get("Ntes-UU"))
	trimmed := bytes.TrimSpace(raw)
	if out == nil || len(trimmed) == 0 {
		return respSess, nil
	}
	if !strings.EqualFold(strings.TrimSpace(resp.Header.Get("Encryption")), "false") {
		dec, err := uuDecryptBody(string(trimmed), deviceID)
		if err != nil {
			return respSess, err
		}
		trimmed = dec
	}
	return respSess, json.Unmarshal(trimmed, out)
}

func normalizePhone(countryCode, mobile string) (string, string, error) {
	cc := strings.TrimPrefix(strings.TrimSpace(countryCode), "+")
	if cc == "" {
		cc = "86"
	}
	for i := range len(cc) {
		if cc[i] < '0' || cc[i] > '9' {
			return "", "", errors.New("国家/地区区号格式无效")
		}
	}
	m := strings.TrimSpace(mobile)
	if len(m) < 6 || len(m) > 15 {
		return "", "", errors.New("请输入有效的手机号")
	}
	for i := range len(m) {
		if m[i] < '0' || m[i] > '9' {
			return "", "", errors.New("手机号只能包含数字")
		}
	}
	return cc, m, nil
}

// SendSMSCode initializes an app session via /app/auth and requests an SMS login code via /app/code.
func (u *uuController) SendSMSCode(ctx context.Context, countryCode, mobile string) error {
	cc, m, err := normalizePhone(countryCode, mobile)
	if err != nil {
		return err
	}
	u.mu.Lock()
	defer u.mu.Unlock()

	if u.pendingDeviceID == "" || u.pendingSessID == "" || u.pendingMobile != cc+"-"+m {
		devID := uuRandomDeviceID()
		var authRes struct {
			Status    string `json:"status"`
			Message   string `json:"message"`
			SessionID string `json:"session_id"`
		}
		hdrSess, err := u.doApp(ctx, "/app/auth", nil, devID, "", &authRes)
		if err != nil {
			return errors.New("连接网易 UU 认证服务失败")
		}
		sessID := hdrSess
		if sessID == "" {
			sessID = strings.TrimSpace(authRes.SessionID)
		}
		if authRes.Status != "ok" || sessID == "" {
			if authRes.Message != "" {
				return errors.New(authRes.Message)
			}
			return errors.New("初始化 UU 登录会话失败")
		}
		u.pendingDeviceID = devID
		u.pendingSessID = sessID
		u.pendingMobile = cc + "-" + m
		u.pendingTimes = 0
	}

	var codeRes struct {
		Status  string `json:"status"`
		Message string `json:"message"`
	}
	_, err = u.doApp(ctx, "/app/code", map[string]any{
		"country_code": cc,
		"mobile":       m,
		"type":         0,
		"for":          0,
		"times":        u.pendingTimes,
	}, u.pendingDeviceID, u.pendingSessID, &codeRes)
	if err != nil {
		return errors.New("发送短信验证码失败，请稍后重试")
	}
	if codeRes.Status != "ok" {
		if codeRes.Message != "" {
			return errors.New(codeRes.Message)
		}
		return errors.New("发送短信验证码失败")
	}
	u.pendingTimes++
	return nil
}

// LoginWithSMS completes phone + SMS login via /app/account/login and persists uu_sess_id.
func (u *uuController) LoginWithSMS(ctx context.Context, countryCode, mobile, code, routerSN string) error {
	cc, m, err := normalizePhone(countryCode, mobile)
	if err != nil {
		return err
	}
	code = strings.TrimSpace(code)
	if len(code) < 4 || len(code) > 8 {
		return errors.New("请输入有效的短信验证码")
	}
	for i := range len(code) {
		if code[i] < '0' || code[i] > '9' {
			return errors.New("验证码只能包含数字")
		}
	}
	sn := strings.TrimSpace(routerSN)
	if strings.ContainsAny(sn, "\r\n\x00 ") {
		return errors.New("路由器 SN 格式无效")
	}

	u.mu.Lock()
	defer u.mu.Unlock()

	if u.pendingDeviceID == "" || u.pendingSessID == "" || u.pendingMobile != cc+"-"+m {
		return errors.New("请先点击获取短信验证码")
	}

	var loginRes struct {
		Status  string `json:"status"`
		Message string `json:"message"`
	}
	hdrSess, err := u.doApp(ctx, "/app/account/login", map[string]any{
		"country_code": cc,
		"mobile":       m,
		"code":         code,
		"device_info":  "OpenWrt Router Android 13 OpenWrt",
	}, u.pendingDeviceID, u.pendingSessID, &loginRes)
	if err != nil {
		return errors.New("登录请求失败，请稍后重试")
	}
	if loginRes.Status != "ok" {
		if loginRes.Message != "" {
			return errors.New(loginRes.Message)
		}
		return errors.New("验证码登录失败")
	}

	_ = u.loadConfigLocked()
	sessID := u.pendingSessID
	if hdrSess != "" {
		sessID = hdrSess
	}
	devID := u.pendingDeviceID
	if err := u.saveConfigLocked(uuAccountConfig{
		UUSessID:    sessID,
		DeviceID:    devID,
		RouterSN:    sn,
		Pinned:      u.cfg.Pinned,
		DeviceTypes: u.cfg.DeviceTypes,
		GameUsage:   u.cfg.GameUsage,
	}, false); err != nil {
		return err
	}
	u.pendingDeviceID = ""
	u.pendingSessID = ""
	u.pendingMobile = ""
	u.pendingTimes = 0

	return u.ensureSessionLocked(ctx)
}

// SwitchRouter switches the active UU router SN, persists the choice, and re-establishes sess.
func (u *uuController) SwitchRouter(ctx context.Context, routerSN string) error {
	sn := strings.TrimSpace(routerSN)
	if sn == "" || strings.ContainsAny(sn, "\r\n\x00 ") {
		return errors.New("路由器 SN 无效")
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if err := u.loadConfigLocked(); err != nil {
		return err
	}
	if u.cfg.UUSessID == "" {
		return errors.New("尚未登录网易 UU 账号")
	}
	prevCfg := u.cfg
	prevSN, prevType, prevRouters, prevSess := u.routerSN, u.routerType, u.routers, u.sess
	cfg := u.cfg
	cfg.RouterSN = sn
	u.cfg = cfg
	u.routerSN = ""
	u.routerType = ""
	u.sess = ""
	if err := u.ensureSessionLocked(ctx); err != nil {
		u.cfg = prevCfg
		u.routerSN, u.routerType, u.routers, u.sess = prevSN, prevType, prevRouters, prevSess
		return err
	}
	if err := u.writeConfigKeepSessionLocked(cfg); err != nil {
		u.cfg = prevCfg
		u.routerSN, u.routerType, u.routers, u.sess = prevSN, prevType, prevRouters, prevSess
		return err
	}
	u.clearDynamicCachesLocked(false)
	return nil
}

// SetAutoAcc toggles auto-acceleration for a device via /api/devicesetting/auto-acc.
func (u *uuController) SetAutoAcc(ctx context.Context, deviceID string, enabled bool) error {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return errors.New("目标设备无效")
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if err := u.loadConfigLocked(); err != nil {
		return err
	}
	if err := u.ensureSessionLocked(ctx); err != nil {
		return err
	}
	var devs uuDevicesResp
	if err := u.doJSON(ctx, http.MethodGet, "/api/devices/", nil, u.cfg.UUSessID, u.sess, &devs); err != nil {
		return err
	}
	devs.Devices = dedupeUUDevices(devs.Devices)
	var target *uuDeviceInfo
	for _, d := range devs.Devices {
		if uuDeviceKey(d.DeviceInfo) == deviceID {
			info := d.DeviceInfo
			target = &info
			break
		}
	}
	if target == nil {
		return errors.New("未找到目标主机")
	}
	var res struct {
		Status  string `json:"status"`
		Message string `json:"message"`
	}
	if err := u.doJSON(ctx, http.MethodPost, "/api/devicesetting/auto-acc", map[string]any{
		"deviceinfo": target,
		"auto_acc":   enabled,
	}, u.cfg.UUSessID, u.sess, &res); err != nil {
		return errors.New("更新自动加速设置失败")
	}
	if res.Status != "" && res.Status != "ok" {
		if res.Message != "" {
			return errors.New(res.Message)
		}
		return errors.New("更新自动加速设置失败")
	}
	u.statusFetchedAt = time.Time{}
	u.allDevFetchedAt = time.Time{}
	return nil
}

// SetFavorite pins or unpins a device locally (本地置顶) scoped to the active router.
func (u *uuController) SetFavorite(ctx context.Context, deviceID string, enabled bool) error {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" || strings.ContainsAny(deviceID, "\r\n\x00") {
		return errors.New("目标设备无效")
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if err := u.loadConfigLocked(); err != nil {
		return err
	}
	if u.cfg.UUSessID == "" {
		return errors.New("尚未登录网易 UU 账号")
	}
	if err := u.ensureSessionLocked(ctx); err != nil {
		return err
	}
	scope := u.routerSN
	if scope == "" {
		scope = "_default"
	}
	nextPinned := make(map[string][]string, len(u.cfg.Pinned)+1)
	for k, list := range u.cfg.Pinned {
		cp := make([]string, len(list))
		copy(cp, list)
		nextPinned[k] = cp
	}
	cur := nextPinned[scope]
	updated := make([]string, 0, len(cur)+1)
	found := false
	for _, f := range cur {
		if f == deviceID {
			found = true
			if enabled {
				updated = append(updated, f)
			}
			continue
		}
		updated = append(updated, f)
	}
	if enabled && !found {
		updated = append(updated, deviceID)
	}
	if len(updated) == 0 {
		delete(nextPinned, scope)
	} else {
		nextPinned[scope] = updated
	}
	cfg := u.cfg
	cfg.Pinned = nextPinned
	return u.writeConfigKeepSessionLocked(cfg)
}

// RefreshLatency triggers uuplugin node latency measurement via /api/node/latency/refresh.
func (u *uuController) RefreshLatency(ctx context.Context, _ string) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if err := u.loadConfigLocked(); err != nil {
		return err
	}
	if err := u.ensureSessionLocked(ctx); err != nil {
		return err
	}
	var res struct {
		Status  string `json:"status"`
		Message string `json:"message"`
	}
	if err := u.doJSON(ctx, http.MethodPost, "/api/node/latency/refresh", nil, u.cfg.UUSessID, u.sess, &res); err != nil {
		return errors.New("触发加速链路测速失败")
	}
	if res.Status != "" && res.Status != "ok" {
		if res.Message != "" {
			return errors.New(res.Message)
		}
		return errors.New("触发加速链路测速失败")
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(500 * time.Millisecond):
	}
	clear(u.accDetails)
	return nil
}

func uuValidPlatform(p string) bool {
	switch p {
	case "switch", "switch2", "switch_cn", "ps4", "ps5", "xbox", "xboxx", "xboxs", "steam_deck", "pc", "windows":
		return true
	}
	return false
}

func (u *uuController) effectivePlatformLocked(deviceID, detected string) string {
	scope := u.routerSN
	if scope == "" {
		scope = "_default"
	}
	if m := u.cfg.DeviceTypes[scope]; m != nil {
		if ov := strings.TrimSpace(m[deviceID]); uuValidPlatform(ov) {
			return ov
		}
	}
	return strings.TrimSpace(detected)
}

func (u *uuController) usageScopeKeyLocked(deviceID string) string {
	scope := u.routerSN
	if scope == "" {
		scope = "_default"
	}
	return scope + "|" + deviceID
}

func (u *uuController) recordGameUsageLocked(deviceID, gameName string) {
	gameName = strings.TrimSpace(gameName)
	if deviceID == "" || gameName == "" {
		return
	}
	scopeKey := u.usageScopeKeyLocked(deviceID)
	nextUsage := make(map[string]map[string]uuGameUsage, len(u.cfg.GameUsage)+1)
	for k, m := range u.cfg.GameUsage {
		cp := make(map[string]uuGameUsage, len(m))
		for gk, gv := range m {
			cp[gk] = gv
		}
		nextUsage[k] = cp
	}
	if nextUsage[scopeKey] == nil {
		nextUsage[scopeKey] = make(map[string]uuGameUsage)
	}
	cur := nextUsage[scopeKey][gameName]
	cur.Count++
	cur.LastUsed = time.Now().Unix()
	nextUsage[scopeKey][gameName] = cur
	cfg := u.cfg
	cfg.GameUsage = nextUsage
	_ = u.writeConfigKeepSessionLocked(cfg)
}

func (u *uuController) fetchRecentGamesLocked(ctx context.Context, platform string, forceRefresh bool) []string {
	if platform == "" {
		return nil
	}
	cacheKey := u.routerSN + "|" + platform
	if !forceRefresh {
		if c, ok := u.recent[cacheKey]; ok && time.Since(c.fetchedAt) < uuRecentTTL {
			return c.games
		}
	}
	var resp struct {
		Status   string `json:"status"`
		GameList []struct {
			GameName string `json:"game_name"`
		} `json:"gamelist"`
	}
	if err := u.doJSON(ctx, http.MethodGet, "/api/recent-acc-gamelist?device_type="+url.QueryEscape(platform), nil, u.cfg.UUSessID, u.sess, &resp); err != nil {
		return nil
	}
	seen := make(map[string]bool)
	out := make([]string, 0, len(resp.GameList))
	for _, g := range resp.GameList {
		name := strings.TrimSpace(g.GameName)
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	if u.recent == nil {
		u.recent = make(map[string]uuRecentCache)
	}
	u.recent[cacheKey] = uuRecentCache{games: out, fetchedAt: time.Now()}
	return out
}

func (u *uuController) findDeviceLocked(ctx context.Context, deviceID string) (*uuDeviceInfo, bool, error) {
	var devs uuDevicesResp
	if err := u.doJSON(ctx, http.MethodGet, "/api/devices/", nil, u.cfg.UUSessID, u.sess, &devs); err != nil {
		return nil, false, err
	}
	devs.Devices = dedupeUUDevices(devs.Devices)
	for _, d := range devs.Devices {
		if uuDeviceKey(d.DeviceInfo) == deviceID {
			info := d.DeviceInfo
			accing := d.AccStatus == "acced" || d.DeviceInfo.Acced
			return &info, accing, nil
		}
	}
	return nil, false, errors.New("未找到目标主机")
}

// flexString unmarshals either a JSON string or a JSON number into a string.
type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || string(b) == "null" {
		*f = ""
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*f = flexString(s)
		return nil
	}
	var num json.Number
	if err := json.Unmarshal(b, &num); err == nil {
		*f = flexString(num.String())
		return nil
	}
	*f = flexString(string(b))
	return nil
}

func parseNodeListRaw(raw []byte) ([]gameAccNode, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, err
	}
	if stRaw, ok := root["status"]; ok {
		var st string
		_ = json.Unmarshal(stRaw, &st)
		if st != "" && st != "ok" {
			var msg string
			if mRaw, ok := root["message"]; ok {
				_ = json.Unmarshal(mRaw, &msg)
			}
			if msg != "" {
				return nil, errors.New(msg)
			}
			return nil, errors.New("获取加速节点列表失败")
		}
	}
	type rawNode struct {
		ID          flexString `json:"id"`
		NodeID      flexString `json:"node_id"`
		Name        string     `json:"name"`
		DisplayName string     `json:"display_name"`
		NodeName    string     `json:"node_name"`
		LineID      flexString `json:"line_id"`
		AccLineID   flexString `json:"acc_line_id"`
		LineName    string     `json:"line_name"`
		AccLineName string     `json:"acc_line_name"`
		Latency     int        `json:"latency"`
		RTT         int        `json:"rtt"`
		Loss        float64    `json:"loss"`
		Tags        []string   `json:"tags"`
		Nodes       []struct {
			ID       flexString `json:"id"`
			NodeID   flexString `json:"node_id"`
			Name     string     `json:"name"`
			NodeName string     `json:"node_name"`
			LineID   flexString `json:"line_id"`
			LineName string     `json:"line_name"`
			Latency  int        `json:"latency"`
			RTT      int        `json:"rtt"`
			Loss     float64    `json:"loss"`
		} `json:"nodes"`
	}
	type bucketEntry struct {
		key string
		arr []rawNode
	}
	var buckets []bucketEntry
	for _, key := range []string{"acc_line_list", "lines", "nodes", "node_list", "data"} {
		if b, ok := root[key]; ok {
			var arr []rawNode
			if json.Unmarshal(b, &arr) == nil && len(arr) > 0 {
				buckets = append(buckets, bucketEntry{key: key, arr: arr})
			} else {
				var nested map[string]json.RawMessage
				if json.Unmarshal(b, &nested) == nil {
					for _, sub := range []string{"acc_line_list", "lines", "nodes", "list"} {
						if sb, ok := nested[sub]; ok {
							var sarr []rawNode
							if json.Unmarshal(sb, &sarr) == nil && len(sarr) > 0 {
								buckets = append(buckets, bucketEntry{key: sub, arr: sarr})
							}
						}
					}
				}
			}
		}
	}
	seen := make(map[string]bool)
	out := make([]gameAccNode, 0)
	add := func(n gameAccNode) {
		if n.ID == "" && n.LineID == "" {
			return
		}
		if n.Name == "" {
			n.Name = n.LineName
		}
		if n.Name == "" {
			n.Name = n.ID
		}
		if n.Name == "" {
			n.Name = "专线 #" + n.LineID
		}
		dedup := n.ID + "|" + n.LineID
		if seen[dedup] {
			return
		}
		seen[dedup] = true
		out = append(out, n)
	}
	for _, b := range buckets {
		for _, item := range b.arr {
			lineID := string(item.AccLineID)
			if lineID == "" {
				lineID = string(item.LineID)
			}
			lineName := item.AccLineName
			if lineName == "" {
				lineName = item.LineName
			}
			if len(item.Nodes) > 0 {
				for _, sub := range item.Nodes {
					nid := string(sub.NodeID)
					if nid == "" {
						nid = string(sub.ID)
					}
					nname := sub.NodeName
					if nname == "" {
						nname = sub.Name
					}
					lid := string(sub.LineID)
					if lid == "" {
						lid = lineID
					}
					lname := sub.LineName
					if lname == "" {
						lname = lineName
					}
					lat := sub.Latency
					if lat <= 0 {
						lat = sub.RTT
					}
					add(gameAccNode{ID: nid, LineID: lid, Name: nname, LineName: lname, Latency: lat, Loss: sub.Loss})
				}
				continue
			}
			nid := string(item.NodeID)
			if nid == "" {
				nid = string(item.ID)
			}
			nname := item.NodeName
			if nname == "" {
				nname = item.DisplayName
			}
			if nname == "" {
				nname = item.Name
			}
			// NetEase /api/node/list-acc-line returns line objects with integer `id` + `display_name` + `tags`.
			if (b.key == "acc_line_list" || b.key == "lines") && item.NodeID == "" && lineID == "" && item.ID != "" {
				lineID = string(item.ID)
				nid = ""
			}
			if lineName == "" && len(item.Tags) > 0 {
				lineName = strings.Join(item.Tags, " · ")
			}
			lat := item.Latency
			if lat <= 0 {
				lat = item.RTT
			}
			add(gameAccNode{ID: nid, LineID: lineID, Name: nname, LineName: lineName, Latency: lat, Loss: item.Loss})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		li, lj := out[i].Latency, out[j].Latency
		if li > 0 && lj > 0 {
			return li < lj
		}
		if li > 0 {
			return true
		}
		if lj > 0 {
			return false
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// ListNodes retrieves available acceleration lines/nodes for an accelerating device.
func (u *uuController) ListNodes(ctx context.Context, deviceID string, refresh bool) ([]gameAccNode, error) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" || strings.ContainsAny(deviceID, "\r\n\x00") {
		return nil, errors.New("目标设备无效")
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if err := u.loadConfigLocked(); err != nil {
		return nil, err
	}
	if err := u.ensureSessionLocked(ctx); err != nil {
		return nil, err
	}
	targetInfo, accing, err := u.findDeviceLocked(ctx, deviceID)
	if err != nil {
		return nil, err
	}
	if !accing {
		return nil, errors.New("主机未处于加速状态，请先开启加速后再切换节点")
	}
	if refresh {
		_ = u.doJSON(ctx, http.MethodPost, "/api/node/acc-line-latency/refresh", map[string]any{
			"deviceinfo": targetInfo,
		}, u.cfg.UUSessID, u.sess, nil)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(400 * time.Millisecond):
		}
	}
	reqBody := map[string]any{
		"deviceinfo": targetInfo,
		"page":       1,
		"page_size":  40,
	}
	var detailRaw struct {
		Status string `json:"status"`
		Detail struct {
			AccNode json.RawMessage `json:"acc_node"`
		} `json:"detail"`
	}
	if err := u.doJSON(ctx, http.MethodPost, "/api/acc-detail", map[string]any{"deviceinfo": targetInfo}, u.cfg.UUSessID, u.sess, &detailRaw); err == nil && detailRaw.Status == "ok" && len(detailRaw.Detail.AccNode) > 2 {
		reqBody["current_acc_node"] = detailRaw.Detail.AccNode
	}
	var raw json.RawMessage
	if err := u.doJSON(ctx, http.MethodPost, "/api/node/list-acc-line", reqBody, u.cfg.UUSessID, u.sess, &raw); err != nil {
		return nil, errors.New("获取加速节点列表失败")
	}
	nodes, err := parseNodeListRaw(raw)
	if err != nil {
		return nil, err
	}
	return nodes, nil
}

// SwitchNode switches an active device to a specific UU node/line or back to automatic selection.
func (u *uuController) SwitchNode(ctx context.Context, deviceID, nodeID, lineID string, autoNode bool) error {
	deviceID = strings.TrimSpace(deviceID)
	nodeID = strings.TrimSpace(nodeID)
	lineID = strings.TrimSpace(lineID)
	if deviceID == "" || strings.ContainsAny(deviceID, "\r\n\x00") {
		return errors.New("目标设备无效")
	}
	if !autoNode && nodeID == "" && lineID == "" {
		return errors.New("请选择目标加速节点")
	}
	if strings.ContainsAny(nodeID+lineID, "\r\n\x00") {
		return errors.New("节点参数无效")
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if err := u.loadConfigLocked(); err != nil {
		return err
	}
	if err := u.ensureSessionLocked(ctx); err != nil {
		return err
	}
	targetInfo, accing, err := u.findDeviceLocked(ctx, deviceID)
	if err != nil {
		return err
	}
	if !accing {
		return errors.New("主机未处于加速状态，无法切换节点")
	}
	if err := u.doJSON(ctx, http.MethodPost, "/api/stop-acc", map[string]any{
		"deviceinfo": targetInfo,
		"stop_rtmp":  true,
	}, u.cfg.UUSessID, u.sess, nil); err != nil {
		return errors.New("切换节点前停止当前加速失败")
	}
	accBody := map[string]any{
		"enable_stop_acc": true,
		"deviceinfo":      targetInfo,
	}
	if !autoNode {
		nodeObj := map[string]any{}
		if nodeID != "" {
			nodeObj["id"] = nodeID
		}
		if lineID != "" {
			if n, err := strconv.Atoi(lineID); err == nil {
				nodeObj["line_id"] = n
			} else {
				nodeObj["line_id"] = lineID
			}
		}
		accBody["acc_node"] = nodeObj
	}
	for range 15 {
		var accRes struct {
			Status  string `json:"status"`
			Message string `json:"message"`
		}
		if err := u.doJSON(ctx, http.MethodPost, "/api/acc", accBody, u.cfg.UUSessID, u.sess, &accRes); err != nil {
			return errors.New("切换加速节点失败")
		}
		if accRes.Status == "ok" {
			clear(u.accDetails)
			return nil
		}
		if accRes.Status != "stopping" {
			if accRes.Message != "" {
				return errors.New(accRes.Message)
			}
			return fmt.Errorf("切换加速节点失败: %s", accRes.Status)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(400 * time.Millisecond):
		}
	}
	return errors.New("切换加速节点超时")
}

// RenameDevice updates the device's custom display name on NetEase UU cloud via /api/devicesetting/set-name.
func (u *uuController) RenameDevice(ctx context.Context, deviceID, name string) error {
	deviceID = strings.TrimSpace(deviceID)
	name = strings.TrimSpace(name)
	if deviceID == "" || strings.ContainsAny(deviceID, "\r\n\x00") {
		return errors.New("目标设备无效")
	}
	if name == "" || len([]rune(name)) > 40 || strings.ContainsAny(name, "\r\n\x00") {
		return errors.New("设备名称需为 1-40 个字符")
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if err := u.loadConfigLocked(); err != nil {
		return err
	}
	if err := u.ensureSessionLocked(ctx); err != nil {
		return err
	}
	targetInfo, _, err := u.findDeviceLocked(ctx, deviceID)
	if err != nil {
		return err
	}
	var res struct {
		Status  string `json:"status"`
		Message string `json:"message"`
	}
	if err := u.doJSON(ctx, http.MethodPost, "/api/devicesetting/set-name", map[string]any{
		"deviceinfo": targetInfo,
		"name":       name,
	}, u.cfg.UUSessID, u.sess, &res); err != nil {
		return errors.New("修改设备名称失败")
	}
	if res.Status != "" && res.Status != "ok" {
		if res.Message != "" {
			return errors.New(res.Message)
		}
		return errors.New("修改设备名称失败")
	}
	return nil
}

// SetDevicePlatform persists a local per-router game catalog platform override for a device (or clears it when empty/"auto").
func (u *uuController) SetDevicePlatform(ctx context.Context, deviceID, platform string) error {
	deviceID = strings.TrimSpace(deviceID)
	platform = strings.ToLower(strings.TrimSpace(platform))
	if deviceID == "" || strings.ContainsAny(deviceID, "\r\n\x00") {
		return errors.New("目标设备无效")
	}
	if platform == "auto" {
		platform = ""
	}
	if platform != "" && !uuValidPlatform(platform) {
		return errors.New("不支持的设备平台类型")
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if err := u.loadConfigLocked(); err != nil {
		return err
	}
	if u.cfg.UUSessID == "" {
		return errors.New("尚未登录网易 UU 账号")
	}
	if err := u.ensureSessionLocked(ctx); err != nil {
		return err
	}
	scope := u.routerSN
	if scope == "" {
		scope = "_default"
	}
	nextTypes := make(map[string]map[string]string, len(u.cfg.DeviceTypes)+1)
	for k, m := range u.cfg.DeviceTypes {
		cp := make(map[string]string, len(m))
		for dk, dv := range m {
			cp[dk] = dv
		}
		nextTypes[k] = cp
	}
	if platform == "" {
		if m := nextTypes[scope]; m != nil {
			delete(m, deviceID)
			if len(m) == 0 {
				delete(nextTypes, scope)
			}
		}
	} else {
		if nextTypes[scope] == nil {
			nextTypes[scope] = make(map[string]string)
		}
		nextTypes[scope][deviceID] = platform
	}
	cfg := u.cfg
	cfg.DeviceTypes = nextTypes
	return u.writeConfigKeepSessionLocked(cfg)
}

// Configure updates or clears the saved NetEase UU session credentials.
func (u *uuController) Configure(ctx context.Context, in gameAccountInput) error {
	u.mu.Lock()
	defer u.mu.Unlock()

	var cfg uuAccountConfig
	if !in.Clear {
		_ = u.loadConfigLocked()
		sessID := strings.TrimSpace(in.SessID)
		if len(sessID) < 8 || len(sessID) > 128 || strings.ContainsAny(sessID, "\r\n\x00 ") {
			return errors.New("uu_sess_id 格式无效")
		}
		sn := strings.TrimSpace(in.RouterSN)
		if strings.ContainsAny(sn, "\r\n\x00 ") {
			return errors.New("路由器 SN 格式无效")
		}
		cfg = uuAccountConfig{
			UUSessID:    sessID,
			RouterSN:    sn,
			Pinned:      u.cfg.Pinned,
			DeviceTypes: u.cfg.DeviceTypes,
			GameUsage:   u.cfg.GameUsage,
		}
	}

	if err := u.saveConfigLocked(cfg, in.Clear); err != nil {
		return err
	}
	if in.Clear {
		u.pendingDeviceID = ""
		u.pendingSessID = ""
		u.pendingMobile = ""
		u.pendingTimes = 0
		return nil
	}
	return u.ensureSessionLocked(ctx)
}

func (u *uuController) doJSON(ctx context.Context, method, path string, body any, uuSessID, sess string, out any) error {
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.baseURL+path, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("channel", "official")
	req.Header.Set("client-origin", "3001")
	req.Header.Set("rn-version", "254")
	req.Header.Set("systemtype", "android")
	if uuSessID != "" {
		req.Header.Set("uu-sess-id", uuSessID)
		req.Header.Set("ntes-uu", uuSessID)
	}
	if sess != "" {
		req.Header.Set("sess", sess)
	}
	resp, err := u.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("uu api %s %s: http %d", method, path, resp.StatusCode)
	}
	if out == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func (u *uuController) ensureSessionLocked(ctx context.Context) error {
	if u.cfg.UUSessID == "" {
		return errors.New("未配置 uu_sess_id")
	}
	if u.sess != "" && u.routerSN != "" {
		return nil
	}

	if len(u.routers) == 0 {
		var res struct {
			Status  string         `json:"status"`
			Routers []uuRouterInfo `json:"routers"`
		}
		q := "/api/routers/?uu_sess_id=" + url.QueryEscape(u.cfg.UUSessID)
		if err := u.doJSON(ctx, http.MethodGet, q, nil, u.cfg.UUSessID, "", &res); err != nil {
			if u.cfg.RouterSN == "" {
				return err
			}
		} else if uuIsAuthExpiredStatus(res.Status) {
			return errUUAuthExpired
		} else if res.Status == "ok" && len(res.Routers) > 0 {
			u.routers = res.Routers
		}
	}

	sn := u.cfg.RouterSN
	routerType := "openwrt"
	if sn != "" {
		for _, r := range u.routers {
			if r.SN == sn && r.Type != "" {
				routerType = r.Type
				break
			}
		}
	} else {
		if len(u.routers) == 0 {
			return errors.New("未找到已绑定的路由器")
		}
		mac := strings.ToLower(strings.TrimSpace(u.lanMAC()))
		for _, r := range u.routers {
			if mac != "" && strings.HasPrefix(strings.ToLower(r.SN), mac) {
				sn = r.SN
				if r.Type != "" {
					routerType = r.Type
				}
				break
			}
		}
		if sn == "" {
			for _, r := range u.routers {
				if r.Type == "openwrt" && r.Active {
					sn = r.SN
					routerType = r.Type
					break
				}
			}
		}
		if sn == "" {
			sn = u.routers[0].SN
			if u.routers[0].Type != "" {
				routerType = u.routers[0].Type
			}
		}
	}

	var sessRes struct {
		Status string `json:"status"`
		Sess   string `json:"sess"`
	}
	if err := u.doJSON(ctx, http.MethodPost, "/api/sess", map[string]string{"type": routerType, "sn": sn}, u.cfg.UUSessID, "", &sessRes); err != nil {
		return err
	}
	if sessRes.Status != "ok" || sessRes.Sess == "" {
		return errors.New("无法创建路由器会话")
	}

	var loginRes struct {
		Status string `json:"status"`
	}
	if err := u.doJSON(ctx, http.MethodPost, "/api/login-uu-sess", map[string]any{"uu_sess_id": u.cfg.UUSessID, "no_auto_bind": true}, u.cfg.UUSessID, sessRes.Sess, &loginRes); err != nil {
		return err
	}
	if loginRes.Status != "" && loginRes.Status != "ok" {
		if uuIsAuthExpiredStatus(loginRes.Status) {
			return errUUAuthExpired
		}
		return errors.New("绑定路由器会话失败")
	}

	u.routerSN = sn
	u.routerType = routerType
	u.sess = sessRes.Sess
	return nil
}

type uuUserInfoResp struct {
	Status            string  `json:"status"`
	VIP               string  `json:"vip"`
	ExpireTime        float64 `json:"expire_time"`
	RemainSeconds     int64   `json:"remain_seconds"`
	MaxDevices        int     `json:"max_devices"`
	MaxDevicesAutoAcc float64 `json:"max_devices_auto_acc"`
	MaxRouters        int     `json:"max_routers"`
	Nickname          string  `json:"nickname"`
	Mobile            string  `json:"mobile"`
}

type uuDeviceInfo struct {
	AccDuration *float64 `json:"acc_duration,omitempty"`
	AccID       string   `json:"acc_id,omitempty"`
	Acced       bool     `json:"acced"`
	Hostname    string   `json:"hostname"`
	IP          string   `json:"ip"`
	MAC         string   `json:"mac"`
	Type        string   `json:"type"`
	Online      *bool    `json:"online,omitempty"`
}

type uuDeviceItem struct {
	AccStatus  string       `json:"acc_status"`
	AccPeriod  *float64     `json:"acc_period,omitempty"`
	Online     *bool        `json:"online,omitempty"`
	DeviceInfo uuDeviceInfo `json:"deviceinfo"`
	Name       string       `json:"name"`
}

type uuDevicesResp struct {
	Status          string         `json:"status"`
	Online          bool           `json:"online"`
	Devices         []uuDeviceItem `json:"devices"`
	GameModeSetting struct {
		DeviceSetting map[string]struct {
			AccMode    string `json:"acc_mode"`
			AreaName   string `json:"area_name"`
			GameID     string `json:"game_id"`
			GameName   string `json:"game_name"`
			ZoneID     string `json:"zone_id"`
			ZoneName   string `json:"zone_name"`
			ServerID   string `json:"server_id"`
			ServerName string `json:"server_name"`
		} `json:"device_setting"`
	} `json:"game_mode_setting"`
}

type uuStatusResp struct {
	Status                 string `json:"status"`
	DevicesRefreshInterval int    `json:"devices_refresh_interval"`
	DeviceSettings         map[string]struct {
		AutoAcc bool `json:"auto_acc"`
	} `json:"device_settings"`
}

type uuAllDevicesResp struct {
	Status     string `json:"status"`
	AllDevices []struct {
		RouterName string `json:"router_name"`
		Devices    []struct {
			Custom struct {
				AutoAcc bool `json:"auto_acc"`
			} `json:"custom"`
			DeviceInfo uuDeviceInfo `json:"deviceinfo"`
		} `json:"devices"`
	} `json:"all_devices"`
}

type uuAccDetailResp struct {
	Status string `json:"status"`
	Detail struct {
		AccNode struct {
			ID               flexString `json:"id"`
			NodeID           flexString `json:"node_id"`
			LineID           flexString `json:"line_id"`
			Name             string     `json:"name"`
			LineName         string     `json:"line_name"`
			DisplayScoreName string     `json:"display_score_name"`
			Latency          int        `json:"latency"`
			Router2Acc       int        `json:"router2acc"`
			Acc2Game         int        `json:"acc2game"`
			Loss             float64    `json:"loss"`
		} `json:"acc_node"`
		Latency struct {
			Display struct {
				RTT  int     `json:"rtt"`
				Loss float64 `json:"loss"`
			} `json:"display"`
			Device2Router struct {
				RTT int `json:"rtt"`
			} `json:"device2router"`
			Router2Acc struct {
				RTT int `json:"rtt"`
			} `json:"router2acc"`
			Acc2Game struct {
				RTT int `json:"rtt"`
			} `json:"acc2game"`
		} `json:"latency"`
		NATType string `json:"nat_type"`
	} `json:"detail"`
}

func uuAreaDisplay(code string) string {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "auto":
		return "自动"
	case "hk":
		return "中国香港"
	case "jp":
		return "日本"
	case "na":
		return "美国"
	case "global":
		return "全球联机"
	case "eu":
		return "欧洲"
	case "kr":
		return "韩国"
	case "sg":
		return "新加坡"
	case "sea":
		return "东南亚"
	case "au":
		return "澳大利亚"
	case "ru":
		return "俄罗斯"
	case "tw":
		return "中国台湾"
	case "cn":
		return "大陆"
	default:
		return code
	}
}

func uuUsToMs(v int) int {
	if v <= 0 {
		return 0
	}
	return (v + 500) / 1000
}

func (u *uuController) fetchAccDetailRaw(ctx context.Context, info uuDeviceInfo, uuSessID, sess string) *gameAccDetail {
	var resp uuAccDetailResp
	if err := u.doJSON(ctx, http.MethodPost, "/api/acc-detail", map[string]any{
		"deviceinfo": info,
	}, uuSessID, sess, &resp); err != nil || resp.Status != "ok" {
		return nil
	}
	d := resp.Detail
	rtt := d.Latency.Display.RTT
	loss := d.Latency.Display.Loss
	if rtt <= 0 && d.AccNode.Latency > 0 {
		rtt = d.AccNode.Latency
		loss = d.AccNode.Loss
	}
	d2r := uuUsToMs(d.Latency.Device2Router.RTT)
	r2a := uuUsToMs(d.Latency.Router2Acc.RTT)
	if r2a <= 0 {
		r2a = d.AccNode.Router2Acc
	}
	a2g := uuUsToMs(d.Latency.Acc2Game.RTT)
	if a2g <= 0 {
		a2g = d.AccNode.Acc2Game
	}
	if rtt <= 0 && d.AccNode.Name == "" && d.NATType == "" {
		return nil
	}
	nodeID := string(d.AccNode.NodeID)
	if nodeID == "" {
		nodeID = string(d.AccNode.ID)
	}
	return &gameAccDetail{
		NodeID:         nodeID,
		LineID:         string(d.AccNode.LineID),
		NodeName:       d.AccNode.Name,
		LineName:       d.AccNode.LineName,
		ScoreName:      d.AccNode.DisplayScoreName,
		RTT:            rtt,
		Loss:           loss,
		NATType:        d.NATType,
		DeviceToRouter: d2r,
		RouterToAcc:    r2a,
		AccToGame:      a2g,
	}
}

func sanitizeUUIconURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host != "uu.fp.ps.netease.com" && host != "uum.fp.ps.netease.com" {
		return ""
	}
	return u.String()
}

func trimRunes(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 || len(s) <= max {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

func (u *uuController) fetchCatalogRaw(ctx context.Context, platform, uuSessID, sess string) (uuCatalogCache, error) {
	var resp struct {
		Status   string `json:"status"`
		GameList map[string]map[string][]struct {
			GameID          string `json:"game_id"`
			GameName        string `json:"game_name"`
			IconURL         string `json:"icon_url"`
			IsHot           bool   `json:"is_hot"`
			RouterHotWeight int    `json:"router_hot_weight"`
			SearchString    string `json:"search_string"`
		} `json:"gamelist"`
		ZoneList map[string][]struct {
			ZoneID   string `json:"zone_id"`
			ZoneName string `json:"zone_name"`
		} `json:"zonelist"`
		ServerList map[string][]struct {
			ServerID   string `json:"server_id"`
			ServerName string `json:"server_name"`
		} `json:"serverlist"`
	}
	var areaResp struct {
		Status string `json:"status"`
		Areas  []struct {
			Name      string `json:"name"`
			Display   string `json:"display"`
			LargeIcon string `json:"large_icon"`
		} `json:"areas"`
	}
	var gameErr, areaErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		gameErr = u.doJSON(ctx, http.MethodGet, "/api/gamelist?platform="+url.QueryEscape(platform), nil, uuSessID, sess, &resp)
	}()
	go func() {
		defer wg.Done()
		areaErr = u.doJSON(ctx, http.MethodGet, "/api/areas/?platform="+url.QueryEscape(platform), nil, uuSessID, sess, &areaResp)
	}()
	wg.Wait()
	if gameErr != nil {
		return uuCatalogCache{}, gameErr
	}
	if resp.Status != "ok" {
		return uuCatalogCache{}, errors.New("获取游戏列表失败")
	}

	zoneAuto := make(map[string]bool)
	serverAuto := make(map[string]bool)
	for _, zones := range resp.ZoneList {
		for _, z := range zones {
			if z.ZoneName == "智能匹配" {
				zoneAuto[z.ZoneID] = true
			}
		}
	}
	for _, servers := range resp.ServerList {
		for _, s := range servers {
			if s.ServerName == "所有服务器" {
				serverAuto[s.ServerID] = true
			}
		}
	}

	seenGames := make(map[string]bool)
	routes := make([]gameRoute, 0)
	meta := make(map[string]gameInfo)

	// Merge official whole-console area acceleration options (e.g., Switch/PS/Xbox).
	if areaErr == nil && areaResp.Status == "ok" && len(areaResp.Areas) > 0 {
		var areaIcon string
		var searchTerms []string
		seenArea := make(map[string]bool)
		for _, a := range areaResp.Areas {
			code := strings.TrimSpace(a.Name)
			if code == "" || seenArea[code] {
				continue
			}
			seenArea[code] = true
			disp := strings.TrimSpace(a.Display)
			if disp == "" {
				disp = uuAreaDisplay(code)
			}
			if areaIcon == "" {
				areaIcon = sanitizeUUIconURL(a.LargeIcon)
			}
			routes = append(routes, gameRoute{
				ID:     "area|" + code,
				Game:   "全区服加速",
				Region: disp,
				Server: "所有服务器",
			})
			searchTerms = append(searchTerms, strings.ToLower(code), strings.ToLower(disp))
		}
		if len(routes) > 0 {
			meta["全区服加速"] = gameInfo{
				Icon:   areaIcon,
				Letter: "#",
				Hot:    1000,
				Search: trimRunes("quanqufu;qqf;all;area;global;"+strings.Join(searchTerms, ";"), 240),
			}
		}
	}

	letters := make([]string, 0, len(resp.GameList[platform]))
	for letter := range resp.GameList[platform] {
		letters = append(letters, letter)
	}
	sort.Strings(letters)
	for _, letter := range letters {
		normLetter := strings.ToUpper(strings.TrimSpace(letter))
		if len(normLetter) != 1 || normLetter[0] < 'A' || normLetter[0] > 'Z' {
			normLetter = "#"
		}
		for _, g := range resp.GameList[platform][letter] {
			if g.GameID == "" || seenGames[g.GameID] {
				continue
			}
			seenGames[g.GameID] = true
			zones := resp.ZoneList[g.GameID]
			added := false
			for _, z := range zones {
				servers := resp.ServerList[z.ZoneID]
				if len(servers) == 0 {
					continue
				}
				for _, s := range servers {
					routes = append(routes, gameRoute{
						ID:     g.GameID + "|" + z.ZoneID + "|" + s.ServerID,
						Game:   g.GameName,
						Region: z.ZoneName,
						Server: s.ServerName,
					})
					added = true
				}
			}
			if added && g.GameName != "" {
				hot := g.RouterHotWeight
				if hot <= 0 && g.IsHot {
					hot = 1
				}
				info := gameInfo{
					Icon:   sanitizeUUIconURL(g.IconURL),
					Letter: normLetter,
					Hot:    hot,
					Search: trimRunes(strings.ToLower(g.SearchString), 240),
				}
				if info.Icon != "" || info.Letter != "" || info.Hot > 0 || info.Search != "" {
					meta[g.GameName] = info
				}
			}
		}
	}

	h := sha256.New()
	h.Write([]byte(platform))
	h.Write([]byte("|"))
	h.Write([]byte(strconv.Itoa(len(routes))))
	h.Write([]byte("|"))
	for _, rt := range routes {
		h.Write([]byte(rt.ID))
		h.Write([]byte{0})
	}
	version := platform + "-" + hex.EncodeToString(h.Sum(nil)[:6])

	return uuCatalogCache{
		version:    version,
		routes:     routes,
		meta:       meta,
		zoneAuto:   zoneAuto,
		serverAuto: serverAuto,
		fetchedAt:  time.Now(),
	}, nil
}

func (u *uuController) fetchCatalogLocked(ctx context.Context, platform string) (uuCatalogCache, error) {
	if c, ok := u.catalog[platform]; ok && time.Since(c.fetchedAt) < uuCatalogTTL {
		return c, nil
	}
	c, err := u.fetchCatalogRaw(ctx, platform, u.cfg.UUSessID, u.sess)
	if err != nil {
		return uuCatalogCache{}, err
	}
	if len(c.routes) > 0 {
		if u.catalog == nil {
			u.catalog = make(map[string]uuCatalogCache)
		}
		u.catalog[platform] = c
	}
	return c, nil
}

func uuDeviceKey(info uuDeviceInfo) string {
	return info.Type + "-" + info.MAC
}

func uuDeviceScore(d uuDeviceItem) int {
	score := 0
	if d.AccStatus == "acced" || d.DeviceInfo.Acced {
		score += 4
	}
	if (d.Online != nil && *d.Online) || (d.DeviceInfo.Online != nil && *d.DeviceInfo.Online) {
		score += 2
	}
	if strings.TrimSpace(d.DeviceInfo.IP) != "" {
		score++
	}
	return score
}

// dedupeUUDevices collapses duplicate entries sharing the same type-mac key
// (e.g. when a console's LAN IP changes while uuplugin still holds the old IP),
// preferring the actively accelerating entry so it can be stopped or switched,
// and otherwise preferring online / newer entries.
func dedupeUUDevices(devices []uuDeviceItem) []uuDeviceItem {
	if len(devices) <= 1 {
		return devices
	}
	out := make([]uuDeviceItem, 0, len(devices))
	idxByKey := make(map[string]int, len(devices))
	for _, d := range devices {
		key := uuDeviceKey(d.DeviceInfo)
		if prevIdx, ok := idxByKey[key]; !ok {
			idxByKey[key] = len(out)
			out = append(out, d)
		} else if uuDeviceScore(d) >= uuDeviceScore(out[prevIdx]) {
			out[prevIdx] = d
		}
	}
	return out
}

func uuRevision(key, active, ip string, online bool) string {
	sum := sha256.Sum256([]byte(key + "|" + active + "|" + ip + "|" + strconv.FormatBool(online)))
	return hex.EncodeToString(sum[:6])
}

func (u *uuController) State(ctx context.Context) (gameState, error) {
	return u.StateWithRefresh(ctx, false)
}

func (u *uuController) StateWithRefresh(ctx context.Context, forceRefresh bool) (gameState, error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	if err := u.loadConfigLocked(); err != nil {
		return gameState{}, err
	}
	if u.cfg.UUSessID == "" {
		return gameState{Devices: []gameDevice{}, NeedsAuth: true}, nil
	}
	if err := u.ensureSessionLocked(ctx); err != nil {
		if errors.Is(err, errUUAuthExpired) {
			u.sess = ""
			u.routers = nil
			return gameState{Devices: []gameDevice{}, NeedsAuth: true}, nil
		}
		return gameState{}, err
	}

	var user uuUserInfoResp
	var devs uuDevicesResp
	needUser := forceRefresh || u.userFetchedAt.IsZero() || time.Since(u.userFetchedAt) >= uuUserInfoTTL
	fetch := func() error {
		uuSessID, sess := u.cfg.UUSessID, u.sess
		var userErr, devsErr error
		if needUser {
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				userErr = u.doJSON(ctx, http.MethodGet, "/api/userinfo", nil, uuSessID, sess, &user)
			}()
			go func() {
				defer wg.Done()
				devsErr = u.doJSON(ctx, http.MethodGet, "/api/devices/", nil, uuSessID, sess, &devs)
			}()
			wg.Wait()
			if userErr != nil {
				return userErr
			}
			if user.Status != "ok" {
				if uuIsAuthExpiredStatus(user.Status) {
					return errUUAuthExpired
				}
				return errors.New("userinfo status not ok")
			}
		} else {
			user = u.cachedUser
			devsErr = u.doJSON(ctx, http.MethodGet, "/api/devices/", nil, uuSessID, sess, &devs)
		}
		if devsErr != nil {
			return devsErr
		}
		if devs.Status != "ok" {
			if uuIsAuthExpiredStatus(devs.Status) {
				return errUUAuthExpired
			}
			return errors.New("devices status not ok")
		}
		if needUser {
			u.cachedUser = user
			u.userFetchedAt = time.Now()
		}
		return nil
	}
	if err := fetch(); err != nil {
		if errors.Is(err, errUUAuthExpired) {
			u.sess = ""
			u.routers = nil
			return gameState{Devices: []gameDevice{}, NeedsAuth: true}, nil
		}
		u.sess = ""
		if err := u.ensureSessionLocked(ctx); err != nil {
			if errors.Is(err, errUUAuthExpired) {
				u.routers = nil
				return gameState{Devices: []gameDevice{}, NeedsAuth: true}, nil
			}
			return gameState{}, err
		}
		if err := fetch(); err != nil {
			if errors.Is(err, errUUAuthExpired) {
				u.sess = ""
				u.routers = nil
				return gameState{Devices: []gameDevice{}, NeedsAuth: true}, nil
			}
			return gameState{}, err
		}
	}

	devs.Devices = dedupeUUDevices(devs.Devices)

	// Wave 2: concurrently refresh any uncached/expired read-only endpoints + LAN online probe.
	uuSessID, sess, routerSN := u.cfg.UUSessID, u.sess, u.routerSN
	needStatus := forceRefresh || u.statusFetchedAt.IsZero() || time.Since(u.statusFetchedAt) >= uuStatusTTL
	needAllDev := forceRefresh || u.allDevFetchedAt.IsZero() || time.Since(u.allDevFetchedAt) >= uuAllDevicesTTL

	var statusResp uuStatusResp
	var statusErr error
	var allDevs uuAllDevicesResp
	var allDevErr error
	var probedOnline map[string]bool
	probedOK := false

	needProbe := false
	var probeInfos []uuDeviceInfo
	if devs.Online && u.lanOnline != nil {
		mac := strings.ToLower(strings.TrimSpace(u.lanMAC()))
		if mac == "" || strings.HasPrefix(strings.ToLower(routerSN), mac) {
			needProbe = true
			probeInfos = make([]uuDeviceInfo, 0, len(devs.Devices))
			for _, d := range devs.Devices {
				probeInfos = append(probeInfos, d.DeviceInfo)
			}
		}
	}

	type catJob struct {
		platform string
		cat      uuCatalogCache
		err      error
	}
	type recentJob struct {
		platform string
		cacheKey string
		games    []string
		ok       bool
	}
	type detailJob struct {
		cacheKey string
		info     uuDeviceInfo
		detail   *gameAccDetail
	}
	seenCatPlat := make(map[string]bool)
	seenRecPlat := make(map[string]bool)
	seenDetail := make(map[string]bool)
	var catJobs []catJob
	var recentJobs []recentJob
	var detailJobs []detailJob

	for _, d := range devs.Devices {
		key := uuDeviceKey(d.DeviceInfo)
		effPlatform := u.effectivePlatformLocked(key, d.DeviceInfo.Type)
		if effPlatform != "" {
			if !seenCatPlat[effPlatform] {
				seenCatPlat[effPlatform] = true
				if c, ok := u.catalog[effPlatform]; !ok || time.Since(c.fetchedAt) >= uuCatalogTTL {
					catJobs = append(catJobs, catJob{platform: effPlatform})
				}
			}
			if !seenRecPlat[effPlatform] {
				seenRecPlat[effPlatform] = true
				rk := routerSN + "|" + effPlatform
				if forceRefresh {
					recentJobs = append(recentJobs, recentJob{platform: effPlatform, cacheKey: rk})
				} else if c, ok := u.recent[rk]; !ok || time.Since(c.fetchedAt) >= uuRecentTTL {
					recentJobs = append(recentJobs, recentJob{platform: effPlatform, cacheKey: rk})
				}
			}
		}
		if d.AccStatus == "acced" || d.DeviceInfo.Acced {
			ds := devs.GameModeSetting.DeviceSetting[key]
			active := "active"
			switch {
			case ds.AccMode == "game" && ds.GameID != "" && ds.ZoneID != "" && ds.ServerID != "":
				active = ds.GameID + "|" + ds.ZoneID + "|" + ds.ServerID
			case ds.AccMode == "area" && ds.AreaName != "":
				active = "area|" + ds.AreaName
			}
			dk := routerSN + "|" + key + "|" + active
			if !seenDetail[dk] {
				seenDetail[dk] = true
				c, ok := u.accDetails[dk]
				if forceRefresh || !ok || time.Since(c.fetchedAt) >= uuAccDetailTTL || c.detail == nil || c.detail.RTT <= 0 {
					detailJobs = append(detailJobs, detailJob{cacheKey: dk, info: d.DeviceInfo})
				}
			}
		}
	}

	var wg sync.WaitGroup
	if needStatus {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statusErr = u.doJSON(ctx, http.MethodGet, "/api/status", nil, uuSessID, sess, &statusResp)
		}()
	}
	if needAllDev {
		wg.Add(1)
		go func() {
			defer wg.Done()
			allDevErr = u.doJSON(ctx, http.MethodGet, "/api/devicesetting/all-devices", nil, uuSessID, sess, &allDevs)
		}()
	}
	if needProbe {
		lanOnlineFn := u.lanOnline
		wg.Add(1)
		go func() {
			defer wg.Done()
			probedOnline, probedOK = lanOnlineFn(ctx, probeInfos)
		}()
	}
	for i := range catJobs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			catJobs[idx].cat, catJobs[idx].err = u.fetchCatalogRaw(ctx, catJobs[idx].platform, uuSessID, sess)
		}(i)
	}
	for i := range recentJobs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var resp struct {
				Status   string `json:"status"`
				GameList []struct {
					GameName string `json:"game_name"`
				} `json:"gamelist"`
			}
			if err := u.doJSON(ctx, http.MethodGet, "/api/recent-acc-gamelist?device_type="+url.QueryEscape(recentJobs[idx].platform), nil, uuSessID, sess, &resp); err == nil {
				seen := make(map[string]bool)
				out := make([]string, 0, len(resp.GameList))
				for _, g := range resp.GameList {
					name := strings.TrimSpace(g.GameName)
					if name != "" && !seen[name] {
						seen[name] = true
						out = append(out, name)
					}
				}
				recentJobs[idx].games = out
				recentJobs[idx].ok = true
			}
		}(i)
	}
	for i := range detailJobs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			detailJobs[idx].detail = u.fetchAccDetailRaw(ctx, detailJobs[idx].info, uuSessID, sess)
		}(i)
	}
	wg.Wait()

	// Commit Wave 2 results back to controller caches under u.mu.
	if needStatus {
		if statusErr == nil && (statusResp.Status == "ok" || statusResp.Status == "") {
			u.cachedStatus = statusResp
			u.statusFetchedAt = time.Now()
		} else if !u.statusFetchedAt.IsZero() {
			statusResp = u.cachedStatus
		}
	} else {
		statusResp = u.cachedStatus
	}

	cloudAutoAcc := make(map[string]bool)
	if needAllDev {
		if allDevErr == nil && allDevs.Status == "ok" {
			for _, grp := range allDevs.AllDevices {
				for _, d := range grp.Devices {
					k := uuDeviceKey(d.DeviceInfo)
					if d.Custom.AutoAcc {
						cloudAutoAcc[k] = true
					}
				}
			}
			cp := make(map[string]bool, len(cloudAutoAcc))
			for k, v := range cloudAutoAcc {
				cp[k] = v
			}
			u.cachedAutoAcc = cp
			u.allDevFetchedAt = time.Now()
		} else if !u.allDevFetchedAt.IsZero() {
			for k, v := range u.cachedAutoAcc {
				cloudAutoAcc[k] = v
			}
		}
	} else {
		for k, v := range u.cachedAutoAcc {
			cloudAutoAcc[k] = v
		}
	}

	failedPlatforms := make(map[string]bool)
	for _, cj := range catJobs {
		if cj.err != nil {
			failedPlatforms[cj.platform] = true
			continue
		}
		if len(cj.cat.routes) > 0 {
			if u.catalog == nil {
				u.catalog = make(map[string]uuCatalogCache)
			}
			u.catalog[cj.platform] = cj.cat
		}
	}
	for _, rj := range recentJobs {
		if rj.ok {
			if u.recent == nil {
				u.recent = make(map[string]uuRecentCache)
			}
			u.recent[rj.cacheKey] = uuRecentCache{games: rj.games, fetchedAt: time.Now()}
		}
	}
	fetchedDetails := make(map[string]*gameAccDetail, len(detailJobs))
	for _, dj := range detailJobs {
		fetchedDetails[dj.cacheKey] = dj.detail
		if dj.detail != nil && dj.detail.RTT > 0 {
			if u.accDetails == nil {
				u.accDetails = make(map[string]uuAccDetailCache)
			}
			cp := *dj.detail
			u.accDetails[dj.cacheKey] = uuAccDetailCache{detail: &cp, fetchedAt: time.Now()}
		}
	}

	// Local pins are strictly router-scoped and never implicitly fall back to cloud groups.
	pinScope := routerSN
	if pinScope == "" {
		pinScope = "_default"
	}
	localPins := make(map[string]bool, len(u.cfg.Pinned[pinScope]))
	for _, f := range u.cfg.Pinned[pinScope] {
		localPins[f] = true
	}

	out := make([]gameDevice, 0, len(devs.Devices))
	for _, d := range devs.Devices {
		key := uuDeviceKey(d.DeviceInfo)
		name := d.Name
		if name == "" {
			name = d.DeviceInfo.Hostname
		}
		accing := d.AccStatus == "acced" || d.DeviceInfo.Acced
		active := ""
		var activeRoute *gameRoute
		var accDetail *gameAccDetail
		var accDuration int64
		hasDuration := false
		if accing {
			ds := devs.GameModeSetting.DeviceSetting[key]
			switch {
			case ds.AccMode == "game" && ds.GameID != "" && ds.ZoneID != "" && ds.ServerID != "":
				active = ds.GameID + "|" + ds.ZoneID + "|" + ds.ServerID
				if ds.GameName != "" || ds.ZoneName != "" || ds.ServerName != "" {
					activeRoute = &gameRoute{
						ID:     active,
						Game:   ds.GameName,
						Region: ds.ZoneName,
						Server: ds.ServerName,
					}
				}
			case ds.AccMode == "area" && ds.AreaName != "":
				active = "area|" + ds.AreaName
				activeRoute = &gameRoute{
					ID:     active,
					Game:   "全区服加速",
					Region: uuAreaDisplay(ds.AreaName),
				}
			default:
				active = "active"
			}
			if d.DeviceInfo.AccDuration != nil && *d.DeviceInfo.AccDuration >= 0 {
				accDuration = int64(*d.DeviceInfo.AccDuration)
				hasDuration = true
			} else if d.AccPeriod != nil && *d.AccPeriod >= 0 {
				accDuration = int64(*d.AccPeriod)
				hasDuration = true
			}
			dk := routerSN + "|" + key + "|" + active
			if dVal, ok := fetchedDetails[dk]; ok {
				accDetail = dVal
			} else if c, ok := u.accDetails[dk]; ok && c.detail != nil {
				cp := *c.detail
				accDetail = &cp
			}
		}

		routes := make([]gameRoute, 0)
		var gameMeta map[string]gameInfo
		catalogVersion := ""
		routesError := false
		effPlatform := u.effectivePlatformLocked(key, d.DeviceInfo.Type)
		if effPlatform != "" {
			if failedPlatforms[effPlatform] {
				routesError = true
			} else if cat, ok := u.catalog[effPlatform]; ok {
				if cat.routes != nil {
					routes = cat.routes
				}
				catalogVersion = cat.version
				if len(cat.meta) > 0 {
					gameMeta = make(map[string]gameInfo, len(cat.meta))
					for k, v := range cat.meta {
						gameMeta[k] = v
					}
				}
			}
		}

		// Observe active game changes (including starts from mobile App) for frequency tracking.
		obsKey := u.usageScopeKeyLocked(key)
		activeGameName := ""
		if active != "" {
			if activeRoute != nil && activeRoute.Game != "" {
				activeGameName = activeRoute.Game
			} else {
				for _, rt := range routes {
					if rt.ID == active {
						activeGameName = rt.Game
						break
					}
				}
			}
			if activeGameName != "" && u.lastObserved[obsKey] != active {
				u.lastObserved[obsKey] = active
				u.recordGameUsageLocked(key, activeGameName)
			}
		} else {
			delete(u.lastObserved, obsKey)
		}

		// Merge persisted usage frequency + NetEase cloud recent games into per-device gameMeta.
		usageMap := u.cfg.GameUsage[obsKey]
		var recentGames []string
		if effPlatform != "" {
			if rc, ok := u.recent[routerSN+"|"+effPlatform]; ok {
				recentGames = rc.games
			}
		}
		if len(usageMap) > 0 || len(recentGames) > 0 {
			if gameMeta == nil {
				gameMeta = make(map[string]gameInfo)
			}
			for gName, rec := range usageMap {
				if rec.Count <= 0 {
					continue
				}
				info := gameMeta[gName]
				info.UseCount = rec.Count
				info.LastUsed = rec.LastUsed
				gameMeta[gName] = info
			}
			for idx, gName := range recentGames {
				info := gameMeta[gName]
				if info.UseCount == 0 {
					info.UseCount = 1
				}
				if info.LastUsed == 0 {
					info.LastUsed = int64(len(recentGames) - idx)
				}
				gameMeta[gName] = info
			}
		}

		online := false
		onlineUnknown := false
		if devs.Online {
			switch {
			case d.Online != nil:
				online = *d.Online
			case d.DeviceInfo.Online != nil:
				online = *d.DeviceInfo.Online
			case probedOK:
				online = probedOnline[key]
			default:
				// Remote router or non-OpenWrt host where br-lan neighbor table is unavailable:
				// mark onlineUnknown so UI clearly distinguishes unverified reachability.
				online = strings.TrimSpace(d.DeviceInfo.IP) != ""
				onlineUnknown = true
			}
		}

		autoAcc := cloudAutoAcc[key]
		if ds, ok := statusResp.DeviceSettings[key]; ok {
			autoAcc = ds.AutoAcc
		}
		favorite := localPins[key]

		out = append(out, gameDevice{
			ID:               key,
			Name:             name,
			IP:               d.DeviceInfo.IP,
			Platform:         effPlatform,
			DetectedPlatform: d.DeviceInfo.Type,
			Online:           online,
			OnlineUnknown: onlineUnknown,
			Active:        active,
			ActiveRoute:   activeRoute,
			AccDetail:     accDetail,
			AccDuration:   accDuration,
			HasDuration:   hasDuration,
			AutoAcc:       autoAcc,
			Favorite:      favorite,
			RoutesError:      routesError,
			Revision:         uuRevision(key, active, d.DeviceInfo.IP, online),
			CatalogVersion:   catalogVersion,
			Routes:           routes,
			GameMeta:         gameMeta,
		})
	}

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Favorite != out[j].Favorite {
			return out[i].Favorite
		}
		return false
	})

	routers := make([]gameRouter, 0, len(u.routers))
	for _, r := range u.routers {
		rName := strings.TrimSpace(r.FriendlyName)
		if rName == "" {
			rName = strings.TrimSpace(r.Name)
		}
		if rName == "" {
			rName = strings.TrimSpace(r.Model)
		}
		if rName == "" {
			rName = r.SN
		}
		routers = append(routers, gameRouter{
			SN:      r.SN,
			Name:    rName,
			Model:   r.Model,
			Type:    r.Type,
			Version: r.Version,
			Active:  r.Active,
			Current: r.SN == u.routerSN,
		})
	}

	refreshInterval := 10
	if statusResp.DevicesRefreshInterval > 0 {
		refreshInterval = statusResp.DevicesRefreshInterval
		if refreshInterval < 10 {
			refreshInterval = 10
		}
		if refreshInterval > 60 {
			refreshInterval = 60
		}
	}

	vipActive := strings.EqualFold(user.VIP, "yes") || strings.EqualFold(user.VIP, "true") || strings.EqualFold(user.VIP, "vip") || user.RemainSeconds > 0
	return gameState{
		Devices: out,
		Limit:   user.MaxDevices,
		Membership: &gameMembership{
			Nickname:      user.Nickname,
			Mobile:        user.Mobile,
			VIP:           user.VIP,
			Active:        vipActive,
			ExpireTime:    int64(user.ExpireTime),
			RemainSeconds: user.RemainSeconds,
			MaxDevices:    user.MaxDevices,
			MaxAutoAcc:    int(user.MaxDevicesAutoAcc),
			MaxRouters:    user.MaxRouters,
		},
		RouterSN:        u.routerSN,
		Routers:         routers,
		RefreshInterval: refreshInterval,
	}, nil
}

func (u *uuController) Apply(ctx context.Context, cmd gameCommand) error {
	u.mu.Lock()
	defer u.mu.Unlock()

	if err := u.loadConfigLocked(); err != nil {
		return err
	}
	if err := u.ensureSessionLocked(ctx); err != nil {
		return err
	}

	var devs uuDevicesResp
	if err := u.doJSON(ctx, http.MethodGet, "/api/devices/", nil, u.cfg.UUSessID, u.sess, &devs); err != nil {
		return err
	}
	devs.Devices = dedupeUUDevices(devs.Devices)
	var targetInfo *uuDeviceInfo
	var accing bool
	for _, d := range devs.Devices {
		if uuDeviceKey(d.DeviceInfo) == cmd.Device {
			info := d.DeviceInfo
			targetInfo = &info
			accing = d.AccStatus == "acced" || d.DeviceInfo.Acced
			break
		}
	}
	if targetInfo == nil {
		return errors.New("未找到目标主机")
	}

	if cmd.Action == "stop" {
		var stopRes struct {
			Status  string `json:"status"`
			Message string `json:"message"`
		}
		if err := u.doJSON(ctx, http.MethodPost, "/api/stop-acc", map[string]any{
			"deviceinfo": targetInfo,
			"stop_rtmp":  true,
		}, u.cfg.UUSessID, u.sess, &stopRes); err != nil {
			return err
		}
		if stopRes.Status != "" && stopRes.Status != "ok" && stopRes.Status != "stopping" {
			if stopRes.Message != "" {
				return errors.New(stopRes.Message)
			}
			return fmt.Errorf("停止加速失败: %s", stopRes.Status)
		}
		for range 25 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(400 * time.Millisecond):
			}
			var cur uuDevicesResp
			if err := u.doJSON(ctx, http.MethodGet, "/api/devices/", nil, u.cfg.UUSessID, u.sess, &cur); err == nil {
				stopped := true
				for _, d := range cur.Devices {
					if uuDeviceKey(d.DeviceInfo) == cmd.Device && (d.AccStatus == "acced" || d.DeviceInfo.Acced) {
						stopped = false
					}
				}
				if stopped {
					clear(u.accDetails)
					return nil
				}
			}
		}
		return errors.New("停止加速超时，请稍后刷新核实")
	}

	parts := strings.Split(cmd.Route, "|")
	isArea := len(parts) == 2 && parts[0] == "area" && strings.TrimSpace(parts[1]) != ""
	if !isArea && len(parts) != 3 {
		return errors.New("区服路由无效")
	}

	var setting map[string]any
	appliedGameName := ""
	if isArea {
		appliedGameName = "全区服加速"
		setting = map[string]any{
			"acc_mode":  "area",
			"area_name": strings.TrimSpace(parts[1]),
			"key_type":  "device",
			"key":       cmd.Device,
		}
	} else {
		gameID, zoneID, serverID := parts[0], parts[1], parts[2]
		effPlatform := u.effectivePlatformLocked(cmd.Device, targetInfo.Type)
		cat, err := u.fetchCatalogLocked(ctx, effPlatform)
		if err != nil {
			return err
		}
		for _, rt := range cat.routes {
			if rt.ID == cmd.Route {
				appliedGameName = rt.Game
				break
			}
		}
		setting = map[string]any{
			"acc_mode":    "game",
			"game_id":     gameID,
			"zone_id":     zoneID,
			"server_id":   serverID,
			"zone_auto":   cat.zoneAuto[zoneID],
			"server_auto": cat.serverAuto[serverID],
			"key_type":    "device",
			"key":         cmd.Device,
		}
	}

	if cmd.Action == "switch" && accing {
		if err := u.doJSON(ctx, http.MethodPost, "/api/stop-acc", map[string]any{
			"deviceinfo": targetInfo,
			"stop_rtmp":  true,
		}, u.cfg.UUSessID, u.sess, nil); err != nil {
			return err
		}
	}

	if err := u.doJSON(ctx, http.MethodPost, "/api/acc-mode-setting", map[string]any{
		"acc_mode":          "game",
		"game_mode_setting": []map[string]any{setting},
	}, u.cfg.UUSessID, u.sess, nil); err != nil {
		return err
	}

	for range 15 {
		var accRes struct {
			Status  string `json:"status"`
			Message string `json:"message"`
		}
		if err := u.doJSON(ctx, http.MethodPost, "/api/acc", map[string]any{
			"enable_stop_acc": true,
			"deviceinfo":      targetInfo,
		}, u.cfg.UUSessID, u.sess, &accRes); err != nil {
			return err
		}
		if accRes.Status == "ok" {
			if appliedGameName != "" {
				obsKey := u.usageScopeKeyLocked(cmd.Device)
				u.lastObserved[obsKey] = cmd.Route
				u.recordGameUsageLocked(cmd.Device, appliedGameName)
			}
			delete(u.recent, u.routerSN+"|"+u.effectivePlatformLocked(cmd.Device, targetInfo.Type))
			clear(u.accDetails)
			return nil
		}
		if accRes.Status != "stopping" {
			return fmt.Errorf("uu acc status: %s %s", accRes.Status, accRes.Message)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(400 * time.Millisecond):
		}
	}
	return errors.New("加速启动超时")
}
