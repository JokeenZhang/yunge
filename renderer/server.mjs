import http from "node:http";
import net from "node:net";
import { URL } from "node:url";
import { chromium } from "playwright";

const PORT = Number(process.env.PORT || 3000);
const RESTART_AFTER_TASKS = Number(process.env.RESTART_AFTER_TASKS || 50);
const IDLE_CLOSE_MS = Number(process.env.IDLE_CLOSE_MS || 600000);
const DEFAULT_MAX_ASSET_BYTES = 15728640;
const DEFAULT_MAX_TOTAL_BYTES = 52428800;

let browser = null;
let tasksSinceLaunch = 0;
let inFlight = 0;
let idleTimer = null;
let activeLock = Promise.resolve();

function clearIdleTimer() {
  if (idleTimer) {
    clearTimeout(idleTimer);
    idleTimer = null;
  }
}

function scheduleIdleClose() {
  clearIdleTimer();
  if (inFlight > 0 || !browser || !(IDLE_CLOSE_MS > 0)) {
    return;
  }
  idleTimer = setTimeout(() => {
    idleTimer = null;
    if (inFlight > 0 || !browser) {
      return;
    }
    const closing = activeLock.then(async () => {
      if (inFlight > 0 || !browser) {
        return;
      }
      const inst = browser;
      browser = null;
      tasksSinceLaunch = 0;
      try {
        await inst.close();
        console.log("[yunge-renderer] closed idle chromium browser");
      } catch (err) {
        console.warn("[yunge-renderer] close idle chromium failed:", err instanceof Error ? err.message : String(err));
      }
    });
    activeLock = closing.catch((err) => {
      console.warn("[yunge-renderer] idle close lock error:", err instanceof Error ? err.message : String(err));
    });
  }, IDLE_CLOSE_MS);
  if (typeof idleTimer.unref === "function") {
    idleTimer.unref();
  }
}

function isBlockedIPv4(octets) {
  const [a, b] = octets;
  if (a === 0 || a === 10 || a === 127) return true;
  if (a === 169 && b === 254) return true;
  if (a === 172 && b >= 16 && b <= 31) return true;
  if (a === 192 && b === 168) return true;
  if (a === 100 && b >= 64 && b <= 127) return true;
  if (a >= 224) return true;
  return false;
}

function isBlockedIPv6(addr) {
  const low = addr.toLowerCase();
  if (low === "::" || low === "::1") return true;
  if (low.startsWith("fc") || low.startsWith("fd")) return true;
  if (low.startsWith("fe8") || low.startsWith("fe9") || low.startsWith("fea") || low.startsWith("feb")) return true;
  if (low.startsWith("ff")) return true;
  // IPv4-mapped IPv6 in dotted form (::ffff:127.0.0.1)
  const mappedDot = low.match(/^::ffff:(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/);
  if (mappedDot) {
    return isBlockedIPv4([Number(mappedDot[1]), Number(mappedDot[2])]);
  }
  // IPv4-mapped IPv6 normalized by WHATWG URL (::ffff:7f00:1)
  const mappedHex = low.match(/^::ffff:([0-9a-f]{1,4}):([0-9a-f]{1,4})$/);
  if (mappedHex) {
    const hi = parseInt(mappedHex[1], 16);
    return isBlockedIPv4([(hi >> 8) & 0xff, hi & 0xff]);
  }
  return false;
}

function isBlockedHostname(hostname) {
  const h = (hostname || "").toLowerCase().replace(/^\[|\]$/g, "");
  if (!h || h === "localhost" || h.endsWith(".local") || h.endsWith(".internal")) {
    return true;
  }
  const ipVer = net.isIP(h);
  if (ipVer === 4) {
    const parts = h.split(".").map(Number);
    return isBlockedIPv4(parts);
  }
  if (ipVer === 6) {
    return isBlockedIPv6(h);
  }
  // Block single-label internal Docker/Kubernetes service hostnames (e.g. "yunge").
  if (!h.includes(".")) {
    return true;
  }
  return false;
}

async function ensureBrowser() {
  if (browser && tasksSinceLaunch < RESTART_AFTER_TASKS) {
    return browser;
  }
  if (browser) {
    try {
      await browser.close();
    } catch {
      // Ignore close errors during periodic browser recycling.
    }
    browser = null;
  }
  browser = await chromium.launch({
    headless: true,
    args: [
      "--no-sandbox",
      "--disable-setuid-sandbox",
      "--disable-dev-shm-usage",
      "--disable-gpu"
    ]
  });
  tasksSinceLaunch = 0;
  return browser;
}

async function scrollPage(page) {
  await page.evaluate(async () => {
    const step = Math.max(window.innerHeight, 600);
    const maxScroll = Math.min(document.body ? document.body.scrollHeight : 0, 20000);
    for (let y = 0; y < maxScroll; y += step) {
      window.scrollTo(0, y);
      await new Promise((r) => setTimeout(r, 150));
    }
    window.scrollTo(0, 0);
  });
}

async function renderPage(reqBody) {
  const targetURL = String(reqBody.url || "").trim();
  const parsed = new URL(targetURL);
  if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
    throw new Error("disallowed URL scheme");
  }
  if (isBlockedHostname(parsed.hostname)) {
    throw new Error("blocked destination host");
  }

  const timeoutMS = Math.min(Math.max(Number(reqBody.timeout_ms || 35000), 5000), 60000);
  const maxAssetBytes = Math.min(Number(reqBody.max_asset_bytes || DEFAULT_MAX_ASSET_BYTES), DEFAULT_MAX_ASSET_BYTES);
  const maxTotalBytes = Math.min(Number(reqBody.max_total_bytes || DEFAULT_MAX_TOTAL_BYTES), DEFAULT_MAX_TOTAL_BYTES);
  const shouldScroll = reqBody.scroll_to_bottom !== false;

  inFlight += 1;
  clearIdleTimer();
  let instance;
  let context;
  try {
    instance = await ensureBrowser();
    tasksSinceLaunch += 1;

    context = await instance.newContext({
      ignoreHTTPSErrors: false,
      userAgent: "YungeRenderer/1.0 (+https://github.com/yunge-org/yunge)"
    });
  } catch (err) {
    inFlight -= 1;
    scheduleIdleClose();
    throw err;
  }

  const interceptedAssets = [];
  let totalAssetBytes = 0;
  const seenAssets = new Set();
  const pendingReads = [];

  try {
    // Defense-in-depth: allow only public http(s) requests from Chromium.
    await context.route("**/*", (route) => {
      try {
        const u = new URL(route.request().url());
        if (u.protocol !== "http:" && u.protocol !== "https:") {
          if (u.protocol === "data:" || u.protocol === "blob:") {
            return route.continue();
          }
          return route.abort();
        }
        if (isBlockedHostname(u.hostname)) {
          return route.abort();
        }
      } catch {
        return route.abort();
      }
      return route.continue();
    });

    const page = await context.newPage();
    page.on("response", (resp) => {
      const p = (async () => {
        try {
          const headers = resp.headers();
          const ct = (headers["content-type"] || "").toLowerCase();
          if (!ct.startsWith("image/") || resp.status() < 200 || resp.status() >= 300) {
            return;
          }
          const cl = Number(headers["content-length"] || "0");
          if (cl > maxAssetBytes || (cl > 0 && totalAssetBytes + cl > maxTotalBytes)) {
            return;
          }
          const imgURL = resp.url();
          if (seenAssets.has(imgURL) || totalAssetBytes >= maxTotalBytes) {
            return;
          }
          seenAssets.add(imgURL);
          const body = await resp.body();
          if (!body || body.length === 0 || body.length > maxAssetBytes) {
            return;
          }
          if (totalAssetBytes + body.length > maxTotalBytes) {
            return;
          }
          totalAssetBytes += body.length;
          interceptedAssets.push({
            url: imgURL,
            mime_type: ct.split(";")[0].trim(),
            data_base64: body.toString("base64")
          });
        } catch {
          // Ignore aborted or unreadable subresource bodies.
        }
      })();
      pendingReads.push(p);
    });

    const navResp = await page.goto(targetURL, {
      waitUntil: "networkidle",
      timeout: timeoutMS
    });
    if (shouldScroll) {
      await scrollPage(page);
      await page.waitForTimeout(400);
    }

    await Promise.allSettled(pendingReads);
    const html = await page.content();
    return {
      html,
      final_url: page.url(),
      http_status: navResp ? navResp.status() : 200,
      intercepted_assets: interceptedAssets
    };
  } finally {
    try {
      await context.close();
    } catch (err) {
      console.warn("[yunge-renderer] context close failed:", err instanceof Error ? err.message : String(err));
    } finally {
      inFlight -= 1;
      scheduleIdleClose();
    }
  }
}

