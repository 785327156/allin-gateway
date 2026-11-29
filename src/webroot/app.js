/* AllIn 网关 WebUI —— 通过 ksu.exec 调用模块脚本，不依赖任何外部资源 */
(function () {
  'use strict';

  var APP_VERSION = '2.0.5';
  var CTL = null;          // 运行时探测出来的 ctl.sh 路径
  var state = { page: 'overview', status: null, cfg: null, logs: [], usage: null, recent: [] };

  // 不同管理器的 shell 接口形态不一样，逐个探测并记录，便于排障。
  var EXEC_KIND = 'none';
  var EXEC_FN = null;
  var EXEC_OBJ = null;   // 必须从注入对象上调用方法，否则 Java bridge 报 non-injected object
  var EXEC_METHOD = '';  // 方法名单独存，不要从 EXEC_KIND 字符串里解析
  (function detectExec() {
    var cands = [];
    var roots = [
      ['ksu', window.ksu], ['ksud', window.ksud], ['kernelsu', window.kernelsu],
      ['kernel', window.kernel], ['KernelSU', window.KernelSU], ['mmrl', window.mmrl]
    ];
    var methods = ['exec', 'execCmd', 'execSilent', 'shell', 'run', 'command'];
    for (var r = 0; r < roots.length; r++) {
      for (var m = 0; m < methods.length; m++) {
        if (roots[r][1] && typeof roots[r][1][methods[m]] === 'function') {
          cands.push([roots[r][0] + '.' + methods[m], roots[r][1][methods[m]], roots[r][1]]);
        }
      }
    }
    // 全局函数兜底
    for (var g = 0; g < methods.length; g++) {
      if (typeof window[methods[g]] === 'function') cands.push(['window.' + methods[g], window[methods[g]], window]);
    }
    for (var i = 0; i < cands.length; i++) {
      if (typeof cands[i][1] === 'function') {
        EXEC_FN = cands[i][1];
        EXEC_OBJ = cands[i][2];
        EXEC_METHOD = methods[m];
        EXEC_KIND = cands[i][0] + '(arity=' + cands[i][1].length + ')';
        return;
      }
    }
  })();

  // ===== 工具 =====
  function $(id) { return document.getElementById(id); }
  function esc(s) {
    return String(s == null ? '' : s).replace(/[&<>"']/g, function (c) {
      return { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c];
    });
  }
  function toast(msg) {
    var t = $('toast');
    t.textContent = msg; t.classList.add('on');
    clearTimeout(t._tm); t._tm = setTimeout(function () { t.classList.remove('on'); }, 1900);
  }
  function fmtBytes(n) {
    if (!n) return '不限';
    if (n > 1048576) return (n / 1048576).toFixed(1) + ' MB';
    if (n > 1024) return (n / 1024).toFixed(0) + ' KB';
    return n + ' B';
  }

  // ===== 传输层：ksu（管理器 WebUI）与 http（浏览器）双通道 =====
  // 同一份页面两种入口：
  //   file:// + ksu.exec  → 经模块脚本以 root 控制（可启停、改端口）
  //   http://127.0.0.1:端口/#key=口令 → 直接调网关 /api/ctl（浏览器也能开）
  var TRANSPORT = { mode: 'none', key: '' };

  function canShell() { return !!EXEC_FN; }

  function hashKey() {
    var h = (location.hash || '').replace(/^#/, '');
    if (!h) return '';
    var parts = h.split('&');
    for (var i = 0; i < parts.length; i++) {
      var kv = parts[i].split('=');
      if (kv[0] === 'key') return decodeURIComponent(kv[1] || '');
    }
    return '';
  }

  async function initTransport() {
    if (canShell()) { TRANSPORT.mode = 'ksu'; return; }
    if (location.protocol === 'http:' || location.protocol === 'https:') {
      TRANSPORT.mode = 'http';
      TRANSPORT.key = hashKey();
      if (!TRANSPORT.key) {
        try {
          // 本机同名 cookie 不复用；口令只从地址栏 hash 取，避免落到日志里
          TRANSPORT.key = localStorage.getItem('allin_key') || '';
        } catch (e) { }
      }
      return;
    }
    TRANSPORT.mode = 'none';
  }

  function withTimeout(promise, ms, label) {
    var timer = null;
    return Promise.race([
      promise,
      new Promise(function (_, reject) {
        timer = setTimeout(function () { reject(new Error(label + ' 超时（' + (ms / 1000) + '秒），管理器可能没有正确注入 shell 接口')); }, ms);
      })
    ]).then(function (v) { clearTimeout(timer); return v; },
            function (e) { clearTimeout(timer); throw e; });
  }

  async function sh(cmd) {
    if (!EXEC_FN) throw new Error('当前环境没有可用的 shell 接口（检测到：' + EXEC_KIND + '）');
    var p = new Promise(function (resolve, reject) {
      var settled = false;
      function finish(code, out, err) {
        if (settled) return;
        settled = true;
        resolve({ code: code || 0, out: out || '', err: err || '' });
      }
      try {
        // 回调式：exec(cmd, opts, callback) 或 exec(cmd, callback)
        function cb3(code, out, err) {
          if (code && typeof code === 'object') {
            finish(code.errno || code.code || 0, code.stdout || code.out || '', code.stderr || code.err || '');
          } else if (code && typeof code === 'string' && out === undefined) {
            // 部分实现回调只有一个参数：stdout
            finish(0, code, '');
          } else {
            finish(code, out, err);
          }
        }
        // 先按三参数试；BakaSU 等分支可能把 options 省略，回调在第三位也没关系
        try {
          var ret3 = (EXEC_OBJ && EXEC_METHOD)
            ? EXEC_OBJ[EXEC_METHOD](cmd, { cwd: '/' }, cb3)
            : EXEC_FN(cmd, { cwd: '/' }, cb3);
          if (ret3 && typeof ret3.then === 'function') {
            ret3.then(function (v) {
              if (v && typeof v === 'object') finish(v.errno || v.code || 0, v.stdout || v.out || '', v.stderr || v.err || '');
              else finish(0, typeof v === 'string' ? v : String(v), '');
            }, function (e) { finish(1, '', String(e)); });
          } else if (ret3 !== undefined && ret3 !== null) {
            if (typeof ret3 === 'object') finish(ret3.errno || 0, ret3.stdout || ret3.out || '', ret3.stderr || ret3.err || '');
            else finish(0, String(ret3), '');
          }
          return;
        } catch (e3) {
          // 三参数抛错，退回两参数
        }
        try {
          var ret2 = (EXEC_OBJ && EXEC_METHOD)
            ? EXEC_OBJ[EXEC_METHOD](cmd, cb3)
            : EXEC_FN(cmd, cb3);
          if (ret2 && typeof ret2.then === 'function') {
            ret2.then(function (v) {
              if (v && typeof v === 'object') finish(v.errno || v.code || 0, v.stdout || v.out || '', v.stderr || v.err || '');
              else finish(0, typeof v === 'string' ? v : String(v), '');
            }, function (e) { finish(1, '', String(e)); });
          }
          return;
        } catch (e2) { /* 两参数也报错，再退回一参数 */ }
        try {
          var ret1 = (EXEC_OBJ && EXEC_METHOD)
            ? EXEC_OBJ[EXEC_METHOD](cmd)
            : EXEC_FN(cmd);
          if (ret1 && typeof ret1.then === 'function') {
            ret1.then(function (v) {
              if (v && typeof v === 'object') finish(v.errno || v.code || 0, v.stdout || v.out || '', v.stderr || v.err || '');
              else finish(0, typeof v === 'string' ? v : String(v), '');
            }, function (e) { finish(1, '', String(e)); });
          } else if (ret1 !== undefined && ret1 !== null) {
            if (typeof ret1 === 'object') finish(ret1.errno || 0, ret1.stdout || ret1.out || '', ret1.stderr || ret1.err || '');
            else finish(0, String(ret1), '');
          }
          return;
        } catch (e1) { finish(1, '', String(e1)); return; }
      } catch (e) { finish(1, '', String(e)); }
    });
    return withTimeout(p, 8000, 'shell 执行');
  }

  var CTL = null;
  async function findCtl() {
    if (CTL) return CTL;
    var r = await sh('for d in /data/adb/modules/allin_gateway/bin/ctl.sh /data/adb/modules_update/allin_gateway/bin/ctl.sh; do [ -x "$d" ] && echo "$d" && break; done');
    var p = (r.out || '').trim().split('\n')[0];
    if (!p) throw new Error('找不到模块的 ctl.sh，模块可能未正确安装');
    CTL = p;
    return CTL;
  }

  function q(s) { return "'" + String(s).replace(/'/g, "'\\''") + "'"; }

  // --- HTTP 通道 ---
  async function httpCtl(obj) {
    if (!TRANSPORT.key) throw new Error('缺少网关口令：请用 action.sh 打开面板，或在地址后加 #key=口令');
    var r = await fetch('/api/ctl', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'Authorization': 'Bearer ' + TRANSPORT.key },
      body: JSON.stringify(obj)
    });
    if (r.status === 401) throw new Error('网关口令不正确');
    var j = await r.json();
    if (!j || j.ok !== true) throw new Error((j && j.error) || '网关返回异常');
    return j.data;
  }

  // --- ksu 通道 ---
  async function modKsu(cmd) {
    var c = await findCtl();
    var r = await sh(c + ' ' + cmd);
    var out = (r.out || '').trim();
    var i = out.indexOf('{');
    if (i < 0) throw new Error(out || r.err || '脚本无输出');
    try { return JSON.parse(out.slice(i)); } catch (e) { throw new Error('返回不是 JSON: ' + out.slice(0, 160)); }
  }

  // 统一的脚本命令入口，两种通道返回同构的 {ok,data,error}
  async function mod(cmd) {
    if (TRANSPORT.mode === 'ksu') return modKsu(cmd);
    return modHTTP(cmd);
  }

  async function modHTTP(cmd) {
    var m = cmd.match(/^(\w+)\s*(.*)$/);
    var name = m ? m[1] : cmd;
    var arg = m ? m[2].trim() : '';

    if (name === 'status') {
      // httpCtl 返回的已经是响应里的 data，本身没有 ok 字段；
      // 能拿到 pid/port 就说明网关在跑（否则 fetch 根本连不上）。
      var st = null, stErr = '';
      try { st = await httpCtl({ cmd: 'status' }); } catch (e) { stErr = e.message; }
      var se = {}, cf = {}, us = {};
      try { se = await httpCtl({ cmd: 'settings.get' }); } catch (e) { }
      try { cf = await httpCtl({ cmd: 'config.get' }); } catch (e) { }
      try { us = await httpCtl({ cmd: 'usage.summary', days: 1 }); } catch (e) { }
      var running = !!(st && (st.pid || st.port));
      return {
        ok: true, data: {
          state: running ? 'running' : 'stopped',
          pid: (st && st.pid) || 0,
          port: (se.port) || ((st && st.port) || 0),
          listening: running,
          runUid: (se.runAsUid || 2000),
          hold: 0,
          autostart: se.autostart ? 1 : 0,
          watchdog: se.watchdog ? 1 : 0,
          interval: se.interval || 60,
          authKeyHint: (cf.server && cf.server.authKeyHint) || '',
          version: APP_VERSION,
          versionBin: APP_VERSION,
          versionOk: true,
          host: (cf.server && cf.server.host) || '',
          runDir: '（浏览器模式）',
          error: stErr,
          gw: { ok: running, data: Object.assign({}, (st || {}), { today: us.today || null }) }
        }
      };
    }
    if (name === 'service') {
      return { ok: false, error: '启停需要进程权限，请在 KernelSU 管理器的模块 WebUI 里操作' };
    }
    if (name === 'settings') {
      var s2 = await httpCtl({ cmd: 'settings.get' });
      return {
        ok: true, data: {
          AUTOSTART: s2.autostart ? '1' : '0', WATCHDOG: s2.watchdog ? '1' : '0',
          INTERVAL: String(s2.interval || 60), HOLD: '0', PORT: String(s2.port || 0)
        }
      };
    }
    if (name === 'set') {
      var kv = arg.split('=');
      var k = kv[0], v = kv.slice(1).join('=');
      if (k === 'AUTOSTART') { await httpCtl({ cmd: 'settings.set', server: { autostart: v === '1' } }); return { ok: true }; }
      if (k === 'WATCHDOG') { await httpCtl({ cmd: 'settings.set', server: { watchdog: v === '1' } }); return { ok: true }; }
      if (k === 'INTERVAL') { await httpCtl({ cmd: 'settings.set', server: { interval: parseInt(v, 10) || 60 } }); return { ok: true }; }
      return { ok: true };
    }
    if (name === 'port') {
      var pn = parseInt(arg, 10);
      await httpCtl({ cmd: 'server.save', server: { port: pn } });
      return { ok: true, data: { saved: true, needRestart: true } };
    }
    if (name === 'info') {
      return { ok: true, data: { moddir: '', runDir: '', bin: '', port: 0, busybox: '', runAs: 2000 } };
    }
    if (name === 'open') {
      window.open(location.pathname + location.hash, '_blank');
      return { ok: true, data: { url: location.href } };
    }
    if (name === 'open-url') {
      var u = arg.replace(/^['"]|['"]$/g, '');
      window.open(u, '_blank');
      return { ok: true, data: { url: u } };
    }
    throw new Error('该操作只支持管理器 WebUI：' + cmd);
  }

  async function gw(obj) {
    if (TRANSPORT.mode === 'http') return await httpCtl(obj);
    var res = await modKsu('gw ' + q(JSON.stringify(obj)));
    if (!res.ok) throw new Error(res.error || '网关无响应');
    return res.data;
  }

  async function call(cmd, extra) {
    var o = Object.assign({ cmd: cmd }, extra || {});
    return gw(o);
  }

  // ===== 导航 =====
  var PAGES = [
    ['overview', '总览'], ['login', '登录'], ['ingress', '接入'], ['providers', '供应商'],
    ['groups', '路由'], ['usage', '用量'], ['govern', '治理'], ['privacy', '隐私'],
    ['logs', '日志'], ['settings', '设置'], ['diag', '诊断']
  ];

  function renderNav() {
    $('nav').innerHTML = PAGES.map(function (p) {
      return '<button data-p="' + p[0] + '" class="' + (state.page === p[0] ? 'on' : '') + '">' + p[1] + '</button>';
    }).join('');
    $('nav').onclick = function (e) {
      var b = e.target.closest('button[data-p]');
      if (!b) return;
      state.page = b.dataset.p;
      renderNav();
      render();
    };
  }

  function go(page) { state.page = page; renderNav(); render(); }

  // ===== 通用组件 =====
  function kv(k, v, cls) {
    return '<div class="kv"><div class="k">' + esc(k) + '</div><div class="v ' + (cls || '') + '">' + v + '</div></div>';
  }
  function pill(on, text) {
    return '<span class="pill ' + (on ? 'on' : 'off') + '">' + esc(text) + '</span>';
  }

  // ===== 数据刷新 =====
  async function refreshStatus() {
    try {
      state.status = await mod('status');
      var d = state.status.data || {};
      var badge = $('stateBadge');
      var run = d.state === 'running' && d.listening;
      badge.textContent = run ? '运行中' : (d.state === 'running' ? '端口未监听' : '已停止');
      badge.className = 'badge ' + (run ? 'ok' : 'bad');
      $('verText').textContent = 'v' + (d.version || APP_VERSION) + (TRANSPORT.mode === 'http' ? ' · 浏览器' : '');
      if (d.versionOk === false) {
        badge.textContent = '版本不一致';
        badge.className = 'badge bad';
      }
    } catch (e) {
      var b = $('stateBadge');
      if (b) {
        b.textContent = '不可用';
        b.className = 'badge bad';
        b.title = '通道：' + TRANSPORT.mode + ' · shell：' + EXEC_KIND + ' · ' + (e.message || e);
      }
    }
  }

  async function refreshCfg() {
    try { state.cfg = await call('config.get'); } catch (e) { state.cfg = null; }
  }

  // ===== 页面渲染 =====
  async function render() {
    var app = $('app');
    if (TRANSPORT.mode === 'http' && !TRANSPORT.key) {
      app.innerHTML = '<div class="card"><h2>需要网关口令</h2>' +
        '<p class="muted">面板由网关直接提供，需要口令才能管理。口令在模块的「运行」输出里，或配置文件 server.authKey。</p>' +
        '<label class="field"><span>网关口令</span><input id="keyInput" placeholder="粘贴口令"></label>' +
        '<div class="row"><button class="btn primary" id="keyOk">进入</button></div>' +
        '<p class="muted" style="margin-top:10px">也可以在地址后直接带 <code>#key=口令</code>。</p></div>';
      $('keyOk').onclick = function () {
        var v = ($('keyInput').value || '').trim();
        if (!v) { toast('口令不能为空'); return; }
        TRANSPORT.key = v;
        try { localStorage.setItem('allin_key', v); } catch (e) { }
        render();
      };
      return;
    }
    if (TRANSPORT.mode === 'none') {
      app.innerHTML = '<div class="card"><h2>无法连接</h2>' +
        '<p class="muted">当前环境既没有管理器的 shell 接口，也不是从网关地址打开。</p>' +
        '<p class="muted">已探测到的接口：' + esc(EXEC_KIND) + '</p>' +
        '<p class="muted">两种可用方式：<br>1) 在 KernelSU 管理器里打开本模块的 WebUI；<br>' +
        '2) 浏览器访问 <code>http://127.0.0.1:7878/#key=你的口令</code>。</p></div>';
      return;
    }
    if (TRANSPORT.mode === 'ksu') {
      // 先跑一次 echo，确认 shell 通道真的能用，避免页面停在「加载中」
      try {
        var probe = await sh('echo ALLIN_WEBUI_OK');
        if ((probe.out || '').indexOf('ALLIN_WEBUI_OK') < 0) {
          throw new Error('shell 返回：' + ((probe.out || probe.err || '').slice(0, 120)));
        }
      } catch (e) {
        app.innerHTML = '<div class="card"><h2>管理器接口不可用</h2>' +
          '<pre>' + esc(e.message || e) + '</pre>' +
          '<p class="muted" style="margin-top:10px">探测到的接口：' + esc(EXEC_KIND) + '</p>' +
          '<p class="muted">请改用浏览器打开：<code>http://127.0.0.1:7878/#key=口令</code>。功能完全一样。</p>' +
          '<div class="row" style="margin-top:10px"><button class="btn" id="retryProbe">重试</button></div></div>';
        $('retryProbe').onclick = render;
        return;
      }
    }
    app.innerHTML = '<div class="card"><p class="muted">加载中…</p></div>';
    try {
      await refreshStatus();
      if (state.page !== 'logs' && state.page !== 'diag' && state.page !== 'settings') {
        if (!state.cfg) await refreshCfg();
      }
      switch (state.page) {
        case 'overview': return renderOverview(app);
        case 'login': return renderLogin(app);
        case 'ingress': return renderIngress(app);
        case 'providers': return renderProviders(app);
        case 'groups': return renderGroups(app);
        case 'usage': return renderUsage(app);
        case 'govern': return renderGovern(app);
        case 'privacy': return renderPrivacy(app);
        case 'logs': return renderLogs(app);
        case 'settings': return renderSettings(app);
        case 'diag': return renderDiag(app);
        default: go('overview');
      }
    } catch (e) {
      app.innerHTML = '<div class="card"><h2>出错了</h2><pre>' + esc(e.message || e) + '</pre>' +
        '<div class="row" style="margin-top:10px"><button class="btn" id="retryBtn">重试</button></div></div>';
      var rb = $('retryBtn'); if (rb) rb.onclick = render;
    }
  }

  // ---------- 登录中心 ----------
  // 打开供应商官网让用户自己登录；回来后粘贴凭据，自动识别格式并建好供应商。
  var SITES = [
    { key: 'deepseek', name: 'DeepSeek', home: 'https://platform.deepseek.com/', kind: 'openai',
      base: 'https://api.deepseek.com/v1', models: 'deepseek-chat\ndeepseek-reasoner',
      tip: '登录后到 API Keys 页创建 Key，以 sk- 开头' },
    { key: 'openai', name: 'OpenAI', home: 'https://platform.openai.com/', kind: 'openai',
      base: 'https://api.openai.com/v1', models: 'gpt-4o-mini\ngpt-4o',
      tip: '登录后到 API keys 页创建 Key，以 sk- 开头' },
    { key: 'anthropic', name: 'Anthropic', home: 'https://console.anthropic.com/', kind: 'anthropic',
      base: 'https://api.anthropic.com/v1', models: 'claude-sonnet-4-5-20250929',
      tip: '登录后到 API Keys 页创建 Key，以 sk-ant- 开头' },
    { key: 'siliconflow', name: '硅基流动', home: 'https://cloud.siliconflow.cn/', kind: 'openai',
      base: 'https://api.siliconflow.cn/v1', models: '',
      tip: '登录后到 API 密钥页创建 Key' },
    { key: 'openrouter', name: 'OpenRouter', home: 'https://openrouter.ai/', kind: 'openai',
      base: 'https://openrouter.ai/api/v1', models: '',
      tip: '登录后到 Keys 页创建 Key，以 sk-or- 开头' },
    { key: 'hunyuan', name: '腾讯混元', home: 'https://cloud.tencent.com/product/hunyuan', kind: 'openai',
      base: 'https://api.hunyuan.cloud.tencent.com/v1', models: 'hunyuan-turbo',
      tip: '需在腾讯云控制台开通并创建 API Key' },
    { key: 'minimax', name: 'MiniMax', home: 'https://platform.minimaxi.com/', kind: 'openai',
      base: 'https://api.minimaxi.com/v1', models: 'MiniMax-Text-01',
      tip: '登录后到接口密钥页创建 Key' },
    { key: 'custom', name: '自定义网页', home: '', kind: 'openai',
      base: '', models: '', tip: '自己提供网址，用 cURL 方式接入' }
  ];

  async function openExternal(url) {
    if (!url) { toast('这个供应商没有预设网址'); return; }
    try {
      await mod('open-url ' + q(url));
      toast('已打开浏览器');
    } catch (e) {
      // 浏览器模式窗口可能被拦，退回直接跳转
      try { window.open(url, '_blank'); toast('已打开新窗口'); }
      catch (e2) { toast('请在系统浏览器打开：' + url); }
    }
  }

  async function renderLogin(app) {
    var html = '<div class="card"><h2>登录中心</h2>' +
      '<p class="muted">点供应商打开官网登录。登录完成后，把凭据粘到下面的框里，模块会自动识别格式并建好供应商。</p>' +
      '<p class="muted" style="margin-top:6px">纯模块没有独立浏览器，读不到系统浏览器的 Cookie，所以最后一步需要你复制一次。之后所有请求由模块自动带上。</p></div>';

    html += '<div class="card"><h2>1. 打开官网登录</h2><div class="list">';
    SITES.forEach(function (s) {
      html += '<div class="item"><div class="between"><div><div class="t">' + esc(s.name) + '</div>' +
        '<div class="s">' + esc(s.tip) + '</div></div>' +
        '<button class="btn primary" data-site="' + esc(s.key) + '">打开</button></div></div>';
    });
    html += '</div><div class="row" style="margin-top:10px">' +
      '<input id="customUrl" placeholder="也可以粘贴任意登录网址" style="flex:1">' +
      '<button class="btn" id="openCustom">打开</button></div></div>';

    html += '<div class="card"><h2>2. 粘贴凭据</h2>' +
      '<label class="field"><span>支持四种格式：API Key、Cookie、cURL 命令、JSON token</span>' +
      '<textarea id="credText" placeholder="粘贴 api key，或从浏览器复制的 Cookie，或 F12 复制的 cURL"></textarea></label>' +
      '<label class="field"><span>归属供应商（帮模块匹配 Base URL 和模型，可先留空）</span><select id="credSite">' +
      '<option value="">自动识别</option>' +
      SITES.map(function (s) { return '<option value="' + esc(s.key) + '">' + esc(s.name) + '</option>'; }).join('') +
      '</select></label>' +
      '<div class="row"><button class="btn primary" id="credParse">识别并预览</button></div>' +
      '<div id="credResult" class="hide"></div></div>';

    app.innerHTML = html;

    app.querySelectorAll('[data-site]').forEach(function (b) {
      b.onclick = function () {
        var s = SITES.find(function (x) { return x.key === b.dataset.site; });
        if (s && s.home) openExternal(s.home);
        else if (s) {
          toast('自定义网址已选中，请在上方输入');
          $('credSite').value = 'custom';
          $('credText').focus();
        }
      };
    });
    $('openCustom').onclick = function () {
      var u = $('customUrl').value.trim();
      if (u && !/^https?:\/\//.test(u)) u = 'https://' + u;
      openExternal(u);
    };
    $('credParse').onclick = function () { previewCredential(); };
  }

  async function previewCredential() {
    var text = ($('credText').value || '').trim();
    var siteKey = $('credSite').value;
    var box = $('credResult');
    box.classList.remove('hide');
    if (!text) { box.innerHTML = '<p class="muted">先粘贴凭据</p>'; return; }
    box.innerHTML = '<p class="muted">识别中…</p>';

    var kind = '', info = {}, site = SITES.find(function (x) { return x.key === siteKey; });

    try {
      if (/^curl\b/i.test(text)) {
        var r = await call('curl.parse', { text: text });
        kind = 'cURL 模板';
        info = { parsed: r.parsed, template: r.template };
        if (!site && r.parsed && r.parsed.host) {
          site = SITES.find(function (x) { return r.parsed.host.indexOf(x.base.split('/')[2]) >= 0; });
        }
      } else if (/^[A-Za-z0-9_\-]+\s*=/.test(text) && text.indexOf(';') >= 0) {
        kind = '网页会话 Cookie';
        info = { cookie: text };
      } else if (/^sk-/.test(text) || /^[A-Za-z0-9._\-]{24,}$/.test(text)) {
        kind = 'API Key';
        info = { key: text };
        if (!site) {
          if (/^sk-ant-/.test(text)) site = SITES.find(function (x) { return x.key === 'anthropic'; });
          else if (/^sk-or-/.test(text)) site = SITES.find(function (x) { return x.key === 'openrouter'; });
        }
      } else {
        try {
          var j = JSON.parse(text);
          kind = 'JSON 凭据';
          info = { json: j };
        } catch (e) {
          kind = '原始文本';
          info = { raw: text.slice(0, 200) };
        }
      }
    } catch (e) {
      box.innerHTML = '<pre>' + esc(e.message || e) + '</pre>';
      return;
    }

    var name = site ? site.name : '自定义供应商';
    var baseURL = site ? site.base : (info.parsed && info.parsed.host ? info.parsed.host : '');
    var sessionType = kind === '网页会话 Cookie' ? 'cookie' : 'bearer';
    var summary = '识别为：' + esc(kind) + '\n' +
      '归属：' + esc(name) + '\n' +
      'Base URL：' + esc(baseURL || '（需手动填）') + '\n' +
      '会话方式：' + esc(sessionType);

    box.innerHTML = '<pre>' + esc(summary) + '</pre>' +
      '<div class="row" style="margin-top:10px">' +
      '<button class="btn primary" id="credCreate">创建供应商</button>' +
      '<button class="btn" id="credEdit">手动修改</button></div>';

    $('credCreate').onclick = async function () {
      var id = 'p' + Math.random().toString(36).slice(2, 8);
      var account = {
        id: 'a' + Math.random().toString(36).slice(2, 8),
        name: '登录账号', enabled: true, weight: 1
      };
      if (info.key) account.apiKey = info.key;
      if (info.cookie) account.cookie = info.cookie;
      var payload = {
        id: id, name: name, kind: site ? site.kind : 'openai',
        baseURL: baseURL, models: site ? site.models.split('\n').filter(Boolean) : [],
        enabled: true, weight: 1, cooldownSec: 60,
        sessionType: sessionType, accounts: [account],
        template: info.template || null
      };
      try {
        await call('provider.save', { provider: payload });
        toast('已创建 ' + name);
        state.cfg = null;
        go('providers');
      } catch (e) { toast(e.message); }
    };
    $('credEdit').onclick = function () { go('providers'); };
  }

  function runLabel(uid) {
    var u = String(uid == null ? '' : uid);
    if (u === '2000') return 'shell（已降权）';
    if (u === '0') return 'root（兜底）';
    if (u === '-') return '未知';
    return esc(u);
  }

  // ---------- 总览 ----------
  async function renderOverview(app) {
    var d = state.status.data || {};
    var gws = (d.gw && d.gw.ok === true) ? d.gw.data : null;
    var today = gws && gws.today ? gws.today : null;
    var recent = [];
    try { recent = await call('usage.recent', { n: 4 }); } catch (e) { }
    var html = '';
    html += '<div class="card"><div class="between"><h2>网关状态</h2><span class="muted">' +
      (d.state === 'running' ? 'PID ' + esc(d.pid) : '未运行') + '</span></div>';
    html += '<div class="grid">' +
      kv('监听端口', esc(d.port)) +
      kv('运行身份', runLabel(d.runUid)) +
      kv('端口状态', d.listening ? '<span style="color:var(--ok)">已监听</span>' : '<span style="color:var(--bad)">未监听</span>') +
      kv('供应商', gws ? gws.providers : '-') +
      kv('路由组', gws ? gws.groups : '-') +
      kv('今日请求', today ? today.requests : 0) +
      kv('今日 Token', today ? (today.prompt + today.completion) : 0) +
      '</div>';
    if (TRANSPORT.mode === 'ksu') {
      html += '<div class="row" style="margin-top:12px">' +
        '<button class="btn ok" id="btnStart">启动</button>' +
        '<button class="btn bad" id="btnStop">停止</button>' +
        '<button class="btn" id="btnRestart">重启</button>' +
        '<button class="btn" id="btnReload">重载配置</button>' +
        '<button class="btn primary" id="btnOpen">浏览器打开</button>' +
        '</div>';
    } else {
      html += '<div class="row" style="margin-top:12px">' +
        '<button class="btn primary" id="btnReload">重载配置</button>' +
        '</div>' +
        '<p class="muted" style="margin-top:8px">浏览器模式下不能启停进程；改端口后守护会在 1 分钟内自动重启到新端口。</p>';
    }
    html += '</div>';

    if (recent && recent.length) {
      html += '<div class="card"><h2>最近请求</h2><table><tr><th>时间</th><th>协议</th><th>模型</th><th>状态</th><th>Token</th></tr>';
      recent.forEach(function (e) {
        var ok = e.status === 200 && !e.err;
        html += '<tr><td>' + esc((e.t || '').slice(11, 19)) + '</td><td>' + esc(e.ingress) +
          '</td><td class="w">' + esc(e.model) + '</td><td style="color:' + (ok ? 'var(--ok)' : 'var(--bad)') + '">' +
          esc(e.status) + '</td><td>' + (e.pt || 0) + '/' + (e.ct || 0) + '</td></tr>';
      });
      html += '</table></div>';
    }
    app.innerHTML = html;

    if ($('btnStart')) $('btnStart').onclick = function () { act('service start', '已启动'); };
    if ($('btnStop')) $('btnStop').onclick = function () { act('service stop', '已停止'); };
    if ($('btnRestart')) $('btnRestart').onclick = function () { act('service restart', '已重启'); };
    if ($('btnOpen')) $('btnOpen').onclick = async function () {
      try {
        var r = await mod('open');
        toast('已打开 ' + ((r.data && r.data.url) || '浏览器'));
      } catch (e) { toast(e.message); }
    };
    $('btnReload').onclick = async function () {
      try { await call('reload'); toast('配置已重载'); render(); } catch (e) { toast(e.message); }
    };

  }

  async function act(cmd, okMsg) {
    try {
      var r = await mod(cmd);
      if (r && r.ok === false) throw new Error(r.error || '失败');
      toast(okMsg);
      setTimeout(render, 700);
    } catch (e) { toast(e.message); }
  }

  // ---------- 接入 ----------
  async function renderIngress(app) {
    var d = state.status.data || {};
    var port = d.port || 3425;
    var key = '';
    try { key = (await call('authKey.get')).authKey; } catch (e) { }
    var lan = '';
    try {
      var r = await sh("ip -4 addr show 2>/dev/null | grep -o 'inet [0-9.]*/' | grep -v '127.0.0.1' | head -n 1");
      var m = (r.out || '').match(/inet ([0-9.]+)/);
      if (m) lan = m[1];
    } catch (e) { }
    var local = 'http://127.0.0.1:' + port + '/v1';
    var lanURL = lan ? 'http://' + lan + ':' + port + '/v1' : '（未检测到局域网地址）';
    app.innerHTML =
      '<div class="card"><h2>本机</h2><div class="kv"><div class="k">OpenAI 兼容 Base URL</div><div class="v">' + esc(local) + '</div></div>' +
      '<div class="row" style="margin-top:10px"><button class="btn" id="cpLocal">复制本机地址</button></div></div>' +
      '<div class="card"><h2>局域网</h2><div class="kv"><div class="k">同一 WiFi 设备可用</div><div class="v">' + esc(lanURL) + '</div></div>' +
      '<div class="row" style="margin-top:10px"><button class="btn" id="cpLan">复制局域网地址</button></div></div>' +
      '<div class="card"><h2>网关口令</h2><div class="kv"><div class="k">Authorization: Bearer &lt;口令&gt; / x-api-key</div>' +
      '<div class="v" id="keyText">' + (key ? '••••••••' : '未设置') + '</div></div>' +
      '<div class="row" style="margin-top:10px">' +
      '<button class="btn" id="showKey">显示</button>' +
      '<button class="btn" id="cpKey">复制</button>' +
      '<button class="btn" id="newKey">重置口令</button></div>' +
      '<p class="muted" style="margin-top:8px">重置后所有客户端需要同步更新口令。</p></div>' +
      '<div class="card"><h2>curl 验证</h2><pre>BASE_URL="' + esc(local) + '"\n' +
      'curl -sS "$BASE_URL/models" \\\n  -H "Authorization: Bearer ' + esc(key) + '"\n\n' +
      'curl -sS "$BASE_URL/chat/completions" \\\n  -H "Authorization: Bearer ' + esc(key) + '" \\\n' +
      '  -H "Content-Type: application/json" \\\n' +
      '  -d \'{"model":"供应商ID/模型","messages":[{"role":"user","content":"你好"}]}\'</pre></div>';
    var shown = false;
    $('cpLocal').onclick = function () { copy(local); };
    $('cpLan').onclick = function () { if (lan) copy(lanURL); else toast('没有局域网地址'); };
    $('showKey').onclick = function () {
      shown = !shown;
      $('keyText').textContent = shown ? key : '••••••••';
      $('showKey').textContent = shown ? '隐藏' : '显示';
    };
    $('cpKey').onclick = function () { copy(key); };
    $('newKey').onclick = async function () {
      if (!confirm('重置后旧口令立即失效，继续？')) return;
      try {
        var r = await call('authKey.set', { key: '' });
        toast('新口令：' + r.authKey);
        render();
      } catch (e) { toast(e.message); }
    };
  }

  function copy(text) {
    if (!text) { toast('没有内容可复制'); return; }
    try {
      var ta = document.createElement('textarea');
      ta.value = text; ta.style.position = 'fixed'; ta.style.opacity = '0';
      document.body.appendChild(ta); ta.select();
      var ok = document.execCommand('copy');
      document.body.removeChild(ta);
      toast(ok ? '已复制' : '复制失败，请长按选择');
    } catch (e) { toast('复制失败'); }
  }
  // ---------- 供应商 ----------
  async function renderProviders(app) {
    await refreshCfg();
    var cfg = state.cfg || {};
    var provs = cfg.providers || [];
    var html = '<div class="card"><div class="between"><h2>供应商（' + provs.length + '）</h2>' +
      '<button class="btn primary" id="addProv">新增</button></div>';
    if (!provs.length) {
      html += '<p class="muted">还没有供应商。可以在浏览器复制一段 cURL 粘贴进来，自动生成配置。</p>';
    } else {
      html += '<div class="list" style="margin-top:10px">';
      provs.forEach(function (p) {
        var accs = p.accounts || [];
        var enabled = accs.filter(function (a) { return a.enabled; }).length;
        html += '<div class="item"><div class="between"><div><div class="t">' + esc(p.name) + ' ' +
          pill(p.enabled, p.enabled ? '启用' : '停用') + '</div>' +
          '<div class="s">' + esc(p.id) + ' · ' + esc(p.kind) + ' · ' + esc(p.baseURL) + '</div>' +
          '<div class="s">模型 ' + (p.models || []).length + ' · 账号 ' + enabled + '/' + accs.length +
          (p.sessionType !== 'bearer' ? ' · ' + esc(p.sessionType) : '') + '</div></div></div>' +
          '<div class="row" style="margin-top:9px">' +
          '<button class="btn" data-edit="' + esc(p.id) + '">编辑</button>' +
          '<button class="btn" data-test="' + esc(p.id) + '">测试</button>' +
          '<button class="btn" data-fetch="' + esc(p.id) + '">拉模型</button>' +
          '<button class="btn bad" data-del="' + esc(p.id) + '">删除</button>' +
          '</div></div>';
      });
      html += '</div>';
    }
    html += '</div><div id="editor"></div>';
    app.innerHTML = html;

    $('addProv').onclick = function () { editProvider(null); };
    app.querySelectorAll('[data-edit]').forEach(function (b) {
      b.onclick = function () { editProvider(provs.find(function (x) { return x.id === b.dataset.edit; })); };
    });
    app.querySelectorAll('[data-del]').forEach(function (b) {
      b.onclick = async function () {
        if (!confirm('删除供应商 ' + b.dataset.del + ' 及其路由成员？')) return;
        try { await call('provider.delete', { id: b.dataset.del }); toast('已删除'); state.cfg = null; render(); }
        catch (e) { toast(e.message); }
      };
    });
    app.querySelectorAll('[data-test]').forEach(function (b) {
      b.onclick = async function () {
        b.textContent = '测试中…';
        try {
          var r = await call('provider.test', { id: b.dataset.test });
          toast((r.ok ? '连通 ' : '失败 ') + r.status + ' · ' + r.ms + 'ms');
        } catch (e) { toast(e.message); }
        b.textContent = '测试';
      };
    });
    app.querySelectorAll('[data-fetch]').forEach(function (b) {
      b.onclick = async function () {
        b.textContent = '拉取中…';
        try {
          var r = await call('provider.fetchModels', { id: b.dataset.fetch });
          toast('拿到 ' + r.count + ' 个模型');
          if (r.models && r.models.length) {
            var p = provs.find(function (x) { return x.id === b.dataset.fetch; });
            if (p) { p.models = r.models; editProvider(p); }
          }
        } catch (e) { toast(e.message); }
        b.textContent = '拉模型';
      };
    });
  }

  function editProvider(p) {
    var isNew = !p;
    p = p || { id: '', name: '', kind: 'openai', baseURL: '', models: [], enabled: true, weight: 1, cooldownSec: 60, sessionType: 'bearer', accounts: [], template: null, defaultHeaders: {}, probePath: '' };
    var box = $('editor');
    var accHTML = function (a, i) {
      return '<div class="item acc" data-i="' + i + '"><div class="grid">' +
        '<label class="field"><span>账号名称</span><input class="ac-name" value="' + esc(a.name) + '"></label>' +
        '<label class="field"><span>权重</span><input class="ac-weight" type="number" min="1" value="' + (a.weight || 1) + '"></label>' +
        '</div><label class="field"><span>API Key / Token（留空则保留原值）</span><input class="ac-key" placeholder="' + esc(a.keyHint || '') + '"></label>' +
        '<label class="field"><span>Cookie（网页会话类填写，留空保留）</span><textarea class="ac-cookie" placeholder="' + (a.hasCookie ? '已保存，留空保留' : '从浏览器复制 Cookie 头') + '"></textarea></label>' +
        '<div class="row"><button class="btn ok ac-save">保存账号</button><button class="btn bad ac-del">删除账号</button></div></div>';
    };
    var accs = (p.accounts || []).map(accHTML).join('');
    box.innerHTML = '<div class="card"><div class="between"><h2>' + (isNew ? '新增供应商' : '编辑 ' + esc(p.name)) + '</h2>' +
      '<button class="btn" id="cancelEdit">关闭</button></div>' +
      '<label class="field"><span>名称</span><input id="f-name" value="' + esc(p.name) + '"></label>' +
      '<label class="field"><span>类型</span><select id="f-kind">' +
      ['openai', 'anthropic', 'custom'].map(function (k) {
        return '<option value="' + k + '"' + (p.kind === k ? ' selected' : '') + '>' + k + '</option>';
      }).join('') + '</select></label>' +
      '<label class="field"><span>Base URL（例如 https://api.openai.com/v1）</span><input id="f-base" value="' + esc(p.baseURL) + '"></label>' +
      '<label class="field"><span>模型（逗号或换行分隔）</span><textarea id="f-models">' + esc((p.models || []).join('\n')) + '</textarea></label>' +
      '<div class="grid">' +
      '<label class="field"><span>会话方式</span><select id="f-session">' +
      ['bearer', 'cookie', 'none'].map(function (k) {
        return '<option value="' + k + '"' + (p.sessionType === k ? ' selected' : '') + '>' + k + '</option>';
      }).join('') + '</select></label>' +
      '<label class="field"><span>冷却秒数</span><input id="f-cool" type="number" value="' + (p.cooldownSec || 60) + '"></label>' +
      '</div>' +
      '<div class="row"><button class="btn" id="f-enabled">' + (p.enabled ? '当前：启用' : '当前：停用') + '</button></div>' +
      '<h3>账号</h3><div class="list" id="accList">' + (accs || '<p class="muted">还没有账号</p>') + '</div>' +
      '<div class="row" style="margin-top:8px"><button class="btn" id="addAcc">添加账号</button></div>' +
      '<h3>自定义模板（类型 custom 时使用）</h3>' +
      '<label class="field"><span>请求 URL</span><input id="t-url" value="' + esc(p.template ? p.template.url : '') + '"></label>' +
      '<label class="field"><span>请求体模板（支持 {{.Model}} {{.Messages}} {{.Prompt}} {{.Stream}}）</span><textarea id="t-body">' + esc(p.template ? p.template.body : '') + '</textarea></label>' +
      '<label class="field"><span>响应取值路径（JSONPath，点号分隔）</span><input id="t-resp" value="' + esc(p.template ? p.template.responsePath : 'choices.0.message.content') + '"></label>' +
      '<label class="field"><span>流式增量路径</span><input id="t-stream" value="' + esc(p.template ? p.template.streamPath : 'choices.0.delta.content') + '"></label>' +
      '<h3>从 cURL 生成</h3><label class="field"><span>浏览器 F12 → 复制为 cURL → 粘贴到这里</span><textarea id="curlText" placeholder="curl \'https://...\' -H \'...\' --data-raw \'{...}\'"></textarea></label>' +
      '<div class="row"><button class="btn" id="parseCurl">解析并填充</button></div>' +
      '<div class="row" style="margin-top:12px"><button class="btn primary" id="saveProv">保存供应商</button></div></div>';

    var cur = JSON.parse(JSON.stringify(p));
    var tmpEnabled = !!p.enabled;
    $('f-enabled').onclick = function () {
      tmpEnabled = !tmpEnabled;
      this.textContent = tmpEnabled ? '当前：启用' : '当前：停用';
    };
    $('cancelEdit').onclick = function () { box.innerHTML = ''; };

    var bindAcc = function () {
      box.querySelectorAll('.acc').forEach(function (node) {
        var i = parseInt(node.dataset.i, 10);
        node.querySelector('.ac-save').onclick = async function () {
          var a = cur.accounts[i] || {};
          a.name = node.querySelector('.ac-name').value.trim() || ('账号' + (i + 1));
          a.weight = parseInt(node.querySelector('.ac-weight').value, 10) || 1;
          a.enabled = true;
          var k = node.querySelector('.ac-key').value.trim();
          var c = node.querySelector('.ac-cookie').value.trim();
          if (k) a.apiKey = k;
          if (c) a.cookie = c;
          if (!a.id) a.id = 'a' + Math.random().toString(36).slice(2, 8);
          cur.accounts[i] = a;
          toast('账号已写入表单，记得保存供应商');
        };
        node.querySelector('.ac-del').onclick = function () {
          if (!confirm('删除该账号？')) return;
          delete cur.accounts[i];
          cur.accounts.splice(i, 1);
          editProvider(cur);
        };
      });
    };
    bindAcc();

    $('addAcc').onclick = function () {
      cur.accounts = cur.accounts || [];
      cur.accounts.push({ name: '', weight: 1, enabled: true });
      editProvider(cur);
    };

    $('parseCurl').onclick = async function () {
      var txt = $('curlText').value.trim();
      if (!txt) { toast('先粘贴 cURL'); return; }
      try {
        var r = await call('curl.parse', { text: txt });
        var t = r.template, pr = r.parsed;
        $('t-url').value = t.url;
        $('t-body').value = t.body || '';
        $('t-resp').value = t.responsePath || '';
        $('t-stream').value = t.streamPath || '';
        if (!$('f-base').value) $('f-base').value = pr.host;
        if (pr.model && !$('f-models').value) $('f-models').value = pr.model;
        $('f-kind').value = 'custom';
        if (pr.headers && pr.headers.Cookie) {
          cur.accounts = cur.accounts || [];
          cur.accounts.push({ name: '网页会话', weight: 1, enabled: true, cookie: pr.headers.Cookie });
        }
        toast('已解析，补上 Key/Cookie 后保存');
      } catch (e) { toast(e.message); }
    };

    $('saveProv').onclick = async function () {
      var models = $('f-models').value.split(/[,\n]/).map(function (s) { return s.trim(); }).filter(Boolean);
      var tpl = null;
      if ($('f-kind').value === 'custom') {
        tpl = {
          url: $('t-url').value.trim(), method: 'POST', headers: { 'content-type': 'application/json' },
          body: $('t-body').value, responsePath: $('t-resp').value.trim(),
          streamPath: $('t-stream').value.trim(),
          promptTokensPath: 'usage.prompt_tokens', completionTokensPath: 'usage.completion_tokens'
        };
      }
      var payload = {
        id: cur.id || ('p' + Math.random().toString(36).slice(2, 8)),
        name: $('f-name').value.trim() || '未命名',
        kind: $('f-kind').value, baseURL: $('f-base').value.trim(),
        models: models, enabled: tmpEnabled,
        weight: cur.weight || 1, cooldownSec: parseInt($('f-cool').value, 10) || 60,
        sessionType: $('f-session').value,
        accounts: (cur.accounts || []).map(function (a, i) {
          return {
            id: a.id || ('a' + Math.random().toString(36).slice(2, 8)),
            name: a.name || ('账号' + (i + 1)), weight: a.weight || 1, enabled: a.enabled !== false,
            apiKey: a.apiKey || '', cookie: a.cookie || '', headers: a.headers || null
          };
        }),
        template: tpl, defaultHeaders: cur.defaultHeaders || null, probePath: ''
      };
      try {
        await call('provider.save', { provider: payload });
        toast('已保存');
        state.cfg = null;
        render();
      } catch (e) { toast(e.message); }
    };
  }

  // ---------- 路由组 ----------
  async function renderGroups(app) {
    await refreshCfg();
    var cfg = state.cfg || {};
    var groups = cfg.groups || [];
    var provs = cfg.providers || [];
    var html = '<div class="card"><div class="between"><h2>路由组（' + groups.length + '）</h2>' +
      '<button class="btn primary" id="addGroup">新增</button></div>' +
      '<p class="muted">客户端用 <code>group/组ID</code> 作为 model 调用。</p>';
    if (groups.length) {
      html += '<div class="list" style="margin-top:10px">';
      groups.forEach(function (g) {
        html += '<div class="item"><div class="between"><div><div class="t">' + esc(g.name) + ' ' +
          pill(g.enabled, g.enabled ? '启用' : '停用') + ' <span class="pill">' + esc(g.mode) + '</span></div>' +
          '<div class="s">group/' + esc(g.id) + ' · ' + (g.members || []).length + ' 个成员</div>' +
          '<div class="s">' + (g.members || []).map(function (m) { return esc(m.provider + '/' + m.model); }).join('、') + '</div></div></div>' +
          '<div class="row" style="margin-top:9px"><button class="btn" data-gedit="' + esc(g.id) + '">编辑</button>' +
          '<button class="btn bad" data-gdel="' + esc(g.id) + '">删除</button></div></div>';
      });
      html += '</div>';
    }
    html += '</div><div id="geditor"></div>';
    app.innerHTML = html;
    $('addGroup').onclick = function () { editGroup(null, provs); };
    app.querySelectorAll('[data-gedit]').forEach(function (b) {
      b.onclick = function () { editGroup(groups.find(function (x) { return x.id === b.dataset.gedit; }), provs); };
    });
    app.querySelectorAll('[data-gdel]').forEach(function (b) {
      b.onclick = async function () {
        if (!confirm('删除该路由组？')) return;
        try { await call('group.delete', { id: b.dataset.gdel }); toast('已删除'); state.cfg = null; render(); }
        catch (e) { toast(e.message); }
      };
    });
  }

  function editGroup(g, provs) {
    var isNew = !g;
    g = g || { id: '', name: '', mode: 'failover', enabled: true, members: [] };
    var box = $('geditor');
    var opts = provs.map(function (p) { return '<option value="' + esc(p.id) + '">' + esc(p.name) + '</option>'; }).join('');
    var members = (g.members || []).map(function (m, i) {
      return '<div class="row mem" data-i="' + i + '" style="margin-bottom:8px">' +
        '<select class="m-prov" style="flex:1">' + opts + '</select>' +
        '<input class="m-model" style="flex:1" value="' + esc(m.model) + '" placeholder="模型">' +
        '<button class="btn bad m-del">删</button></div>';
    }).join('');
    box.innerHTML = '<div class="card"><div class="between"><h2>' + (isNew ? '新增路由组' : '编辑路由组') + '</h2>' +
      '<button class="btn" id="cancelG">关闭</button></div>' +
      '<label class="field"><span>名称</span><input id="g-name" value="' + esc(g.name) + '"></label>' +
      '<label class="field"><span>策略</span><select id="g-mode">' +
      [['failover', '顺序主备'], ['roundrobin', '轮询'], ['least', '低负载优先']].map(function (m) {
        return '<option value="' + m[0] + '"' + (g.mode === m[0] ? ' selected' : '') + '>' + m[1] + '</option>';
      }).join('') + '</select></label>' +
      '<h3>成员</h3><div id="memList">' + (members || '<p class="muted">还没有成员</p>') + '</div>' +
      '<div class="row" style="margin-top:8px"><button class="btn" id="addMem">添加成员</button></div>' +
      '<div class="row" style="margin-top:12px"><button class="btn primary" id="saveGroup">保存</button></div></div>';

    box.querySelectorAll('.mem').forEach(function (node) {
      var i = parseInt(node.dataset.i, 10);
      if (g.members[i]) node.querySelector('.m-prov').value = g.members[i].provider;
      node.querySelector('.m-del').onclick = function () { g.members.splice(i, 1); editGroup(g, provs); };
    });
    $('cancelG').onclick = function () { box.innerHTML = ''; };
    $('addMem').onclick = function () {
      g.members = g.members || [];
      g.members.push({ provider: provs[0] ? provs[0].id : '', model: provs[0] && provs[0].models ? provs[0].models[0] : '' });
      editGroup(g, provs);
    };
    $('saveGroup').onclick = async function () {
      var members = [];
      box.querySelectorAll('.mem').forEach(function (node) {
        members.push({ provider: node.querySelector('.m-prov').value, model: node.querySelector('.m-model').value.trim() });
      });
      var payload = {
        id: g.id || ('g' + Math.random().toString(36).slice(2, 7)),
        name: $('g-name').value.trim() || '未命名组',
        mode: $('g-mode').value, enabled: true, members: members
      };
      try {
        await call('group.save', { group: payload });
        toast('已保存'); state.cfg = null; render();
      } catch (e) { toast(e.message); }
    };
  }

  // ---------- 用量 ----------
  async function renderUsage(app) {
    var sum = { days: [], total: { requests: 0, prompt: 0, completion: 0 }, today: {} };
    var recent = [];
    try { sum = await call('usage.summary', { days: 7 }); } catch (e) { }
    try { recent = await call('usage.recent', { n: 100 }); } catch (e) { }
    var days = sum.days || [];
    var max = Math.max.apply(null, days.map(function (d) { return d.requests; }).concat([1]));
    var bars = days.map(function (d) {
      return '<div class="bar" style="height:' + Math.max(2, Math.round(d.requests / max * 100)) + '%">' +
        (d.requests ? '<span>' + d.requests + '</span>' : '') + '</div>';
    }).join('');
    var xs = days.map(function (d) { return '<div>' + d.day.slice(5) + '</div>'; }).join('');
    var t = sum.total || {};
    var html = '<div class="card"><h2>近 7 日</h2><div class="grid">' +
      kv('请求', t.requests || 0) + kv('输入 Token', t.prompt || 0) +
      kv('输出 Token', t.completion || 0) + kv('失败', t.failures || 0) + '</div>' +
      '<div class="chart">' + bars + '</div><div class="chart-x">' + xs + '</div></div>';
    html += '<div class="card"><div class="between"><h2>请求明细（最近 100 条）</h2>' +
      '<button class="btn" id="csvBtn">导出 CSV</button></div>';
    if (recent.length) {
      html += '<div style="overflow:auto"><table><tr><th>时间</th><th>协议</th><th>供应商</th><th>模型</th><th>状态</th><th>Token</th><th>耗时</th></tr>';
      recent.forEach(function (e) {
        var ok = e.status === 200 && !e.err;
        html += '<tr><td>' + esc((e.t || '').slice(5, 16).replace('T', ' ')) + '</td><td>' + esc(e.ingress) +
          '</td><td>' + esc(e.provider) + '</td><td class="w">' + esc(e.model) + '</td>' +
          '<td style="color:' + (ok ? 'var(--ok)' : 'var(--bad)') + '">' + esc(e.status) + (e.switched ? '↷' : '') + '</td>' +
          '<td>' + (e.pt || 0) + '/' + (e.ct || 0) + '</td><td>' + (e.durMs || 0) + 'ms</td></tr>';
      });
      html += '</table></div>';
    } else {
      html += '<p class="muted">还没有请求记录。</p>';
    }
    html += '</div><div class="card hide" id="csvBox"><h2>CSV</h2><pre id="csvPre"></pre></div>';
    app.innerHTML = html;
    $('csvBtn').onclick = async function () {
      try {
        var r = await call('usage.csv');
        $('csvBox').classList.remove('hide');
        $('csvPre').textContent = r.csv || '';
        copy(r.csv || '');
      } catch (e) { toast(e.message); }
    };
  }

  // ---------- 治理 ----------
  async function renderGovern(app) {
    await refreshCfg();
    var s = (state.cfg && state.cfg.server) || {};
    app.innerHTML = '<div class="card"><h2>网关治理</h2>' +
      '<label class="field"><span>请求体上限（字节，0 = 不限）</span><input id="g-body" type="number" value="' + (s.maxBodyBytes || 0) + '"></label>' +
      '<div class="grid">' +
      '<label class="field"><span>总超时（秒）</span><input id="g-timeout" type="number" value="' + (s.requestTimeoutSec || 120) + '"></label>' +
      '<label class="field"><span>连接超时（秒）</span><input id="g-conn" type="number" value="' + (s.connectTimeoutSec || 30) + '"></label>' +
      '<label class="field"><span>并发上限</span><input id="g-conc" type="number" value="' + (s.maxConcurrent || 64) + '"></label>' +
      '<label class="field"><span>每分钟限流（0 = 不限）</span><input id="g-rate" type="number" value="' + (s.rateLimitPerMin || 0) + '"></label>' +
      '<label class="field"><span>账本保留天数</span><input id="g-keep" type="number" value="' + (s.ledgerKeepDays || 30) + '"></label>' +
      '</div><div class="row"><button class="btn primary" id="saveGovern">保存</button></div></div>';
    $('saveGovern').onclick = async function () {
      var server = Object.assign({}, s, {
        maxBodyBytes: parseInt($('g-body').value, 10) || 0,
        requestTimeoutSec: parseInt($('g-timeout').value, 10) || 120,
        connectTimeoutSec: parseInt($('g-conn').value, 10) || 30,
        maxConcurrent: parseInt($('g-conc').value, 10) || 64,
        rateLimitPerMin: parseInt($('g-rate').value, 10) || 0,
        ledgerKeepDays: parseInt($('g-keep').value, 10) || 30
      });
      delete server.authKeyHint;
      try {
        var r = await call('server.save', { server: server });
        toast(r.needRestart ? '已保存，端口类改动需重启网关' : '已保存');
        state.cfg = null;
      } catch (e) { toast(e.message); }
    };
  }

  // ---------- 隐私 ----------
  async function renderPrivacy(app) {
    await refreshCfg();
    var p = (state.cfg && state.cfg.privacy) || { enabled: true, maskKeys: true, maskEmails: true, maskPhones: true, patterns: [] };
    app.innerHTML = '<div class="card"><h2>出站脱敏</h2>' +
      '<p class="muted">对发往上游的请求体做替换，命中内容不会离开这台手机。</p>' +
      '<div class="row" style="margin-bottom:10px"><button class="sw ' + (p.enabled ? 'on' : '') + '" id="p-enabled"></button><span>总开关</span></div>' +
      '<div class="row" style="margin-bottom:10px"><button class="sw ' + (p.maskKeys ? 'on' : '') + '" id="p-keys"></button><span>API Key</span></div>' +
      '<div class="row" style="margin-bottom:10px"><button class="sw ' + (p.maskEmails ? 'on' : '') + '" id="p-mail"></button><span>邮箱</span></div>' +
      '<div class="row" style="margin-bottom:10px"><button class="sw ' + (p.maskPhones ? 'on' : '') + '" id="p-phone"></button><span>手机号</span></div>' +
      '<label class="field"><span>自定义正则（每行一条）</span><textarea id="p-patterns">' + esc((p.patterns || []).join('\n')) + '</textarea></label>' +
      '<label class="field"><span>预览文本</span><textarea id="p-preview" placeholder="把要测试的一段文本粘进来，点预览看脱敏结果"></textarea></label>' +
      '<div class="row"><button class="btn" id="p-test">预览脱敏</button><button class="btn primary" id="p-save">保存</button></div>' +
      '<pre id="p-out" style="margin-top:10px" class="hide"></pre></div>';
    var cur = JSON.parse(JSON.stringify(p));
    var tg = function (id, key) {
      $(id).onclick = function () {
        cur[key] = !cur[key];
        this.classList.toggle('on', cur[key]);
      };
    };
    tg('p-enabled', 'enabled'); tg('p-keys', 'maskKeys'); tg('p-mail', 'maskEmails'); tg('p-phone', 'maskPhones');
    $('p-test').onclick = async function () {
      try {
        var r = await call('privacy.preview', { text: $('p-preview').value });
        $('p-out').classList.remove('hide');
        $('p-out').textContent = '命中 ' + r.hits + ' 处\n\n' + r.result;
      } catch (e) { toast(e.message); }
    };
    $('p-save').onclick = async function () {
      cur.patterns = $('p-patterns').value.split('\n').map(function (s) { return s.trim(); }).filter(Boolean);
      try {
        await call('privacy.save', { privacy: cur });
        toast('已保存'); state.cfg = null;
      } catch (e) { toast(e.message); }
    };
  }

  // ---------- 日志 ----------
  async function renderLogs(app) {
    var lines = [];
    try { var r = await call('logs.tail', { n: 200 }); lines = r.lines || []; } catch (e) { lines = ['（读取失败）' + e.message]; }
    var body = lines.map(function (l) {
      var bad = /error|fail|panic|超时|失败|拒绝/i.test(l);
      return bad ? '<span class="err">' + esc(l) + '</span>' : esc(l);
    }).join('\n');
    app.innerHTML = '<div class="card"><div class="between"><h2>网关日志</h2>' +
      '<button class="btn" id="logRefresh">刷新</button></div><pre>' + (body || '（暂无日志）') + '</pre></div>';
    $('logRefresh').onclick = render;
  }

  // ---------- 设置 ----------
  async function renderSettings(app) {
    var d = state.status.data || {};
    var st = {};
    try {
      var r = await mod('settings');
      st = r.data || {};
    } catch (e) { }
    app.innerHTML = '<div class="card"><h2>模块设置</h2>' +
      '<div class="row" style="margin-bottom:12px"><button class="sw ' + (st.AUTOSTART === '1' ? 'on' : '') + '" id="s-auto"></button>' +
      '<span>开机自启</span></div>' +
      '<div class="row" style="margin-bottom:12px"><button class="sw ' + (st.WATCHDOG === '1' ? 'on' : '') + '" id="s-wd"></button>' +
      '<span>进程守护</span></div>' +
      '<label class="field"><span>守护间隔（秒）</span><input id="s-int" type="number" value="' + esc(st.INTERVAL || '60') + '"></label>' +
      '<div class="row" style="margin-top:8px"><button class="btn primary" id="s-save">保存</button></div></div>' +
      '<div class="card"><h2>端口</h2>' +
      '<label class="field"><span>监听端口</span><input id="s-port" type="number" value="' + esc(d.port || 3425) + '"></label>' +
      '<div class="row"><button class="btn primary" id="s-port-save">保存并重启</button></div>' +
      '<p class="muted" style="margin-top:8px">改端口后，客户端地址里的端口要同步修改。</p></div>' +
      '<div class="card"><h2>网关口令</h2>' +
      '<label class="field"><span>新口令（留空则随机生成）</span><input id="s-key" placeholder="至少 8 位更安全"></label>' +
      '<div class="row"><button class="btn primary" id="s-key-save">保存口令</button></div></div>';

    var auto = st.AUTOSTART === '1', wd = st.WATCHDOG === '1';
    $('s-auto').onclick = function () { auto = !auto; this.classList.toggle('on', auto); };
    $('s-wd').onclick = function () { wd = !wd; this.classList.toggle('on', wd); };
    $('s-save').onclick = async function () {
      try {
        await mod('set AUTOSTART=' + (auto ? '1' : '0'));
        await mod('set WATCHDOG=' + (wd ? '1' : '0'));
        await mod('set INTERVAL=' + (parseInt($('s-int').value, 10) || 60));
        toast('已保存');
        render();
      } catch (e) { toast(e.message); }
    };
    $('s-port-save').onclick = async function () {
      var p = parseInt($('s-port').value, 10);
      if (!p || p < 80 || p > 65535) { toast('端口不合法'); return; }
      try {
        await mod('set PORT=' + p);
        await mod('port ' + p);
        toast('端口已改为 ' + p + '，正在重启');
        await mod('service restart');
        setTimeout(render, 1200);
      } catch (e) { toast(e.message); }
    };
    $('s-key-save').onclick = async function () {
      var k = $('s-key').value.trim();
      try {
        var r = await call('authKey.set', { key: k });
        toast('新口令：' + r.authKey);
        render();
      } catch (e) { toast(e.message); }
    };
  }

  // ---------- 诊断 ----------
  async function renderDiag(app) {
    var out = {};
    try { out.selftest = await call('selftest'); } catch (e) { out.selftest = { error: e.message }; }
    try { out.info = (await mod('info')).data; } catch (e) { out.info = { error: e.message }; }
    try { out.status = await mod('status'); } catch (e) { out.status = { error: e.message }; }
    var brief = '模块 v' + ((out.status.data && out.status.data.version) || '2.0.1') +
      ' | 通道 ' + TRANSPORT.mode + ' | shell ' + EXEC_KIND +
      ' | 端口 ' + (out.info.port || '-') +
      ' | 自检 ' + (out.selftest && out.selftest.ok ? '通过' : '失败') +
      ' | 供应商 ' + ((out.status.data && out.status.data.gw && out.status.data.gw.data && out.status.data.gw.data.providers) || 0);
    app.innerHTML = '<div class="card"><h2>环境摘要</h2><pre>' + esc(brief) + '</pre>' +
      '<div class="row" style="margin-top:10px"><button class="btn" id="cpBrief">复制摘要</button>' +
      '<button class="btn" id="diagRefresh">重新自检</button></div></div>' +
      '<div class="card"><h2>原始诊断</h2><pre>' + esc(JSON.stringify(out, null, 2)) + '</pre></div>';
    $('cpBrief').onclick = function () { copy(brief); };
    $('diagRefresh').onclick = render;
  }

  // ===== 启动 =====
  async function boot() {
    await initTransport();
    renderNav();
    await refreshStatus();
    render();
    setInterval(async function () {
      await refreshStatus();
      var b = $('stateBadge');
      var d = state.status && state.status.data;
      if (!b) return;
      if (!d) {
        b.textContent = '不可用';
        b.className = 'badge bad';
        b.title = '通道：' + TRANSPORT.mode + '，shell：' + EXEC_KIND;
        return;
      }
      var run = d.state === 'running' && d.listening;
      b.textContent = run ? '运行中' : (d.state === 'running' ? '端口未监听' : '已停止');
      b.className = 'badge ' + (run ? 'ok' : 'bad');
      b.title = '通道：' + TRANSPORT.mode + (d.error ? ' · ' + d.error : '');
    }, 8000);
  }

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', boot);
  } else { boot(); }
})();
