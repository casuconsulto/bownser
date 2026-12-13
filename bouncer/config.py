"""
Configuration loader and validation for irc-bouncer daemon.
Reads from environment variables and optional .env file.
"""

from dataclasses import dataclass, field
import os
from pathlib import Path
from typing import List, Optional


def parse_bool(value: Optional[str], default: bool = False) -> bool:
    if value is None:
        return default
    val = value.strip().lower()
    return val in ("1", "true", "yes", "on")


def parse_int(value: Optional[str], default: int) -> int:
    if value is None or not value.strip():
        return default
    try:
        return int(value.strip())
    except ValueError:
        return default


def parse_float(value: Optional[str], default: float) -> float:
    if value is None or not value.strip():
        return default
    try:
        return float(value.strip())
    except ValueError:
        return default


def load_env_file(filepath: Path) -> dict[str, str]:
    """Parse a simple .env file into a dictionary without external dependencies."""
    loaded = {}
    if not filepath.is_file():
        return loaded

    try:
        with open(filepath, "r", encoding="utf-8") as f:
            for line in f:
                line = line.strip()
                if not line or line.startswith("#"):
                    continue
                if "=" in line:
                    key, val = line.split("=", 1)
                    key = key.strip()
                    val = val.strip()
                    # Strip matching surrounding quotes if present
                    if len(val) >= 2 and (
                        (val.startswith('"') and val.endswith('"'))
                        or (val.startswith("'") and val.endswith("'"))
                    ):
                        val = val[1:-1]
                    loaded[key] = val
    except Exception as exc:
        print(f"[config] Warning: failed reading {filepath}: {exc}")
    return loaded


