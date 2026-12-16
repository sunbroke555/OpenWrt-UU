"""Boot a throwaway copy with two user-mode networks on a Linux KVM host."""
import base64
import json
import os
from pathlib import Path
import select
import socket
import subprocess
import sys
import tempfile
import time


def check(archive, tmp):
    disk = tmp / "uu.img"
    with disk.open("wb") as output:
        unpack = subprocess.run(["gzip", "-dc", archive], stdout=output)
    if unpack.returncode != 2 or archive.read_bytes()[-16:-12] != b"FWx0":
        unpack.check_returncode()
    channel = tmp / "agent"
    bios = os.getenv("OVMF", "/usr/share/edk2/x64/OVMF.4m.fd")
    cmd = [
        "qemu-system-x86_64", "-enable-kvm", "-cpu", "host", "-m", "512",
        "-machine", "q35", "-bios", bios, "-display", "none", "-serial", f"file:{tmp}/serial",
        "-drive", f"file={disk},if=virtio,format=raw",
        "-nic", "user,model=virtio-net-pci,net=10.0.2.0/24",
        "-nic", "user,model=virtio-net-pci,net=10.0.3.0/24,restrict=on",
        "-device", "virtio-serial", "-chardev", f"socket,id=agent,path={channel},server=on,wait=off",
        "-device", "virtserialport,chardev=agent,name=org.qemu.guest_agent.0",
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
            status = json.loads(shell("wget -qO- http://127.0.0.1:8080/cgi-bin/uu"))
            assert status["running"] and status["logs"], status
            assert status["firmware"] == archive.parent.name
            assert status["lan"] == "10.0.3.15" and status["wan"] == "10.0.2.15"
            assert shell("ip route").count("default") == 1
            assert shell("uci get dhcp.lan.ignore; uci get dhcp.wan.ignore") == "1\n1"
            assert shell("uci get dropbear.main.PasswordAuth") == "off"
            assert shell("netstat -lnt | grep ':8080' | awk '{print $4}'") == "127.0.0.1:8080"
            old_pid = shell("pidof uuplugin")
            shell("uuctl restart")
            time.sleep(3)
            assert shell("pidof uuplugin") not in ("", old_pid)
            print("PASS", archive.parent.name, flush=True)
        except Exception:
            print((tmp / "serial").read_text(errors="replace")[-800:])
            raise
        finally:
            vm.terminate()


if __name__ == "__main__":
    for path in sys.argv[1:]:
        with tempfile.TemporaryDirectory() as name:
            check(Path(path), Path(name))
