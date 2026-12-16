package main

import (
	"bytes"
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
	if len(list) != 3 || !list[0].Rule || list[0].IP != "10.0.0.8" || list[0].MAC == "" || list[1].MAC != "" || list[2].Rule {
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
