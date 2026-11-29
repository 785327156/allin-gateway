#!/system/bin/sh
# shellcheck shell=ash
# AllIn 网关 控制入口（以 root 运行；WebUI、action.sh、guard.sh、service.sh 共用）
#
# 运行模型与参照模块一致：
#   模块目录（/data/adb/modules/allin_gateway）只有 root 能访问，存权威二进制与配置备份；
#   运行时把二进制和配置同步到 /data/local/tmp/allin_gw，chown 给 shell(2000)，
#   用 setuidgid 2000 启动 —— 网关即使被攻破也拿不到 root，也读不到 /data/adb。
#
# 用法：
#   ctl.sh status                     汇总状态（JSON）
#   ctl.sh start|stop|restart         启停
#   ctl.sh sync                       把模块二进制/配置同步到运行目录
#   ctl.sh settings                   模块设置（JSON）
#   ctl.sh set K=V                    写模块设置
#   ctl.sh port <n>                   改端口（改完自动重启）
#   ctl.sh authkey [新口令]           查看/设置网关口令
#   ctl.sh open                       打开面板
#   ctl.sh logs [n]                   网关日志
#   ctl.sh selftest                   健康检查
#   ctl.sh info                       环境信息
#   ctl.sh gw '<json>'                直通控制口（socket 优先，HTTP 兜底）
#   ctl.sh daemons                    重拉 guard 与 watchdog

SELF_DIR=$(cd "$(dirname "$0")" 2>/dev/null && pwd)
MODDIR=$(dirname "$SELF_DIR")

RUNDIR=/data/local/tmp/allin_gw
RUNDATA="$RUNDIR/data"
MODDATA="$MODDIR/data"
BIN_SRC="$MODDIR/bin/allin-gw"
BIN_RUN="$RUNDIR/allin-gw"
SOCK="$RUNDIR/control.sock"
GWLOG="$MODDIR/gateway.log"
MODLOG="$MODDIR/allin.log"
RUNLOG="$RUNDIR/gateway.log"
MODCONF="$MODDIR/config.conf"
PIDF="$RUNDIR/gateway.pid"
STAGE="$RUNDIR/stage"
RUNAS=2000

BUSYBOX=""
for c in /data/adb/ksu/bin/busybox /data/adb/magisk/busybox /data/adb/ap/bin/busybox \
         /data/adb/modules/busybox-ndk/system/bin/busybox /system/xbin/busybox \
         /system/bin/busybox /vendor/bin/busybox; do
    [ -x "$c" ] && { BUSYBOX="$c"; break; }
done
[ -z "$BUSYBOX" ] && command -v busybox >/dev/null 2>&1 && BUSYBOX=$(command -v busybox)

log() { echo "$(date '+%Y-%m-%d %H:%M:%S') $*" >> "$MODLOG" 2>/dev/null; }
missing() { echo "{\"ok\":false,\"error\":\"$1\"}"; }

# ---------- 基础工具 ----------

file_sum() {
    [ -f "$1" ] || { echo "missing"; return; }
    if command -v md5sum >/dev/null 2>&1; then
        md5sum "$1" 2>/dev/null | cut -d' ' -f1; return
    fi
    if [ -n "$BUSYBOX" ]; then
        "$BUSYBOX" md5sum "$1" 2>/dev/null | cut -d' ' -f1; return
    fi
    set -- $(wc -c < "$1") $(date -r "$1" +%s 2>/dev/null || echo 0)
    echo "$1-$2"
}

