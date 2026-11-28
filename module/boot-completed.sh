#!/system/bin/sh
# shellcheck shell=ash
# 开机完成后补检查：万一 post-fs-data 那轮有东西没起来，这里补一把。

MODDIR=$(cd "$(dirname "$0")" 2>/dev/null && pwd)
LOG="$MODDIR/allin.log"
CTL="$MODDIR/bin/ctl.sh"
GUARD_LOCK="$MODDIR/run/guard.pid"
WD_LOCK="$MODDIR/run/watchdog.pid"

log() { echo "$(date '+%Y-%m-%d %H:%M:%S') [boot] $*" >> "$LOG" 2>/dev/null; }

i=0
if command -v getprop >/dev/null 2>&1; then
    while [ "$(getprop sys.boot_completed)" != "1" ] && [ $i -lt 150 ]; do
        sleep 2
        i=$((i+1))
    done
fi
sleep 8

alive() {
    [ -f "$1" ] || return 1
    pid=$(cat "$1" 2>/dev/null)
    [ -n "$pid" ] && [ -d "/proc/$pid" ] || return 1
    return 0
}

[ -x "$CTL" ] || exit 0
[ "$($CTL settings 2>/dev/null | grep -o '"AUTOSTART":"0"')" = '"AUTOSTART":"0"' ] && exit 0

if ! "$CTL" gw '{"cmd":"status"}' 2>/dev/null | grep -q '"ok":true'; then
    log "开机补拉网关"
    "$CTL" start >> "$LOG" 2>&1
fi

if ! alive "$GUARD_LOCK"; then
    [ -f "$GUARD_LOCK" ] && rm -f "$GUARD_LOCK"
    log "开机补拉 guard.sh"
    setsid sh "$MODDIR/guard.sh" > /dev/null 2>&1 < /dev/null &
    sleep 3
fi

if ! alive "$WD_LOCK"; then
    [ -f "$WD_LOCK" ] && rm -f "$WD_LOCK"
    log "开机补拉 watchdog.sh"
    setsid sh "$MODDIR/watchdog.sh" > /dev/null 2>&1 < /dev/null &
fi

exit 0
