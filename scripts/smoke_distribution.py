"""Offline distribution gate: stage local changes first (CI tests the Git index).

Needs the project's runtime dependencies, pip >= 22.3, setuptools and wheel.
Build both wheel paths from clean tracked trees. Each wheel gets a fresh venv;
only the current interpreter's third-party dependencies are reused.
"""

from __future__ import annotations

import asyncio
import os
import site
import subprocess
import sys
import sysconfig
import tarfile
import tempfile
import venv
import zipfile
from pathlib import Path

SCRIPT = Path(__file__).resolve()
ROOT = SCRIPT.parents[1]
PIP = (sys.executable, "-m", "pip", "--disable-pip-version-check")
OFFLINE = ("--no-deps", "--no-cache-dir", "--no-index")

LEGACY_CONFIG = (
    b"# Existing operator settings\r\nnetwork: {keepalive_interval: 167}\r\n"
)


def files(directory: Path) -> dict[str, bytes]:
    return {
        p.relative_to(directory).as_posix(): p.read_bytes()
        for p in directory.rglob("*")
        if p.is_file()
    }


def check_installed(source: Path, fixture: str) -> None:
    def no_network(event: str, _args: tuple) -> None:
        if event in {"socket.connect", "socket.getaddrinfo", "subprocess.Popen"}:
            raise RuntimeError(f"Distribution smoke must be offline: {event}")

    sys.addaudithook(no_network)
    import httpx
    import yaml

    import aistudio_api
    from aistudio_api.api.app import app
    from aistudio_api.config import resolve_config_file, resolve_data_dir, settings
    from aistudio_api.infrastructure.gateway import model_defaults

    installed = Path(aistudio_api.__file__).resolve().parent
    assert installed == Path(sysconfig.get_path("purelib")) / "aistudio_api", installed
    if fixture == "--legacy-seed":
        active = resolve_config_file()
        legacy = installed.parents[1] / "config.yaml"
        assert active.read_bytes() == legacy.read_bytes() == LEGACY_CONFIG
        assert settings.keepalive_interval == 167
        if os.name == "posix":
            assert not (active.stat().st_mode & 0o077), "legacy config must be private"
        return
    if fixture == "--legacy-template":
        customized = yaml.safe_load((Path.cwd() / "defaults/config.yaml").read_bytes())
        assert model_defaults._read_default_config() == customized
        assert not resolve_config_file().exists(), "must not shadow inherited settings"
        return
    static = files(source / "static")
    assert "index.html" in static and any(k.startswith("assets/") for k in static)
    assert files(installed / "static") == static, "static tree differs"
    notice = "THIRD_PARTY_NOTICES.md"
    assert (installed / notice).read_bytes() == (source / notice).read_bytes()

    template = (source / "defaults/config.yaml").read_bytes()
    defaults = yaml.safe_load(template)
    assert defaults["api_keys"] == [] and defaults["model_defaults"]["profiles"]
    assert model_defaults._read_default_config() == defaults
    state = Path.home() / ".aistudio-api"
    assert resolve_data_dir() == state
    assert resolve_config_file() == state / "config.yaml"
    assert (state / "config.yaml").read_bytes() == template
    for raw, profiles in [
        (b"", defaults["model_defaults"]["profiles"]),
        (b"# user settings\r\nmodel_defaults: {profiles: []}\r\n", []),
    ]:
        custom = Path.cwd() / "existing.yaml"
        custom.write_bytes(raw)
        assert resolve_config_file(custom) == custom
        effective = model_defaults._load_yaml_config(custom)
        assert effective["model_defaults"]["profiles"] == profiles
        assert custom.read_bytes() == raw

    async def verify_http() -> None:
        # ASGITransport does not run lifespan or start native/provider services.
        async with httpx.AsyncClient(
            transport=httpx.ASGITransport(app=app),
            base_url="http://local.invalid",
            trust_env=False,
        ) as client:
            for path in ("/", "/settings", "/requests"):
                r = await client.get(path, headers={"Accept": "text/html"})
                assert (r.status_code, r.content) == (200, static["index.html"]), path
                assert r.headers["content-type"].startswith("text/html")
            assert (await client.get("/healthz")).status_code == 200
            for name, body in static.items():
                paths = [f"/static/{name}"]
                if name.startswith("assets/"):
                    paths.append(f"/{name}")
                for path in paths:
                    r = await client.get(path)
                    assert (r.status_code, r.content) == (200, body), path

    asyncio.run(verify_http())
    print(f"Verified {len(static)} assets, SPA, health, config and notice: {installed}")