function sendJSON(res, code, payload) {
  const buf = Buffer.from(JSON.stringify(payload));
  res.writeHead(code, {
    "Content-Type": "application/json; charset=utf-8",
    "Content-Length": buf.length
  });
  res.end(buf);
}

const server = http.createServer(async (req, res) => {
  if (req.method === "GET" && req.url === "/healthz") {
    return sendJSON(res, 200, {
      status: "ok",
      tasks_since_launch: tasksSinceLaunch,
      browser_running: Boolean(browser)
    });
  }
  if (req.method !== "POST" || req.url !== "/render") {
    return sendJSON(res, 404, { error: "not found" });
  }

  let body = "";
  let tooBig = false;
  req.on("data", (chunk) => {
    body += chunk;
    if (body.length > 1024 * 1024) {
      tooBig = true;
      req.destroy();
    }
  });
  req.on("end", async () => {
    if (tooBig) {
      return sendJSON(res, 413, { error: "request body too large" });
    }
    let parsed;
    try {
      parsed = JSON.parse(body || "{}");
    } catch {
      return sendJSON(res, 400, { error: "invalid json" });
    }

    // Serialize render execution on the single Chromium instance to bound peak RAM.
    const run = activeLock.then(() => renderPage(parsed));
    // intentional: keep activeLock chain resolved; error is handled by await run below
    activeLock = run.catch(() => {});
    try {
      const result = await run;
      sendJSON(res, 200, result);
    } catch (err) {
      console.warn("[yunge-renderer] render failed:", err instanceof Error ? err.message : String(err));
      sendJSON(res, 500, { error: err instanceof Error ? err.message : String(err) });
    }
  });
});

server.listen(PORT, "0.0.0.0", () => {
  console.log(`yunge-renderer listening on :${PORT}`);
});

let shuttingDown = false;

async function shutdown(signal) {
  if (shuttingDown) {
    return;
  }
  shuttingDown = true;
  clearIdleTimer();
  console.log(`[yunge-renderer] shutting down on ${signal}`);
  const serverClosed = new Promise((resolve) => server.close(() => resolve()));
  try {
    await activeLock;
  } catch {
    // Active task errors are already handled by request handler.
  }
  if (browser) {
    const inst = browser;
    browser = null;
    try {
      await inst.close();
    } catch (err) {
      console.warn("[yunge-renderer] shutdown browser close failed:", err instanceof Error ? err.message : String(err));
    }
  }
  await serverClosed;
  process.exit(0);
}

process.on("SIGTERM", () => { void shutdown("SIGTERM"); });
process.on("SIGINT", () => { void shutdown("SIGINT"); });
