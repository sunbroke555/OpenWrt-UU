"""Boot a throwaway copy with isolated LAN and simulated tunnel on a Linux KVM host."""
import base64
import hashlib
import http.client
import json
import re
import secrets
import shutil
import ssl
import os
from pathlib import Path
import select
import socket
import subprocess
import struct
import sys
import tempfile
import time


def port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def check_timezone(shell):
    zone = shell("uci get system.@system[0].timezone; uci get system.@system[0].zonename; date +%z")
    assert zone.splitlines() == ["CST-8", "Asia/Shanghai", "+0800"], zone
    print("PASS Beijing time (UTC+8)", flush=True)


def check_firewall(shell):
    assert shell("/etc/init.d/firewall enabled || echo disabled") == "disabled"
    assert shell("cat /proc/sys/net/ipv4/ip_forward") == "1"
    assert shell("nft list tables && echo ok").endswith("ok")
    assert "table inet fw4" not in shell("nft list tables")


def check_tunnel(shell, request, lan_port, peer_port):
    """Exercise both directions with an unrelated interface on an isolated network."""
    check_firewall(shell)
    setup = shell("""exec 2>&1
set -e
ip link set dev eth2 down
ip link set dev eth2 name testpeer
ip link set dev testpeer up
ip addr add 10.0.4.15/24 dev testpeer
nft add table ip uutest
nft 'add chain ip uutest preroute { type nat hook prerouting priority -105; policy accept; }'
nft 'add rule ip uutest preroute iifname "br-lan" tcp dport 48080 dnat to 10.0.4.2:48080'
nft 'add rule ip uutest preroute iifname "testpeer" udp dport 48081 dnat to 10.0.3.2:48081'
nft 'add chain ip uutest sent { type filter hook postrouting priority 150; policy accept; }'
nft 'add rule ip uutest sent oifname "testpeer" tcp dport 48080 counter'
nft 'add rule ip uutest sent oifname "br-lan" udp dport 48081 counter'
echo ready""")
    assert setup.endswith("ready"), setup
    try:
        stats = json.loads(request("/stats"))
        assert stats["tunnelName"] == "" and stats["tunnelID"] == 0
        with socket.create_connection(("127.0.0.1", lan_port), timeout=5), socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as peer:
            for _ in range(20):
                peer.sendto(b"test", ("127.0.0.1", peer_port))
                rules = shell("nft list chain ip uutest sent")
                if len(re.findall(r'counter packets [1-9]', rules)) == 2:
                    break
            else:
                raise AssertionError(rules)
    finally:
        shell("nft delete table ip uutest; ip addr flush dev testpeer; ip link set dev testpeer down; ip link set dev testpeer name eth2")
    print("PASS no fw4, outbound TCP and independent inbound UDP forwarding", flush=True)


