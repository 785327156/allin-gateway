# AllIn 网关 · KernelSU 模块

把一台 Android 手机变成一个本地 AI 网关。刷入即用，不安装任何 App，全部功能在网页面板里完成。

网关本体是一个纯 Go 静态二进制，随模块分发；面板由同一个二进制直接提供，浏览器和管理器 WebUI 都能打开。

## 特性

**协议入口**

- `GET  /v1/models`
- `POST /v1/chat/completions`（OpenAI）
- `POST /v1/messages`（Anthropic）
- `POST /v1/responses`（OpenAI Responses）
- `POST /v1/images/generations`、`/v1/images/edits`
- `POST /v1/videos`、`GET /v1/videos/{id}`、`GET /v1/videos/{id}/content`
- `GET  /api/health`（免鉴权）

OpenAI ↔ Anthropic 双向转换，包含 `system`、`tools` / `tool_choice`、多模态图片（URL 与 base64）、`stop` / `max_tokens` / `temperature` 映射；SSE 流式实时重封装，客户端断开即取消上游。

**供应商接入（三种）**

| 方式 | 说明 |
| --- | --- |
| API Key | 填 Base URL、Key、模型；可点「拉模型」自动读上游 `/models` |
| 网页会话 | 浏览器登录后复制 `Cookie` 头粘贴进来，模块按供应商注入会话头 |
| cURL 模板 | 浏览器 Copy as cURL 粘进来，自动拆出 URL / 请求头 / 请求体，生成可复用模板 |

**账号与路由**

- 同一供应商多账号，权重、启停、冷却期、失败计数与自动恢复
- 路由组 `group/<id>`：顺序主备（`failover`）、加权轮询（`roundrobin`）、低负载优先（`least`）
- 429 / 5xx / 超时触发切换并记账，4xx 语义错误不切换

**治理与观测**

- 请求体上限、连接与总超时、并发上限、每分钟限流
- 出站脱敏：API Key、邮箱、手机号、自定义正则，支持命中预览
- 用量账本逐条记录，7 日柱状图、明细表、CSV 导出，按天数自动裁剪
- 网关日志与脚本日志分离，面板可看最近 200 行

## 运行模型

网关**不以 root 运行**。

```
模块目录 /data/adb/modules/allin_gateway     root 所有
├── bin/allin-gw      网关二进制（权威副本）
├── bin/ctl.sh        控制入口
├── guard.sh          常驻守护循环
├── watchdog.sh       守护的看门狗
├── service.sh        开机启动
├── boot-completed.sh 开机补检查
├── data/             配置备份
├── webroot/          面板（管理器 WebUI）
└── webui/            同上，兼容 WebUI-X 规范

运行目录 /data/local/tmp/allin_gw          shell(2000)
├── allin-gw  control.sock  gateway.pid
├── data/config.json     权威配置
├── data/settings.state  开关哨兵
└── ledger.jsonl         用量账本
```

二进制与配置在启动时同步到 `/data/local/tmp/allin_gw` 并 `chown 2000:2000`，用 busybox `setuidgid` 降权启动。网关读不到 `/data/adb`，也写不进模块目录；需要写模块目录的操作（在线更新）走 `stage/` 交接给 root 侧。

没有 busybox 时会退化为 root 启动并在日志里写明，功能不受影响。

## 安装

1. 管理器里「模块」→ 从本地安装，选 zip。
2. 重启手机。
3. 模块页点「运行」：打印网关口令并直接打开面板。

要求 arm64 设备。

## 面板

**管理器 WebUI**：模块页打开，经 `ksu.exec` 以 root 控制，可以启停进程、改端口。

**浏览器**：`http://127.0.0.1:7878/#key=你的口令`。界面完全一致，只是不能启停进程；改端口后守护会在一个周期内自动重启到新端口。

两者共用同一份页面，页面自己判断当前通道。

## 客户端接入

| 场景 | Base URL |
| --- | --- |
| 同一部手机 | `http://127.0.0.1:7878/v1` |
| 同一局域网 | `http://<手机IP>:7878/v1` |

Anthropic 客户端填 `http://127.0.0.1:7878`（不带 `/v1`）。口令放 `Authorization: Bearer <口令>` 或 `x-api-key`。

```sh
BASE_URL="http://127.0.0.1:7878/v1"
curl -sS "$BASE_URL/models" -H "Authorization: Bearer <口令>"
```

## 常见供应商 Base URL

| 供应商 | 类型 | Base URL |
| --- | --- | --- |
| OpenAI | openai | `https://api.openai.com/v1` |
| Anthropic | anthropic | `https://api.anthropic.com/v1` |
| DeepSeek | openai | `https://api.deepseek.com/v1` |
| 硅基流动 | openai | `https://api.siliconflow.cn/v1` |
| OpenRouter | openai | `https://openrouter.ai/api/v1` |
| 腾讯混元 | openai | `https://api.hunyuan.cloud.tencent.com/v1` |

## cURL 模板

模板变量：`{{.Model}}` `{{.Messages}}` `{{.Prompt}}` `{{.System}}` `{{.Stream}}` `{{.MaxTokens}}` `{{.Temperature}}`。

响应取值用点号路径：`choices.0.message.content`、`data.0.text`。流式增量路径填分片里装文本的字段。

## 构建

```sh
./build.sh            # 编译 arm64 二进制并打包模块 zip
./build.sh --clean    # 先清理再构建
```

产物：`dist/allin_gateway_v<版本>.zip`。

依赖：Go 1.22+、python3（打包用）。

## 排障

```sh
sh /data/adb/modules/allin_gateway/bin/ctl.sh status     # 状态、运行身份、版本一致性
sh /data/adb/modules/allin_gateway/bin/ctl.sh selftest   # 健康检查
sh /data/adb/modules/allin_gateway/action.sh             # 打印口令并开面板
tail -n 50 /data/adb/modules/allin_gateway/allin.log     # 守护日志
tail -n 50 /data/adb/modules/allin_gateway/gateway.log   # 网关日志
```

| 现象 | 处理 |
| --- | --- |
| 面板打不开 | 端口被 Chromium 拦（6665-6669 等），「运行」输出会提示，换端口 |
| 状态 running 但未监听 | 看 `gateway.log`，多为端口被占 |
| 调用 401 | 客户端口令与网关不一致，重新复制 |
| 会话类 403 | 换 cURL 模板方式，把浏览器完整请求头一起带上 |
| 网关反复重启 | 看 `allin.log` 的 `[guard]` 行，多为配置端口与实际不符 |

## 验收

真机与本地实测结果见 [docs/VERIFY.md](docs/VERIFY.md)，包含设备环境、安装日志、运行身份、接口探测、启停回归、协议测试，以及明确标注的未验证项。

## 卸载

管理器里卸载即可，会停进程并清运行目录；配置保留在模块 `data/`。

## 许可

MIT
