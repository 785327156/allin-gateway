# 验收记录 · v2.0.0

本文件记录 v2.0.0 在真机与本地环境上的实测结果。凡是未在真机验证的项目，都会明确标注。

## 环境

| 项 | 值 |
| --- | --- |
| 设备 | 25128PNA1C（nezha） |
| Android | 17（SDK 37） |
| 内核 | 6.12.69-android16 |
| 管理器 | BakaSU v4.2.0-rc3 |
| ksud | 4.2.0-rc3-118 (uapi: 6) |
| 安装包 | `allin_gateway_v2.0.0.zip`，2.87 MB |

## 一、安装（真机）

用真机 ksud 安装，命令与输出：

```
$ /data/adb/ksud module install AllIn网关_KSU模块_v2.0.0_20261129.zip
- Module size: 7.42 MB
- Installing to /data/adb/modules_update/allin_gateway
- Extracting module files
- Running module installer
- AllIn 网关 安装中
- 已生成网关口令: 6619****
- 自动选择端口: 7878
- 运行目录: /data/local/tmp/allin_gw（uid 2000）
- 网关只以 shell 权限运行，无 root
- Installation complete
- Module installed successfully!
INSTALL_EXIT=0
```

结果：

- 安装目录文件齐全：`bin/allin-gw`、`bin/ctl.sh`、`service.sh`、`guard.sh`、`watchdog.sh`、`boot-completed.sh`、`action.sh`、`uninstall.sh`、`webroot/`、`webui/`、`config.conf`、`data/config.json`
- 权限：脚本 0755，二进制 0755
- `customize.sh` 已在 `NVBASE/modules_update` 环境下正确找到 `$MODPATH`

> 早前 v1.0.0 曾出现「安装后只剩 `module.prop` + `update` 占位」的失败。原因是包内缺少 `META-INF` 安装入口，且 `customize.sh` 里用了 `abort`。v2.0.0 已补 `META-INF/com/google/android/update-binary`，并把 `abort` 改成 `exit 1` 加 `ui_print`。

## 二、启动与运行身份（真机）

```
$ sh /data/adb/modules_update/allin_gateway/bin/ctl.sh start
{"ok":true,"data":{"state":"started","pid":25712,"port":7878}}
```

进程身份与资源：

```
Uid:     2000 2000 2000 2000
Gid:     2000 2000 2000 2000
VmRSS:   4064 kB
VmSize:  1231624 kB
Threads: 9
```

- 降权生效：UID/GID 均为 2000，不是 root
- 常驻内存 4.0 MB（冷启动后），早期观测 5.4 MB
- 9 个线程（HTTP 服务、控制口、定时任务）

## 三、状态检查（真机）

```
{"ok":true,"data":{
  "state":"running","pid":25712,"port":7878,"listening":true,
  "runUid":"2000","hold":0,"autostart":1,"watchdog":1,"interval":60,
  "authKeyHint":"6619****","version":"2.0.0","versionBin":"2.0.0",
  "versionOk":true,"host":"0.0.0.0","runDir":"/data/local/tmp/allin_gw",
  "gw":{"ok":true,"data":{...}}
}}
```

`versionOk: true` 表示二进制内嵌版本标记与 `module.prop` 一致，用于发现「升级没刷全」。

## 四、面板与接口（真机）

| 请求 | 结果 |
| --- | --- |
| `GET /` | 200 |
| `GET /app.js` | 200 |
| `GET /style.css` | 200 |
| `GET /api/health` | 200（免鉴权） |
| `GET /v1/models` 无口令 | 401 |
| `GET /v1/models` 带口令 | 200 |
| `POST /api/ctl` 带口令 | 200 |

`/api/ctl` 是给浏览器面板用的管理通道，与 unix socket 共用同一套命令派发；`shutdown` / `restart` 这类进程级命令被显式拒绝，只允许经 socket 执行。

## 五、启停对称（真机）

连续执行「启动 → 停止 → 立即启动」，全部通过：

```
{"ok":true,"data":{"state":"started","pid":26396,"port":7878}}
{"ok":true,"data":{"state":"stopped"}}
{"ok":true,"data":{"state":"started","pid":26788,"port":7878}}
```

停止后 `ps -A` 无残留 `allin-gw` 进程。

### 修复过的问题：TIME_WAIT 误判

首次回归时，停止后立刻启动会报「端口 7878 已被其他程序占用」。原因：

