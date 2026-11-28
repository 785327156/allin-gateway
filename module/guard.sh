#!/system/bin/sh
# shellcheck shell=ash
# 常驻守护循环：60 秒一轮
#   1. 应用在线更新包（$RUNDIR/stage）
#   2. 端口配置变更后重启网关
#   3. 网关掉线重拉
#   4. 每 10 轮回写配置与日志
#   5. 配置备份：模块目录与运行目录对齐
#
# 抽成独立脚本的理由同参照模块：匿名后台子 shell 会被系统静默回收，
# 独立 setsid + pid 文件才能被 watchdog 检测和重启。

MODDIR=$(cd "$(dirname "$0")" 2>/dev/null && pwd)
CTL="$MODDIR/bin/ctl.sh"
LOG="$MODDIR/allin.log"
LOCK="$MODDIR/run/guard.pid"
RUNDIR=/data/local/tmp/allin_gw
RUNDATA="$RUNDIR/data"
MODDATA="$MODDIR/data"
STAGE="$RUNDIR/stage"

mkdir -p "$MODDIR/run" 2>/dev/null

log() { echo "$(date '+%Y-%m-%d %H:%M:%S') [guard] $*" >> "$LOG" 2>/dev/null; }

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

cfg_port() {
    f="$RUNDATA/config.json"
    [ -f "$f" ] || f="$MODDATA/config.json"
    [ -f "$f" ] || { echo 7878; return; }
    v=$(sed -n 's/.*"port"[[:space:]]*:[[:space:]]*\([0-9]*\).*/\1/p' "$f" 2>/dev/null | head -1)
    [ -n "$v" ] && echo "$v" || echo 7878
}

alive() {
    [ "$("$CTL" gw '{"cmd":"status"}' 2>/dev/null | grep -c '"ok":true')" -gt 0 ]
}

# 应用网关（uid 2000）放进 stage 的在线更新包；网关自己写不了模块目录。
apply_staged_update() {
    ZIP="$STAGE/allin_gateway-update.zip"
    [ -f "$ZIP" ] || return 0
    log "发现待应用的更新包"
    WORK="$STAGE/x"
    rm -rf "$WORK"; mkdir -p "$WORK" 2>/dev/null
    if command -v unzip >/dev/null 2>&1; then
        unzip -o -q "$ZIP" -d "$WORK" 2>/dev/null
    elif [ -x /data/adb/ksu/bin/busybox ]; then
        /data/adb/ksu/bin/busybox unzip -o -q "$ZIP" -d "$WORK" 2>/dev/null
    fi
    if [ ! -f "$WORK/module.prop" ] || [ ! -f "$WORK/bin/allin-gw" ]; then
        log "更新包不完整，丢弃"
        rm -rf "$ZIP" "$WORK"; return 0
    fi
    if ! grep -q '^id=allin_gateway' "$WORK/module.prop" 2>/dev/null; then
        log "更新包 id 不符，拒绝安装"
        rm -rf "$ZIP" "$WORK"; return 0
    fi
    cp -f "$WORK/bin/allin-gw" "$MODDIR/bin/allin-gw" 2>/dev/null
    chmod 755 "$MODDIR/bin/allin-gw" 2>/dev/null
    cp -f "$WORK/module.prop" "$MODDIR/module.prop" 2>/dev/null
    for f in service.sh guard.sh watchdog.sh boot-completed.sh action.sh uninstall.sh bin/ctl.sh; do
        [ -f "$WORK/$f" ] && cp -f "$WORK/$f" "$MODDIR/$f" 2>/dev/null && chmod 755 "$MODDIR/$f" 2>/dev/null
    done
    log "更新包已应用"
    rm -rf "$ZIP" "$WORK"
    "$CTL" restart >/dev/null 2>&1
}

log "守护循环启动（pid $$）"

ticks=0
while true; do
    sleep "$(getconf interval 60)"
    ticks=$((ticks+1))

    [ "$(getconf watchdog 1)" = "0" ] && continue
    # 用户手动停止后 HOLD=1，守护不再拉起
    [ "$(getconf hold 0)" = "1" ] && continue

    apply_staged_update

    # 端口变更：配置里的 port 与当前运行的不一致就重启
    CFGPORT=$(cfg_port)
    if alive && ! "$CTL" gw '{"cmd":"status"}' 2>/dev/null | grep -q "\"port\":$CFGPORT,"; then
        log "端口配置变更 → $CFGPORT，重启网关"
        "$CTL" restart >/dev/null 2>&1
        continue
    fi

    if ! alive; then
        log "网关掉线，重拉"
        "$CTL" start >> "$LOG" 2>&1
    fi

    if [ $((ticks % 10)) -eq 0 ]; then
        "$CTL" sync-back >/dev/null 2>&1
    fi
done