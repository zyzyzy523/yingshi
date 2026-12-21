"""Exercise the same command and filenames used in the release job."""
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


class ManifestTest(unittest.TestCase):
    def test_release(self):
        with tempfile.TemporaryDirectory() as tmp:
            dist = Path(tmp) / "dist"
            dist.mkdir()
            names = {
                "macos-arm64": "YingShi-1.0.13-macos-arm64.dmg",
                "macos-x64": "YingShi-1.0.13-macos-x64.dmg",
                "windows-x64": "YingShi-1.0.13-Windows-x64-Setup.exe",
            }
            for name in names.values():
                (dist / name).write_bytes(name.encode())
                digest = hashlib.sha256(name.encode()).hexdigest()
                (dist / (name + ".sha256")).write_text(f"{digest}  {name}\n")
            script = Path(__file__).resolve().parents[1] / "installer/version_manifest.py"
            env = dict(os.environ, GITHUB_REF_NAME="v1.0.13", GITHUB_REPOSITORY="owner/repo",
                       GITHUB_SERVER_URL="https://github.com", YINGSHI_UPDATE_NOTES="更新")
            cmd = [sys.executable, str(script)]
            subprocess.run(cmd, cwd=tmp, env=env, check=True)
            manifest = json.loads((dist / "version.json").read_text())
            self.assertEqual(manifest["notes"], "更新")
            self.assertEqual(set(manifest["platforms"]), set(names))
            for platform, name in names.items():
                self.assertEqual(manifest["platforms"][platform], {
                    "version": "1.0.13",
                    "url": f"https://github.com/owner/repo/releases/download/v1.0.13/{name}",
                    "size": len(name),
                    "sha256": hashlib.sha256(name.encode()).hexdigest(),
                })
            (dist / names["windows-x64"]).write_bytes(b"changed")
            result = subprocess.run(cmd, cwd=tmp, env=env, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn(b"checksum mismatch", result.stderr)


if __name__ == "__main__":
    unittest.main()