@dataclass
class BouncerConfig:
    # IRC Server settings
    irc_server: str = "irc.libera.chat"
    irc_port: int = 6697
    irc_tls: bool = True
    irc_nick: str = "bouncer_bot"
    irc_user: str = "bouncer"
    irc_realname: str = "IRC Bouncer Daemon"
    irc_sasl_user: Optional[str] = None
    irc_sasl_pass: Optional[str] = None
    irc_channels: List[str] = field(default_factory=lambda: ["#test"])

    # API Sync settings
    bouncer_api_base: str = "https://hardchats.casuconsulto.click/api/bouncer"
    bouncer_api_token: str = ""
    # bidipoqo machine bearer for the /ai command: submit + status
    # polling (see ai_command.py); token unset = submit fails and
    # the daemon posts the failure in channel.
    bidipoqo_api_base: str = (
        "https://api.casuconsulto.click/bidipoqo/api/bidipoqo"
    )
    bidipoqo_submit_token: Optional[str] = None
    ingest_flush_ms: int = 300
    # fast/active outbox poll interval; idle backoff lives in daemon.py
    outbox_poll_ms: int = 300
    max_history_per_chan: int = 500
    max_ingest_buffer_size: int = 5000

    # Rate Limiting & Safety
    irc_send_delay_ms: int = 700

    # Burst & ANSI Art Detection
    burst_detection_enabled: bool = True
    burst_window_sec: float = 1.5
    burst_max_size: int = 100
    # Shadow ansi-art model: scores + logs beside the rules, never
    # decides. Set ART_MODEL_SHADOW_ENABLED=false to disable instantly.
    art_model_shadow_enabled: bool = True
    art_model_shadow_log_path: str = "logs/art-model-shadow.ndjson"
    art_model_shadow_max_bytes: int = 10 * 1024 * 1024

    # Cold Archival settings
    archive_to_drive: bool = False
    archive_flush_interval_sec: int = 3600
    log_dir: str = "logs"
    drive_folder_id: Optional[str] = None
    google_service_account_key: Optional[str] = None

    @classmethod
    def from_env(cls, env_path: Optional[str] = None) -> "BouncerConfig":
        """Load configuration from environment, overlaid on .env file values."""
        # 1. Resolve .env file
        file_env: dict[str, str] = {}
        target_path = Path(env_path) if env_path else Path(".env")
        if target_path.is_file():
            file_env = load_env_file(target_path)

        def get_val(key: str, default: Optional[str] = None) -> Optional[str]:
            # OS environment takes precedence over .env file
            if key in os.environ and os.environ[key] != "":
                return os.environ[key]
            if key in file_env and file_env[key] != "":
                return file_env[key]
            return default

        # Channels parsing
        raw_channels = get_val("IRC_CHANNELS", "#test") or ""
        channels = [
            c.strip()
            for c in raw_channels.split(",")
            if c.strip()
        ]
        if not channels:
            channels = ["#test"]

        # Port and TLS
        port = parse_int(get_val("IRC_PORT"), 6697)
        tls_val = get_val("IRC_TLS")
        tls = parse_bool(tls_val, default=(port == 6697))

        nick = get_val("IRC_NICK", "bouncer_bot") or "bouncer_bot"
        user = get_val("IRC_USER", nick) or nick
        realname = get_val("IRC_REALNAME", "IRC Bouncer Daemon") or "IRC Bouncer Daemon"

        return cls(
            irc_server=get_val("IRC_SERVER", "irc.libera.chat") or "irc.libera.chat",
            irc_port=port,
            irc_tls=tls,
            irc_nick=nick,
            irc_user=user,
            irc_realname=realname,
            irc_sasl_user=get_val("IRC_SASL_USER"),
            irc_sasl_pass=get_val("IRC_SASL_PASS"),
            irc_channels=channels,
            bouncer_api_base=get_val(
                "BOUNCER_API_BASE", "https://hardchats.casuconsulto.click/api/bouncer"
            ).rstrip("/"),
            bouncer_api_token=get_val("BOUNCER_API_TOKEN", "") or "",
            bidipoqo_api_base=get_val(
                "BIDIPOQO_API_BASE",
                "https://api.casuconsulto.click/bidipoqo/api/bidipoqo",
            ).rstrip("/"),
            bidipoqo_submit_token=get_val("BIDIPOQO_SUBMIT_TOKEN"),
            ingest_flush_ms=parse_int(get_val("INGEST_FLUSH_MS"), 300),
            outbox_poll_ms=parse_int(get_val("OUTBOX_POLL_MS"), 300),
            max_history_per_chan=parse_int(get_val("MAX_HISTORY_PER_CHAN"), 500),
            max_ingest_buffer_size=parse_int(get_val("MAX_INGEST_BUFFER_SIZE"), 5000),
            irc_send_delay_ms=parse_int(get_val("IRC_SEND_DELAY_MS"), 700),
            burst_detection_enabled=parse_bool(get_val("BURST_DETECTION_ENABLED"), True),
            burst_window_sec=parse_float(get_val("BURST_WINDOW_SEC"), 1.5),
            burst_max_size=parse_int(get_val("BURST_MAX_SIZE"), 100),
            art_model_shadow_enabled=parse_bool(
                get_val("ART_MODEL_SHADOW_ENABLED"), True
            ),
            art_model_shadow_log_path=get_val(
                "ART_MODEL_SHADOW_LOG_PATH", "logs/art-model-shadow.ndjson"
            ) or "logs/art-model-shadow.ndjson",
            art_model_shadow_max_bytes=parse_int(
                get_val("ART_MODEL_SHADOW_MAX_BYTES"), 10 * 1024 * 1024
            ),
            archive_to_drive=parse_bool(get_val("ARCHIVE_TO_DRIVE"), False),
            archive_flush_interval_sec=parse_int(
                get_val("ARCHIVE_FLUSH_INTERVAL_SEC"), 3600
            ),
            log_dir=get_val("LOG_DIR", "logs") or "logs",
            drive_folder_id=get_val("DRIVE_FOLDER_ID"),
            google_service_account_key=get_val("GOOGLE_SERVICE_ACCOUNT_KEY"),
        )
