"""Runtime configuration helpers."""

from __future__ import annotations

import json
import math
import os
import re
import sys
import tempfile
from dataclasses import dataclass
from functools import lru_cache
from pathlib import Path

import yaml
from dotenv import load_dotenv

from aistudio_api.config_yaml import load_config_yaml

# 加载 .env 文件（如果存在）
load_dotenv()

DEFAULT_TEXT_MODEL = os.getenv("AISTUDIO_DEFAULT_TEXT_MODEL", "gemini-3.7-flash")


def _load_env(*names: str) -> str | None:
    for name in names:
        value = os.getenv(name)
        if value not in (None, ""):
            return value
    return None


def _load_bool_env(*names: str, default: bool) -> bool:
    value = _load_env(*names)
    if value is None:
        return default
    return value not in ("0", "false", "False")


def _seconds(name: str, default: float, *, allow_zero: bool = False) -> float:
    raw = _load_env(name)
    value = float(raw) if raw is not None else default
    if not math.isfinite(value) or value < 0 or (value == 0 and not allow_zero):
        minimum = "non-negative" if allow_zero else "positive"
        raise ValueError(f"{name} must be a finite {minimum} number")
    return value


def _load_web_password() -> str | None:
    return os.getenv("AISTUDIO_WEB_PASSWORD") or os.getenv("AISTUDIO_ADMIN_PASSWORD")


def _load_api_keys() -> frozenset[str]:
    """从环境变量加载 API Key 集合（AISTUDIO_API_KEYS / AISTUDIO_API_KEY）。

    适用于无持久磁盘的 PaaS 部署：config.yaml 中的 api_keys 随重启丢失，
    改由环境变量在每次启动时注入，与 config.yaml 中配置的 Key 合并生效。

    取值支持三种等价写法：
    - 逗号分隔:        AISTUDIO_API_KEYS=sk-aaa,sk-bbb
    - 换行 / 字面 \\n:   多行值，或单行内嵌 \\n 转义
    - JSON 字符串数组: AISTUDIO_API_KEYS=["sk-aaa","sk-bbb"]

    单数别名 AISTUDIO_API_KEY（单个 Key，适合只注入一个的平台）可与
    复数变量同时使用，自动合并去重；空值 / 纯空白条目自动忽略。
    """
    raw_values: list[str] = []
    for name in ("AISTUDIO_API_KEYS", "AISTUDIO_API_KEY"):
        value = os.getenv(name)
        if value and value.strip():
            raw_values.append(value.strip())

    keys: list[str] = []
    for raw in raw_values:
        if raw.startswith("["):
            try:
                arr = json.loads(raw)
            except json.JSONDecodeError:
                arr = None
            if isinstance(arr, list):
                keys.extend(str(k).strip() for k in arr if str(k).strip())
                continue
        normalized = raw.replace("\\n", "\n")
        keys.extend(part.strip() for part in re.split(r"[,\n]", normalized))

    return frozenset(k for k in keys if k)


def _load_dump_requests_env() -> bool:
    """检查 DEBUG / AISTUDIO_DEBUG 环境变量是否启用请求转储。

    注意：此环境变量专用于触发请求详细信息转储 (Dump)，不影响日志输出级别。
    """
    val = _load_env("DEBUG", "AISTUDIO_DEBUG", "AISTUDIO_DUMP_REQUESTS")
    if val is None:
        return False
    return val.strip().lower() in ("1", "true", "yes", "on", "dump", "y", "t")


def _load_dump_to_file_env() -> bool:
    """检查 AISTUDIO_DUMP_FILE / AISTUDIO_DUMP_TO_FILE 环境变量是否启用将请求转储持久化保存到文件。"""
    val = _load_env("AISTUDIO_DUMP_FILE", "AISTUDIO_DUMP_TO_FILE")
    if val is None:
        return False
    return val.strip().lower() in ("1", "true", "yes", "on", "dump", "y", "t")


_PACKAGE_DIR = Path(__file__).resolve().parent
_PROJECT_ROOT = _PACKAGE_DIR.parents[1]
_SOURCE_LAYOUT = _PACKAGE_DIR.parent.name == "src" and (
    (_PROJECT_ROOT / "pyproject.toml").is_file()
    or (_PROJECT_ROOT / "main.py").is_file()
)


