// recorder/cases.mjs —— golden 录制用例定义（旧 Node 版 → NDJSON fixture）
//
// 每个用例是「一份完整旧版 config.json + 一个客户端请求」。录制时：
//   1. 把 config 写到 /tmp/oldrec/config.json（upstream 全部指向 127.0.0.1:7002 mock）
//   2. 起旧 server.mjs，等 /health
//   3. 发请求，抓客户端响应 + mock 上游调用序列 → testdata/golden/<name>.ndjson
//
// 所有配置都用旧版 schema（camelCase）。stickySessionTtlSeconds=0 关闭粘性会话，
// 避免上一个用例的绑定影响下一个用例的候选排序。

const ORIGIN = "http://127.0.0.1:7002";
const JSON_CT = "application/json";
const SSE_ACCEPT = "text/event-stream";

function profile(name, protocol, route, extra = {}) {
  return {
    suffix: name,
    protocol,
    upstream: `${ORIGIN}/mock/${route}`,
    users: { "jx-fixture": { key: `sk-${name}` } },
    ...extra,
  };
}

function config({ profiles, anthropicGroup = [], responsesGroup = [] }) {
  return {
    port: 7001,
    dashboardPassword: "",
    users: { "jx-fixture": { username: "fixture" } },
    profiles,
    defaultProfileGroup: anthropicGroup,
    responsesProfileGroup: responsesGroup,
    proxy: {
      timeout: 5000,
      streamTimeout: 10000,
      maxRetries: 3,
      retryDelay: 5,
      retryableStatusCodes: [429, 502, 503, 504],
      maxConcurrentPerUser: 10,
      rateLimitPerMinute: 10000,
      ipRateLimitPerMinute: 10000,
      streamIdleTimeout: 3000,
      stickySessionTtlSeconds: 0,
    },
    autoQuotaAdjust: { enabled: false },
    upstreamQuota: { enabled: false },
    codeReview: { enabled: false },
    productionTracking: { enabled: false },
    notifier: { enabled: false },
  };
}

function headers(extra = {}) {
  return { authorization: "Bearer jx-fixture", "content-type": JSON_CT, ...extra };
}

// ── 请求体 ──────────────────────────────────────────────────────────────────

const ANTH_BODY = JSON.stringify({
  model: "claude-golden-1",
  max_tokens: 64,
  messages: [{ role: "user", content: "hello from golden" }],
});

const ANTH_STREAM_BODY = JSON.stringify({
  model: "claude-golden-1",
  max_tokens: 64,
  stream: true,
  messages: [{ role: "user", content: "hello from golden" }],
});

const RESP_BODY = JSON.stringify({
  model: "gpt-golden-1",
  input: [{ type: "message", role: "user", content: [{ type: "input_text", text: "hello from golden" }] }],
  stream: false,
});

const RESP_STREAM_BODY = JSON.stringify({
  model: "gpt-golden-1",
  input: [{ type: "message", role: "user", content: [{ type: "input_text", text: "hello from golden" }] }],
  stream: true,
});

const RESP_EMPTY_INPUT_BODY = JSON.stringify({
  model: "gpt-golden-1",
  input: [],
  stream: false,
});

// 工具 schema 里带 lookahead pattern：旧版 tool-pattern 自愈会把 `pattern` 剥掉重发。
const ANTH_TOOL_PATTERN_BODY = JSON.stringify({
  model: "claude-golden-1",
  max_tokens: 64,
  messages: [{ role: "user", content: "look up alice" }],
  tools: [
    {
      name: "lookup_user",
      description: "Look up a user by name",
      input_schema: {
        type: "object",
        properties: { name: { type: "string", pattern: "^(?!.*admin).*$" } },
        required: ["name"],
      },
    },
  ],
});

