"""Generate version.json from the three verified GitHub release installers."""
import hashlib
import json
import os
from pathlib import Path
import re


def installer_names(version):
    return {
        "macos-arm64": f"YingShi-{version}-macos-arm64.dmg",
        "macos-x64": f"YingShi-{version}-macos-x64.dmg",
        "windows-x64": f"YingShi-{version}-Windows-x64-Setup.exe",
    }


def generate(dist, tag, repo_url, notes=""):
    if not re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+", tag):
        raise ValueError("Expected a release tag such as v1.0.13")
    version = tag[1:]
    platforms = {}
    for platform, name in installer_names(version).items():
        path = dist / name
        with path.open("rb") as stream:
            digest = hashlib.file_digest(stream, "sha256").hexdigest()
        if not path.stat().st_size or digest != (dist / (name + ".sha256")).read_text().split()[0]:
            raise ValueError(f"Empty installer or checksum mismatch: {name}")
        platforms[platform] = {
            "version": version,
            "url": f"{repo_url}/releases/download/{tag}/{name}",
            "size": path.stat().st_size,
            "sha256": digest,
        }
    manifest = {"platforms": platforms, "notes": notes}
    (dist / "version.json").write_text(json.dumps(manifest, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")


if __name__ == "__main__":
    generate(Path("dist"), os.environ["GITHUB_REF_NAME"],
             os.environ["GITHUB_SERVER_URL"] + "/" + os.environ["GITHUB_REPOSITORY"],
             os.getenv("YINGSHI_UPDATE_NOTES", ""))
