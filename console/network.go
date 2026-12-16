package main

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

type portConfig struct {
	Mode    string
	CIDR    string
	Gateway string
	DNS     string
}
type networkConfig struct{ LAN, WAN portConfig }

func (c networkConfig) commands() (string, error) {
	var s strings.Builder
	var first netip.Addr
	for _, item := range []struct {
		name string
		cfg  portConfig
	}{{"lan", c.LAN}, {"wan", c.WAN}} {
		name, v := item.name, item.cfg
		if v.Mode != "dhcp" && v.Mode != "static" {
			return "", errors.New("地址模式无效")
		}
		fmt.Fprintf(&s, "set network.%s.proto='%s'\n", name, v.Mode)
		for _, key := range []string{"ipaddr", "netmask", "gateway", "dns"} {
			fmt.Fprintf(&s, "set network.%s.%s=''\n", name, key)
		}
		if v.Mode == "dhcp" {
			continue
		}
		p, e := netip.ParsePrefix(v.CIDR)
		valid := func(ip netip.Addr) bool {
			if !ip.Is4() || !ip.IsGlobalUnicast() || !p.Contains(ip) || ip == p.Masked().Addr() {
				return false
			}
			next := ip.Next()
			return p.Contains(next)
		}
		if e != nil || p.Bits() < 1 || p.Bits() > 30 || !valid(p.Addr()) || p.Addr() == first {
			return "", errors.New("请输入不同且有效的 IPv4 主机地址和前缀，如 192.168.1.20/24")
		}
		first = p.Addr()
		fmt.Fprintf(&s, "set network.%s.ipaddr='%s'\n", name, p)
		if name == "wan" {
			gw, _ := netip.ParseAddr(v.Gateway)
			dns, _ := netip.ParseAddr(v.DNS)
			lan, _, _ := strings.Cut(c.LAN.CIDR, "/")
			if !valid(gw) || gw == p.Addr() || gw.String() == lan || !dns.Is4() || !dns.IsGlobalUnicast() {
				return "", errors.New("请检查 WAN 同网段网关和 DNS 地址")
			}
			fmt.Fprintf(&s, "set network.wan.gateway='%s'\nset network.wan.dns='%s'\n", gw, dns)
		}
	}
	return s.String() + "commit network\n", nil
}

func config(ctx context.Context) networkConfig {
	out, _ := exec.CommandContext(ctx, "uci", "-q", "show", "network").Output()
	kv := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		k, v, _ := strings.Cut(line, "=")
		kv[k] = strings.Trim(v, "'")
	}
	get := func(dev string) portConfig {
		k := "network." + dev + "."
		return portConfig{kv[k+"proto"], kv[k+"ipaddr"], kv[k+"gateway"], kv[k+"dns"]}
	}
	return networkConfig{get("lan"), get("wan")}
}

const previous = "/etc/uu-network.prev"

var state struct {
	sync.Mutex
	deadline time.Time
	timer    *time.Timer
	applying bool
}

func pending() int {
	state.Lock()
	defer state.Unlock()
	return max(0, int(time.Until(state.deadline).Seconds()+0.99))
}

func reload() {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	_ = exec.CommandContext(ctx, "/etc/init.d/network", "reload").Run()
	_ = exec.CommandContext(ctx, "/etc/init.d/uu", "restart").Run()
}

func applyNetwork(ctx context.Context, c networkConfig) error {
	commands, e := c.commands()
	if e != nil {
		return e
	}
	state.Lock()
	defer state.Unlock()
	if state.timer != nil || state.applying {
		return errors.New("请先确认上一次网络变更")
	}
	path := "/etc/config/network"
	dir, e := os.MkdirTemp("/tmp", "net-")
	if e != nil {
		return e
	}
	defer os.RemoveAll(dir)
	old, e := os.ReadFile(path)
	if e != nil {
		return e
	}
	if e = os.WriteFile(dir+"/network", old, 0600); e != nil {
		return e
	}
	if e = os.Mkdir(dir+"/save", 0700); e != nil {
		return e
	}
	cmd := exec.CommandContext(ctx, "uci", "-c", dir, "-t", dir+"/save", "batch")
	cmd.Stdin = strings.NewReader(commands)
	if msg, e := cmd.CombinedOutput(); e != nil || len(msg) > 0 {
		return errors.New("配置生成失败")
	}
	data, e := os.ReadFile(dir + "/network")
	if e != nil {
		return e
	}
	if e = os.WriteFile(path+".new", data, 0600); e != nil {
		return e
	}
	if e = os.WriteFile(previous+".tmp", old, 0600); e != nil {
		return e
	}
	if e = os.Rename(previous+".tmp", previous); e != nil {
		return e
	}
	if e = os.Rename(path+".new", path); e != nil {
		os.Remove(previous)
		return e
	}
	state.applying = true
	state.deadline = time.Now().Add(120 * time.Second)
	state.timer = time.AfterFunc(120*time.Second, func() { _ = finishNetwork(false) })
	time.AfterFunc(time.Second, func() {
		reload()
		state.Lock()
		state.applying = false
		state.Unlock()
	})
	return nil
}

func finishNetwork(keep bool) error {
	state.Lock()
	defer state.Unlock()
	if state.timer == nil {
		return errors.New("没有待确认的修改")
	}
	if state.applying {
		return errors.New("网络正在重新加载，请稍后重试")
	}
	if keep {
		if err := os.Remove(previous); err != nil {
			return err
		}
	} else {
		if err := os.Rename(previous, "/etc/config/network"); err != nil {
			return err
		}
		state.applying = true
		time.AfterFunc(time.Second, func() { reload(); state.Lock(); state.applying = false; state.Unlock() })
	}
	state.timer.Stop()
	state.timer = nil
	state.deadline = time.Time{}
	return nil
}
