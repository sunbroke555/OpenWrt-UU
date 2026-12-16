import hashlib
import json
import os
from pathlib import Path
import runpy
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]
resolve = runpy.run_path(str(ROOT / "scripts/check-updates"))["resolve"]
package = b"test archive"
sha = hashlib.sha256(package).hexdigest()


class UpdateTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        (self.root / "files/etc").mkdir(parents=True)
        (self.root / "versions").write_text("25.12.6\n24.10.8\n24.10.3\n")
        (self.root / "builders.sha256").touch()
        self.release = self.root / "files/etc/uu-release"
        self.release.write_text("UU_VERSION=v1.0.0\nUU_SHA256=" + "b"*64 + "\n")
        self.version = "1.0.1"

    def get(self, url):
        if url.endswith(".json"):
            return json.dumps(dict(stable_version="25.12.7", oldstable_version="24.10.9")).encode()
        if url.endswith("/sha256sums"):
            version = url.split("/")[4]
            return ("a"*64 + f" *openwrt-imagebuilder-{version}-x86-64.Linux-x86_64.tar.zst\n").encode()
        if "api/plugin" in url:
            return (f"/openwrt-x86_64/v{self.version}/uu.tar.gz," +
                    hashlib.md5(package, usedforsecurity=False).hexdigest()).encode()
        return package

    def test_refresh(self):
        changes = resolve(self.root, self.get)
        self.assertEqual(changes["versions"], "25.12.7\n24.10.9\n24.10.3\n")
        self.assertIn(sha, changes["files/etc/uu-release"])
        for name, text in changes.items():
            (self.root / name).write_text(text)
        self.assertEqual(changes, resolve(self.root, self.get))

    def test_reject_replacement_and_downgrade(self):
        for self.version in ("1.0.0", "0.9.9", "999999999.0.0"):
            with self.assertRaises(ValueError):
                resolve(self.root, self.get)

    def test_install_and_rollback(self):
        # Redirect the guest paths to an isolated directory and mock downloads and services.
        script = (ROOT / "files/usr/sbin/uu-update").read_text()
        for path in ("/usr/sbin/uu", "/etc/uu-release", "/etc/init.d/uu", "/tmp/uu-updating"):
            script = script.replace(path, str(self.root) + path)
        (self.root / "etc/init.d").mkdir(parents=True)
        (self.root / "usr/sbin").mkdir(parents=True)
        (self.root / "tmp").mkdir()
        for binary, body in {
            "wget": 'case "$6" in *release) cp manifest "$5";; *) cp package "$5";; esac',
            "pidof": "exit 0",
            "sleep": "exit 0",
            "logger": "exit 0",
            "etc/init.d/uu": 'test "$FAIL" = 0 || grep -q v1.0.0 etc/uu-release',
        }.items():
            f = self.root / binary
            f.write_text("#!/bin/sh\n"+body+"\n")
            f.chmod(0o755)
        (self.root / "package").write_bytes(package)
        config = self.root / "etc/uu-release"
        for fail, digest in [(False, "f"*64), (True, sha), (False, sha)]:
            config.write_text(self.release.read_text())
            manifest = "UU_VERSION=v1.0.1\nUU_SHA256="+digest+"\n"
            (self.root / "manifest").write_text(manifest)
            result = subprocess.run(["sh", "-c", script], cwd=self.root,
                                    env=dict(PATH=str(self.root)+":"+os.environ["PATH"], FAIL=str(int(fail))))
            ok = not fail and digest == sha
            self.assertEqual(result.returncode == 0, ok)
            self.assertEqual(config.read_text(), manifest if ok else self.release.read_text())


if __name__ == "__main__":
    unittest.main()