def run(*args, **kwargs) -> None:
    subprocess.run(args, check=True, **kwargs)


def test_wheel(wheel: Path, source: Path, work: Path) -> None:
    prefix = work / "venv"
    venv.EnvBuilder().create(prefix)
    bindir = prefix / ("Scripts" if os.name == "nt" else "bin")
    python = bindir / ("python.exe" if os.name == "nt" else "python")
    run(*PIP, "--python", python, "install", *OFFLINE, "--no-compile", wheel)
    purelib = Path(sysconfig.get_path("purelib", "venv", vars={"base": str(prefix)}))
    # Adding these directories does not evaluate their .pth (including editable installs).
    (purelib / "smoke_dependencies.pth").write_text(
        "\n".join(site.getsitepackages()) + "\n", encoding="utf-8"
    )
    with zipfile.ZipFile(wheel) as archive:
        assert [p for p in archive.namelist() if p.endswith("/config.yaml")] == [
            "aistudio_api/defaults/config.yaml"
        ]
        assert "config.yaml" not in archive.namelist()
    cwd, home = work / "cwd", work / "home"
    cwd.mkdir()
    home.mkdir()
    env = {
        "HOME": str(home),
        "USERPROFILE": str(home),
        "PATH": os.defpath,
        "PYTHONDONTWRITEBYTECODE": "1",
        "PYTHON_DOTENV_DISABLED": "1",
        "AISTUDIO_PROXY": "http://127.0.0.1:9",  # No automatic loopback port probes.
    }
    if "SYSTEMROOT" in os.environ:
        env["SYSTEMROOT"] = os.environ["SYSTEMROOT"]
    # The historical default root sits just above site-packages. A system install
    # may not own it. Assert new state stays outside even if the CI UID is root.
    legacy = purelib.parent
    mode = legacy.stat().st_mode
    if os.name == "posix":
        legacy.chmod(0o555)
    try:
        probe = [python, "-IB", SCRIPT]
        run(*probe, "--installed", source, cwd=cwd, env=env)
        for command in [
            ["aistudio-api", "--help"],
            ["aistudio-api", "server", "--help"],
            ["aistudio-api-server", "--help"],
        ]:
            executable, *args = command
            run(str(bindir / executable), *args, cwd=cwd, env=env)
        (cwd / "defaults").mkdir()
        (cwd / "defaults/config.yaml").write_text("custom: true\n", encoding="utf-8")
        env["AISTUDIO_CONFIG_FILE"] = str(cwd / "missing.yaml")
        run(*probe, "--legacy-template", source, cwd=cwd, env=env)
        assert not (legacy / "config.yaml").exists() and not (legacy / "data").exists()
    finally:
        if os.name == "posix":
            legacy.chmod(mode)
    (legacy / "config.yaml").write_bytes(LEGACY_CONFIG)
    run(*probe, "--legacy-seed", source, cwd=cwd, env=env)


def build_and_test(work: Path) -> None:
    trees = {}
    for kind in ("direct", "sdist"):
        tree = work / f"source-{kind}"
        tree.mkdir()
        run("git", "checkout-index", "--all", f"--prefix={tree}/", cwd=ROOT)
        trees[kind] = tree
    source = trees["direct"] / "src/aistudio_api"
    run(
        sys.executable,
        "-c",
        "import sys; from setuptools.build_meta import build_sdist; build_sdist(sys.argv[1])",
        str(work),
        cwd=trees["sdist"],
    )
    (sdist,) = work.glob("*.tar.gz")
    with tarfile.open(sdist) as archive:
        configs = [
            p.split("/", 1)[1] for p in archive.getnames() if p.endswith("/config.yaml")
        ]
        assert configs == ["src/aistudio_api/defaults/config.yaml"], configs
    for label, artifact in [("direct", trees["direct"]), ("from-sdist", sdist)]:
        out = work / label
        out.mkdir()
        run(
            *PIP,
            "wheel",
            *OFFLINE,
            "--no-build-isolation",
            "-w",
            out,
            artifact,
            cwd=out,
        )
        (wheel,) = out.glob("*.whl")
        test_wheel(wheel, source, out)


if __name__ == "__main__":
    if len(sys.argv) == 3 and sys.argv[1] in {
        "--installed",
        "--legacy-template",
        "--legacy-seed",
    }:
        check_installed(Path(sys.argv[2]), sys.argv[1])
    else:
        with tempfile.TemporaryDirectory(prefix="aistudio-dist-") as tmp:
            build_and_test(Path(tmp))
