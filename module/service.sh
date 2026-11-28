#!/system/bin/sh
# shellcheck shell=ash
# AllIn 网关 模块启动脚本
#
# 结构参照设备上已装的 allin 模块：
#   1. 单实例锁，反复执行不会堆出多个守护循环
#   2. 等 sys.boot_completed，再动手
#   3. 同步二进制/配置到 /data/local/tmp/allin_gw，降权到 shell(2000) 启动
#   4. 拉起 guard.sh（常驻循环）与 watchdog.sh（看门狗），主脚本立即退出

MODDIR=$(cd "$(dirname "$0")" 2>/dev/null && pwd)
CTL="$MODDIR/bin/ctl.sh"
LOG="$MODDIR/allin.log"
LOCK="$MODDIR/run/service.pid"
RUNDIR=/data/local/tmp/allin_gw

mkdir -p "$MODDIR/run" 2>/dev/null

log() { echo "$(date '+%Y-%m-%d %H:%M:%S') $*" >> "$LOG" 2>/dev/null; }

# ---- 单实例 ----
if [ -f "$LOCK" ]; then
    OLD=$(cat "$LOCK" 2>/dev/null)
    if [ -n "$OLD" ] && [ -d "/proc/$OLD" ]; then
        exit 0
    fi
fi
echo $$ > "$LOCK"
trap 'rm -f "$LOCK"' EXIT INT TERM

# 设置来源：运行目录哨兵（网关写）→ 模块副本 → config.conf → 默认值
getconf() {
    k="$1"; d="$2"
    for f in "$RUNDIR/data/settings.state" "$MODDIR/data/settings.state" "$MODDIR/config.conf"; do
        [ -f "$f" ] || continue
        v=$(sed -n "s|^${k}=||p" "$f" 2>/dev/null | tail -n 1 | tr -d ' \r')
        [ -n "$v" ] && { echo "$v"; return; }
    done
    echo "$d"
}

[ "$(getconf autostart 1)" = "0" ] && exit 0
[ -x "$CTL" ] || { log "缺少 ctl.sh，模块不完整"; exit 1; }

# ---- 等系统起来 ----
i=0
if command -v getprop >/dev/null 2>&1; then
    while [ "$(getprop sys.boot_completed)" != "1" ] && [ $i -lt 150 ]; do
        sleep 2
        i=$((i+1))
    done
else
    log "未找到 getprop，跳过开机等待"
fi
sleep 5

# ---- 启动网关 ----
log "启动网关"
"$CTL" start >> "$LOG" 2>&1

# 启动后立刻把首次自动生成的口令回写到模块目录，否则「运行」键读不到
"$CTL" sync-back >/dev/null 2>&1

# ---- 常驻守护与看门狗 ----
# 单独成脚本，而不是本脚本里的匿名后台子 shell：匿名子 shell 没有会话保护，
# 被系统回收后会静默消失，而网关进程还在 —— 表现就是「网关正常但守护不起作用」。
if [ -f "$MODDIR/guard.sh" ]; then
    setsid sh "$MODDIR/guard.sh" > /dev/null 2>&1 < /dev/null &
else
    log "缺少 guard.sh（请重刷模块）"
fi

if [ -f "$MODDIR/watchdog.sh" ]; then
    setsid sh "$MODDIR/watchdog.sh" > /dev/null 2>&1 < /dev/null &
fi

exit 0