def web_test(shell, https, ssh, tmp, lan_port, peer_port):
    setup = shell("uuctl setup")
    fingerprint = re.search(r"SHA-256: ([0-9A-F]+)", setup)[1]
    password = secrets.token_hex(14)
    login = dict(username="root", password=password)
    cookie = ""

    def request(path, data=None, expected=200, origin="https://10.0.3.15"):
        nonlocal cookie
        # Pin the certificate obtained over the independent guest-agent channel.
        client = http.client.HTTPSConnection("127.0.0.1", https, timeout=15,
                                              context=ssl._create_unverified_context())
        client.connect()
        cert = client.sock.getpeercert(binary_form=True)
        assert hashlib.sha256(cert).hexdigest().upper() == fingerprint
        headers = {"Host": "10.0.3.15", "Cookie": cookie, "Origin": origin,
                   "Content-Type": "application/json"}
        client.request("GET" if data is None else "POST", path,
                       None if data is None else json.dumps(data), headers)
        response = client.getresponse()
        body = response.read()
        client.close()
        assert response.status == expected, (path, response.status, body[:120])
        if response.getheader("Set-Cookie"):
            cookie = response.getheader("Set-Cookie").split(";")[0]
        return body

    assert json.loads(request("/status")) == {"setup": True, "authenticated": False}
    request("/restart", {}, 401)
    request("/setup", dict(login, password="short"), 400)
    request("/setup", login, 403, origin="https://other.invalid")
    request("/setup", login, 204)
    request("/setup", login, 409)
    request("/restart", {}, 403, origin="https://other.invalid")
    status = json.loads(request("/status"))
    assert status["authenticated"]
    request("/logout", {}, 204)
    request("/restart", {}, 401)
    request("/login", dict(login, password="wrong"), 401)
    request("/login", login, 204)
    assert json.loads(request("/status"))["authenticated"]
    assert shell("uci get dropbear.main.RootPasswordAuth") == "on"
    result = subprocess.run(["sshpass", "ssh", "-p", str(ssh), "-o", "StrictHostKeyChecking=accept-new",
                             "-o", f"UserKnownHostsFile={tmp}/known", "-o", "PreferredAuthentications=password",
                             "root@127.0.0.1", "id -u"], input=password+chr(10),
                            capture_output=True, text=True, timeout=15)
    assert result.stdout.strip() == "0", result.stderr
    assert json.loads(request("/stats"))["disk"] > 0
    assert isinstance(json.loads(request("/devices"))["devices"], list)
    check_tunnel(shell, request, lan_port, peer_port)
    network = json.loads(request("/network"))
    assert network["LAN"]["Mode"] == "dhcp"
    request("/network", {"Network": {"LAN": {"Mode": "invalid"}}}, 400)
    request("/upgrade", {}, 400)
    request("/reboot", {}, 400)
    new_password = secrets.token_hex(15)
    request("/password", {"old": password, "new": new_password}, 204)
    request("/login", login, 401)
    request("/login", dict(login, password=new_password), 204)
    if os.getenv("UU_ADMIN_TEST"):
        network["LAN"] = {"Mode": "static", "CIDR": "10.0.3.15/24"}
        request("/network", {"Network": network}, 204)
        time.sleep(6)
        assert shell("uci get network.lan.proto") == "static"
        request("/login", dict(login, password=new_password), 204)
        assert json.loads(request("/status"))["pending"] > 0
        if os.getenv("UU_TIMEOUT_TEST") == "1":
            time.sleep(123)
        else:
            request("/rollback", {}, 204)
            time.sleep(7)
        assert shell("uci get network.lan.proto") == "dhcp"
        request("/login", dict(login, password=new_password), 204)
        # Exercise the local image preflight entirely inside this throwaway VM.
        fw = Path(os.environ["UU_ADMIN_TEST"]).read_bytes()
        sha = hashlib.sha256(fw).hexdigest()
        name = "openwrt-" + status["firmware"] + "-x86-64-generic-ext4-combined-efi.img.gz"
        client = http.client.HTTPSConnection("127.0.0.1", https, timeout=60, context=ssl._create_unverified_context())
        client.connect()
        assert hashlib.sha256(client.sock.getpeercert(binary_form=True)).hexdigest().upper() == fingerprint
        headers = {"Cookie": cookie, "Origin": "https://10.0.3.15", "Host": "10.0.3.15",
                   "Content-Type": "application/octet-stream"}
        client.request("POST", f"/upload?name={name}&sha={sha}", fw, headers)
        response = client.getresponse()
        result = response.read()
        client.close()
        if response.status != 200:
            print(result.decode(), shell("sysupgrade -T /tmp/uu-firmware.img.gz 2>&1"), flush=True)
        assert response.status == 200
        assert json.loads(result)["SHA256"] == sha
        if os.getenv("UU_FLASH_TEST") == "1":
            # Only web_test on an ephemeral disk under TemporaryDirectory calls this.
            request("/upgrade", {"Confirm": "UPGRADE", "Image": json.loads(result)}, 204)
            time.sleep(15)
            for _ in range(80):
                try:
                    if not json.loads(request("/status"))["authenticated"]:
                        break
                except (OSError, http.client.HTTPException):
                    pass
                time.sleep(1)
            else:
                raise RuntimeError("Upgrade did not come back")
            request("/login", dict(login, password=new_password), 204)
            check_timezone(shell)
            check_firewall(shell)
            print("PASS firmware boot, TLS identity and password preservation", flush=True)
            return status
        request("/discard", {}, 204)
        print("PASS password, network rollback, firmware preflight", flush=True)
    return status


def check_dns(shell, dns):
    """Resolve through the guest LAN, with neither WAN DNS nor DHCP listeners."""
    sockets = shell("netstat -lntu | awk '{print $1, $4}'").splitlines()
    for proto in ("udp", "tcp"):
        assert f"{proto} 10.0.3.15:53" in sockets, sockets
    assert not any(entry.endswith((":67", ":547")) or
                   entry.endswith(("10.0.2.15:53", "0.0.0.0:53", ":::53"))
                   for entry in sockets), sockets
    txid = secrets.randbits(16)
    query = struct.pack("!6H", txid, 0x0100, 1, 0, 0, 0)
    query += b"".join(bytes([len(part)]) + part for part in b"downloads.openwrt.org".split(b"."))
    query += struct.pack("!BHH", 0, 1, 1)
    with socket.create_connection(("127.0.0.1", dns), timeout=8) as client:
        client.sendall(struct.pack("!H", len(query)) + query)
        with client.makefile("rb") as stream:
            size, = struct.unpack("!H", stream.read(2))
            reply = stream.read(size)
            assert len(reply) == size
    rid, flags, _, answers, _, _ = struct.unpack("!6H", reply[:12])
    assert rid == txid and flags & 0x8000 and not flags & 0x000F and answers > 0
    print("PASS LAN DNS forwarding and DHCP isolation", flush=True)


