#!/usr/bin/env bash
# Updates only backupzit-connector (not the console), after read-only checks:
#   sudo bash update-connector.sh <build number> <sha256 of the .deb>
# Stops before any change when a check fails; rolls back when the new
# version does not run.
set -euo pipefail
NEW=${1:-} SHA=${2:-}
PKG=backupzit-connector
BASE=https://github.com/pepelotte/backupzit/releases/download
STATE=/var/lib/backupzit-connector/restore-state.json
CONF=/etc/backupzit-connector/config.json
export DEBIAN_FRONTEND=noninteractive NEEDRESTART_SUSPEND=1

stop() { echo "RESULT: STOPPED, nothing changed: $*"; exit 1; }
ver() { dpkg-query -W -f '${Version}' "$1" 2>/dev/null || true; }
num() { local v=${1##*itdocs.}; v=${v%%[!0-9]*}; echo "${v:-0}"; }
deb() { echo "${PKG}_0.48.2+itdocs.$1_amd64.deb"; }
check() { sudo -u "$PKG" "$PKG" -check; }
idle() { python3 - "$STATE" <<'PY'
import json, re, sys
from datetime import datetime, timedelta, timezone
s = json.load(open(sys.argv[1]))
def recent(t, minutes=30):
    m = re.match(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d", t or "")
    z = re.search(r"([+-]\d\d:\d\d|Z)$", t or "")
    if not m or not z:
        return True
    at = datetime.fromisoformat(m.group(0) + z.group(1).replace("Z", "+00:00"))
    return datetime.now(timezone.utc) - at < timedelta(minutes=minutes)
w = sum(1 for k in s.get("sticks") or [] if (k.get("write") or {}).get("state") == "writing" and recent(k.get("write_at")))
r = sum(1 for x in s.get("restores") or [] if x.get("state") not in ("done", "failed", "cancelled"))
t = sum(1 for x in s.get("tool_jobs") or [] if (x.get("job") or {}).get("state") in ("running", "queued"))
print(f"active: stick writes {w}, restores {r}, tool jobs {t}")
sys.exit(1 if w or r or t else 0)
PY
}

[[ $NEW =~ ^[0-9]+$ && $SHA =~ ^[0-9a-f]{64}$ ]] || stop "usage: update-connector.sh <build number> <sha256>"
[ "$(id -u)" = 0 ] || stop "not root"
for c in curl python3; do command -v "$c" >/dev/null || stop "$c is missing"; done
CUR=$(ver $PKG); SRV=$(ver backupzit-server)
echo "installed: connector ${CUR:-none}, server ${SRV:-none}"
[ -n "$CUR" ] && [ -n "$SRV" ] || stop "this is not the backup server"
if [ "$(num "$CUR")" -ge "$NEW" ]; then echo "RESULT: ALREADY $CUR"; check; exit 0; fi
[ "$(num "$CUR")" -ge 41 ] || stop "connector older than .41"
[ "$(num "$SRV")" -ge 41 ] || stop "server older than .41"
systemctl is-active --quiet backupzit-server || stop "backupzit-server is not active"
systemctl is-active --quiet $PKG || stop "$PKG is not active"
[ -r "$STATE" ] || stop "state file missing"
idle || stop "a stick, restore or tool is in use"
check || stop "connection check fails already before the update"
SRVSTART=$(systemctl show backupzit-server -p ActiveEnterTimestamp --value)

umask 077
DIR=/root/itdocs-backup/connector-$(date +%Y%m%d-%H%M%S)
mkdir -p "$DIR"
cp -a "$CONF" "$DIR/"
cp -a "$STATE" "$DIR/"
OLD=$(num "$CUR")
curl -fsSL --retry 3 -o "$DIR/$(deb "$NEW")" "$BASE/v0.48.2-itdocs.$NEW/$(deb "$NEW")" || stop "download failed"
echo "$SHA  $DIR/$(deb "$NEW")" | sha256sum -c --quiet || stop "checksum wrong"
curl -fsSL --retry 3 -o "$DIR/$(deb "$OLD")" "$BASE/v0.48.2-itdocs.$OLD/$(deb "$OLD")" || stop "download of the old version failed"
curl -fsSL --retry 3 "$BASE/v0.48.2-itdocs.$OLD/SHA256SUMS" | grep -F " $(deb "$OLD")" > "$DIR/old.sum" || stop "checksum of the old version missing"
(cd "$DIR" && sha256sum -c --quiet old.sum) || stop "checksum of the old version wrong"
SIM=$(apt-get -s install "$DIR/$(deb "$NEW")") || stop "apt simulation failed"
PLAN=$(grep -E '^(Inst|Remv) ' <<<"$SIM" | awk '{print $1" "$2}' | sort -u)
[ "$PLAN" = "Inst $PKG" ] || stop "apt would change more: $PLAN"
idle || stop "a stick, restore or tool is in use"
echo "backup of the settings: $DIR"

ok=1
apt-get -o DPkg::Lock::Timeout=900 install -y "$DIR/$(deb "$NEW")" || ok=0
sleep 20
systemctl is-active --quiet $PKG || ok=0
[ "$(num "$(ver $PKG)")" = "$NEW" ] || ok=0
check || ok=0
if [ $ok = 0 ]; then
    echo "new version does not run properly, going back to .$OLD"
    journalctl -u $PKG -n 20 --no-pager | grep -v -i 'token\|code\|config_b64' || true
    apt-get -o DPkg::Lock::Timeout=900 install -y --allow-downgrades "$DIR/$(deb "$OLD")" || true
    systemctl restart $PKG || true
    sleep 10
    echo "RESULT: ROLLED BACK, connector $(ver $PKG), $(systemctl is-active $PKG || true)"
    exit 1
fi
[ "$SRVSTART" = "$(systemctl show backupzit-server -p ActiveEnterTimestamp --value)" ] && echo "console: not restarted"
echo "restarts: $(systemctl show $PKG -p NRestarts --value)"
python3 -c 'import json;w=json.load(open("'$CONF'")).get("workspace",{});c=json.load(open("'$CONF'"));print("technician_actions:",w.get("technician_actions",False),"workspace_poll_seconds:",c.get("workspace_poll_seconds","default 15"))'
echo "errors since start: $(journalctl -u $PKG --since '-1min' --no-pager | grep -c 'level=ERROR' || true)"
echo "RESULT: OK, connector $(ver $PKG), $(systemctl is-active $PKG), server $(ver backupzit-server), $(systemctl is-active backupzit-server)"