```
$ netstat -tln | grep 7878
tcp  0  0 127.0.0.1:46532  127.0.0.1:7878  TIME_WAIT
```

Android 的 `netstat -l` 会把 `TIME_WAIT` 连接也列出来，而旧检测只匹配端口号。

修复：改用 `ss -H -tln` 匹配本地地址列结尾，`netstat` 分支额外要求状态为 `LISTEN`。修复后连续启停正常。

## 六、协议与流式（本地，mock 上游）

以下在没有真实供应商的情况下，用 `test/mock-upstream.js` 起一个模拟 OpenAI / Anthropic 上游验证。

| 项目 | 结果 |
| --- | --- |
| `/v1/models` 聚合（含 `group/<id>`） | 通过 |
| OpenAI 入 → OpenAI 出（非流式） | 通过，usage 正确回填 |
| OpenAI 入 → Anthropic 出 | 通过，`content[].text` 结构正确 |
| Anthropic 入 → OpenAI 出 | 通过，`finish_reason` / `stop_reason` 映射正确 |
| Anthropic 入 → Anthropic 出 | 通过 |
| SSE 流式（双向） | 通过，逐块输出，`[DONE]` 与 `message_stop` 完整 |
| tools / tool_calls 双向映射 | 通过 |
| 图片生成透传 | 通过，body 未被改写 |
| 首个上游 429 自动切换 | 通过，账本记 `switched: true` |
| 错误 Key 返回 401 | 通过，不触发切换 |
| cURL 解析生成模板 | 通过，`model` 被替换为变量 |

## 七、守护与自愈（本地模拟，真机待重启验证）

在本地模拟环境（同架构、同脚本）验证：

- `guard.sh` 检测到网关被杀后，一个周期内自动重拉，日志记录 `[guard] 网关掉线，重拉`
- `watchdog.sh` 单实例锁生效，重复启动时第二个立即退出
- 端口配置变更后，`guard.sh` 检测到并重启到新端口，旧端口释放

> 这一项用的是与真机完全相同的脚本和二进制，但未在真机经历完整开机周期。**重启后的完整生命周期（post-fs-data 启动、boot-completed 补检查、长时间值守）需要重启一次确认。**

## 八、构建可复现（CI）

GitHub Actions `build.yml` 首次运行成功：

```
构建 v2.0.0
编译 linux/arm64
打包完成 18 个文件
大小: 2868 KB
SHA256: d6b338911dc583957d0f77467f373f0a2a63ae9ff921e1a6a6c856dcb1673b44
```

与本地构建（2870 KB）差异来自 Go 编译时间戳，属正常。两次构建的二进制均为静态链接 arm64。

## 九、尚未验证

以下是本次没有覆盖、需要在后续版本补的：

1. **真机开机自启全流程**：`service.sh` 在 post-fs-data 阶段执行、等待 `sys.boot_completed`、`boot-completed.sh` 补检查，需要重启一次观察 `allin.log`。
2. **真实供应商端到端**：所有协议测试都用 mock 上游，没有用真实 OpenAI / Anthropic / DeepSeek 账号跑过完整对话。
3. **网页会话类的 Cookie 注入**：注入逻辑已实现，但没有用真实网页会话验证过。
4. **媒体接口跨协议**：生图与视频只做同构透传，未在真实上游验证过。
5. **降权失败兜底**：没有 busybox 时退化为 root 启动的路径未在真机触发过（本机有 busybox）。
6. **管理器 WebUI 通道**：面板的管理器入口依赖 `ksu.exec` 注入，本次只在浏览器通道验证过页面与接口。

## 复现方式

```sh
# 本地起 mock 上游
node test/mock-upstream.js &

# 构建并解包
./build.sh
mkdir -p /tmp/m && unzip -o dist/allin_gateway_v2.0.0.zip -d /tmp/m

# 造一份测试配置后启动
sh /tmp/m/bin/ctl.sh start
sh /tmp/m/bin/ctl.sh selftest

# 真机安装
adb push dist/allin_gateway_v2.0.0.zip /data/local/tmp/
su -c '/data/adb/ksud module install /data/local/tmp/allin_gateway_v2.0.0.zip'
```


---

## 附：v2.0.1 前端修复（真机复验）

v2.0.0 在真机出现两个面板缺陷，网关本身一直正常（重启后 09:33 自启，UID 2000，端口 7878 监听）。

