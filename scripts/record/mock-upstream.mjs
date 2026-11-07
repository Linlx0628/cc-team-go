// recorder/mock-upstream.mjs —— 旧版网关的上游替身（录制用，端口 7002）
//
// 职责：
//   1) 按 /mock/<key>/... 返回固定成功载荷或可切换异常 fixture（429/502/400 自愈/流内失败）
//   2) 记录每次上游调用（method/path/query/headers/body + 本次响应），供 record.mjs 写入 NDJSON
//   3) POST /__reset 清空捕获与自愈计数；GET /__captured 取全部捕获
//
// 流式判定：请求体 JSON 的 stream===true 或 Accept 含 text/event-stream。

import http from "node:http";

const PORT = Number(process.env.MOCK_PORT || 7002);

/** @type {Array<{method:string,path:string,query:string,headers:Object,body:string,response:{status:number,headers:Object,body:string}}>} */
let captured = [];
/** @type {Map<string, number>} */
const healCounters = new Map();

const JSON_CT = "application/json; charset=utf-8";
const SSE_HEADERS = {
  "content-type": "text/event-stream; charset=utf-8",
  "cache-control": "no-cache",
};

// ── 固定载荷 ────────────────────────────────────────────────────────────────

const ANTH_JSON = JSON.stringify({
  id: "msg_golden",
  type: "message",
  role: "assistant",
  model: "claude-golden-1",
  content: [{ type: "text", text: "hello from mock" }],
  stop_reason: "end_turn",
  stop_sequence: null,
  usage: {
    input_tokens: 1200,
    output_tokens: 180,
    cache_creation_input_tokens: 50,
    cache_read_input_tokens: 300,
  },
});

function anthropicSSE() {
  const lines = [
    "event: message_start",
    'data: {"type":"message_start","message":{"id":"msg_golden","type":"message","role":"assistant","model":"claude-golden-1","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":900,"output_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":200}}}',
    "",
    "event: content_block_start",
    'data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}',
    "",
    "event: content_block_delta",
    'data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello from mock"}}',
    "",
    "event: content_block_stop",
    'data: {"type":"content_block_stop","index":0}',
    "",
    "event: message_delta",
    'data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":42}}',
    "",
    "event: message_stop",
    'data: {"type":"message_stop"}',
    "",
  ];
  return lines.join("\n");
}

const RESP_JSON = JSON.stringify({
  id: "resp_golden",
  object: "response",
  created_at: 1736640000,
  status: "completed",
  model: "gpt-golden-1",
  output: [
    {
      type: "message",
      id: "msg_golden",
      role: "assistant",
      content: [{ type: "output_text", text: "hello from mock" }],
    },
  ],
  usage: {
    input_tokens: 800,
    output_tokens: 120,
    input_tokens_details: { cached_tokens: 150 },
    output_tokens_details: { reasoning_tokens: 0 },
  },
});

function responsesSSE() {
  const lines = [
    "event: response.created",
    'data: {"type":"response.created","response":{"id":"resp_golden","object":"response","created_at":1736640000,"status":"in_progress","model":"gpt-golden-1"}}',
    "",
    "event: response.output_text.delta",
    'data: {"type":"response.output_text.delta","item_id":"msg_golden","output_index":0,"content_index":0,"delta":"hello from mock"}',
    "",
    "event: response.completed",
    'data: {"type":"response.completed","response":{"id":"resp_golden","object":"response","created_at":1736640000,"status":"completed","model":"gpt-golden-1","output":[{"type":"message","id":"msg_golden","role":"assistant","content":[{"type":"output_text","text":"hello from mock"}]}],"usage":{"input_tokens":700,"output_tokens":90,"input_tokens_details":{"cached_tokens":100},"output_tokens_details":{"reasoning_tokens":0}}}}',
    "",
  ];
  return lines.join("\n");
}

function responsesSSEFailed() {
  const lines = [
    "event: response.created",
    'data: {"type":"response.created","response":{"id":"resp_golden","object":"response","created_at":1736640000,"status":"in_progress","model":"gpt-golden-1"}}',
    "",
    "event: response.failed",
    'data: {"type":"response.failed","response":{"id":"resp_golden","object":"response","status":"failed","error":{"code":"rate_limit_exceeded","message":"You have exceeded your usage quota."}}}',
    "",
  ];
  return lines.join("\n");
}

// ── 异常 fixture ────────────────────────────────────────────────────────────

