#!/system/bin/sh
# shellcheck shell=ash
# 管理器里的「运行」键：
#   1. 确保网关在跑（服务没起就拉起）
#   2. 把网关口令打印出来（首次使用最需要）
#   3. 用带 #key= 的地址打开面板

MODDIR=$(cd "$(dirname "$0")" 2>/dev/null && pwd)
CTL="$MODDIR/bin/ctl.sh"
RUNDIR=/data/local/tmp/allin_gw
RUNDATA="$RUNDIR/data"
MODDATA="$MODDIR/data"

cfg_file() {
    [ -f "$RUNDATA/config.json" ] && { echo "$RUNDATA/config.json"; return; }
    [ -f "$MODDATA/config.json" ] && { echo "$MODDATA/config.json"; return; }
    echo ""
}

read_port() {
    f=$(cfg_file)
    [ -n "$f" ] || { echo 7878; return; }
    v=$(sed -n 's/.*"port"[[:space:]]*:[[:space:]]*\([0-9]*\).*/\1/p' "$f" 2>/dev/null | head -1)
    [ -n "$v" ] && echo "$v" || echo 7878
}

read_key() {
    f=$(cfg_file)
    [ -n "$f" ] || return
    sed -n 's/.*"authKey"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$f" 2>/dev/null | head -1
}

alive() { "$CTL" gw '{"cmd":"status"}' 2>/dev/null | grep -q '"ok":true'; }

PORT=$(read_port)

if ! alive; then
    echo "网关未运行，正在拉起…"
    "$CTL" start > /dev/null 2>&1
    n=0
    while [ $n -lt 30 ]; do
        sleep 1
        alive && break
        n=$((n+1))
    done
fi

if ! alive; then
    echo "❌ 网关没起来"
    echo
    echo "排查："
    echo "  1. 看日志：cat $MODDIR/gateway.log"
    echo "  2. 手动启动：sh $MODDIR/bin/ctl.sh start"
    echo "  3. 检查二进制：ls -l $MODDIR/bin/allin-gw"
    exit 1
fi

PORT=$(read_port)
KEY=$(read_key)

echo "================================================"
echo " AllIn 网关 v2.0.0 已运行"
echo "================================================"
echo
if [ -n "$KEY" ]; then
    echo "网关口令（客户端 API Key 填这个）:"
    echo
    echo "    $KEY"
    echo
else
    echo "⚠️  还没读到网关口令，等几秒再点一次「运行」"
    echo
fi
echo "面板地址:  http://127.0.0.1:$PORT/#key=$KEY"
echo "接口地址:  http://127.0.0.1:$PORT/v1"
echo "配置文件:  $(cfg_file)"
echo
echo "客户端这样填："
echo "    Base URL : http://127.0.0.1:$PORT/v1"
echo "    API Key  : 上面那串口令"
echo "================================================"

# Chromium 内核浏览器会拒绝一批受限端口，面板会打不开
case "$PORT" in
    666|667|1008|2049|3655|3659|4045|6000|6566|6665|6666|6667|6668|6669|6679|6697)
        echo "⚠️  端口 $PORT 被 Chromium 内核拦截，面板打不开（网关本身正常）"
        echo "    到面板「设置」换成别的端口，推荐 7878"
        echo
        ;;
esac

if [ -n "$KEY" ]; then
    am start -a android.intent.action.VIEW -d "http://127.0.0.1:$PORT/#key=$KEY" >/dev/null 2>&1
else
    am start -a android.intent.action.VIEW -d "http://127.0.0.1:$PORT/" >/dev/null 2>&1
fi