def check(archive, tmp):
    disk = tmp / "uu.img"
    with disk.open("wb") as output:
        unpack = subprocess.run(["gzip", "-dc", archive], stdout=output)
    if unpack.returncode != 2 or archive.read_bytes()[-16:-12] != b"FWx0":
        unpack.check_returncode()
    channel = tmp / "agent"
    bios = os.getenv("OVMF", "/usr/share/edk2/x64/OVMF.4m.fd")
    https, ssh, dns, lan_port, peer_port = port(), port(), port(), port(), port()
    cmd = [
        "qemu-system-x86_64", "-enable-kvm", "-cpu", "host", "-m", "512",
        "-machine", "q35", "-bios", bios, "-display", "none", "-serial", f"file:{tmp}/serial",
        "-drive", f"file={disk},if=virtio,format=raw",
        "-nic", "user,model=virtio-net-pci,net=10.0.2.0/24",
        "-nic", f"user,model=virtio-net-pci,net=10.0.3.0/24,restrict=on,hostfwd=tcp:127.0.0.1:{https}-:443,hostfwd=tcp:127.0.0.1:{ssh}-:22,hostfwd=tcp:127.0.0.1:{dns}-:53,hostfwd=tcp:127.0.0.1:{lan_port}-:48080",
        "-nic", f"user,model=virtio-net-pci,net=10.0.4.0/24,restrict=on,hostfwd=udp:127.0.0.1:{peer_port}-:48081",
        "-device", "virtio-serial", "-chardev", f"socket,id=agent,path={channel},server=on,wait=off",
        "-device", "virtserialport,chardev=agent,name=org.qemu.guest_agent.0",
    ]
    if variables := os.getenv("OVMF_VARS"):
        shutil.copyfile(variables, tmp / "vars.fd")
        idx = cmd.index("-bios")
        cmd[idx:idx + 2] = [
            "-drive", f"if=pflash,format=raw,readonly=on,file={bios}",
            "-drive", f"if=pflash,format=raw,file={tmp}/vars.fd",
        ]
    with subprocess.Popen(cmd) as vm, socket.socket(socket.AF_UNIX) as sock:
        try:
            for _ in range(100):
                if channel.exists():
                    break
                time.sleep(.1)
            sock.settimeout(55)
            sock.connect(str(channel))
            stream = sock.makefile("rb")

            def rpc(method, **args):
                request = json.dumps(dict(execute=method, arguments=args))
                sock.sendall(request.encode() + b"\n")
                response = json.loads(stream.readline())
                return response["return"]

            def shell(script):
                pid = rpc("guest-exec", path="/bin/sh", arg=["-c", script],
                          **{"capture-output": True})["pid"]
                for _ in range(100):
                    time.sleep(.1)
                    result = rpc("guest-exec-status", pid=pid)
                    if result["exited"]:
                        return base64.b64decode(result.get("out-data", "")).decode().strip()
                raise TimeoutError(script)

            # Messages sent before the virtio port opens can be discarded.
            for seq in range(60):
                probe = {"execute": "guest-sync", "arguments": {"id": seq}}
                sock.sendall(json.dumps(probe).encode() + b"\n")
                if select.select([sock], [], [], 1)[0]:
                    while json.loads(stream.readline())["return"] != seq:
                        pass
                    break
            else:
                raise TimeoutError("guest agent")
            rpc("guest-ping")
            for _ in range(35):
                if shell("pidof uuplugin"):
                    break
                time.sleep(2)
            print(archive.name, shell("uuctl status; uuctl log"), flush=True)
            assert shell("uci get dropbear.main.PasswordAuth") == "off"
            check_timezone(shell)
            check_dns(shell, dns)
            status = web_test(shell, https, ssh, tmp, lan_port, peer_port)
            if os.getenv("UU_FLASH_TEST") == "1" and os.getenv("UU_ADMIN_TEST"):
                return
            assert status["running"] and status["logs"], status
            assert status["firmware"] == archive.parent.name
            assert status["lan"] == "10.0.3.15" and status["wan"] == "10.0.2.15"
            assert shell("cat /proc/sys/net/ipv4/conf/all/arp_announce") == "2"
            assert shell("ip route").count("default") == 1
            assert shell("uci get dhcp.lan.ignore; uci get dhcp.wan.ignore") == "1\n1"
            assert shell("netstat -lnt | grep ':443 ' | awk '{print $4}'") == "10.0.3.15:443"
            old_pid = shell("pidof uuplugin")
            # Optional online check against the already published manifest.
            if os.getenv("UU_TEST_UPDATER"):
                assert shell("uuctl update && echo success").endswith("success")
                assert shell("pidof uuplugin") == old_pid
            shell("uuctl restart")
            time.sleep(3)
            assert shell("pidof uuplugin") not in ("", old_pid)
            check_firewall(shell)
            print("PASS", archive.parent.name, flush=True)
        except Exception:
            print((tmp / "serial").read_text(errors="replace")[-800:])
            raise
        finally:
            vm.terminate()


if __name__ == "__main__":
    if len(sys.argv)<2:
        raise SystemExit("Please specify a firmware image")
    for path in sys.argv[1:]:
        with tempfile.TemporaryDirectory() as name:
            check(Path(path), Path(name))