const ANTH_429_PLAN = JSON.stringify({
  error: {
    type: "rate_limit_error",
    code: 1310,
    message: "使用上限：本周期额度已用尽",
  },
});

const ANTH_400_PATTERN = JSON.stringify({
  type: "error",
  error: {
    type: "invalid_request_error",
    message: "tools.0.custom.input_schema: 1210 is not a valid regex: lookbehind is not supported",
  },
});

const ANTH_400_THINKING = JSON.stringify({
  type: "error",
  error: {
    type: "invalid_request_error",
    message: "The content[].thinking in the thinking mode must be passed back to the API.",
  },
});

const RESP_400_EMPTY_INPUT = JSON.stringify({
  error: {
    code: "invalid_request_error",
    message: "Input items array must not be empty.",
  },
});

// ── 路由 ────────────────────────────────────────────────────────────────────

function wantsStream(body, headers) {
  if (String(headers.accept || "").includes("text/event-stream")) return true;
  try {
    const parsed = JSON.parse(body);
    return parsed && parsed.stream === true;
  } catch {
    return false;
  }
}

function json(status, body) {
  return { status, headers: { "content-type": JSON_CT }, body };
}

function sse(body) {
  return { status: 200, headers: SSE_HEADERS, body };
}

function incrementCounter(path) {
  const n = (healCounters.get(path) || 0) + 1;
  healCounters.set(path, n);
  return n;
}

function respond(pathname, body, headers) {
  const key = pathname.startsWith("/mock/") ? pathname.slice("/mock/".length).split("/")[0] : "";
  const stream = wantsStream(body, headers);
  switch (key) {
    case "anth-ok":
      return stream ? sse(anthropicSSE()) : json(200, ANTH_JSON);
    case "resp-ok":
      return stream ? sse(responsesSSE()) : json(200, RESP_JSON);
    case "anth-429-plan":
      return json(429, ANTH_429_PLAN);
    case "anth-502":
      return json(502, JSON.stringify({ error: "mock bad gateway" }));
    case "anth-400-pattern": {
      const n = incrementCounter(pathname);
      if (n === 1) return json(400, ANTH_400_PATTERN);
      return stream ? sse(anthropicSSE()) : json(200, ANTH_JSON);
    }
    case "anth-400-thinking": {
      const n = incrementCounter(pathname);
      if (n === 1) return json(400, ANTH_400_THINKING);
      return stream ? sse(anthropicSSE()) : json(200, ANTH_JSON);
    }
    case "resp-400-empty": {
      const n = incrementCounter(pathname);
      if (n === 1) return json(400, RESP_400_EMPTY_INPUT);
      return stream ? sse(responsesSSE()) : json(200, RESP_JSON);
    }
    case "resp-stream-planfail":
      return sse(responsesSSEFailed());
    default:
      // 兜底：任何未识别路径返回成功 JSON，便于排查录制环境。
      return json(200, JSON.stringify({ ok: true, mock: true, path: pathname }));
  }
}

// ── HTTP server ────────────────────────────────────────────────────────────

const server = http.createServer((req, res) => {
  const chunks = [];
  req.on("data", (c) => chunks.push(c));
  req.on("end", () => {
    const rawUrl = req.url || "/";
    const qIndex = rawUrl.indexOf("?");
    const pathname = qIndex >= 0 ? rawUrl.slice(0, qIndex) : rawUrl;
    const query = qIndex >= 0 ? rawUrl.slice(qIndex + 1) : "";
    const body = Buffer.concat(chunks).toString("utf8");
    const headers = { ...req.headers };

    if (pathname === "/__reset") {
      captured = [];
      healCounters.clear();
      res.writeHead(200, { "content-type": JSON_CT });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    if (pathname === "/__captured") {
      res.writeHead(200, { "content-type": JSON_CT });
      res.end(JSON.stringify(captured));
      return;
    }

    const out = respond(pathname, body, headers);
    res.writeHead(out.status, out.headers);
    res.end(out.body);

    captured.push({
      method: req.method,
      path: pathname,
      query,
      headers,
      body,
      response: { status: out.status, headers: out.headers, body: out.body },
    });
  });
});

server.listen(PORT, "127.0.0.1", () => {
  console.log(`[mock-upstream] listening on http://127.0.0.1:${PORT}`);
});

function shutdown() {
  server.close(() => process.exit(0));
}
process.on("SIGTERM", shutdown);
process.on("SIGINT", shutdown);