json_esc() { printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g' | tr -d '\r\n'; }

# 设置读取顺序：网关写的哨兵（最权威）→ 模块 config.conf → 默认值。
# 不从 config.json 直接抠：多行 JSON 的 BRE 匹配在 busybox sed 上不可靠（参照模块踩过）。
STATE="$RUNDATA/settings.state"
getconf() {
    k="$1"; d="$2"
    if [ -f "$STATE" ]; then
        v=$(sed -n "s|^${k}=||p" "$STATE" 2>/dev/null | tail -n 1 | tr -d ' \r')
        [ -n "$v" ] && { echo "$v"; return; }
        if [ -f "$MODDATA/settings.state" ]; then
            v=$(sed -n "s|^${k}=||p" "$MODDATA/settings.state" 2>/dev/null | tail -n 1 | tr -d ' \r')
            [ -n "$v" ] && { echo "$v"; return; }
        fi
    fi
    if [ -f "$MODCONF" ]; then
        v=$(sed -n "s|^${k}=||p" "$MODCONF" 2>/dev/null | tail -n 1 | tr -d ' \r')
        [ -n "$v" ] && { echo "$v"; return; }
    fi
    echo "$d"
}

setconf() {
    k="$1"; v="$2"
    touch "$MODCONF" 2>/dev/null
    if grep -q "^${k}=" "$MODCONF" 2>/dev/null; then
        sed -i "s|^${k}=.*|${k}=${v}|" "$MODCONF"
    else
        echo "${k}=${v}" >> "$MODCONF"
    fi
}

# 配置可能出现在两处：运行目录（权威，网关自己写）与模块目录（guard 回写副本）。
cfg_file() {
    if [ -f "$RUNDATA/config.json" ]; then echo "$RUNDATA/config.json"
    elif [ -f "$MODDATA/config.json" ]; then echo "$MODDATA/config.json"
    else echo ""; fi
}

cfg_port() {
    f=$(cfg_file)
    [ -n "$f" ] || { getconf PORT 7878; return; }
    v=$(sed -n 's/.*"port"[[:space:]]*:[[:space:]]*\([0-9]*\).*/\1/p' "$f" 2>/dev/null | head -1)
    [ -n "$v" ] && echo "$v" || getconf PORT 7878
}

cfg_key() {
    f=$(cfg_file)
    [ -n "$f" ] || return
    sed -n 's/.*"authKey"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$f" 2>/dev/null | head -1
}

cfg_host() {
    f=$(cfg_file)
    [ -n "$f" ] || { echo "0.0.0.0"; return; }
    v=$(sed -n 's/.*"host"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$f" 2>/dev/null | head -1)
    [ -n "$v" ] && echo "$v" || echo "0.0.0.0"
}

port_up() {
    p="${1:-$(cfg_port)}"
    # Android netstat 的 -l 可能仍列 TIME_WAIT，不能只匹配端口号，
    # 否则刚停止后的 TIME_WAIT 会被误判成端口占用。
    ss -H -tln 2>/dev/null | awk -v p=":$p" '$4 ~ (p "$") { found=1 } END { exit found ? 0 : 1 }' && return 0
    netstat -tln 2>/dev/null | awk -v p=":$p" '$1 ~ /^tcp/ && $4 ~ (p "$") && $6 == "LISTEN" { found=1 } END { exit found ? 0 : 1 }' && return 0
    return 1
}

pid_of() {
    if [ -f "$PIDF" ]; then
        pid=$(cat "$PIDF" 2>/dev/null | tr -d ' \r')
        [ -n "$pid" ] && [ -d "/proc/$pid" ] && { echo "$pid"; return 0; }
    fi
    # pid 文件丢了：按二进制名找
    pid=$(ps -A 2>/dev/null | grep -E 'allin-gw' | grep -v grep | awk '{print $2}' | head -1)
    [ -n "$pid" ] && { echo "$pid"; return 0; }
    return 1
}

gw() {
    # 直通控制口：socket 优先，失败退回 HTTP（需要端口与口令）
    ALLIN_SOCK="$SOCK" ALLIN_PORT="$(cfg_port)" ALLIN_KEY="$(cfg_key)" \
        "$BIN_RUN" ctl "$1" 2>/dev/null || "$BIN_SRC" ctl "$1" 2>/dev/null
}

# ---------- 同步与启动 ----------

sync_to_run() {
    mkdir -p "$RUNDIR" "$RUNDATA" 2>/dev/null
    [ -x "$BIN_SRC" ] || { log "缺少二进制 $BIN_SRC"; return 1; }

    # 二进制变了才复制；复制前先杀旧进程，避免 Text file busy
    NEW=$(file_sum "$BIN_SRC")
    OLD=$(file_sum "$BIN_RUN")
    if [ "$NEW" != "$OLD" ]; then
        pid=$(pid_of) && kill -9 "$pid" 2>/dev/null && sleep 1
        cp -f "$BIN_SRC" "$BIN_RUN" 2>/dev/null || { log "复制二进制失败"; return 1; }
        log "已同步二进制 $NEW"
    fi
    chmod 755 "$BIN_RUN" 2>/dev/null

    # 模块目录的配置比运行目录新（刚在模块里手改过）就下发
    if [ -f "$MODDATA/config.json" ]; then
        if [ ! -f "$RUNDATA/config.json" ] || [ "$MODDATA/config.json" -nt "$RUNDATA/config.json" ]; then
            cp -f "$MODDATA/config.json" "$RUNDATA/config.json" 2>/dev/null
            log "配置已下发到运行目录"
        fi
    fi

    if [ -n "$BUSYBOX" ] && [ -d "$RUNDIR" ]; then
        "$BUSYBOX" chown -R "$RUNAS:$RUNAS" "$RUNDIR" 2>/dev/null
    else
        chown -R "$RUNAS:$RUNAS" "$RUNDIR" 2>/dev/null
    fi
    chmod 700 "$RUNDIR" 2>/dev/null
    return 0
}

start_gateway() {
    setconf HOLD 0
    if gw '{"cmd":"status"}' 2>/dev/null | grep -q '"ok":true'; then
        echo '{"ok":true,"data":{"state":"already-running"}}'
        return 0
    fi
    sync_to_run || { missing "二进制同步失败"; return 1; }

    port=$(cfg_port)
    if port_up "$port"; then
        missing "端口 $port 已被其他程序占用，请在设置里改端口"
        return 1
    fi

    : > "$RUNLOG" 2>/dev/null
    if [ -n "$BUSYBOX" ]; then
        setsid "$BUSYBOX" setuidgid "$RUNAS" "$BIN_RUN" serve \
            --dir "$RUNDIR" --config "$RUNDATA/config.json" --socket "$SOCK" --log "$RUNLOG" \
            >> "$RUNLOG" 2>&1 < /dev/null &
    else
        log "警告：未找到 busybox，退化为 root 启动（功能可用，权限隔离失效）"
        setsid "$BIN_RUN" serve --dir "$RUNDIR" --config "$RUNDATA/config.json" \
            --socket "$SOCK" --log "$RUNLOG" >> "$RUNLOG" 2>&1 < /dev/null &
    fi

    n=0
    while [ $n -lt 40 ]; do
        sleep 1
        if gw '{"cmd":"status"}' 2>/dev/null | grep -q '"ok":true'; then
            log "网关就绪 $port（uid=$RUNAS）"
            echo "{\"ok\":true,\"data\":{\"state\":\"started\",\"pid\":$(pid_of 2>/dev/null || echo 0),\"port\":$port}}"
            return 0
        fi
        n=$((n+1))
    done
    log "启动超时，见 $RUNLOG"
    missing "启动超时，请查看日志"
    return 1
}

stop_gateway() {
    setconf HOLD 1
    gw '{"cmd":"shutdown"}' >/dev/null 2>&1
    pid=$(pid_of) || { rm -f "$PIDF" "$SOCK" 2>/dev/null; echo '{"ok":true,"data":{"state":"stopped"}}'; return 0; }
    n=0
    while [ $n -lt 15 ]; do
        [ -d "/proc/$pid" ] || break
        sleep 1
        n=$((n+1))
    done
    [ -d "/proc/$pid" ] && kill -9 "$pid" 2>/dev/null
    rm -f "$PIDF" "$SOCK" 2>/dev/null
    echo '{"ok":true,"data":{"state":"stopped"}}'
}

# 把运行目录配置与日志回写到模块目录（guard 定期调用，也可手动）
sync_back() {
    mkdir -p "$MODDATA" 2>/dev/null
    if [ -f "$RUNDATA/config.json" ]; then
        cp -f "$RUNDATA/config.json" "$MODDATA/config.json" 2>/dev/null
    fi
    if [ -s "$RUNLOG" ]; then
        cat "$RUNLOG" >> "$GWLOG" 2>/dev/null
        : > "$RUNLOG" 2>/dev/null
    fi
    if [ -f "$GWLOG" ]; then
        lines=$(wc -l < "$GWLOG" 2>/dev/null)
        if [ -n "$lines" ] && [ "$lines" -gt 2000 ]; then
            tail -n 1000 "$GWLOG" > "$GWLOG.tmp" 2>/dev/null && mv -f "$GWLOG.tmp" "$GWLOG" 2>/dev/null
        fi
    fi
}

# ---------- 状态 ----------

do_status() {
    port=$(cfg_port)
    pid=0
    state="stopped"
    listening=false
    if p=$(pid_of); then pid="$p"; state="running"; fi
    ry=$(gw '{"cmd":"status"}' 2>/dev/null)
    case "$ry" in
        *'"ok":true'*) listening=true ;;
        *) [ -z "$ry" ] && ry='{"ok":false}' ;;
    esac
    # 有进程但控制口不通，说明还在启动或已卡死，不能当成 running 报给面板
    if [ "$state" = "running" ] && [ "$listening" = "false" ]; then
        state="starting"
    fi
    [ "$listening" = "false" ] && [ "$state" != "starting" ] && state="stopped"

    # 运行身份：uid 2000 = 降权运行；0 = 兜底为 root
    run_uid="-"
    [ "$pid" != "0" ] && run_uid=$(awk '/^Uid:/{print $2}' "/proc/$pid/status" 2>/dev/null)

    # 版本一致性：二进制内嵌标记 vs module.prop
    ver_prop=$(sed -n 's/^version=//p' "$MODDIR/module.prop" 2>/dev/null | tr -d ' \r')
    ver_bin=""
    if [ -n "$BUSYBOX" ]; then
        ver_bin=$("$BUSYBOX" strings "$BIN_SRC" 2>/dev/null | grep -o 'allin_gw_version=[0-9.]*' | head -1 | cut -d= -f2)
    fi
    [ -z "$ver_bin" ] && ver_bin=$(strings "$BIN_SRC" 2>/dev/null | grep -o 'allin_gw_version=[0-9.]*' | head -1 | cut -d= -f2)
    ver_ok=false
    [ -n "$ver_bin" ] && [ "v$ver_bin" = "$ver_prop" ] && ver_ok=true

    hold=$(getconf hold 0)
    printf '{"ok":true,"data":{"state":"%s","pid":%s,"port":%s,"listening":%s,"runUid":"%s","hold":%s,"autostart":%s,"watchdog":%s,"interval":%s,"authKeyHint":"%s","version":"%s","versionBin":"%s","versionOk":%s,"host":"%s","runDir":"%s","gw":%s}}\n' \
        "$state" "${pid:-0}" "$port" "$listening" "${run_uid:--}" "$hold" "$(getconf autostart 1)" \
        "$(getconf watchdog 1)" "$(getconf interval 60)" \
        "$(cfg_key | cut -c1-4)****" "${ver_prop#v}" "$ver_bin" "$ver_ok" "$(cfg_host)" "$RUNDIR" "$ry"
}

