package main

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func read(path string) string {
	b, _ := os.ReadFile(path)
	return strings.TrimSpace(string(b))
}

func count(s string) uint64 {
	n, _ := strconv.ParseUint(s, 10, 64)
	return n
}

// pluginTunnel reads only TUN descriptors owned by the running UU executable.
// It is used for display only. Packet forwarding never depends on this name.
func pluginTunnel(proc string) string {
	procs, _ := os.ReadDir(proc)
	for _, p := range procs {
		if !p.IsDir() || count(p.Name()) == 0 {
			continue
		}
		dir := filepath.Join(proc, p.Name())
		if exe, _ := os.Readlink(dir + "/exe"); exe != "/tmp/uu/uuplugin" {
			continue
		}
		fds, _ := os.ReadDir(dir + "/fd")
		for _, fd := range fds {
			if target, _ := os.Readlink(dir + "/fd/" + fd.Name()); target != "/dev/net/tun" {
				continue
			}
			for _, line := range strings.Split(read(dir+"/fdinfo/"+fd.Name()), "\n") {
				fields := strings.Fields(line)
				if len(fields) == 2 && fields[0] == "iff:" && filepath.IsLocal(fields[1]) && filepath.Base(fields[1]) == fields[1] && fields[1] != "." {
					return fields[1]
				}
			}
		}
	}
	return ""
}

// interfaceCounters omits the tunnel if it disappears mid-sample.
func interfaceCounters(root, tunnel string) (map[string][2]uint64, uint64) {
	interfaces := map[string][2]uint64{}
	var tunnelID uint64
	for _, dev := range []string{"eth0", "br-lan", tunnel} {
		if dev == "" {
			continue
		}
		base := root + "/" + dev + "/"
		if dev == tunnel {
			tunnelID = count(read(base + "ifindex"))
			if tunnelID == 0 {
				continue
			}
		}
		rx := read(base + "statistics/rx_bytes")
		tx := read(base + "statistics/tx_bytes")
		if dev == tunnel && (rx == "" || tx == "" || count(read(base+"ifindex")) != tunnelID) {
			tunnelID = 0
			continue
		}
		interfaces[dev] = [2]uint64{count(rx), count(tx)}
	}
	return interfaces, tunnelID
}

func stats() map[string]any {
	var total, idle, mem, available uint64
	cpu, _, _ := strings.Cut(read("/proc/stat"), "\n")
	for i, x := range strings.Fields(cpu) {
		if i > 0 && i <= 8 {
			total += count(x)
		}
		if i == 4 || i == 5 {
			idle += count(x)
		}
	}
	for _, line := range strings.Split(read("/proc/meminfo"), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		switch f[0] {
		case "MemTotal:":
			mem = count(f[1]) * 1024
		case "MemAvailable:":
			available = count(f[1]) * 1024
		}
	}
	var fs syscall.Statfs_t
	_ = syscall.Statfs("/", &fs)
	var uptime float64
	fmt.Sscan(read("/proc/uptime"), &uptime)
	tunnel := pluginTunnel("/proc")
	interfaces, tunnelID := interfaceCounters("/sys/class/net", tunnel)
	if tunnelID == 0 {
		tunnel = ""
	}
	return map[string]any{"ticks": total, "idle": idle, "memory": mem, "available": available, "disk": fs.Blocks * uint64(fs.Bsize), "used": (fs.Blocks - fs.Bfree) * uint64(fs.Bsize), "uptime": uptime, "interfaces": interfaces, "tunnelID": tunnelID, "tunnelName": tunnel}
}

type device struct {
	IP     string
	MAC    string
	Rule   bool
	Tables int
}

var ruleIP = regexp.MustCompile(`\bXU_ACC_DEVICE_([0-9]+\.[0-9]+\.[0-9]+\.[0-9]+)(?:_|\s|$)`)

func devices(arp, tables string) []device {
	m := map[string]device{}
	for _, line := range strings.Split(arp, "\n") {
		f := strings.Fields(line)
		if len(f) != 6 || f[5] != "br-lan" || f[2] == "0x0" || f[3] == "00:00:00:00:00:00" {
			continue
		}
		ip, e := netip.ParseAddr(f[0])
		if e != nil || !ip.Is4() {
			continue
		}
		m[f[0]] = device{IP: f[0], MAC: f[3]}
	}
	for _, match := range ruleIP.FindAllStringSubmatch(tables, -1) {
		ip, e := netip.ParseAddr(match[1])
		if e != nil || !ip.Is4() {
			continue
		}
		d := m[match[1]]
		d.IP = match[1]
		d.Rule = true
		d.Tables++
		m[d.IP] = d
	}
	list := make([]device, 0, len(m))
	for _, d := range m {
		list = append(list, d)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Rule != list[j].Rule {
			return list[i].Rule
		}
		return netip.MustParseAddr(list[i].IP).Less(netip.MustParseAddr(list[j].IP))
	})
	return list
}

func gateway() string {
	for _, line := range strings.Split(read("/proc/net/route"), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || f[0] != "eth0" || f[1] != "00000000" {
			continue
		}
		n, e := strconv.ParseUint(f[2], 16, 32)
		if e == nil && n != 0 {
			return netip.AddrFrom4([4]byte{byte(n), byte(n >> 8), byte(n >> 16), byte(n >> 24)}).String()
		}
	}
	return ""
}

func detect(ctx context.Context) ([]device, bool) {
	out, err := exec.CommandContext(ctx, "nft", "list", "tables").Output()
	return devices(read("/proc/net/arp"), string(out)), err == nil
}

var pingTime = regexp.MustCompile(`time[=<]([0-9.]+) ms`)

func ping(ctx context.Context, ip string) string {
	dev := "eth0"
	if ip != gateway() {
		dev = "br-lan"
		list, _ := detect(ctx)
		allowed := false
		for _, d := range list {
			if d.IP == ip {
				allowed = true
				break
			}
		}
		if !allowed {
			return ""
		}
	}
	if ip == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ping", "-I", dev, "-c", "1", "-W", "2", ip).Output()
	if m := pingTime.FindSubmatch(out); err == nil && m != nil {
		return string(m[1]) + " ms"
	}
	return "未响应"
}