_TEMPLATE_NAME = Path("defaults/config.yaml")
_PACKAGED_TEMPLATE = _PACKAGE_DIR / _TEMPLATE_NAME
_PROJECT_TEMPLATE = _PROJECT_ROOT / _TEMPLATE_NAME
_CWD_TEMPLATE = Path.cwd() / _TEMPLATE_NAME
# A checkout always shipped a project template. In an ordinary wheel that
# lacked one, model defaults could come from a deployment-specific CWD file.
MODEL_CONFIG_TEMPLATES = (
    (_PROJECT_TEMPLATE, _PACKAGED_TEMPLATE, _CWD_TEMPLATE)
    if _SOURCE_LAYOUT
    else (_PROJECT_TEMPLATE, _CWD_TEMPLATE, _PACKAGED_TEMPLATE)
)


_LEGACY_CONFIG = _PROJECT_ROOT / "config.yaml"
_STANDARD_INSTALL = _PACKAGE_DIR.parent.name in {"site-packages", "dist-packages"}


def _read_seed_config(*, explicit_path: bool) -> tuple[bytes, Path] | None:
    templates = (_PROJECT_TEMPLATE,)
    if _STANDARD_INSTALL and explicit_path:
        # Historically an ordinary install copied its existing operator
        # settings to a new explicit destination when no deployment template
        # could be read. Never use a developer checkout's config.yaml here.
        templates += (_LEGACY_CONFIG,)

    found_local_path = False
    for template in templates:
        try:
            template.lstat()
        except FileNotFoundError:
            continue
        except OSError:
            found_local_path = True
            continue
        found_local_path = True
        try:
            if template.is_file():  # Also keep working symlinks to regular files.
                return template.read_bytes(), template
        except OSError:
            continue

    if found_local_path or (not _SOURCE_LAYOUT and _CWD_TEMPLATE.is_file()):
        # Do not lay down pristine defaults over an unreadable/broken local
        # config or mask the old read-only inheritance from a CWD template.
        return None
    return _PACKAGED_TEMPLATE.read_bytes(), _PACKAGED_TEMPLATE


@lru_cache(maxsize=2)
def _default_state_path(name: str) -> Path:
    """Keep source/container paths and existing wheel state; never move data."""
    legacy = _PROJECT_ROOT / name
    if not _SOURCE_LAYOUT:
        try:
            legacy.lstat()  # Includes empty files and symlinks; don't hide access errors.
        except FileNotFoundError:
            home = Path.home() / ".aistudio-api"
            return home if name == "data" else home / name
    return legacy


def _mkdir_state_dir(path: Path) -> None:
    # Preserve source/explicit directory permissions; make the new per-user
    # state location private (the configuration can later contain API keys).
    private = (
        not _SOURCE_LAYOUT
        and path.name == ".aistudio-api"
        and path == Path.home() / ".aistudio-api"
    )
    path.mkdir(mode=0o700 if private else 0o777, parents=True, exist_ok=True)


def config_file_path(config_path: str | os.PathLike[str] | None = None) -> Path:
    """Active path without first-run seeding (read-only settings)."""
    if config_path is not None:
        return Path(config_path)
    return Path(os.getenv("AISTUDIO_CONFIG_FILE") or _default_state_path("config.yaml"))


def get_disconnect_grace_seconds() -> int:
    """Snapshot once when accepting a new keyed generation, never on a reattach."""
    from aistudio_api.reconnect_config import effective_grace

    return effective_grace(config_file_path().absolute())


def _private_seed_open(path: str, flags: int) -> int:
    return os.open(path, flags, 0o600)


def resolve_config_file(config_path: str | os.PathLike[str] | None = None) -> Path:
    """解析配置文件路径（优先使用 AISTUDIO_CONFIG_FILE 环境变量）。

    若配置不存在，使用部署模板、旧安装配置或包内模板；绝不覆盖已有文件。
    """
    target = config_file_path(config_path)

    if not target.exists():
        try:
            seed = _read_seed_config(
                explicit_path=config_path is not None
                or bool(os.getenv("AISTUDIO_CONFIG_FILE"))
            )
            if seed is not None:
                content, origin = seed
                _mkdir_state_dir(target.parent)
                # Legacy operator settings may contain credentials. Also
                # never truncate a destination created by a concurrent writer.
                opener = _private_seed_open if origin == _LEGACY_CONFIG else None
                with open(target, "xb", opener=opener) as dest:
                    dest.write(content)
        except OSError:
            pass
    return target


