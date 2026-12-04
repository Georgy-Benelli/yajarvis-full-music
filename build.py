#!/usr/bin/env python3
"""Cross-compile the SDK host and music worker and create YaJarvis packages."""
import json
import os
from pathlib import Path
import subprocess
import tempfile
from zipfile import ZIP_DEFLATED, ZipFile, ZipInfo

ROOT = Path(__file__).resolve().parent
TARGETS = {"arm64": ("aarch64-unknown-linux-musl", "arm64"), "armv7": ("armv7-unknown-linux-musleabihf", "arm")}
os.chdir(ROOT)
out = ROOT / "dist"
out.mkdir(exist_ok=True)
cargo_dir = Path(os.getenv("CARGO_TARGET_DIR", ROOT / "target")).resolve()
for arch, (target, goarch) in TARGETS.items():
    subprocess.run(["cargo", "build", "--release", "--locked", "--target", target], check=True)
    with tempfile.TemporaryDirectory() as tmp:
        worker = Path(tmp) / "music-worker"
        env = dict(os.environ, GOOS="linux", GOARCH=goarch, CGO_ENABLED="0")
        if goarch == "arm":
            env["GOARM"] = "7"
        subprocess.run(["go", "build", "-buildvcs=false", "-trimpath", "-ldflags=-s -w", "-o", worker, "."],
                       cwd=ROOT / "worker", env=env, check=True)
        manifest = json.loads((ROOT / "plugin.json").read_text())
        manifest["arch"] = arch
        files = {"plugin.json": json.dumps(manifest, ensure_ascii=False).encode(),
                 "full-music": (cargo_dir / target / "release/full-music").read_bytes(),
                 "music-worker": worker.read_bytes(), "LICENSE": Path("LICENSE").read_bytes(),
                 "NOTICE-musicmatch": Path("worker/internal/musicmatch/NOTICE").read_bytes(),
                 "LICENSE-musicmatch": Path("worker/internal/musicmatch/LICENSE").read_bytes(),
                 "LICENSE-mp4ff": Path("worker/LICENSE-mp4ff.txt").read_bytes(),
                 "LICENSE-sdk": Path("sdk/LICENSE").read_bytes(), "LICENSE-x-sys": Path("worker/LICENSE-x-sys.txt").read_bytes()}
        package = out / f"jarvis-plugin-{arch}.zip"
        with ZipFile(package.with_suffix(".tmp"), "w") as bundle:
            for name, data in files.items():
                info = ZipInfo(name)
                info.external_attr = (0o100755 if name in {"full-music", "music-worker"} else 0o100644) << 16
                bundle.writestr(info, data, compress_type=ZIP_DEFLATED)
        package.with_suffix(".tmp").replace(package)
        print(package, flush=True)
