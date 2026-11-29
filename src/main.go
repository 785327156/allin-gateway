package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const Version = "2.0.4"

// VersionMarker 供脚本用 strings 提取，校验二进制与 module.prop 是否一致。
const VersionMarker = "allin_gw_version=" + Version

func main() {
	if len(os.Args) < 2 {
		usage()
		return
	}
	switch os.Args[1] {
	case "serve":
		cmdServe(os.Args[2:])
	case "ctl":
		cmdCtl(os.Args[2:])
	case "curl-parse":
		cmdCurlParse(os.Args[2:])
	case "version", "-v", "--version":
		fmt.Println(Version)
	case "marker":
		fmt.Println(VersionMarker)
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `AllIn 网关
  allin-gw serve --dir <数据目录> [--config <配置文件>] [--socket <控制口>] [--log <日志>]
  allin-gw ctl '<json>'
  allin-gw curl-parse '<curl 文本>'
  allin-gw version`)
}

func cmdServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	dir := fs.String("dir", "/data/local/tmp/allin_gw", "数据目录")
	cfgPath := fs.String("config", "", "配置文件（默认 <dir>/config.json）")
	sock := fs.String("socket", "", "控制口（默认 <dir>/control.sock）")
	logPath := fs.String("log", "", "日志文件（默认 <dir>/logs/gateway.log）")
	fs.Parse(args)

	if *cfgPath == "" {
		*cfgPath = filepath.Join(*dir, "config.json")
	}
	if *sock == "" {
		*sock = filepath.Join(*dir, "control.sock")
	}
	if *logPath == "" {
		*logPath = filepath.Join(*dir, "logs", "gateway.log")
	}
	os.MkdirAll(filepath.Dir(*logPath), 0700)
	os.MkdirAll(*dir, 0700)

	lf, err := os.OpenFile(*logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		fmt.Fprintln(os.Stderr, "打开日志失败:", err)
		os.Exit(1)
	}
	defer lf.Close()
	log.SetOutput(io.MultiWriter(lf, os.Stderr))
	log.SetFlags(log.LstdFlags)

	st, err := NewStore(*cfgPath)
	if err != nil {
		log.Println("加载配置失败:", err)
		os.Exit(1)
	}
	gw := NewGateway(st)
	ctl := NewControl(gw, st, *sock, *logPath, func() {
		log.Println("收到停止指令")
	})
	gw.ctl = ctl

	go func() {
		if err := ctl.Serve(); err != nil {
			log.Println("控制口退出:", err)
		}
	}()

	go func() {
		tick := time.NewTicker(6 * time.Hour)
		defer tick.Stop()
		for range tick.C {
			if n := gw.ledger.Trim(st.Get().Server.LedgerKeepDays); n > 0 {
				log.Printf("账本裁剪 %d 条", n)
			}
		}
	}()

	// 写 pid 文件：脚本侧停止/守护用它定位进程，避免去猜 setsid 的子进程号。
	pidFile := filepath.Join(*dir, "gateway.pid")
	_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0644)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		log.Println("退出信号")
		os.Remove(*sock)
		os.Remove(pidFile)
		os.Exit(0)
	}()

	log.Printf("AllIn 网关 v%s 启动，数据目录 %s", Version, *dir)
	if err := gw.Start(); err != nil {
		log.Println("监听失败:", err)
		os.Exit(1)
	}
}

func cmdCtl(args []string) {
	if len(args) == 0 {
		fmt.Println(`{"ok":false,"error":"缺少参数"}`)
		return
	}
	raw := strings.Join(args, " ")
	var req ctlRequest
	if strings.HasPrefix(strings.TrimSpace(raw), "{") {
		if err := json.Unmarshal([]byte(raw), &req); err != nil {
			fmt.Printf(`{"ok":false,"error":%q}`+"\n", "参数不是合法 JSON: "+err.Error())
			return
		}
	} else {
		fields := strings.Fields(raw)
		req.Cmd = fields[0]
		if len(fields) > 1 {
			req.ID = fields[1]
		}
	}
	sock := os.Getenv("ALLIN_SOCK")
	if sock == "" {
		dir := os.Getenv("ALLIN_DIR")
		if dir == "" {
			dir = "/data/local/tmp/allin_gw"
		}
		sock = filepath.Join(dir, "control.sock")
	}
	resp, err := CallControl(sock, req, 120*time.Second)
	if err != nil {
		// 控制口不可用（权限/未创建）时，退回 HTTP 管理通道：需要端口与口令。
		if r2, e2 := callCtlHTTP(req); e2 == nil {
			b, _ := json.Marshal(r2)
			fmt.Println(string(b))
			return
		}
		b, _ := json.Marshal(ctlResponse{Error: err.Error()})
		fmt.Println(string(b))
		return
	}
	b, _ := json.Marshal(resp)
	fmt.Println(string(b))
}

func cmdCurlParse(args []string) {
	if len(args) == 0 {
		fmt.Println(`{"ok":false,"error":"缺少 cURL 文本"}`)
		return
	}
	parsed, err := ParseCurl(strings.Join(args, " "))
	if err != nil {
		b, _ := json.Marshal(ctlResponse{Error: err.Error()})
		fmt.Println(string(b))
		return
	}
	b, _ := json.Marshal(ctlResponse{OK: true, Data: map[string]any{
		"parsed": parsed, "template": BuildTemplateFromCurl(parsed),
	}})
	fmt.Println(string(b))
}

// callCtlHTTP 用网关口令走 HTTP 管理通道，作为 unix socket 的兜底。
func callCtlHTTP(req ctlRequest) (*ctlResponse, error) {
	port := os.Getenv("ALLIN_PORT")
	key := os.Getenv("ALLIN_KEY")
	host := os.Getenv("ALLIN_HOST")
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	if port == "" || key == "" {
		return nil, fmt.Errorf("缺少端口或口令")
	}
	b, _ := json.Marshal(req)
	hreq, err := http.NewRequest(http.MethodPost, "http://"+host+":"+port+"/api/ctl", strings.NewReader(string(b)))
	if err != nil {
		return nil, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Authorization", "Bearer "+key)
	hc := &http.Client{Timeout: 120 * time.Second}
	resp, err := hc.Do(hreq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	var out ctlResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
