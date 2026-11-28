#!/system/bin/sh
# shellcheck shell=ash
# AllIn 网关 模块安装脚本
#
# 设计要点：
#   - 网关不以 root 运行：二进制与配置放到 /data/local/tmp/allin_gw，chown 给 shell(2000)
#   - 模块目录只做权威备份，网关本身读不到 /data/adb
#   - 首次安装自动挑一个没被占用的端口（避开 All In 应用与 allin 模块常用的 3425/6868）

ui_print "- AllIn 网关 安装中"

MODDIR=${MODPATH:-$(cd "$(dirname "$0")" 2>/dev/null && pwd)}
[ -z "$MODDIR" ] && MODDIR="$NVBASE/modules_update/allin_gateway"

# Magisk 安装器与 ksud 的环境不同：没有现成 MODPATH 时，
# 先把整个 zip 解到模块目录，再执行下面的初始化。
if [ ! -f "$MODDIR/bin/allin-gw" ] && [ -n "$ZIPFILE" ]; then
    mkdir -p "$MODDIR" 2>/dev/null
    if command -v unzip >/dev/null 2>&1; then
        unzip -oq "$ZIPFILE" -d "$MODDIR" || exit 1
    elif [ -x /data/adb/ksu/bin/busybox ]; then
        /data/adb/ksu/bin/busybox unzip -oq "$ZIPFILE" -d "$MODDIR" || exit 1
    elif [ -x /data/adb/magisk/busybox ]; then
        /data/adb/magisk/busybox unzip -oq "$ZIPFILE" -d "$MODDIR" || exit 1
    else
        ui_print "! 找不到 unzip"
        exit 1
    fi
fi

ARCH=$(uname -m 2>/dev/null)
case "$ARCH" in
    aarch64|arm64) ;;
    *)
        ui_print "! 本模块只提供 arm64 二进制，当前架构：$ARCH"
        exit 1
        ;;
esac

[ -f "$MODDIR/bin/allin-gw" ] || {
    ui_print "! 模块文件不完整"
    exit 1
}
RUNDIR=/data/local/tmp/allin_gw
RUNDATA="$RUNDIR/data"
MODDATA="$MODDIR/data"
PORT_PREF=7878

# ---- busybox ----
BUSYBOX=""
for c in /data/adb/ksu/bin/busybox /data/adb/magisk/busybox /data/adb/ap/bin/busybox \
         /data/adb/modules/busybox-ndk/system/bin/busybox /system/xbin/busybox \
         /system/bin/busybox /vendor/bin/busybox; do
    [ -x "$c" ] && { BUSYBOX="$c"; break; }
done

# ---- 端口选择：跳过 3425 / 6868 与已占用端口 ----
port_busy() {
    p="$1"
    if command -v ss >/dev/null 2>&1; then
        ss -H -tln 2>/dev/null | awk -v p=":$p" '$4 ~ (p "$") { found=1 } END { exit found ? 0 : 1 }' && return 0
    fi
    if command -v netstat >/dev/null 2>&1; then
        netstat -tln 2>/dev/null | awk -v p=":$p" '$1 ~ /^tcp/ && $4 ~ (p "$") && $6 == "LISTEN" { found=1 } END { exit found ? 0 : 1 }' && return 0
    fi
    return 1
}

pick_port() {
    for p in 7878 7879 7880 7890 7891 7892 8008 8088 9090 18080; do
        case "$p" in
            3425|6868) continue ;;
        esac
        port_busy "$p" || { echo "$p"; return; }
    done
    echo 7878
}

# ---- 运行目录 ----
mkdir -p "$RUNDIR" "$RUNDATA" "$MODDATA" "$MODDIR/run" 2>/dev/null

# 运行目录里已有配置（升级场景）优先沿用，避免换端口把客户端配置打散
if [ -f "$RUNDATA/config.json" ]; then
    ui_print "- 沿用已有运行配置"
