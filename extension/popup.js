var batchCancelled = false;

function setStatus(text, kind) {
  var el = document.getElementById("status");
  if (!el) return;
  el.textContent = text || "";
  el.className = "status" + (kind ? " " + kind : "");
}

function setResultLink(href, label) {
  var link = document.getElementById("openArticleLink");
  var textEl = document.getElementById("openArticleLinkText");
  if (!link) return;
  if (!href) {
    link.classList.add("hidden");
    link.removeAttribute("href");
    return;
  }
  link.href = href;
  if (textEl) {
    textEl.textContent = label || "在芸阁中打开";
  } else {
    link.textContent = label || "在芸阁中打开";
  }
  link.classList.remove("hidden");
}

function setBatchProgress(current, total) {
  var wrap = document.getElementById("batchProgressWrap");
  var bar = document.getElementById("batchProgressBar");
  if (!wrap || !bar) return;
  if (!total || total <= 0) {
    wrap.classList.add("hidden");
    bar.style.width = "0%";
    return;
  }
  wrap.classList.remove("hidden");
  bar.style.width = Math.min(100, Math.round((current / total) * 100)) + "%";
}

function normalizeServerURL(raw) {
  return String(raw || "").trim().replace(/\/+$/, "");
}

async function loadConfig() {
  var cfg = await chrome.storage.local.get(["serverUrl", "apiToken"]);
  var url = normalizeServerURL(cfg.serverUrl || "");
  document.getElementById("serverUrl").value = url;
  document.getElementById("apiToken").value = cfg.apiToken || "";
  var settingsPanel = document.getElementById("settingsPanel");
  if (!url) {
    settingsPanel.classList.remove("hidden");
  }
}

document.getElementById("toggleSettingsBtn").addEventListener("click", function () {
  document.getElementById("settingsPanel").classList.toggle("hidden");
});

document.getElementById("saveBtn").addEventListener("click", async function () {
  var url = normalizeServerURL(document.getElementById("serverUrl").value);
  var token = document.getElementById("apiToken").value.trim();
  await chrome.storage.local.set({ serverUrl: url, apiToken: token });
  document.getElementById("serverUrl").value = url;
  setStatus("已保存配置", "ok");
  if (url) {
    document.getElementById("settingsPanel").classList.add("hidden");
  }
});

document.getElementById("testBtn").addEventListener("click", async function () {
  var btn = document.getElementById("testBtn");
  var url = normalizeServerURL(document.getElementById("serverUrl").value);
  var token = document.getElementById("apiToken").value.trim();
  if (!url) {
    setStatus("请先填写服务地址", "err");
    return;
  }
  btn.disabled = true;
  setStatus("正在测试连接…");
  try {
    var headers = {};
    if (token) headers["Authorization"] = "Bearer " + token;
    var r = await fetch(url + "/api/v1/sites?limit=1", { headers: headers });
    if (r.ok) {
      setStatus("连接正常，鉴权通过", "ok");
    } else if (r.status === 401 || r.status === 403) {
      setStatus("服务可达，但 API 密钥无效或未填写（HTTP " + r.status + "）", "err");
    } else {
      setStatus("连接异常（HTTP " + r.status + "）", "err");
    }
  } catch (err) {
    setStatus("无法连接服务：" + (err && err.message ? err.message : "网络错误"), "err");
  } finally {
    btn.disabled = false;
  }
});

document.getElementById("clipBtn").addEventListener("click", async function () {
  var btn = document.getElementById("clipBtn");
  btn.disabled = true;
  setResultLink("");
  setStatus("正在提取当前页面与图片…");
  try {
    var tabs = await chrome.tabs.query({ active: true, currentWindow: true });
    var tab = tabs && tabs[0];
    if (!tab || !tab.id) {
      setStatus("未找到当前标签页", "err");
      return;
    }
    var resp = await chrome.runtime.sendMessage({ type: "YUNGE_CLIP_TAB", tabId: tab.id });
    if (resp && resp.ok && resp.data && resp.data.article) {
      var art = resp.data.article;
      setStatus("已归档：" + art.title, "ok");
      var cfg = await chrome.storage.local.get(["serverUrl"]);
      var base = normalizeServerURL(cfg.serverUrl || "");
      var publicID = art.short_id || art.id || "";
      if (base && publicID) {
        setResultLink(base + "/articles/" + encodeURIComponent(publicID), "在芸阁中打开");
      }
    } else {
      setStatus("剪藏失败：" + (resp && resp.error ? resp.error : "未知错误"), "err");
    }
  } catch (err) {
    setStatus("剪藏失败：" + (err && err.message ? err.message : "扩展通信异常"), "err");
  } finally {
    btn.disabled = false;
  }
});

document.getElementById("stopBatchBtn").addEventListener("click", function () {
  batchCancelled = true;
  setStatus("正在停止批量剪藏…");
});

document.getElementById("batchBtn").addEventListener("click", async function () {
  var lines = document.getElementById("batchUrls").value
    .split(/\r?\n/)
    .map(function (s) { return s.trim(); })
    .filter(function (s) { return s.startsWith("http://") || s.startsWith("https://"); });
  if (lines.length === 0) {
    setStatus("请先粘贴至少 1 条有效链接", "err");
    return;
  }
  var batchBtn = document.getElementById("batchBtn");
  var stopBtn = document.getElementById("stopBatchBtn");
  batchCancelled = false;
  batchBtn.disabled = true;
  stopBtn.classList.remove("hidden");
  setResultLink("");
  setBatchProgress(0, lines.length);

  var ok = 0;
  var fail = 0;
  var tab = await chrome.tabs.create({ url: "about:blank", active: false });
  try {
    for (var i = 0; i < lines.length; i += 1) {
      if (batchCancelled) {
        break;
      }
      setStatus("正在剪藏 (" + (i + 1) + " / " + lines.length + ")：" + lines[i]);
      await chrome.tabs.update(tab.id, { url: lines[i] });
      await new Promise(function (resolve) {
        var timeout = setTimeout(function () {
          chrome.tabs.onUpdated.removeListener(listener);
          chrome.tabs.onRemoved.removeListener(removedListener);
          resolve();
        }, 25000);
        var listener = function (tabId, info) {
          if (tabId === tab.id && info.status === "complete") {
            clearTimeout(timeout);
            chrome.tabs.onUpdated.removeListener(listener);
            chrome.tabs.onRemoved.removeListener(removedListener);
            setTimeout(resolve, 1200);
          }
        };
        var removedListener = function (tabId) {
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
      if (batchCancelled) {
        break;
      }
      var resp = await chrome.runtime.sendMessage({ type: "YUNGE_CLIP_TAB", tabId: tab.id });
      if (resp && resp.ok) {
        ok += 1;
      } else {
        fail += 1;
      }
      setBatchProgress(i + 1, lines.length);
    }
  } finally {
    if (tab && tab.id) {
      try { await chrome.tabs.remove(tab.id); } catch (_) {}
    }
    batchBtn.disabled = false;
    stopBtn.classList.add("hidden");
  }
  var prefix = batchCancelled ? "已停止批量剪藏：" : "批量剪藏完成：";
  setStatus(prefix + "成功 " + ok + "，失败 " + fail, fail > 0 ? "err" : "ok");
});

loadConfig();