@lru_cache(maxsize=8)
def _resolved_data_dir(raw: str) -> Path:
    """按路径文本缓存的数据目录解析结果（mkdir + resolve 各一次）。

    ``raw`` 必须是绝对路径文本：传空串会被 ``Path("").resolve()`` 解释成
    进程当前工作目录，从而把数据目录从 ``<repo>/data`` 悄悄挪到 CWD。
    调用方负责传入已选定的默认目录。
    """
    path = Path(raw).resolve()
    _mkdir_state_dir(path)
    return path


def resolve_data_dir() -> Path:
    """解析数据存储根目录（优先使用 AISTUDIO_DATA_DIR 环境变量，默认 data/）。

    仍每次读环境变量（测试/多实例会动态改写），但 ``mkdir`` + ``resolve``
    这两个系统调用按路径值缓存：实测单次约 115 µs，请求历史等热点在事件
    循环上每请求要取一次路径。
    """
    override = os.getenv("AISTUDIO_DATA_DIR")
    return _resolved_data_dir(override or str(_default_state_path("data")))


def detect_memory_budget_mb() -> int | None:
    """探测容器内存预算（MB）；非容器/未设限返回 None。

    Render/Docker/K8s 等平台通过 cgroup 限额约束进程可用内存（512MB 档
    实例即此形态）。进程内有界缓存的默认上限按大内存部署取值（如
    model_turns 回放缓存 64MB），小容器上会显著挤占请求峰值余量——长
    代理会话请求体随轮次增长，最终触发 OOMKiller（SIGKILL，无优雅
    关停）。探测限额供各缓存上限自适应分档；显式设置
    ``AISTUDIO_MEMORY_BUDGET_MB`` 优先于 cgroup 读数。

    cgroup v1 未设限时 limit 是页计数器巨值（≫ 物理内存），视为无预算；
    读取失败（非 Linux / 无权限）同样返回 None，调用方回退默认档。
    """
    override = os.getenv("AISTUDIO_MEMORY_BUDGET_MB")
    if override:
        try:
            value = int(override)
        except ValueError:
            value = 0
        if value > 0:
            return value
    try:
        with Path("/sys/fs/cgroup/memory.max").open(encoding="ascii") as handle:
            raw = handle.read().strip()
        if raw and raw != "max":
            value = int(raw)
            if 0 < value < (1 << 60):
                return value // (1024 * 1024)
    except (OSError, ValueError):
        pass
    try:
        with Path("/sys/fs/cgroup/memory/memory.limit_in_bytes").open(
            encoding="ascii"
        ) as handle:
            value = int(handle.read().strip())
        if 0 < value < (1 << 40):
            return value // (1024 * 1024)
    except (OSError, ValueError):
        pass
    return None


