async function dataURLToBlob(dataUrl, fallbackType) {
  const resp = await fetch(dataUrl);
  const blob = await resp.blob();
  if (blob.type) {
    return blob;
  }
  return new Blob([blob], { type: fallbackType || "application/octet-stream" });
}

async function sendClipToServer(config, payload) {
  const serverUrl = String(config.serverUrl || "").replace(/\/+$/, "");
  if (!serverUrl) {
    throw new Error("请先配置芸阁服务地址");
  }
  const form = new FormData();
  form.append("url", payload.url);
  form.append("title", payload.title || "");
  form.append("html", payload.html);

  const assets = Array.isArray(payload.assets) ? payload.assets : [];
  for (let i = 0; i < assets.length; i += 1) {
    const a = assets[i];
    const blob = await dataURLToBlob(a.dataUrl, a.mimeType);
    form.append("asset_urls[]", a.url);
    form.append("assets[]", blob, `asset_${i}`);
  }

  const headers = {};
  if (config.apiToken) {
    headers["Authorization"] = `Bearer ${config.apiToken}`;
  }
  const resp = await fetch(`${serverUrl}/api/v1/ingest/clip`, {
    method: "POST",
    headers,
    body: form
  });
  if (!resp.ok) {
    const txt = await resp.text();
    throw new Error(`HTTP ${resp.status}: ${txt}`);
  }
  return resp.json();
}

chrome.runtime.onMessage.addListener((msg, sender, sendResponse) => {
  if (msg && msg.type === "YUNGE_CLIP_TAB") {
    (async () => {
      const cfg = await chrome.storage.local.get(["serverUrl", "apiToken"]);
      const [{ result }] = await chrome.scripting.executeScript({
        target: { tabId: msg.tabId },
        files: ["content.js"]
      }).then(() =>
        chrome.scripting.executeScript({
          target: { tabId: msg.tabId },
          func: () => window.__yungeExtractTabPayload()
        })
      );
      const saved = await sendClipToServer(cfg, result);
      sendResponse({ ok: true, data: saved });
    })().catch((err) => {
      sendResponse({ ok: false, error: err instanceof Error ? err.message : String(err) });
    });
    return true;
  }
  return false;
});
