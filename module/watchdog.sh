#!/system/bin/sh
# shellcheck shell=ash
# 守护循环的看门狗：每 5 分钟确认 guard.sh 还活着，没了就拉回来。
#
# 参照模块的真实教训：守护循环被系统回收后静默消失，网关看起来一切正常，
# 但自动重拉与配置回写再也没执行过。这个脚本只做一件事，开销极小。

MODDIR=$(cd "$(dirname "$0")" 2>/dev/null && pwd)
LOG="$MODDIR/allin.log"
LOCK="$MODDIR/run/watchdog.pid"
GUARD_LOCK="$MODDIR/run/guard.pid"

log() { echo "$(date '+%Y-%m-%d %H:%M:%S') [watchdog] $*" >> "$LOG" 2>/dev/null; }

mkdir -p "$MODDIR/run" 2>/dev/null

if [ -f "$LOCK" ]; then
    OLD=$(cat "$LOCK" 2>/dev/null)
    if [ -n "$OLD" ] && [ -d "/proc/$OLD" ]; then
        exit 0
    fi
fi
echo $$ > "$LOCK"
trap 'rm -f "$LOCK"' EXIT INT TERM

guard_alive() {
    [ -f "$GUARD_LOCK" ] || return 1
    pid=$(cat "$GUARD_LOCK" 2>/dev/null)
    [ -n "$pid" ] || return 1
    [ -d "/proc/$pid" ] || return 1
    return 0
}

log "看门狗启动（pid $$）"

while true; do
    sleep 300
    if ! guard_alive; then
        [ -f "$GUARD_LOCK" ] && {
            pid=$(cat "$GUARD_LOCK" 2>/dev/null)
            [ -n "$pid" ] && [ -d "/proc/$pid" ] || rm -f "$GUARD_LOCK"
        }
        log "守护循环不在，重新拉起"
        setsid sh "$MODDIR/guard.sh" > /dev/null 2>&1 < /dev/null &
        sleep 10
        if guard_alive; then
            log "守护循环已恢复"
        else
            log "恢复失败，5 分钟后重试"
        fi
    fi
done