**缺陷一：浏览器面板误报「已停止」**

`httpCtl()` 已经把响应的 `data` 剥出来返回，但状态判定仍去找 `st.ok`，该字段不存在，永远为 false。修复为：能拿到 `pid` / `port` 即判定运行中。

**缺陷二：管理器 WebUI 停在「加载中…」**

`ksu.exec` 调用挂起后没有超时，Promise 永远 pending，页面卡在加载态。修复：

- 探测 `ksu.exec` / `ksud.exec` / `kernelsu.exec` / `kernel.exec` / `mmrl.exec` 五种接口，记录形态与 arity
- 兼容回调式（`exec(cmd, opts, cb)` / `exec(cmd, cb)`）与 Promise 式，回调返回对象也能解析
- 所有 shell 调用加 8 秒超时，超时后给出明确错误而不是卡死
- 徽标 `title` 与「诊断」页显示当前通道、shell 接口形态，便于定位

**复验结果**

- 直接覆盖模块文件并重启网关，版本显示 `2.0.1`，`versionOk: true`
- `/api/ctl status` 返回 `pid:8505`、`port:7878`、`version:2.0.1`
- `/api/ctl settings.get` 返回 `runAsUid:2000`、`autostart:true`、`watchdog:true`
- 网关内嵌前端与模块目录前端均为修复版（均含 `EXEC_KIND` 探测）
- 浏览器面板状态判定路径已用真实数据验证


---

## 附：v2.0.2 登录中心（真机复验）

新增「登录」页签：

- 预置 DeepSeek、OpenAI、Anthropic、硅基流动、OpenRouter、腾讯混元、MiniMax 七个官网入口，点一下用 `am start` 打开系统浏览器
- 支持自定义登录网址
- 粘贴凭据后自动识别四种格式：API Key、网页 Cookie、cURL 命令、JSON token
- 自动匹配供应商、填好 Base URL 与模型，一键建成供应商
- 新增 `ctl.sh open-url <网址>`，仅接受 http/https

**关于自动获取**：模块没有独立 WebView，读不到系统浏览器的 Cookie 存储，零操作自动抓取做不到通用方案。流程是「打开官网登录 → 复制一次凭据 → 模块自动解析配置」。

**真机复验**

- 版本 `2.0.2`，`versionOk: true`，UID 2000，端口 7878 正常
- 网关内嵌前端含 `renderLogin`
- `open-url https://platform.deepseek.com/` 返回 `{"ok":true}`
- `curl.parse` 实测：正确拆出 URL、鉴权头、请求体，生成 `{{.Model}}` 模板并识别 `deepseek-chat`


---

## 附：v2.0.3 / v2.0.4 管理器 WebUI 适配

v2.0.2 在真机管理器 WebUI 里卡「加载中」，徽标「不可用」。v2.0.3 加入自检后拿到明确报错：

```
shell 返回: Error: Error invoking exec: Java bridge method can't be invoked on a non-injected object
探测到的接口: ksu.exec(arity=0)
```

**根因**：Android WebView 的 JavascriptInterface 必须从注入对象上调用。代码把 `window.ksu.exec` 取成裸函数再调用，丢了 `this`，Java 层拒绝执行。

**修复**：

- 保存注入对象与方法名，用 `window.ksu.exec(...)` 形式调用
- 依次尝试三参数、两参数、一参数三种调用签名
- 进入页面先跑 `echo ALLIN_WEBUI_OK` 自检，失败直接显示接口名与错误，不再卡加载
- 探测范围扩展到 `exec` / `execCmd` / `execSilent` / `shell` / `run` / `command`

**v2.0.4 真机状态**：版本 2.0.4，`versionOk: true`，网关运行中，UID 2000，端口 7878。


---

## 附：v2.0.5 方法名解析修复

v2.0.4 修了 non-injected object 后，真机又报 `TypeError: EXEC_OBJ[EXEC_KIND.split('.')[1]] is not a function`。

**原因**：`EXEC_KIND` 存的是展示用字符串 `ksu.exec(arity=0)`，从中 split 得到的是 `exec(arity=0)`，不是方法名 `exec`。

**修复**：新增 `EXEC_METHOD` 变量，探测到方法时直接保存方法名，调用时用 `EXEC_OBJ[EXEC_METHOD](...)`。

**v2.0.5 真机**：版本 2.0.5，网关运行中，UID 2000，端口 7878。