def _inflight_memory_bytes() -> int:
    override = _load_env("AISTUDIO_INFLIGHT_MEMORY_MB")
    if override is not None:
        budget = int(override)
        if budget < 1:
            raise ValueError("AISTUDIO_INFLIGHT_MEMORY_MB must be positive")
    else:
        container_mb = detect_memory_budget_mb()
        # Leave room for the interpreter, native workers, and shared caches.
        budget = 256 if container_mb is None else max(1, min(1024, container_mb // 2))
    return budget * 1024 * 1024


def _read_proc_status(pid: int) -> dict[str, int | str]:
    """读取 /proc/<pid>/status 的 Name/PPid/VmRSS/VmHWM；不可读返回空 dict。"""
    info: dict[str, int | str] = {}
    try:
        with Path(f"/proc/{pid}/status").open(encoding="ascii") as handle:
            for line in handle:
                key, sep, value = line.partition(":")
                if not sep:
                    continue
                if key in ("Name", "PPid", "VmRSS", "VmHWM"):
                    fields = value.split()
                    if fields:
                        info[key] = fields[0] if key == "Name" else int(fields[0])
    except (OSError, ValueError, IndexError):
        pass
    return info


def _read_cgroup_memory() -> tuple[int | None, int | None]:
    """cgroup 内存 (当前用量, 限额) 字节数；v2 优先、v1 回退，非 Linux 为 (None, None)。"""
    pairs = (
        ("/sys/fs/cgroup/memory.current", "/sys/fs/cgroup/memory.max"),
        (
            "/sys/fs/cgroup/memory/memory.usage_in_bytes",
            "/sys/fs/cgroup/memory/memory.limit_in_bytes",
        ),
    )
    for current_path, limit_path in pairs:
        try:
            with Path(current_path).open(encoding="ascii") as handle:
                raw = handle.read().strip()
            if not raw:
                continue
            current = int(raw)
            with Path(limit_path).open(encoding="ascii") as handle:
                raw = handle.read().strip()
            # v2 未设限为 "max"；v1 未设限是页计数器巨值（≫ 物理内存）
            limit = int(raw) if raw and raw != "max" else 0
            if not 0 < limit < (1 << 40):
                limit = 0
            return current, (limit or None)
        except (OSError, ValueError):
            continue
    return None, None


def memory_snapshot() -> dict[str, object]:
    """进程内存快照：RSS/峰值、cgroup 用量、直接子进程（waa-signer 等同 cgroup 内共享 512MB）。

    供 /memory 端点与排障日志使用。/proc 与 cgroup 文件在非 Linux 环境
    不存在：对应字段为 None，不抛错。cgroup 用量是整个容器的口径——
    Python 主进程 + Go 签名器 + 代理桥 + 页缓存，OOM 判定看的就是这个数。
    """
    status = _read_proc_status(os.getpid())
    rss_kb = status.get("VmRSS")
    hwm_kb = status.get("VmHWM")
    children: list[dict[str, object]] = []
    try:
        for entry in Path("/proc").iterdir():
            if not entry.name.isdigit() or int(entry.name) == os.getpid():
                continue
            child = _read_proc_status(int(entry.name))
            if child.get("PPid") == os.getpid():
                child_rss = child.get("VmRSS")
                children.append(
                    {
                        "pid": int(entry.name),
                        "name": child.get("Name"),
                        "rss_mb": (
                            round(child_rss / 1024, 1)
                            if isinstance(child_rss, int)
                            else None
                        ),
                    }
                )
    except OSError:
        pass

    def _child_rss(item: dict[str, object]) -> float:
        value = item["rss_mb"]
        return float(value) if isinstance(value, (int, float)) else 0.0

    children.sort(key=_child_rss, reverse=True)
    cgroup_current, cgroup_limit = _read_cgroup_memory()
    return {
        "pid": os.getpid(),
        "rss_mb": round(rss_kb / 1024, 1) if isinstance(rss_kb, int) else None,
        "rss_peak_mb": round(hwm_kb / 1024, 1) if isinstance(hwm_kb, int) else None,
        "children": children,
        "cgroup_current_mb": (
            round(cgroup_current / 1048576, 1) if cgroup_current is not None else None
        ),
        "cgroup_limit_mb": (
            round(cgroup_limit / 1048576, 1) if cgroup_limit is not None else None
        ),
        "budget_mb": detect_memory_budget_mb(),
        "malloc_arena_max": os.environ.get("MALLOC_ARENA_MAX") or None,
    }


def path_mount_info(path: Path | str) -> tuple[str, str]:
    """返回路径所在挂载点的 (挂载点, 文件系统类型)；解析失败返回 ("", "")。

    用 /proc/mounts 做最长前缀匹配（mount 信息含挂载点覆盖关系）。挂载
    点中的空格等特殊字符在 mounts 文件里以八进制转义（\\040），需还原
    后再比较。
    """
    try:
        target = Path(path).resolve()
        best_point = ""
        best_fs = ""
        with Path("/proc/mounts").open(encoding="utf-8") as handle:
            for line in handle:
                fields = line.split()
                if len(fields) < 3:
                    continue
                point = Path(
                    fields[1]
                    .encode("latin-1", "backslashreplace")
                    .decode("unicode_escape")
                )
                try:
                    if (target == point or point in target.parents) and len(
                        str(point)
                    ) > len(best_point):
                        best_point, best_fs = str(point), fields[2]
                except (OSError, ValueError):
                    continue
        return best_point, best_fs
    except OSError:
        return "", ""


_EPHEMERAL_FILESYSTEMS = frozenset({"overlay", "tmpfs", "squashfs"})


def is_ephemeral_data_dir() -> bool:
    """数据目录是否落在容器临时文件系统（overlay/tmpfs/squashfs）上。

    Render 免费档、未挂卷的 Docker/K8s 容器根文件系统均为临时盘：进程
    崩溃重启（OOMKiller）或重新部署后，data 目录里的账号 Cookie、请求
    历史（SQLite）、签名缓存、统计全部随之清零。落盘写入本身是崩溃
    安全的（SQLite WAL 即时提交），清零根因是"盘没了"而非"没写进去"。
    """
    _, filesystem = path_mount_info(resolve_data_dir())
    return filesystem in _EPHEMERAL_FILESYSTEMS


def resolve_stats_file() -> Path:
    """解析调用量与 Token 统计持久化文件路径（优先使用 AISTUDIO_STATS_FILE）。"""
    override = os.getenv("AISTUDIO_STATS_FILE")
    if override:
        path = Path(override).resolve()
        path.parent.mkdir(parents=True, exist_ok=True)
        return path
    return resolve_data_dir() / "stats.json"


def resolve_rotator_state_file() -> Path:
    """解析账号调度与 429 冷却状态持久化文件路径（优先使用 AISTUDIO_ROTATOR_STATE_FILE）。"""
    override = os.getenv("AISTUDIO_ROTATOR_STATE_FILE")
    if override:
        path = Path(override).resolve()
        path.parent.mkdir(parents=True, exist_ok=True)
        return path
    return resolve_data_dir() / "rotator_state.json"


_AUTH_SEARCH_ROOTS = [
    _PROJECT_ROOT / "data",  # 保留现有账号发现位置（独立于运行状态目录）
]


def discover_auth_file() -> str | None:
    override = os.getenv("AISTUDIO_AUTH_FILE")
    if override:
        return override

    for root in _AUTH_SEARCH_ROOTS:
        # Discovery is optional. A protected old registry must not prevent
        # startup with explicit configuration, data, and accounts overrides.
        try:
            accounts = root / "accounts"
            registry = json.loads(
                (accounts / "registry.json").read_text(encoding="utf-8")
            )
            active_id = registry.get("active_account_id")
            if active_id:
                auth_path = accounts / active_id / "auth.json"
                if auth_path.exists():
                    return str(auth_path)
        except (json.JSONDecodeError, KeyError, UnicodeDecodeError, OSError):
            pass
    return None


def _read_windows_system_proxy() -> str | None:
    """读取 Windows 系统代理（IE/系统设置里的那个），仅 win32 生效。

    很多 Windows 用户只在「设置 → 网络 → 代理」里配了本地端口（Clash/V2Ray
    等），既没有环境变量也没有 config.yaml。上游分支用 winreg 直接读注册表，
    这里同样处理：ProxyEnable=1 时把 ProxyServer 规范成 URL，并保留上游对
    socks= 前缀的兼容（转成 socks5://）。
    """
    if sys.platform != "win32":
        return None
    try:
        import winreg
    except ImportError:
        return None
    try:
        with winreg.OpenKey(
            winreg.HKEY_CURRENT_USER,
            r"Software\Microsoft\Windows\CurrentVersion\Internet Settings",
        ) as key:
            enabled = int(winreg.QueryValueEx(key, "ProxyEnable")[0] or 0)
            if not enabled:
                return None
            raw = str(winreg.QueryValueEx(key, "ProxyServer")[0] or "").strip()
    except OSError:
        return None
    if not raw:
        return None
    # ProxyServer 可能是 "host:port"，也可能是
    # "http=host:port;https=host:port;socks=host:port" 的按协议列表。
    if "=" in raw:
        entries: dict[str, str] = {}
        for item in raw.split(";"):
            if "=" not in item:
                continue
            scheme, _, target = item.partition("=")
            target = target.strip()
            if target:
                entries[scheme.strip().lower()] = target
        https_target = entries.get("https")
        http_target = entries.get("http")
        socks_target = entries.get("socks")
        if https_target or http_target:
            return f"http://{https_target or http_target}"
        if socks_target:
            return f"socks5://{socks_target}"
        return None
    return raw if "://" in raw else f"http://{raw}"


def discover_proxy_url() -> str | None:
    env_proxy = (
        os.getenv("AISTUDIO_PROXY")
        or os.getenv("HTTPS_PROXY")
        or os.getenv("https_proxy")
        or os.getenv("HTTP_PROXY")
        or os.getenv("http_proxy")
        or os.getenv("ALL_PROXY")
        or os.getenv("all_proxy")  # noqa: SIM112 - preserve lowercase proxy support
    )
    if env_proxy:
        return env_proxy
    network = _network_settings()
    if "proxy_url" in network:
        return str(network["proxy_url"] or "").strip() or None
    if windows_proxy := _read_windows_system_proxy():
        return windows_proxy
    # 尝试自动探测本地代理（如 Termux 下的 Clash / v2ray / Mihomo）
    import socket

    for port in (7890, 7897, 10808, 10809, 2080):
        try:
            with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
                s.settimeout(0.05)
                if s.connect_ex(("127.0.0.1", port)) == 0:
                    return f"http://127.0.0.1:{port}"
        except Exception:
            pass
    return None


@lru_cache(maxsize=4)
def _load_network_settings(
    path: Path, _version: tuple[int, int, int, int]
) -> dict[str, object]:
    config = load_config_yaml(path.read_text(encoding="utf-8"))
    network = config.get("network") if isinstance(config, dict) else None
    return network if isinstance(network, dict) else {}


def _network_settings() -> dict[str, object]:
    path = resolve_config_file().absolute()
    try:
        stat = path.stat()
        # One parse for proxy and keepalive settings, invalidated by atomic
        # replacement or an in-place edit of the configuration file.
        return _load_network_settings(
            path, (stat.st_ino, stat.st_mtime_ns, stat.st_ctime_ns, stat.st_size)
        )
    except (OSError, ValueError, yaml.YAMLError):
        return {}


def discover_keepalive_url() -> str:
    """解析出站保活目标 URL（AISTUDIO_KEEPALIVE_URL > config.yaml network.keepalive_url）。

    典型用法：Render / HuggingFace Space 等免费平台会冻结闲置实例，
    填自己的 ``https://域名/healthz`` 定期自我唤醒；留空 = 不启动。
    详见 infrastructure/outbound_keepalive.py。
    """
    env_value = os.getenv("AISTUDIO_KEEPALIVE_URL")
    if env_value is not None and env_value.strip():
        return env_value.strip()
    return str(_network_settings().get("keepalive_url") or "").strip()


def discover_keepalive_interval() -> int:
    """解析保活间隔秒数（env > config.yaml network.keepalive_interval，默认 60，下限 5）。

    与 URL 同源的 env > yaml 链：面板保存写入 yaml，重启后必须继续生效
    （原先只读 env，面板保存的间隔重启后静默回退 60s）。
    """
    raw = os.getenv("AISTUDIO_KEEPALIVE_INTERVAL")
    if raw is not None and raw.strip():
        try:
            return int(raw.strip())
        except ValueError:
            pass
    value = _network_settings().get("keepalive_interval")
    if isinstance(value, (int, float, str)) and not isinstance(value, bool):
        try:
            return int(value)
        except (ValueError, OverflowError):
            pass
    return 60


def discover_keepalive_allow_private() -> bool:
    """解析保活目标是否允许私网地址（env > config.yaml，默认 False）。

    与 interval 同源的 env > yaml 链：面板保存的 allow_private 重启后必须
    继续生效，否则私网自保活目标（http://10.x.x.x/healthz）重启后校验
    失败、保活任务静默不启动。
    """
    raw = os.getenv("AISTUDIO_KEEPALIVE_ALLOW_PRIVATE")
    if raw is not None and raw.strip():
        return raw.strip().lower() in ("1", "true", "yes", "on")
    value = _network_settings().get("keepalive_allow_private")
    if isinstance(value, bool):
        return value
    if isinstance(value, str):
        return value.strip().lower() in ("1", "true", "yes", "on")
    return False


def resolve_timezone() -> str:
    """解析系统或配置时区（优先使用 AISTUDIO_TIMEZONE 环境变量）。"""
    override = os.getenv("AISTUDIO_TIMEZONE")
    if override and override.strip():
        return override.strip()
    try:
        from datetime import datetime

        tz = datetime.now().astimezone().tzinfo
        if tz:
            tz_str = str(tz)
            if "/" in tz_str:
                return tz_str
    except Exception:
        pass
    return "America/Los_Angeles"


@dataclass(slots=True)
class Settings:
    port: int = int(os.getenv("AISTUDIO_PORT", "8080"))
    auth_file: str | None = discover_auth_file()
    tmp_dir: str = os.getenv("AISTUDIO_TMP_DIR", tempfile.gettempdir())
    proxy_url: str | None = discover_proxy_url()
    web_password: str | None = _load_web_password()
    api_keys: frozenset[str] = _load_api_keys()
    timezone: str = resolve_timezone()
    data_dir: str = str(resolve_data_dir())
    accounts_dir: str = os.getenv("AISTUDIO_ACCOUNTS_DIR", "")
    stats_file: str = str(resolve_stats_file())
    rotator_state_file: str = str(resolve_rotator_state_file())
    config_file: str = str(resolve_config_file())
    persist_stats: bool = _load_bool_env("AISTUDIO_PERSIST_STATS", default=True)
    persist_rotator: bool = _load_bool_env("AISTUDIO_PERSIST_ROTATOR", default=True)
    dump_requests: bool = _load_dump_requests_env()
    dump_to_file: bool = _load_dump_to_file_env()
    dump_dir: str = os.getenv("AISTUDIO_DUMP_DIR", "")
    allow_no_auth: bool = _load_bool_env("AISTUDIO_ALLOW_NO_AUTH", default=False)
    signer_secret: str = os.getenv("AISTUDIO_SIGNER_SECRET", "")
    request_history: bool = _load_bool_env("AISTUDIO_REQUEST_HISTORY", default=True)
    history_days: int = max(1, int(os.getenv("AISTUDIO_HISTORY_DAYS", "14")))
    history_max_rows: int = max(
        1, int(os.getenv("AISTUDIO_HISTORY_MAX_ROWS", "100000"))
    )
    history_export_max_bytes: int = max(
        1024, int(os.getenv("AISTUDIO_HISTORY_EXPORT_MAX_BYTES", str(64 * 1024 * 1024)))
    )
    import_bundle_max_bytes: int = max(
        1024, int(os.getenv("AISTUDIO_IMPORT_BUNDLE_MAX_BYTES", str(8 * 1024 * 1024)))
    )
    upstream_capture_max_bytes: int = max(
        1024,
        int(os.getenv("AISTUDIO_UPSTREAM_CAPTURE_MAX_BYTES", str(64 * 1024 * 1024))),
    )
    dump_max_bytes: int = max(
        1024, int(os.getenv("AISTUDIO_DUMP_MAX_BYTES", "1048576"))
    )
    dump_max_files: int = max(1, int(os.getenv("AISTUDIO_DUMP_MAX_FILES", "1000")))
    dump_max_age_days: int = max(1, int(os.getenv("AISTUDIO_DUMP_MAX_AGE_DAYS", "7")))
    dump_max_total_bytes: int = max(
        1024 * 1024,
        int(os.getenv("AISTUDIO_DUMP_MAX_TOTAL_BYTES", str(256 * 1024 * 1024))),
    )
    max_request_bytes: int = max(
        1024, int(os.getenv("AISTUDIO_MAX_REQUEST_BYTES", "33554432"))
    )
    max_concurrent_requests: int = max(
        1, int(os.getenv("AISTUDIO_MAX_CONCURRENT_REQUESTS", "50"))
    )
    inflight_memory_bytes: int = _inflight_memory_bytes()
    max_stream_chunk_bytes: int = max(
        1024, int(os.getenv("AISTUDIO_MAX_STREAM_CHUNK_BYTES", str(64 * 1024 * 1024)))
    )
    request_timeout: float = _seconds("AISTUDIO_REQUEST_TIMEOUT", 0.0, allow_zero=True)
    stream_heartbeat_interval: float = _seconds(
        "AISTUDIO_STREAM_HEARTBEAT_INTERVAL", 15.0
    )
    stream_send_timeout: float = _seconds("AISTUDIO_STREAM_SEND_TIMEOUT", 30.0)
    upstream_read_timeout: float | None = (
        _seconds("AISTUDIO_UPSTREAM_READ_TIMEOUT", 0.0, allow_zero=True) or None
    )
    nonstream_keepalive: bool = _load_bool_env(
        "AISTUDIO_NONSTREAM_KEEPALIVE", default=True
    )
    # 出站保活（见 infrastructure/outbound_keepalive.py）：定期 GET 目标 URL，
    # 防免费托管平台冻结闲置实例；留空 = 不启动（零开销）。
    keepalive_url: str = discover_keepalive_url()
    keepalive_interval: int = max(
        5, discover_keepalive_interval()
    )  # 秒，下限 5（见 outbound_keepalive._MIN_INTERVAL_SECONDS）
    # env > config.yaml network.keepalive_allow_private（与 URL/interval 同链，
    # 面板保存的重启后继续生效）
    keepalive_allow_private: bool = discover_keepalive_allow_private()

    @property
    def auth_enabled(self) -> bool:
        """网页管理端鉴权是否开启。"""
        return bool(self.web_password)


settings = Settings()
