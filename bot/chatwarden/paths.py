"""Where the bot keeps its files. Each location can be moved with an
environment variable, so a deployment does not need the default layout."""
import os
from pathlib import Path


def _env_dir(name, default):
    value = os.environ.get(name, '').strip() or default
    # A leading "//" names the same root as "/" on Linux. A ".." is refused:
    # past a symlink, joining names under it and the file system's own
    # lookup would reach different directories.
    path = Path('/' + value.lstrip('/') if value.startswith('//') else value)
    if '..' in path.parts:
        raise SystemExit(f'{name} must not contain "..": {value}')
    return path


# State, caches and runtime files (groups.json, bot.sqlite3, media caches).
DATA_DIR = _env_dir('CW_DATA_DIR', '/var/lib/chatwarden')
# Bearer key files for the gateways.
SECRETS_DIR = _env_dir('CW_SECRETS_DIR', '/etc/chatwarden/secrets')
# The bot directory: the chatwarden package and the desktop send scripts.
BOT_DIR = Path(__file__).resolve().parent.parent


def secret_file(env_name, file_name):
    """A key file: its own variable if set, else ``file_name`` in SECRETS_DIR."""
    return Path(os.environ.get(env_name, '').strip() or SECRETS_DIR / file_name)