// thinking 模式 + 历史 assistant 轮带 thinking 块：旧版 thinking-passback 自愈会剥掉。
const ANTH_THINKING_BODY = JSON.stringify({
  model: "claude-golden-1",
  max_tokens: 64,
  thinking: { type: "enabled", budget_tokens: 1024 },
  messages: [
    { role: "user", content: "hello from golden" },
    {
      role: "assistant",
      content: [
        { type: "thinking", thinking: "prior reasoning", signature: "sig-golden" },
        { type: "text", text: "previous answer" },
      ],
    },
    { role: "user", content: "continue" },
  ],
});

// ── 用例 ────────────────────────────────────────────────────────────────────

export const cases = [
  {
    name: "anthropic-nonstream",
    description: "Anthropic 非流式成功：响应体逐字节透传、usage 透传、上游鉴权头改写",
    config: config({ profiles: { "anth-ok": profile("anth-ok", "anthropic", "anth-ok") }, anthropicGroup: ["anth-ok"] }),
    request: { method: "POST", path: "/v1/messages", headers: headers(), body: ANTH_BODY },
  },
  {
    name: "anthropic-stream",
    description: "Anthropic 流式成功：SSE 事件原样透传（message_start/delta/message_delta 带 usage）",
    config: config({ profiles: { "anth-ok": profile("anth-ok", "anthropic", "anth-ok") }, anthropicGroup: ["anth-ok"] }),
    request: {
      method: "POST",
      path: "/v1/messages",
      headers: headers({ accept: SSE_ACCEPT }),
      body: ANTH_STREAM_BODY,
    },
  },
  {
    name: "anthropic-models",
    description: "GET /v1/models：本地合成模型目录（Responses 方案 allowedModels+别名），不触上游",
    config: config({
      profiles: {
        "anth-ok": profile("anth-ok", "anthropic", "anth-ok"),
        "resp-ok": profile("resp-ok", "responses", "resp-ok", {
          allowedModels: ["gpt-golden-1", "gpt-golden-2"],
          modelAliases: { "gpt-alias": "gpt-golden-1" },
        }),
      },
      anthropicGroup: ["anth-ok"],
      responsesGroup: ["resp-ok"],
    }),
    request: { method: "GET", path: "/v1/models", headers: headers(), body: "" },
  },
  {
    name: "anthropic-missing-key",
    description: "缺 API Key：404 纯文本 Not found（不泄露端点存在性）",
    config: config({ profiles: { "anth-ok": profile("anth-ok", "anthropic", "anth-ok") }, anthropicGroup: ["anth-ok"] }),
    request: { method: "POST", path: "/v1/messages", headers: { "content-type": JSON_CT }, body: ANTH_BODY },
  },
  {
    name: "anthropic-unknown-key",
    description: "未知虚拟 Key：403 JSON {error:\"Unknown API key\"}（缺 Key 才是 404 纯文本）",
    knownDifferences: [
      "未知虚拟 Key：旧版返回 403 {\"error\":\"Unknown API key\"}；Go 版按新契约（隐藏未知 Key）返回 404 text/plain \"Not found\"。",
      "上游零调用，语义等价：都不放行、不触上游。",
    ],
    config: config({ profiles: { "anth-ok": profile("anth-ok", "anthropic", "anth-ok") }, anthropicGroup: ["anth-ok"] }),
    request: {
      method: "POST",
      path: "/v1/messages",
      headers: { authorization: "Bearer jx-unknown", "content-type": JSON_CT },
      body: ANTH_BODY,
    },
  },
  {
    name: "anthropic-unsupported-endpoint",
    description: "不支持的入口（/v1/chat/completions）：404 OpenAI 风格错误体，不触上游",
    config: config({ profiles: { "anth-ok": profile("anth-ok", "anthropic", "anth-ok") }, anthropicGroup: ["anth-ok"] }),
    request: { method: "POST", path: "/v1/chat/completions", headers: headers(), body: ANTH_BODY },
  },
  {
    name: "anthropic-429-plan-failover",
    description: "套餐额度耗尽 429：不重试本候选，failover 到组内第二个方案并成功",
    config: config({
      profiles: {
        "anth-plan": profile("anth-plan", "anthropic", "anth-429-plan", { isDefault: true }),
        "anth-ok2": profile("anth-ok2", "anthropic", "anth-ok"),
      },
      anthropicGroup: ["anth-plan", "anth-ok2"],
    }),
    request: { method: "POST", path: "/v1/messages", headers: headers(), body: ANTH_BODY },
  },
  {
    name: "anthropic-502-retry",
    description: "上游 502：同上游按 retryableStatusCodes 重试（maxRetries=3），最终把错误透传客户端",
    config: config({ profiles: { "anth-502": profile("anth-502", "anthropic", "anth-502") }, anthropicGroup: ["anth-502"] }),
    request: { method: "POST", path: "/v1/messages", headers: headers(), body: ANTH_BODY },
  },
  {
    name: "anthropic-toolpattern-strip",
    description: "tool-pattern auto 模式（第三方 Anthropic 上游默认）：转发前剥掉 schema 里的 lookaround pattern，上游看到的是无 pattern 的请求",
    knownDifferences: [
      "旧版 auto 模式在转发前主动剥离 tool schema 的 pattern 字段；Go 版仅在收到上游 400 后按 tool-pattern→thinking→empty-input 链自愈，因此首个上游请求体保留 pattern。",
      "客户端可见响应（200 JSON 体）一致。",
    ],
    config: config({
      profiles: { "anth-pattern": profile("anth-pattern", "anthropic", "anth-ok") },
      anthropicGroup: ["anth-pattern"],
    }),
    request: {
      method: "POST",
      path: "/v1/messages",
      headers: headers(),
      body: ANTH_TOOL_PATTERN_BODY,
    },
  },
  {
    name: "anthropic-thinking-heal",
    description: "上游以 content[].thinking 未回传 400 拒绝：删顶层 thinking + 历史 thinking 块后重发成功",
    config: config({
      profiles: { "anth-thinking": profile("anth-thinking", "anthropic", "anth-400-thinking") },
      anthropicGroup: ["anth-thinking"],
    }),
    request: {
      method: "POST",
      path: "/v1/messages",
      headers: headers(),
      body: ANTH_THINKING_BODY,
    },
  },
  {
    name: "responses-nonstream",
    description: "Responses 非流式成功：响应体透传、usage（含 cached_tokens）透传",
    config: config({ profiles: { "resp-ok": profile("resp-ok", "responses", "resp-ok") }, responsesGroup: ["resp-ok"] }),
    request: { method: "POST", path: "/v1/responses", headers: headers(), body: RESP_BODY },
  },
  {
    name: "responses-stream",
    description: "Responses 流式成功：SSE 原样透传（response.created/…/completed 带 usage）",
    config: config({ profiles: { "resp-ok": profile("resp-ok", "responses", "resp-ok") }, responsesGroup: ["resp-ok"] }),
    request: {
      method: "POST",
      path: "/v1/responses",
      headers: headers({ accept: SSE_ACCEPT }),
      body: RESP_STREAM_BODY,
    },
  },
  {
    name: "responses-empty-input-heal",
    description: "Responses 空 input 被上游 400 拒绝：注入占位 input 后重发成功",
    config: config({
      profiles: { "resp-empty": profile("resp-empty", "responses", "resp-400-empty") },
      responsesGroup: ["resp-empty"],
    }),
    request: { method: "POST", path: "/v1/responses", headers: headers(), body: RESP_EMPTY_INPUT_BODY },
  },
  {
    name: "responses-stream-failover",
    description: "Responses 200 流内首帧 response.failed（quota）：头部未发出，failover 到组内第二个方案并成功",
    config: config({
      profiles: {
        "resp-planfail": profile("resp-planfail", "responses", "resp-stream-planfail", { isDefault: true }),
        "resp-ok2": profile("resp-ok2", "responses", "resp-ok"),
      },
      responsesGroup: ["resp-planfail", "resp-ok2"],
    }),
    request: {
      method: "POST",
      path: "/v1/responses",
      headers: headers({ accept: SSE_ACCEPT }),
      body: RESP_STREAM_BODY,
    },
  },
];