# ---------- 命令分发 ----------

case "$1" in
    gw)
        shift
        gw "$*"
        ;;
    status)
        do_status
        ;;
    start)
        start_gateway
        ;;
    stop)
        stop_gateway
        ;;
    restart)
        stop_gateway >/dev/null
        sleep 1
        start_gateway
        ;;
    sync)
        sync_to_run && echo '{"ok":true}'
        ;;
    sync-back)
        sync_back && echo '{"ok":true}'
        ;;
    settings)
        printf '{"ok":true,"data":{"AUTOSTART":"%s","WATCHDOG":"%s","INTERVAL":"%s","HOLD":"%s","PORT":"%s"}}\n' \
            "$(getconf autostart 1)" "$(getconf watchdog 1)" "$(getconf interval 60)" \
            "$(getconf hold 0)" "$(cfg_port)"
        ;;
    set)
        kv="$2"
        k=${kv%%=*}
        v=${kv#*=}
        case "$k" in
            AUTOSTART|WATCHDOG|INTERVAL)
                lk=$(echo "$k" | tr 'A-Z' 'a-z')
                case "$k" in
                    AUTOSTART) b=$([ "$v" = "1" ] && echo true || echo false)
                               r=$(gw "{\"cmd\":\"settings.set\",\"server\":{\"autostart\":$b}}") ;;
                    WATCHDOG)  b=$([ "$v" = "1" ] && echo true || echo false)
                               r=$(gw "{\"cmd\":\"settings.set\",\"server\":{\"watchdog\":$b}}") ;;
                    INTERVAL)  r=$(gw "{\"cmd\":\"settings.set\",\"server\":{\"interval\":$v}}") ;;
                esac
                setconf "$k" "$v"
                case "$r" in *'"ok":true'*) echo '{"ok":true}' ;; *) echo "$r" ;; esac ;;
            HOLD) setconf HOLD "$v"; echo '{"ok":true}' ;;
            PORT) setconf PORT "$v"; echo '{"ok":true}' ;;
            *) missing "不支持的键：$k" ;;
        esac
        ;;
    port)
        p="$2"
        case "$p" in
            ''|*[!0-9]*) missing "端口需为数字"; exit 0 ;;
        esac
        if [ "${#p}" -lt 2 ] || [ "$p" -gt 65535 ]; then
            missing "端口范围 2-65535"; exit 0
        fi
        setconf PORT "$p"
        r=$(gw "{\"cmd\":\"server.save\",\"server\":{\"port\":$p}}")
        case "$r" in
            *'"ok":true'*) stop_gateway >/dev/null; sleep 1; start_gateway ;;
            *) echo "$r" ;;
        esac
        ;;
    authkey)
        if [ -n "$2" ]; then
            gw "{\"cmd\":\"authKey.set\",\"key\":\"$(json_esc "$2")\"}"
        else
            gw '{"cmd":"authKey.get"}'
        fi
        ;;
    open-url)
        u="$2"
        case "$u" in
            http://*|https://*)
                am start -a android.intent.action.VIEW -d "$u" --user 0 >/dev/null 2>&1
                echo "{\"ok\":true,\"data\":{\"url\":\"$(json_esc "$u")\"}}"
                ;;
            *) missing "只允许 http/https 网址" ;;
        esac
        ;;
    open)
        $MODDIR/action.sh
        ;;
    logs)
        n=${2:-100}
        r=$(gw "{\"cmd\":\"logs.tail\",\"n\":$n}")
        case "$r" in
            *'"ok":true'*) echo "$r" ;;
            *) if [ -f "$GWLOG" ]; then
                   tail -n "$n" "$GWLOG" 2>/dev/null | sed 's/\/$//' | awk -v q='"' 'BEGIN{printf "{\"ok\":true,\"data\":{\"lines\":["} {gsub(/\\/,"\\\\"); gsub(/"/,"\\\""); printf "%s\"%s\"", (NR>1?",":""), $0} END{print "]}}"}'
               else
                   echo '{"ok":true,"data":{"lines":[]}}'
               fi ;;
        esac
        ;;
    selftest)
        gw '{"cmd":"selftest"}'
        ;;
    info)
        echo "{\"ok\":true,\"data\":{\"moddir\":\"$(json_esc "$MODDIR")\",\"runDir\":\"$(json_esc "$RUNDIR")\",\"bin\":\"$(json_esc "$BIN_SRC")\",\"port\":$(cfg_port),\"busybox\":\"$(json_esc "$BUSYBOX")\",\"runAs\":$RUNAS}}"
        ;;
    daemons)
        rm -f "$MODDIR/run/guard.pid" "$MODDIR/run/watchdog.pid" 2>/dev/null
        setsid sh "$MODDIR/guard.sh" >/dev/null 2>&1 < /dev/null &
        sleep 1
        setsid sh "$MODDIR/watchdog.sh" >/dev/null 2>&1 < /dev/null &
        echo '{"ok":true}'
        ;;
    *)
        missing "未知命令：$1"
        ;;
esac