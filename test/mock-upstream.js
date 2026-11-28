// 本地 mock 上游：模拟 OpenAI / Anthropic 两种风格，用于网关自测
const http = require('http');

const PORT = parseInt(process.env.MOCK_PORT || '19001', 10);
const FLAKY = process.env.MOCK_FLAKY === '1'; // 第一次返回 429
let hit = 0;

function send(res, code, obj, headers = {}) {
  const body = JSON.stringify(obj);
  res.writeHead(code, { 'Content-Type': 'application/json', ...headers });
  res.end(body);
}

const server = http.createServer((req, res) => {
  let raw = '';
  req.on('data', (c) => (raw += c));
  req.on('end', () => {
    const url = req.url.split('?')[0];
    const auth = req.headers['authorization'] || req.headers['x-api-key'] || '';
    hit++;
    if (FLAKY && hit <= 1 && url.includes('chat/completions')) {
      return send(res, 429, { error: { message: 'rate limited' } });
    }
    if (url === '/v1/models') {
      return send(res, 200, { object: 'list', data: [{ id: 'mock-model' }, { id: 'mock-model-2' }] });
    }
    if (url.endsWith('/chat/completions')) {
      const body = JSON.parse(raw || '{}');
      if (body.stream) {
        res.writeHead(200, { 'Content-Type': 'text/event-stream' });
        const chunks = ['你', '好', '，', '这', '是', '流', '式'];
        for (const c of chunks) {
          res.write(`data: ${JSON.stringify({ id: 'x', choices: [{ index: 0, delta: { content: c }, finish_reason: null }] })}\n\n`);
        }
        res.write(`data: ${JSON.stringify({ id: 'x', choices: [{ index: 0, delta: {}, finish_reason: 'stop' }], usage: { prompt_tokens: 11, completion_tokens: 7 } })}\n\n`);
        res.write('data: [DONE]\n\n');
        return res.end();
      }
      return send(res, 200, {
        id: 'chatcmpl-mock', object: 'chat.completion', created: 1, model: body.model,
        choices: [{ index: 0, message: { role: 'assistant', content: '来自 mock 的回复' }, finish_reason: 'stop' }],
        usage: { prompt_tokens: 12, completion_tokens: 9 },
      });
    }
    if (url.endsWith('/messages')) {
      const body = JSON.parse(raw || '{}');
      if (body.stream) {
        res.writeHead(200, { 'Content-Type': 'text/event-stream' });
        res.write(`event: message_start\ndata: ${JSON.stringify({ type: 'message_start', message: { id: 'm1', usage: { input_tokens: 5 } } })}\n\n`);
        res.write(`event: content_block_start\ndata: ${JSON.stringify({ type: 'content_block_start', index: 0, content_block: { type: 'text', text: '' } })}\n\n`);
        for (const c of ['A', 'n', 't', 'h']) {
          res.write(`event: content_block_delta\ndata: ${JSON.stringify({ type: 'content_block_delta', index: 0, delta: { type: 'text_delta', text: c } })}\n\n`);
        }
        res.write(`event: content_block_stop\ndata: ${JSON.stringify({ type: 'content_block_stop', index: 0 })}\n\n`);
        res.write(`event: message_delta\ndata: ${JSON.stringify({ type: 'message_delta', delta: { stop_reason: 'end_turn' }, usage: { output_tokens: 4 } })}\n\n`);
        res.write(`event: message_stop\ndata: ${JSON.stringify({ type: 'message_stop' })}\n\n`);
        return res.end();
      }
      return send(res, 200, {
        id: 'msg_mock', type: 'message', role: 'assistant', model: body.model,
        content: [{ type: 'text', text: 'Anthropic 风格的模拟回复' }],
        stop_reason: 'end_turn', usage: { input_tokens: 8, output_tokens: 6 },
      });
    }
    if (url.includes('/images/generations')) {
      return send(res, 200, { created: 1, data: [{ url: 'https://example.invalid/mock.png' }] });
    }
    send(res, 404, { error: { message: 'not found: ' + url, auth: auth ? 'yes' : 'no' } });
  });
});

server.listen(PORT, '127.0.0.1', () => console.log('mock upstream on ' + PORT));