// recorder/record.mjs —— 逐用例录制旧 Node 版网关行为，输出 golden NDJSON
//
// 用法（通常由 scripts/record-old.sh 调用）：
//   node recorder/record.mjs [输出目录，默认 ../testdata/golden]
//
// 前提：
//   - /tmp/oldrec 已由 scripts/record-old.sh 准备（server.mjs + lib/ + public/ + node_modules 软链）
//   - mock upstream 已在 127.0.0.1:7002 运行（recorder/mock-upstream.mjs）
//
// 每个用例：
//   写 /tmp/oldrec/config.json → 删 data.db → 起 node server.mjs → 等 /health →
//   POST mock /__reset → 发客户端请求 → GET mock /__captured → 写 NDJSON → kill server

import fs from "node:fs";
import path from "node:path";
import http from "node:http";
import { spawn } from "node:child_process";
import { fileURLToPath } from "node:url";

import { cases } from "./cases.mjs";

const HERE = path.dirname(fileURLToPath(import.meta.url));
const STAGING = path.resolve(HERE, "..");
const REC_DIR = process.env.OLD_REC_DIR || "/tmp/oldrec";
const MOCK_ORIGIN = process.env.MOCK_ORIGIN || "http://127.0.0.1:7002";
const GW_ORIGIN = "http://127.0.0.1:7001";
const OUT_DIR = path.resolve(process.argv[2] || path.join(STAGING, "testdata", "golden"));

const DROP_HEADERS = new Set([
  "host",
  "content-length",
  "connection",
  "transfer-encoding",
  "date",
  "server",
  "keep-alive",
]);

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

function sanitizeHeaders(headers = {}) {
  const out = {};
  for (const [key, value] of Object.entries(headers)) {
    const name = key.toLowerCase();
    if (DROP_HEADERS.has(name)) continue;
    if (Array.isArray(value)) out[name] = value.join(", ");
    else if (value !== undefined && value !== null) out[name] = String(value);
  }
  return out;
}

function httpCall({ origin, method, urlPath, headers = {}, body = "", timeoutMs = 30000 }) {
  return new Promise((resolve, reject) => {
    const target = new URL(urlPath, origin);
    const req = http.request(
      {
        hostname: target.hostname,
        port: target.port,
        path: target.pathname + target.search,
        method,
        headers,
        agent: false,
        timeout: timeoutMs,
      },
      (res) => {
        const chunks = [];
        res.on("data", (c) => chunks.push(c));
        res.on("end", () => {
          resolve({
            status: res.statusCode || 0,
            headers: sanitizeHeaders(res.headers),
            body: Buffer.concat(chunks).toString("utf8"),
          });
        });
      },
    );
    req.on("timeout", () => req.destroy(new Error(`request timeout after ${timeoutMs}ms (${method} ${urlPath})`)));
    req.on("error", reject);
    if (body) req.write(body);
    req.end();
  });
}

async function mockReset() {
  await httpCall({ origin: MOCK_ORIGIN, method: "POST", urlPath: "/__reset", timeoutMs: 5000 });
}

async function mockCaptured() {
  const res = await httpCall({ origin: MOCK_ORIGIN, method: "GET", urlPath: "/__captured", timeoutMs: 5000 });
  return JSON.parse(res.body);
}

async function waitHealth(timeoutMs = 30000) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    try {
      const res = await httpCall({ origin: GW_ORIGIN, method: "GET", urlPath: "/health", timeoutMs: 1000 });
      if (res.status === 200) return;
    } catch {
      /* not up yet */
    }
    await sleep(100);
  }
  throw new Error(`旧版服务在 ${timeoutMs}ms 内未就绪（${GW_ORIGIN}/health）`);
}

function removeDbFiles() {
  for (const suffix of ["", "-wal", "-shm"]) {
    const file = path.join(REC_DIR, `data.db${suffix}`);
    try {
      fs.unlinkSync(file);
    } catch {
      /* absent */
    }
  }
}

