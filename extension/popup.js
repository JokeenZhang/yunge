function setStatus(text) {
  document.getElementById("status").textContent = text;
}

async function loadConfig() {
  const cfg = await chrome.storage.local.get(["serverUrl", "apiToken"]);
  document.getElementById("serverUrl").value = cfg.serverUrl || "";
  document.getElementById("apiToken").value = cfg.apiToken || "";
}

document.getElementById("saveBtn").addEventListener("click", async () => {
  await chrome.storage.local.set({
    serverUrl: document.getElementById("serverUrl").value.trim(),
    apiToken: document.getElementById("apiToken").value.trim()
  });
  setStatus("配置已保存");
});

document.getElementById("clipBtn").addEventListener("click", async () => {
  setStatus("正在提取当前页面与图片…");
  const [tab] = await chrome.tabs.query({ active: true, currentWindow: true });
  if (!tab || !tab.id) {
    setStatus("未找到活动标签页");
    return;
  }
  const resp = await chrome.runtime.sendMessage({ type: "YUNGE_CLIP_TAB", tabId: tab.id });
  if (resp && resp.ok) {
    setStatus(`已归档：${resp.data.article.title}`);
  } else {
    setStatus(`失败：${resp ? resp.error : "未知错误"}`);
  }
});

document.getElementById("batchBtn").addEventListener("click", async () => {
  const lines = document.getElementById("batchUrls").value
    .split(/\r?\n/)
    .map((s) => s.trim())
    .filter((s) => s.startsWith("http://") || s.startsWith("https://"));
  if (lines.length === 0) {
    setStatus("请先粘贴至少一个有效 URL");
    return;
  }
  let ok = 0;
  let fail = 0;
  const tab = await chrome.tabs.create({ url: "about:blank", active: false });
  try {
    for (let i = 0; i < lines.length; i += 1) {
      setStatus(`正在抓 (${i + 1}/${lines.length}): ${lines[i]}`);
      await chrome.tabs.update(tab.id, { url: lines[i] });
      await new Promise((resolve) => {
        const timeout = setTimeout(() => {
          chrome.tabs.onUpdated.removeListener(listener);
          chrome.tabs.onRemoved.removeListener(removedListener);
          resolve();
        }, 25000);
        const listener = (tabId, info) => {
          if (tabId === tab.id && info.status === "complete") {
            clearTimeout(timeout);
            chrome.tabs.onUpdated.removeListener(listener);
            chrome.tabs.onRemoved.removeListener(removedListener);
            setTimeout(resolve, 1200);
          }
        };
        const removedListener = (tabId) => {
          if (tabId === tab.id) {
            clearTimeout(timeout);
            chrome.tabs.onUpdated.removeListener(listener);
            chrome.tabs.onRemoved.removeListener(removedListener);
            resolve();
          }
        };
        chrome.tabs.onUpdated.addListener(listener);
        chrome.tabs.onRemoved.addListener(removedListener);
      });
      const resp = await chrome.runtime.sendMessage({ type: "YUNGE_CLIP_TAB", tabId: tab.id });
      if (resp && resp.ok) {
        ok += 1;
      } else {
        fail += 1;
      }
    }
  } finally {
    if (tab && tab.id) {
      await chrome.tabs.remove(tab.id);
    }
  }
  setStatus(`批抓完成：成功 ${ok}，失败 ${fail}`);
});

loadConfig();
