package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestNetworkValidation(t *testing.T) {
	good := networkConfig{
		LAN: portConfig{Mode: "static", CIDR: "10.0.0.2/24"},
		WAN: portConfig{Mode: "static", CIDR: "10.0.0.3/24", Gateway: "10.0.0.1", DNS: "10.0.0.1"},
	}
	data, err := good.commands()
	if err != nil || !strings.Contains(data, "network.wan.gateway='10.0.0.1'") {
		t.Fatal(data, err)
	}
	for _, bad := range []string{"10.0.0.2/24", "10.0.0.0/24", "10.0.0.255/24", "10.0.0.12/33", "10.0.0.1/24", "10.0.0.3/24'\n", "127.0.0.1/24", "10.0.0.2", "::1/64"} {
		c := good
		c.WAN.CIDR = bad
		if _, err := c.commands(); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestDeviceRules(t *testing.T) {
	arp := "10.0.0.8 0x1 0x2 00:01:02:03:04:05 * br-lan\n10.0.0.9 0x1 0x2 00:01:02:03:04:06 * eth0\n10.0.0.4 0x1 0x2 00:01:02:03:04:07 * br-lan"
	table := "table ip XU_ACC_DEVICE_10.0.0.8_nat\ntable ip XU_ACC_DEVICE_10.0.0.8_filter\ntable ip XU_ACC_DEVICE_10.0.0.10\ntable ip XU_ACC_MAIN_filter\ntable ip XU_ACC_DEVICE_999.0.0.1"
	list := devices(arp, table)
	if len(list) != 3 || !list[0].Rule || list[0].Tables != 2 || list[0].IP != "10.0.0.8" || list[0].MAC == "" || list[1].MAC != "" || list[2].Rule {
		t.Fatal(list)
	}
}
func TestFirmwareFilter(t *testing.T) {
	if imagePattern.MatchString("../openwrt-25.12.6-x86-64-generic-ext4-combined-efi.img.gz") || validDisk(bytes.NewBufferString("invalid")) {
		t.Fatal("invalid firmware accepted")
	}
}

func TestSelectImage(t *testing.T) {
	const suffix = "-x86-64-generic-ext4-combined-efi.img.gz"
	hash := strings.Repeat("e", 64)
	line := func(v string) string { return hash + "  ./openwrt-" + v + suffix + "\n" }
	body := line("24.10.3") + line("25.12.6") + line("24.10.10") + line("24.10.8")
	for _, current := range []string{"24.10.3", "24.10.8", "24.10.10"} {
		got, err := selectImage(body, current)
		if err != nil || got != (image{"openwrt-24.10.10" + suffix, hash}) {
			t.Fatal(current, got, err)
		}
	}
	for _, current := range []string{"24.10.11", "23.05.1", "unknown"} {
		if _, err := selectImage(body, current); err == nil {
			t.Fatal("unexpected upgrade for", current)
		}
	}
}

func TestTunnelLifecycle(t *testing.T) {
	root := t.TempDir()
	absent := func() {
		t.Helper()
		if data, id := interfaceCounters(root, "newuu0"); id != 0 || len(data) != 2 {
			t.Fatalf("unexpected tunnel %d %v", id, data)
		}
	}
	absent()
	dir := root + "/newuu0/"
	if err := os.MkdirAll(dir+"statistics", 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(dir+name, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("ifindex", "7")
	write("statistics/tx_bytes", "304")
	absent()
	write("statistics/rx_bytes", "0")
	if data, id := interfaceCounters(root, "newuu0"); id != 7 || data["newuu0"] != [2]uint64{0, 304} {
		t.Fatal(data, id)
	}
	write("ifindex", "8")
	write("statistics/rx_bytes", "2048")
	write("statistics/tx_bytes", "512")
	if data, id := interfaceCounters(root, "newuu0"); id != 8 || data["newuu0"] != [2]uint64{2048, 512} {
		t.Fatal(data, id)
	}
	if err := os.Remove(dir + "ifindex"); err != nil {
		t.Fatal(err)
	}
	absent()
}

func TestPluginTunnel(t *testing.T) {
	proc := t.TempDir()
	for _, dir := range []string{"/3/fd", "/3/fdinfo", "/7/fd", "/7/fdinfo"} {
		if err := os.MkdirAll(proc+dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for path, target := range map[string]string{"/3/exe": "/usr/bin/other", "/7/exe": "/tmp/uu/uuplugin", "/3/fd/4": "/dev/net/tun", "/7/fd/6": "/dev/null", "/7/fd/9": "/dev/net/tun"} {
		if err := os.Symlink(target, proc+path); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"/3/fdinfo/4", "/7/fdinfo/6"} {
		if err := os.WriteFile(proc+path, []byte("iff:\tunrelated"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"", "../outside", "tun163", "newuu0"} {
		if err := os.WriteFile(proc+"/7/fdinfo/9", []byte("pos:\t0\niff:\t"+name+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		want := name
		if name == "../outside" {
			want = ""
		}
		if got := pluginTunnel(proc); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
