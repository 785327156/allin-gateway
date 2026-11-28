#!/system/bin/sh
# shellcheck shell=ash
# 卸载：停进程、清运行目录里的临时文件；保留 data/ 里的配置与账号。

MODDIR=$(cd "$(dirname "$0")" 2>/dev/null && pwd)
RUNDIR=/data/local/tmp/allin_gw

"$MODDIR/bin/ctl.sh" stop >/dev/null 2>&1

if [ -f "$RUNDIR/gateway.pid" ]; then
    pid=$(cat "$RUNDIR/gateway.pid" 2>/dev/null | tr -d ' \r')
    [ -n "$pid" ] && kill -9 "$pid" 2>/dev/null
fi

# 卸载前把运行目录的权威配置回写到模块目录，随模块一起保留
if [ -f "$RUNDIR/data/config.json" ] && [ -d "$MODDIR/data" ]; then
    cp -f "$RUNDIR/data/config.json" "$MODDIR/data/config.json" 2>/dev/null
fi

rm -rf "$RUNDIR" 2>/dev/null
rm -f "$MODDIR/allin.log" "$MODDIR/gateway.log" 2>/dev/null

exit 0