elif [ -f "$MODDATA/config.json" ]; then
    cp -f "$MODDATA/config.json" "$RUNDATA/config.json" 2>/dev/null
    ui_print "- 从模块备份恢复配置"
else
    PORT=$(pick_port)
    KEY=$(head -c 48 /dev/urandom 2>/dev/null | od -An -tx1 | tr -d ' \n' | cut -c1-24)
    [ -z "$KEY" ] && KEY="allin$(date +%H%M%S)"
    cat > "$RUNDATA/config.json" <<CONF
{
  "server": {
    "host": "0.0.0.0",
    "port": $PORT,
    "authKey": "$KEY",
    "corsAllow": ["*"],
    "maxBodyBytes": 0,
    "requestTimeoutSec": 120,
    "connectTimeoutSec": 30,
    "maxConcurrent": 64,
    "rateLimitPerMin": 0,
    "ledgerKeepDays": 30,
    "autostart": true,
    "watchdog": true,
    "intervalSec": 60,
    "runAsUid": 2000
  },
  "privacy": {"enabled": true, "maskKeys": true, "maskEmails": true, "maskPhones": true, "patterns": []},
  "providers": [],
  "groups": []
}
CONF
    cp -f "$RUNDATA/config.json" "$MODDATA/config.json" 2>/dev/null
    ui_print "- 已生成网关口令: $KEY"
    ui_print "- 自动选择端口: $PORT"
fi

chmod 600 "$RUNDATA/config.json" 2>/dev/null

# ---- 模块侧配置 ----
if [ ! -f "$MODDIR/config.conf" ]; then
    cat > "$MODDIR/config.conf" <<'CONF2'
AUTOSTART=1
WATCHDOG=1
INTERVAL=60
HOLD=0
CONF2
fi

# ---- 权限 ----
chmod 755 "$MODDIR/bin/allin-gw" 2>/dev/null
chmod 755 "$MODDIR"/bin/ctl.sh "$MODDIR"/service.sh "$MODDIR"/action.sh \
          "$MODDIR"/uninstall.sh "$MODDIR"/guard.sh "$MODDIR"/watchdog.sh \
          "$MODDIR"/boot-completed.sh 2>/dev/null

# 运行时降权给 shell(2000)：网关拿不到 root，也读不到 /data/adb
if [ -n "$BUSYBOX" ]; then
    "$BUSYBOX" chown -R 2000:2000 "$RUNDIR" 2>/dev/null
else
    chown -R 2000:2000 "$RUNDIR" 2>/dev/null
fi
chmod 700 "$RUNDIR" 2>/dev/null

# ---- 版本自检 ----
VER_PROP=$(sed -n 's/^version=//p' "$MODDIR/module.prop" 2>/dev/null | tr -d ' \r')
VER_BIN=""
if [ -n "$BUSYBOX" ]; then
    VER_BIN=$("$BUSYBOX" strings "$MODDIR/bin/allin-gw" 2>/dev/null | grep -o 'allin_gw_version=[0-9.]*' | head -1 | cut -d= -f2)
fi
[ -z "$VER_BIN" ] && VER_BIN=$(strings "$MODDIR/bin/allin-gw" 2>/dev/null | grep -o 'allin_gw_version=[0-9.]*' | head -1 | cut -d= -f2)
if [ -n "$VER_BIN" ] && [ "v$VER_BIN" != "$VER_PROP" ]; then
    ui_print "! 二进制版本 v$VER_BIN 与 module.prop $VER_PROP 不一致"
fi

# ---- 清理旧的运行残留 ----
rm -f "$MODDIR/run/service.pid" "$MODDIR/run/guard.pid" "$MODDIR/run/watchdog.pid" 2>/dev/null

ui_print "- 运行目录: $RUNDIR（uid 2000）"
ui_print "- 网关只以 shell 权限运行，无 root"
ui_print "- 面板: 管理器 WebUI，或浏览器 http://127.0.0.1:<端口>/#key=<口令>"
ui_print "- 安装完成，重启后自动启动"