function startOldServer() {
  const child = spawn(process.execPath, ["server.mjs"], {
    cwd: REC_DIR,
    env: { ...process.env, NODE_ENV: "test" },
    stdio: ["ignore", "pipe", "pipe"],
  });
  const stderrLines = [];
  child.stdout.on("data", () => {});
  child.stderr.on("data", (chunk) => {
    for (const line of String(chunk).split("\n")) {
      if (line.trim() && stderrLines.length < 40) stderrLines.push(line.trim());
    }
  });
  child._stderrTail = () => stderrLines.slice(-10).join("\n");
  return child;
}

async function stopOldServer(child) {
  if (!child || child.exitCode !== null) return;
  const exited = new Promise((resolve) => child.once("exit", resolve));
  child.kill("SIGTERM");
  const timer = setTimeout(() => {
    if (child.exitCode === null) child.kill("SIGKILL");
  }, 3000);
  await exited;
  clearTimeout(timer);
}

function writeConfig(config) {
  fs.writeFileSync(path.join(REC_DIR, "config.json"), JSON.stringify(config, null, 2) + "\n");
}

function buildFixture(caseDef, captured, clientRes) {
  const lines = [
    {
      type: "case",
      name: caseDef.name,
      description: caseDef.description,
      recordedAt: new Date().toISOString(),
      legacy: { server: "token-monitor", node: process.version, recorder: "recorder/record.mjs" },
      knownDifferences: caseDef.knownDifferences || [],
      config: caseDef.config,
    },
  ];
  captured.forEach((call, index) => {
    lines.push({
      type: "upstream",
      index,
      request: {
        method: call.method,
        path: call.path,
        query: call.query,
        headers: sanitizeHeaders(call.headers),
        body: call.body,
      },
      response: {
        status: call.response.status,
        headers: sanitizeHeaders(call.response.headers),
        body: call.response.body,
      },
    });
  });
  lines.push({
    type: "client",
    index: 0,
    request: {
      method: caseDef.request.method,
      path: caseDef.request.path,
      headers: sanitizeHeaders(caseDef.request.headers),
      body: caseDef.request.body || "",
    },
    expected: {
      status: clientRes.status,
      headers: clientRes.headers,
      body: clientRes.body,
    },
  });
  return lines;
}

async function main() {
  if (!fs.existsSync(path.join(REC_DIR, "server.mjs"))) {
    throw new Error(`${REC_DIR}/server.mjs 不存在，请先用 scripts/record-old.sh 准备录制环境`);
  }
  try {
    await mockCaptured();
  } catch {
    throw new Error(`mock upstream 未在 ${MOCK_ORIGIN} 运行（请启动 recorder/mock-upstream.mjs）`);
  }
  fs.mkdirSync(OUT_DIR, { recursive: true });

  let failures = 0;
  for (const caseDef of cases) {
    writeConfig(caseDef.config);
    removeDbFiles();
    const child = startOldServer();
    try {
      await waitHealth();
      await mockReset();
      const clientRes = await httpCall({
        origin: GW_ORIGIN,
        method: caseDef.request.method,
        urlPath: caseDef.request.path,
        headers: caseDef.request.headers,
        body: caseDef.request.body || "",
        timeoutMs: 30000,
      });
      const captured = await mockCaptured();
      const lines = buildFixture(caseDef, captured, clientRes);
      const outFile = path.join(OUT_DIR, `${caseDef.name}.ndjson`);
      fs.writeFileSync(outFile, lines.map((line) => JSON.stringify(line)).join("\n") + "\n");
      const size = fs.statSync(outFile).size;
      console.log(
        `[record] ${caseDef.name}: client=${clientRes.status} upstreamCalls=${captured.length} size=${size}B`,
      );
      if (size > 200 * 1024) {
        console.warn(`[record] WARN ${caseDef.name} 超过 200KB 预算`);
      }
    } catch (err) {
      failures += 1;
      console.error(`[record] ${caseDef.name} FAILED: ${err.message}`);
      const tail = child._stderrTail && child._stderrTail();
      if (tail) console.error(`[record] server stderr:\n${tail}`);
    } finally {
      await stopOldServer(child);
      await sleep(150);
    }
  }

  console.log(`[record] done: ${cases.length - failures}/${cases.length} cases → ${OUT_DIR}`);
  if (failures > 0) process.exitCode = 1;
}

main().catch((err) => {
  console.error(`[record] fatal: ${err.stack || err.message}`);
  process.exit(1);
});
