(function () {
  "use strict";

  function cssEsc(val) {
    if (window.CSS && typeof window.CSS.escape === "function") {
      return window.CSS.escape(String(val));
    }
    return String(val).replace(/["\\]/g, "\\$&");
  }

  function showInlineError(msg) {
    var main = document.querySelector(".main-pane");
    if (!main) {
      return;
    }
    var box = document.getElementById("js-inline-error");
    if (!box) {
      box = document.createElement("div");
      box.id = "js-inline-error";
      box.className = "flash flash-err";
      var txt = document.createElement("span");
      txt.className = "js-err-text";
      var closeBtn = document.createElement("button");
      closeBtn.type = "button";
      closeBtn.className = "flash-close";
      closeBtn.setAttribute("aria-label", "关闭提示");
      closeBtn.textContent = "×";
      closeBtn.addEventListener("click", function () { box.remove(); });
      box.appendChild(txt);
      box.appendChild(closeBtn);
      main.insertBefore(box, main.firstChild);
    }
    var textEl = box.querySelector(".js-err-text");
    if (textEl) {
      textEl.textContent = msg;
    }
  }

  function setupModeSwitch() {
    var mdBtn = document.getElementById("mode-md-btn");
    var cleanBtn = document.getElementById("mode-clean-btn");
    var mdPanel = document.getElementById("mode-md-panel");
    var cleanPanel = document.getElementById("mode-clean-panel");
    if (!mdBtn || !cleanBtn || !mdPanel || !cleanPanel) {
      return;
    }
    mdBtn.addEventListener("click", function () {
      mdBtn.classList.add("active");
      cleanBtn.classList.remove("active");
      mdPanel.style.display = "block";
      cleanPanel.style.display = "none";
    });
    cleanBtn.addEventListener("click", function () {
      cleanBtn.classList.add("active");
      mdBtn.classList.remove("active");
      mdPanel.style.display = "none";
      cleanPanel.style.display = "block";
      var frame = cleanPanel.querySelector("iframe[data-src]");
      if (frame && !frame.getAttribute("src")) {
        frame.setAttribute("src", frame.getAttribute("data-src"));
      }
    });
  }

  function setupLightbox() {
    var box = document.getElementById("lightbox");
    if (!box) {
      return;
    }
    var boxImg = box.querySelector("img");
    document.querySelectorAll(".reader-body img").forEach(function (img) {
      img.addEventListener("click", function () {
        boxImg.src = img.currentSrc || img.src;
        box.classList.add("open");
      });
    });
    box.addEventListener("click", function () {
      box.classList.remove("open");
      boxImg.src = "";
    });
    document.addEventListener("keydown", function (ev) {
      if (ev.key === "Escape" && box.classList.contains("open")) {
        box.classList.remove("open");
        boxImg.src = "";
      }
    });
  }

  function updateJobsLiveUI(data) {
    if (!data || !data.counts) {
      return;
    }
    var counts = data.counts;
    ["all", "queued", "running", "retrying", "done", "dead_letter", "canceled"].forEach(function (k) {
      var el = document.querySelector('[data-job-count="' + k + '"]');
      if (el && typeof counts[k] === "number") {
        el.textContent = String(counts[k]);
      }
    });
    if (!Array.isArray(data.hosts)) {
      return;
    }
    data.hosts.forEach(function (h) {
      var hostKey = cssEsc(h.host);
      var pctEl = document.querySelector('[data-host-pct="' + hostKey + '"]');
      if (pctEl) {
        pctEl.textContent = String(h.percent_done || 0) + "%";
      }
      var barEl = document.querySelector('[data-host-bar="' + hostKey + '"]');
      if (barEl) {
        barEl.style.width = String(h.percent_done || 0) + "%";
        if ((h.active_count || 0) === 0) {
          barEl.classList.add("done");
        } else {
          barEl.classList.remove("done");
        }
      }
      var statsEl = document.querySelector('[data-host-stats="' + hostKey + '"]');
      if (statsEl) {
        var parts = ["完成 " + (h.done || 0), "排队 " + (h.queued || 0)];
        if (h.running > 0) parts.push("执行中 " + h.running);
        if (h.retrying > 0) parts.push("重试 " + h.retrying);
        if (h.dead_letter > 0) parts.push("死信 " + h.dead_letter);
        if (h.canceled > 0) parts.push("已取消 " + h.canceled);
        if (h.eta_minutes > 0) parts.push("预计约 " + h.eta_minutes + " 分钟");
        statsEl.textContent = parts.join(" · ");
      }
      var curEl = document.querySelector('[data-host-current="' + hostKey + '"]');
      if (curEl) {
        if (h.current_url) {
          var prefix = h.current_status === "running" ? "正在抓" : (h.current_status === "retrying" ? "重试中" : "下一条");
          curEl.textContent = prefix + " #" + h.current_job_id + "：" + h.current_url;
        } else {
          curEl.textContent = "已全部处理完毕";
        }
      }
    });
  }

  function setButtonLoading(btn, labelText) {
    if (!btn) {
      return;
    }
    if (!btn.dataset.origText) {
      btn.dataset.origText = btn.textContent;
    }
    btn.disabled = true;
    btn.classList.add("is-loading");
    btn.textContent = "";
    var spin = document.createElement("span");
    spin.className = "btn-spinner";
    spin.setAttribute("aria-hidden", "true");
    var label = document.createElement("span");
    label.textContent = labelText || btn.dataset.origText || "处理中…";
    btn.appendChild(spin);
    btn.appendChild(label);
  }

  function resetButtonLoading(btn) {
    if (!btn) {
      return;
    }
    btn.disabled = false;
    btn.classList.remove("is-loading");
    if (btn.dataset.origText) {
      btn.textContent = btn.dataset.origText;
    }
  }

  function setupQueueAutoRefresh() {
    var badge = document.getElementById("sidebar-job-count");
    if (!badge) {
      return;
    }
    var initial = parseInt(badge.textContent || "0", 10);
    if (!initial || initial <= 0) {
      return;
    }
    var doneEl = document.querySelector('[data-job-count="done"]');
    var deadEl = document.querySelector('[data-job-count="dead_letter"]');
    var initDone = doneEl ? parseInt(doneEl.textContent || "0", 10) : null;
    var initDead = deadEl ? parseInt(deadEl.textContent || "0", 10) : null;
    var stalePill = document.getElementById("jobs-stale-pill");
    var intervalMs = location.pathname === "/jobs" ? 3000 : 2000;
    var timer = setInterval(function () {
      fetch("/api/v1/jobs?limit=1", { credentials: "same-origin" })
        .then(function (r) { return r.ok ? r.json() : null; })
        .then(function (data) {
          if (!data || !data.counts) {
            return;
          }
          var total = (data.counts.queued || 0) + (data.counts.running || 0) + (data.counts.retrying || 0);
          badge.textContent = String(total);
          if (location.pathname === "/jobs") {
            updateJobsLiveUI(data);
            if (stalePill) {
              var deltaDone = initDone !== null ? (data.counts.done || 0) - initDone : 0;
              var deltaDead = initDead !== null ? (data.counts.dead_letter || 0) - initDead : 0;
              if (deltaDone > 0 || deltaDead > 0) {
                var parts = [];
                if (deltaDone > 0) parts.push("已完成 +" + deltaDone);
                if (deltaDead > 0) parts.push("死信 +" + deltaDead);
                stalePill.textContent = "进度更新（" + parts.join("，") + "）· 点击刷新列表";
                stalePill.style.display = "inline-flex";
              } else {
                stalePill.style.display = "none";
              }
            }
          }
          if (total === 0) {
            clearInterval(timer);
            if (location.pathname === "/") {
              location.reload();
            }
          }
        })
        .catch(function () {});
    }, intervalMs);
  }

  function setupPrefixSelection() {
    var boxes = Array.from(document.querySelectorAll("input.prefix-cb"));
    var summary = document.getElementById("prefix-selected-summary");
    if (boxes.length === 0) {
      return;
    }
    function updateSummary() {
      if (!summary) {
        return;
      }
      var count = 0;
      var actionable = 0;
      var archived = 0;
      boxes.forEach(function (cb) {
        if (cb.checked) {
          count += 1;
          actionable += parseInt(cb.getAttribute("data-actionable") || "0", 10);
          archived += parseInt(cb.getAttribute("data-archived") || "0", 10);
        }
      });
      var text = "已选 " + count + " 个前缀：预计入队 " + actionable + " 篇";
      if (archived > 0) {
        text += "（自动跳过已归档 " + archived + " 篇）";
      }
      summary.textContent = text;
    }
    boxes.forEach(function (cb) {
      cb.addEventListener("change", updateSummary);
    });
    var btnAll = document.getElementById("prefix-select-all");
    var btnNone = document.getElementById("prefix-select-none");
    var btnDef = document.getElementById("prefix-select-default");
    if (btnAll) {
      btnAll.addEventListener("click", function () {
        boxes.forEach(function (cb) { cb.checked = true; });
        updateSummary();
      });
    }
    if (btnNone) {
      btnNone.addEventListener("click", function () {
        boxes.forEach(function (cb) { cb.checked = false; });
        updateSummary();
      });
    }
    if (btnDef) {
      btnDef.addEventListener("click", function () {
        boxes.forEach(function (cb) { cb.checked = cb.getAttribute("data-default") === "1"; });
        updateSummary();
      });
    }
    updateSummary();
  }

  function setupFormSubmitLoading() {
    var selector = [
      'form[action="/discover"]',
      'form[action="/capture"]',
      'form[action^="/discover/"][action$="/commit"]',
      'form[action="/manage/triage/rescan"]',
      'form[action="/import/bookmarks"]',
      'form[action="/import/linkding"]'
    ].join(", ");
    var forms = document.querySelectorAll(selector);
    function loadingLabel(action) {
      if (action === "/discover") return "探测中…";
      if (action === "/capture") return "剪藏中…";
      if (action.indexOf("/discover/") === 0 && action.slice(-7) === "/commit") return "入队中…";
      if (action === "/manage/triage/rescan") return "重扫中…";
      if (action === "/import/bookmarks") return "导入中…";
      if (action === "/import/linkding") return "拉取中…";
      return "处理中…";
    }
    forms.forEach(function (form) {
      form.addEventListener("submit", function (ev) {
        if (ev.defaultPrevented) {
          return;
        }
        var btn = form.querySelector('button[type="submit"]');
        if (!btn) {
          return;
        }
        if (btn.disabled) {
          ev.preventDefault();
          return;
        }
        var action = form.getAttribute("action") || "";
        setButtonLoading(btn, loadingLabel(action));
      });
    });
    window.addEventListener("pageshow", function () {
      document.querySelectorAll("button.is-loading").forEach(function (btn) {
        resetButtonLoading(btn);
      });
    });
  }

  function setupThemeToggle() {
    document.querySelectorAll("[data-theme-toggle]").forEach(function (btn) {
      btn.addEventListener("click", function () {
        var root = document.documentElement;
        var isDark = root.getAttribute("data-theme") === "dark";
        if (isDark) {
          root.removeAttribute("data-theme");
          try { localStorage.setItem("yunge_theme", "light"); } catch (e) {}
          scheduleUIPrefsSync();
        } else {
          root.setAttribute("data-theme", "dark");
          try { localStorage.setItem("yunge_theme", "dark"); } catch (e) {}
          scheduleUIPrefsSync();
        }
      });
    });
  }

  function setupFlashDismiss() {
    document.querySelectorAll(".flash").forEach(function (box) {
      var closeBtn = document.createElement("button");
      closeBtn.type = "button";
      closeBtn.className = "flash-close";
      closeBtn.setAttribute("aria-label", "关闭提示");
      closeBtn.textContent = "×";
      closeBtn.addEventListener("click", function () {
        box.remove();
      });
      box.appendChild(closeBtn);
    });
    if (window.history && window.history.replaceState && location.search) {
      var params = new URLSearchParams(location.search);
      if (params.has("msg") || params.has("err")) {
        params.delete("msg");
        params.delete("err");
        var next = location.pathname + (params.toString() ? "?" + params.toString() : "") + location.hash;
        window.history.replaceState(null, "", next);
      }
    }
  }

  function setupBackToTop() {
    var btn = document.getElementById("back-to-top");
    if (!btn) {
      return;
    }
    window.addEventListener("scroll", function () {
      if (window.scrollY > 360) {
        btn.classList.add("visible");
      } else {
        btn.classList.remove("visible");
      }
    }, { passive: true });
    btn.addEventListener("click", function () {
      window.scrollTo({ top: 0, behavior: "smooth" });
    });
  }

  function setupAjaxArticleActions() {
    function patchArticle(id, payload, cb, onErr) {
      fetch("/api/v1/articles/" + encodeURIComponent(id), {
        method: "PATCH",
        credentials: "same-origin",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload)
      })
        .then(function (r) {
          if (!r.ok) {
            throw new Error("HTTP " + r.status);
          }
          return r.json();
        })
        .then(function (data) { if (data) cb(data); })
        .catch(function (err) {
          if (typeof onErr === "function") onErr(err);
          showInlineError("操作失败，请稍后重试（" + (err && err.message ? err.message : "网络错误") + "）");
        });
    }

    document.querySelectorAll("[data-ajax-star]").forEach(function (btn) {
      btn.addEventListener("click", function () {
        var id = btn.getAttribute("data-ajax-star");
        var next = btn.getAttribute("data-starred") !== "1";
        patchArticle(id, { is_starred: next }, function (art) {
          var on = !!art.is_starred;
          btn.setAttribute("data-starred", on ? "1" : "0");
          btn.classList.toggle("active", on);
          var onLbl = btn.getAttribute("data-label-on") || "★";
          var offLbl = btn.getAttribute("data-label-off") || "☆";
          btn.textContent = on ? onLbl : offLbl;
          var row = btn.closest("[data-article-row]");
          if (row) {
            var starBadge = row.querySelector(".js-star-badge");
            if (starBadge) starBadge.style.display = on ? "" : "none";
          }
          if (on && art.triage_status === "normal") {
            syncTriageUI(id, "normal", true);
          }
        });
      });
    });

    function syncTriageUI(id, status, fromStar) {
      var idKey = cssEsc(id);
      var isLow = status === "low_value";
      document.querySelectorAll('[data-ajax-triage="' + idKey + '"]').forEach(function (tBtn) {
        var wasLow = tBtn.getAttribute("data-triage-next") === "normal";
        if (fromStar && !wasLow) {
          return;
        }
        var shouldRemove = tBtn.getAttribute("data-triage-remove") === "1";
        if (shouldRemove) {
          var tRow = tBtn.closest("[data-article-row]");
          if (tRow) {
            tRow.classList.add("triage-leaving");
            setTimeout(function () { tRow.remove(); }, 200);
            return;
          }
        }
        tBtn.setAttribute("data-triage-next", isLow ? "normal" : "low_value");
        tBtn.classList.toggle("active", isLow);
        var normalText = tBtn.getAttribute("data-triage-text-normal");
        var lowText = tBtn.getAttribute("data-triage-text-low");
        if (normalText && lowText) {
          tBtn.textContent = isLow ? normalText : lowText;
        } else {
          tBtn.textContent = isLow ? "↩" : "⊘";
          tBtn.setAttribute("title", isLow ? "恢复到正常清单" : "移入不重要清单");
          tBtn.setAttribute("aria-label", isLow ? "恢复到正常清单" : "移入不重要清单");
        }
      });
      var badge = document.querySelector(".js-triage-badge");
      if (badge && !isLow) {
        badge.remove();
      }
    }

    document.querySelectorAll("[data-ajax-triage]").forEach(function (btn) {
      btn.addEventListener("click", function () {
        var id = btn.getAttribute("data-ajax-triage");
        var next = btn.getAttribute("data-triage-next") || "low_value";
        patchArticle(id, { triage_status: next }, function (art) {
          syncTriageUI(id, art.triage_status || next, false);
        });
      });
    });

    document.querySelectorAll("[data-ajax-watch]").forEach(function (cb) {
      cb.addEventListener("change", function () {
        var id = cb.getAttribute("data-ajax-watch");
        var desired = !!cb.checked;
        patchArticle(id, { watch_enabled: desired }, function (art) {
          var on = !!art.watch_enabled;
          cb.checked = on;
          var hint = document.querySelector(".js-watch-hint");
          if (hint) {
            var siteWatch = hint.getAttribute("data-site-watch") === "1";
            var lastChecked = hint.getAttribute("data-last-checked") || "";
            var label = on ? "已开启单篇监听" : (siteWatch ? "已继承所属站点监听" : "未开启自动巡检");
            hint.textContent = label + (lastChecked ? " · 上次检测 " + lastChecked : "");
          }
        }, function () {
          cb.checked = !desired;
        });
      });
    });
  }

  function setupTriageDryRun() {
    var btn = document.getElementById("triage-dryrun-btn");
    var box = document.getElementById("triage-preview-box");
    if (!btn || !box) {
      return;
    }
    btn.addEventListener("click", function () {
      setButtonLoading(btn, "扫描中…");
      box.style.display = "block";
      box.textContent = "正在预览存量文章分拣结果…";
      fetch("/api/v1/triage/rescan", {
        method: "POST",
        credentials: "same-origin",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ dry_run: true })
      })
        .then(function (r) {
          var ct = (r.headers.get("content-type") || "").toLowerCase();
          if (ct.indexOf("application/json") !== -1) {
            return r.json().then(function (data) { return { ok: r.ok, data: data }; });
          }
          return r.text().then(function (txt) {
            return { ok: false, data: { error: (txt || "").trim().slice(0, 120) || ("HTTP " + r.status) } };
          });
        })
        .then(function (res) {
          box.textContent = "";
          if (!res.ok) {
            box.textContent = "预览失败：" + (res.data && res.data.error ? res.data.error : "未知错误");
            return;
          }
          var d = res.data || {};
          var summary = document.createElement("div");
          summary.textContent = "扫描 " + (d.scanned || 0) + " 篇（跳过人工锁定），命中 " + (d.matched || 0) + " 篇，拟变动 " + (d.changed || 0) + " 篇（移入不重要 " + (d.newly_low_value || 0) + " / 恢复正常 " + (d.restored_normal || 0) + "）。";
          box.appendChild(summary);
          if (Array.isArray(d.samples) && d.samples.length > 0) {
            var ul = document.createElement("ul");
            ul.className = "triage-preview-list";
            d.samples.forEach(function (s) {
              var li = document.createElement("li");
              var arrow = s.to_status === "low_value" ? "→ 不重要" : "→ 正常";
              var reason = s.rule_name || s.reason || "";
              li.textContent = "[" + (s.site_host || "") + "] " + (s.title || s.article_id) + " " + arrow + (reason ? "（" + reason + "）" : "");
              ul.appendChild(li);
            });
            box.appendChild(ul);
          }
        })
        .catch(function () {
          box.textContent = "预览请求失败，请检查网络。";
        })
        .finally(function () {
          resetButtonLoading(btn);
        });
    });
  }

  function setupSelectorTester() {
    var btn = document.getElementById("test-selector-btn");
    var urlInput = document.getElementById("selector-sample-url");
    var selInput = document.getElementById("discover-content-selector");
    var box = document.getElementById("selector-preview-box");
    if (!btn || !urlInput || !selInput || !box) {
      return;
    }
    btn.addEventListener("click", function () {
      var sampleURL = (urlInput.value || "").trim();
      var selector = (selInput.value || "").trim();
      if (!sampleURL) {
        box.style.display = "block";
        box.textContent = "请先填写一篇样例文章 URL。";
        return;
      }
      setButtonLoading(btn, "测试中…");
      box.style.display = "block";
      box.textContent = "正在拉取样例页面并解析…";
      fetch("/api/v1/sites/test-selector", {
        method: "POST",
        credentials: "same-origin",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ url: sampleURL, content_selector: selector })
      })
        .then(function (r) {
          var ct = (r.headers.get("content-type") || "").toLowerCase();
          if (ct.indexOf("application/json") !== -1) {
            return r.json().then(function (data) { return { ok: r.ok, data: data }; });
          }
          return r.text().then(function (txt) {
            return { ok: false, data: { error: (txt || "").trim().slice(0, 120) || ("HTTP " + r.status) } };
          });
        })
        .then(function (res) {
          if (!res.ok) {
            box.textContent = "测试失败：" + (res.data && res.data.error ? res.data.error : "未知错误");
            return;
          }
          var d = res.data || {};
          box.textContent = "匹配节点 " + (d.matched_count || 0) + " 个 · 提取约 " + (d.char_count || 0) + " 字\n" + (d.excerpt || "（无摘要）");
          box.style.whiteSpace = "pre-wrap";
        })
        .catch(function () {
          box.textContent = "测试请求失败，请检查网络。";
        })
        .finally(function () {
          resetButtonLoading(btn);
        });
    });
  }

  function setupSidebarResize() {
    var resizer = document.getElementById("sidebar-resizer");
    if (!resizer) {
      return;
    }
    var MIN_W = 200;
    var MAX_W = 480;
    var DEFAULT_W = 248;
    var dragging = false;

    function applyWidth(w, persist) {
      var clamped = Math.max(MIN_W, Math.min(MAX_W, Math.round(w)));
      document.documentElement.style.setProperty("--sidebar-width", clamped + "px");
      if (persist) {
        safeStorageSet("yunge_sidebar_width", String(clamped));
        scheduleUIPrefsSync();
      }
    }

    resizer.addEventListener("pointerdown", function (ev) {
      if (ev.button !== 0 || window.innerWidth <= 960) {
        return;
      }
      dragging = true;
      document.body.classList.add("sidebar-resizing");
      if (typeof resizer.setPointerCapture === "function") {
        try { resizer.setPointerCapture(ev.pointerId); } catch (e) {}
      }
      ev.preventDefault();
    });

    resizer.addEventListener("pointermove", function (ev) {
      if (!dragging) {
        return;
      }
      applyWidth(ev.clientX, false);
    });

    function stopDrag(ev) {
      if (!dragging) {
        return;
      }
      dragging = false;
      document.body.classList.remove("sidebar-resizing");
      if (ev && typeof ev.clientX === "number") {
        applyWidth(ev.clientX, true);
      }
    }

    resizer.addEventListener("pointerup", stopDrag);
    resizer.addEventListener("pointercancel", function () {
      dragging = false;
      document.body.classList.remove("sidebar-resizing");
    });
    resizer.addEventListener("dblclick", function () {
      document.documentElement.style.setProperty("--sidebar-width", DEFAULT_W + "px");
      try { localStorage.removeItem("yunge_sidebar_width"); } catch (e) {}
      scheduleUIPrefsSync({ sidebar_width: DEFAULT_W });
    });
  }

  function setupMobileDrawer() {
    var openBtn = document.getElementById("drawer-open-btn");
    var backdrop = document.getElementById("sidebar-backdrop");
    var sidebar = document.querySelector(".sidebar");
    if (!openBtn || !backdrop || !sidebar) {
      return;
    }
    function closeDrawer() {
      sidebar.classList.remove("drawer-open");
      backdrop.classList.remove("open");
    }
    openBtn.addEventListener("click", function () {
      sidebar.classList.add("drawer-open");
      backdrop.classList.add("open");
    });
    backdrop.addEventListener("click", closeDrawer);
    document.addEventListener("keydown", function (ev) {
      if (ev.key === "Escape") {
        closeDrawer();
      }
    });
  }

  function setupKeyboardShortcuts() {
    document.addEventListener("keydown", function (ev) {
      var t = ev.target;
      var tag = t && t.tagName ? t.tagName.toUpperCase() : "";
      if (ev.key === "Escape") {
        document.querySelectorAll("details.dropdown[open]").forEach(function (d) { d.removeAttribute("open"); });
        return;
      }
      if (ev.metaKey || ev.ctrlKey || ev.altKey) {
        return;
      }
      if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT" || (t && t.isContentEditable)) {
        return;
      }
      var lightbox = document.getElementById("lightbox");
      if (lightbox && lightbox.classList.contains("open")) {
        return;
      }
      var gsearchModal = document.getElementById("global-search-modal");
      if (gsearchModal && gsearchModal.classList.contains("open")) {
        return;
      }
      if (ev.key === "/") {
        var searchInput = document.querySelector('.main-pane input[name="q"]');
        if (searchInput) {
          ev.preventDefault();
          searchInput.focus();
          searchInput.select();
        } else if (gsearchModal) {
          ev.preventDefault();
          openGlobalSearchModal();
        }
      } else if (ev.key === "s") {
        if (!document.querySelector(".reader-article")) {
          return;
        }
        var starBtn = document.querySelector("[data-ajax-star]");
        if (starBtn) {
          ev.preventDefault();
          starBtn.click();
        }
      } else if (ev.key === "j") {
        var nextLink = document.querySelector("[data-nav-next]");
        if (nextLink && nextLink.href) {
          ev.preventDefault();
          location.href = nextLink.href;
        }
      } else if (ev.key === "k") {
        var prevLink = document.querySelector("[data-nav-prev]");
        if (prevLink && prevLink.href) {
          ev.preventDefault();
          location.href = prevLink.href;
        }
      }
    });
  }

  function setupCodeCopy() {
    document.querySelectorAll("[data-copy-code]").forEach(function (btn) {
      btn.addEventListener("click", function () {
        var box = btn.closest(".code-block, .math-block");
        if (!box) {
          return;
        }
        var codeEl = box.querySelector("pre code");
        var text = codeEl ? codeEl.textContent : "";
        if (!text) {
          return;
        }
        function markCopied() {
          var orig = btn.dataset.origText || btn.textContent;
          btn.dataset.origText = orig;
          btn.textContent = "已复制 ✓";
          setTimeout(function () {
            btn.textContent = orig;
          }, 1800);
        }
        if (navigator.clipboard && typeof navigator.clipboard.writeText === "function") {
          navigator.clipboard.writeText(text).then(markCopied).catch(function () {
            fallbackCopy(text, markCopied);
          });
        } else {
          fallbackCopy(text, markCopied);
        }
      });
    });

    function fallbackCopy(text, done) {
      var ta = document.createElement("textarea");
      ta.value = text;
      ta.setAttribute("readonly", "");
      ta.style.position = "fixed";
      ta.style.opacity = "0";
      document.body.appendChild(ta);
      ta.select();
      try {
        if (document.execCommand("copy")) {
          done();
        }
      } catch (e) {}
      document.body.removeChild(ta);
    }
  }

  function setupReadingProgress() {
    var bar = document.getElementById("reading-progress");
    if (!bar) {
      return;
    }
    function update() {
      var doc = document.documentElement;
      var max = doc.scrollHeight - window.innerHeight;
      var pct = max > 0 ? Math.min(100, Math.max(0, (window.scrollY / max) * 100)) : 0;
      bar.style.width = pct.toFixed(1) + "%";
    }
    window.addEventListener("scroll", update, { passive: true });
    window.addEventListener("resize", update, { passive: true });
    update();
  }

  function setupTOCScrollSpy() {
    var links = Array.from(document.querySelectorAll("[data-toc-link]"));
    if (links.length === 0 || typeof IntersectionObserver === "undefined") {
      return;
    }
    var headings = links
      .map(function (a) { return document.getElementById(a.getAttribute("data-toc-link")); })
      .filter(Boolean);
    if (headings.length === 0) {
      return;
    }
    function setActive(id) {
      links.forEach(function (a) {
        a.classList.toggle("active", a.getAttribute("data-toc-link") === id);
      });
    }
    var observer = new IntersectionObserver(function (entries) {
      entries.forEach(function (entry) {
        if (entry.isIntersecting && entry.target && entry.target.id) {
          setActive(entry.target.id);
        }
      });
    }, { rootMargin: "-10% 0px -75% 0px", threshold: 0 });
    headings.forEach(function (h) { observer.observe(h); });
  }

  function setupFontSizeControl() {
    var body = document.querySelector("#mode-md-panel .reader-body");
    var btns = Array.from(document.querySelectorAll("[data-font-size]"));
    if (!body || btns.length === 0) {
      return;
    }
    function apply(size, fromInit) {
      if (size !== "sm" && size !== "md" && size !== "lg") {
        size = "md";
      }
      body.classList.remove("font-sm", "font-md", "font-lg");
      body.classList.add("font-" + size);
      btns.forEach(function (b) {
        b.classList.toggle("active", b.getAttribute("data-font-size") === size);
      });
      try { localStorage.setItem("yunge_font_size", size); } catch (e) {}
      if (!fromInit) {
        scheduleUIPrefsSync();
      }
    }
    var saved = "md";
    try { saved = localStorage.getItem("yunge_font_size") || "md"; } catch (e) {}
    apply(saved, true);
    btns.forEach(function (b) {
      b.addEventListener("click", function () {
        apply(b.getAttribute("data-font-size"), false);
      });
    });
  }

  function safeStorageGet(key, fallback) {
    try {
      var v = localStorage.getItem(key);
      return v === null ? fallback : v;
    } catch (err) {
      return fallback;
    }
  }

  function safeStorageSet(key, val) {
    try {
      localStorage.setItem(key, val);
    } catch (err) {
      return;
    }
  }

  function setupListViewSwitch() {
    var btns = Array.from(document.querySelectorAll("[data-list-view-btn]"));
    if (btns.length === 0) {
      return;
    }
    function normalize(mode) {
      if (mode === "compact" || mode === "card") {
        return mode;
      }
      return "list";
    }
    function apply(mode, fromInit) {
      var next = normalize(mode);
      document.documentElement.setAttribute("data-list-view", next);
      btns.forEach(function (b) {
        b.classList.toggle("active", b.getAttribute("data-list-view-btn") === next);
      });
      safeStorageSet("yunge_list_view", next);
      if (!fromInit) {
        scheduleUIPrefsSync();
      }
    }
    apply(safeStorageGet("yunge_list_view", "list"), true);
    btns.forEach(function (b) {
      b.addEventListener("click", function () {
        apply(b.getAttribute("data-list-view-btn"), false);
      });
    });
  }

  function setupInternalLinkToggle() {
    var toggle = document.getElementById("internal-links-toggle");
    var article = document.querySelector("#mode-md-panel.reader-article");
    if (!toggle || !article) {
      return;
    }
    var links = Array.from(document.querySelectorAll('#mode-md-panel .reader-body a[data-internal-link="1"]'));
    function apply(enabled, fromInit) {
      toggle.checked = enabled;
      article.setAttribute("data-internal-links", enabled ? "on" : "off");
      links.forEach(function (a) {
        if (enabled) {
          var internalHref = a.getAttribute("data-internal-href");
          if (internalHref) {
            a.setAttribute("href", internalHref);
          }
          a.removeAttribute("target");
          a.removeAttribute("rel");
          a.setAttribute("title", a.getAttribute("data-internal-title") || "站内归档文章");
        } else {
          var origHref = a.getAttribute("data-original-href");
          if (origHref) {
            a.setAttribute("href", origHref);
          }
          a.setAttribute("target", "_blank");
          a.setAttribute("rel", "noopener noreferrer");
          var origTitle = a.getAttribute("data-original-title");
          if (origTitle !== null && origTitle !== "") {
            a.setAttribute("title", origTitle);
          } else {
            a.removeAttribute("title");
          }
        }
      });
      safeStorageSet("yunge_rewrite_internal_links", enabled ? "1" : "0");
      if (!fromInit) {
        scheduleUIPrefsSync();
      }
    }
    apply(safeStorageGet("yunge_rewrite_internal_links", "1") !== "0", true);
    toggle.addEventListener("change", function () {
      apply(!!toggle.checked, false);
    });
  }

  var uiPrefsTimer = null;

  function collectLocalWebUIPrefs(override) {
    var web = {};
    var theme = safeStorageGet("yunge_theme", "");
    if (theme === "light" || theme === "dark") {
      web.theme = theme;
    }
    var sw = parseInt(safeStorageGet("yunge_sidebar_width", ""), 10);
    if (sw >= 200 && sw <= 480) {
      web.sidebar_width = sw;
    }
    var fs = safeStorageGet("yunge_font_size", "");
    if (fs === "sm" || fs === "md" || fs === "lg") {
      web.font_size = fs;
    }
    var lv = safeStorageGet("yunge_list_view", "");
    if (lv === "list" || lv === "compact" || lv === "card") {
      web.list_view = lv;
    }
    var il = safeStorageGet("yunge_rewrite_internal_links", "");
    if (il === "1" || il === "0") {
      web.rewrite_internal_links = il === "1";
    }
    if (override && typeof override === "object") {
      Object.keys(override).forEach(function (k) { web[k] = override[k]; });
    }
    return web;
  }

  function pushLocalUIPrefsNow(override) {
    var web = collectLocalWebUIPrefs(override);
    return fetch("/api/v1/preferences/ui", {
      method: "PUT",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ mode: "merge", web: web })
    }).then(function (r) {
      if (!r.ok) {
        throw new Error("HTTP " + r.status);
      }
      return r.json();
    });
  }

  function scheduleUIPrefsSync(override) {
    if (uiPrefsTimer) {
      clearTimeout(uiPrefsTimer);
    }
    uiPrefsTimer = setTimeout(function () {
      uiPrefsTimer = null;
      pushLocalUIPrefsNow(override).catch(function (err) {
        if (window.console && typeof window.console.warn === "function") {
          window.console.warn("sync ui prefs failed:", err);
        }
      });
    }, 350);
  }

  function applyServerWebUIPrefs(web) {
    if (!web || typeof web !== "object") {
      return;
    }
    if (web.theme === "dark") {
      document.documentElement.setAttribute("data-theme", "dark");
      safeStorageSet("yunge_theme", "dark");
    } else if (web.theme === "light") {
      document.documentElement.removeAttribute("data-theme");
      safeStorageSet("yunge_theme", "light");
    }
    if (typeof web.sidebar_width === "number" && web.sidebar_width >= 200 && web.sidebar_width <= 480) {
      document.documentElement.style.setProperty("--sidebar-width", Math.round(web.sidebar_width) + "px");
      safeStorageSet("yunge_sidebar_width", String(Math.round(web.sidebar_width)));
    }
    if (web.font_size === "sm" || web.font_size === "md" || web.font_size === "lg") {
      safeStorageSet("yunge_font_size", web.font_size);
    }
    if (web.list_view === "list" || web.list_view === "compact" || web.list_view === "card") {
      document.documentElement.setAttribute("data-list-view", web.list_view);
      safeStorageSet("yunge_list_view", web.list_view);
    }
    if (typeof web.rewrite_internal_links === "boolean") {
      safeStorageSet("yunge_rewrite_internal_links", web.rewrite_internal_links ? "1" : "0");
    }
  }

  function setupReaderBackNavigation() {
    var key = "yunge_last_list_url";
    var path = location.pathname || "/";
    if (path === "/" || path.indexOf("/sites/") === 0 || path === "/search") {
      try {
        var params = new URLSearchParams(location.search || "");
        params.delete("msg");
        params.delete("err");
        var clean = path + (params.toString() ? "?" + params.toString() : "");
        sessionStorage.setItem(key, clean);
      } catch (err) {
        if (window.console && typeof window.console.warn === "function") {
          window.console.warn("store back url failed:", err);
        }
      }
    }
    var backBtn = document.getElementById("reader-back-btn");
    var delInput = document.getElementById("article-delete-return-to");
    if (!backBtn && !delInput) {
      return;
    }
    var saved = "";
    try {
      saved = sessionStorage.getItem(key) || "";
    } catch (err) {
      if (window.console && typeof window.console.warn === "function") {
        window.console.warn("read back url failed:", err);
      }
    }
    if (saved && saved.charAt(0) === "/" && saved.indexOf("//") !== 0 && saved.indexOf("/\\") !== 0 && saved.indexOf("/articles/") !== 0) {
      if (backBtn) {
        backBtn.setAttribute("href", saved);
      }
      if (delInput) {
        delInput.value = saved;
      }
    }
  }

  function setupBackupUIPrefsButtons() {
    var pushBtn = document.getElementById("ui-prefs-push-btn");
    var pullBtn = document.getElementById("ui-prefs-pull-btn");
    if (pushBtn) {
      pushBtn.addEventListener("click", function () {
        setButtonLoading(pushBtn, "同步中…");
        pushLocalUIPrefsNow()
          .then(function () {
            location.href = "/backup?msg=" + encodeURIComponent("已将当前浏览器界面偏好同步到服务端");
          })
          .catch(function (err) {
            resetButtonLoading(pushBtn);
            showInlineError("同步界面偏好失败：" + (err && err.message ? err.message : "网络错误"));
          });
      });
    }
    if (pullBtn) {
      pullBtn.addEventListener("click", function () {
        setButtonLoading(pullBtn, "应用中…");
        fetch("/api/v1/preferences/ui", { credentials: "same-origin" })
          .then(function (r) {
            if (!r.ok) throw new Error("HTTP " + r.status);
            return r.json();
          })
          .then(function (data) {
            applyServerWebUIPrefs(data && data.web ? data.web : {});
            location.href = "/backup?msg=" + encodeURIComponent("已将服务端界面偏好应用到当前浏览器");
          })
          .catch(function (err) {
            resetButtonLoading(pullBtn);
            showInlineError("读取界面偏好失败：" + (err && err.message ? err.message : "网络错误"));
          });
      });
    }
  }

  document.addEventListener("DOMContentLoaded", function () {
    setupThemeToggle();
    setupSidebarResize();
    setupFlashDismiss();
    setupModeSwitch();
    setupLightbox();
    setupQueueAutoRefresh();
    setupPrefixSelection();
    setupFormSubmitLoading();
    setupBackToTop();
    setupAjaxArticleActions();
    setupSelectorTester();
    setupMobileDrawer();
    setupKeyboardShortcuts();
    setupCodeCopy();
    setupReadingProgress();
    setupTOCScrollSpy();
    setupFontSizeControl();
    setupListViewSwitch();
    setupInternalLinkToggle();
    setupReaderBackNavigation();
    setupBackupUIPrefsButtons();
    setupTriageDryRun();
    setupDiffWorkbench();
    setupGlobalSearchModal();
    setupCopyButtons();
  });

  var openGlobalSearchModal = function () {};

  function appendMarkedSnippet(container, rawSnippet) {
    var text = String(rawSnippet || "");
    var parts = text.split(/(<mark>|<\/mark>)/);
    var inMark = false;
    parts.forEach(function (part) {
      if (part === "<mark>") {
        inMark = true;
      } else if (part === "</mark>") {
        inMark = false;
      } else if (part) {
        if (inMark) {
          var mark = document.createElement("mark");
          mark.textContent = part;
          container.appendChild(mark);
        } else {
          container.appendChild(document.createTextNode(part));
        }
      }
    });
  }

  function setupGlobalSearchModal() {
    var modal = document.getElementById("global-search-modal");
    var input = document.getElementById("gsearch-input");
    var resultsEl = document.getElementById("gsearch-results");
    var fullLink = document.getElementById("gsearch-full-link");
    if (!modal || !input || !resultsEl) {
      return;
    }

    var debounceTimer = null;
    var reqSeq = 0;
    var activeIdx = -1;
    var activeController = null;

    function isOpen() {
      return modal.classList.contains("open");
    }

    function setActive(idx) {
      var items = Array.from(resultsEl.querySelectorAll("a.gsearch-item"));
      items.forEach(function (el) { el.classList.remove("active"); });
      if (items.length === 0) {
        activeIdx = -1;
        return;
      }
      if (idx < 0) {
        idx = items.length - 1;
      } else if (idx >= items.length) {
        idx = 0;
      }
      activeIdx = idx;
      var target = items[activeIdx];
      target.classList.add("active");
      if (typeof target.scrollIntoView === "function") {
        target.scrollIntoView({ block: "nearest" });
      }
    }

    function renderMessage(msg) {
      resultsEl.textContent = "";
      var empty = document.createElement("div");
      empty.className = "gsearch-empty";
      empty.textContent = msg;
      resultsEl.appendChild(empty);
      activeIdx = -1;
    }

    function appendGroup(label, rows) {
      if (!rows || rows.length === 0) {
        return;
      }
      var group = document.createElement("div");
      group.className = "gsearch-group";
      var head = document.createElement("div");
      head.className = "gsearch-group-label";
      head.textContent = label;
      group.appendChild(head);
      rows.forEach(function (row) {
        var a = document.createElement("a");
        a.className = "gsearch-item";
        a.href = row.href;
        var title = document.createElement("div");
        title.className = "gsearch-item-title";
        title.textContent = row.title;
        a.appendChild(title);
        if (row.meta) {
          var meta = document.createElement("div");
          meta.className = "gsearch-item-meta";
          meta.textContent = row.meta;
          a.appendChild(meta);
        }
        if (row.snippet) {
          var snip = document.createElement("div");
          snip.className = "gsearch-item-snippet snippet";
          appendMarkedSnippet(snip, row.snippet);
          a.appendChild(snip);
        }
        group.appendChild(a);
      });
      resultsEl.appendChild(group);
    }

    function renderResults(data) {
      resultsEl.textContent = "";
      var total = data && data.counts ? (data.counts.total || 0) : 0;
      if (total === 0) {
        var emptyMsg = document.createElement("div");
        emptyMsg.className = "gsearch-empty";
        emptyMsg.textContent = "未找到匹配的文章、作者、博主、合集或标签。";
        resultsEl.appendChild(emptyMsg);
        activeIdx = -1;
        if (data && data.hidden_low_value > 0) {
          var emptyNote = document.createElement("div");
          emptyNote.className = "gsearch-note";
          var emptyNoteLink = document.createElement("a");
          emptyNoteLink.href = "/search?q=" + encodeURIComponent(data.query || "") + "&include_low_value=1";
          emptyNoteLink.textContent = "另有 " + data.hidden_low_value + " 篇匹配结果在「不重要」清单中，点击前往完整搜索页查看 →";
          emptyNote.appendChild(emptyNoteLink);
          resultsEl.appendChild(emptyNote);
        }
        return;
      }
      appendGroup("博主 / 站点", (data.sites || []).slice(0, 4).map(function (s) {
        return {
          href: "/sites/" + encodeURIComponent(s.short_id || s.id),
          title: s.title || s.host,
          meta: (s.host || "") + " · " + (s.article_count || 0) + " 篇"
        };
      }));
      appendGroup("作者", (data.authors || []).slice(0, 4).map(function (au) {
        var siteText = Array.isArray(au.sites) && au.sites.length > 0 ? " · " + au.sites.join(", ") : "";
        return {
          href: "/?author=" + encodeURIComponent(au.name || ""),
          title: au.name || "",
          meta: (au.article_count || 0) + " 篇" + siteText
        };
      }));
      appendGroup("专题合集", (data.collections || []).slice(0, 4).map(function (c) {
        return {
          href: "/?collection_id=" + encodeURIComponent(c.id),
          title: c.name || "",
          meta: (c.article_count || 0) + " 篇" + (c.description ? " · " + c.description : "")
        };
      }));
      appendGroup("标签", (data.tags || []).slice(0, 5).map(function (t) {
        return {
          href: "/?tag=" + encodeURIComponent(t.name || ""),
          title: "# " + (t.name || ""),
          meta: (t.article_count || 0) + " 篇"
        };
      }));
      appendGroup("文章", (data.articles || []).slice(0, 6).map(function (hit) {
        var art = hit.article || {};
        var bits = [];
        if (art.site_host) bits.push(art.site_host);
        if (art.author) bits.push(art.author);
        if (art.published_at) bits.push(String(art.published_at).slice(0, 10));
        return {
          href: "/articles/" + encodeURIComponent(art.short_id || art.id || ""),
          title: art.title || "(无标题)",
          meta: bits.join(" · "),
          snippet: hit.snippet || ""
        };
      }));
      if (data.hidden_low_value > 0) {
        var note = document.createElement("div");
        note.className = "gsearch-note";
        var noteLink = document.createElement("a");
        noteLink.href = "/search?q=" + encodeURIComponent(data.query || "") + "&include_low_value=1";
        noteLink.textContent = "另有 " + data.hidden_low_value + " 篇匹配结果在「不重要」清单中，点击前往完整搜索页查看 →";
        note.appendChild(noteLink);
        resultsEl.appendChild(note);
      }
      setActive(0);
    }

    function updateFullLink(q) {
      if (!fullLink) {
        return;
      }
      fullLink.href = q ? "/search?q=" + encodeURIComponent(q) : "/search";
    }

    function runQuery(rawQ) {
      var q = String(rawQ || "").trim();
      updateFullLink(q);
      if (activeController && typeof activeController.abort === "function") {
        activeController.abort();
      }
      if (!q) {
        renderMessage("输入关键词开始检索（支持 ↑/↓ 选择，Enter 打开，Esc 关闭）");
        return;
      }
      var seq = ++reqSeq;
      activeController = typeof AbortController !== "undefined" ? new AbortController() : null;
      var opts = { credentials: "same-origin" };
      if (activeController) {
        opts.signal = activeController.signal;
      }
      fetch("/api/v1/global-search?q=" + encodeURIComponent(q) + "&limit=6", opts)
        .then(function (r) {
          if (!r.ok) {
            throw new Error("HTTP " + r.status);
          }
          return r.json();
        })
        .then(function (data) {
          if (seq !== reqSeq) {
            return;
          }
          renderResults(data);
        })
        .catch(function (err) {
          if (err && err.name === "AbortError") {
            return;
          }
          if (seq !== reqSeq) {
            return;
          }
          renderMessage("检索请求失败，请稍后重试。");
        });
    }

    function open() {
      modal.classList.add("open");
      modal.setAttribute("aria-hidden", "false");
      document.body.classList.add("modal-open");
      input.focus();
      input.select();
      if (input.value.trim()) {
        runQuery(input.value);
      } else {
        updateFullLink("");
      }
    }

    function close() {
      modal.classList.remove("open");
      modal.setAttribute("aria-hidden", "true");
      document.body.classList.remove("modal-open");
      if (debounceTimer) {
        clearTimeout(debounceTimer);
        debounceTimer = null;
      }
      if (activeController && typeof activeController.abort === "function") {
        activeController.abort();
        activeController = null;
      }
    }

    openGlobalSearchModal = open;

    document.querySelectorAll("[data-open-search]").forEach(function (btn) {
      btn.addEventListener("click", function () {
        var sidebar = document.querySelector(".sidebar");
        var backdrop = document.getElementById("sidebar-backdrop");
        if (sidebar) sidebar.classList.remove("drawer-open");
        if (backdrop) backdrop.classList.remove("open");
        open();
      });
    });

    modal.querySelectorAll("[data-close-search]").forEach(function (el) {
      el.addEventListener("click", close);
    });

    input.addEventListener("input", function () {
      if (debounceTimer) {
        clearTimeout(debounceTimer);
      }
      var val = input.value;
      updateFullLink(val.trim());
      debounceTimer = setTimeout(function () {
        runQuery(val);
      }, 180);
    });

    input.addEventListener("keydown", function (ev) {
      // Ignore keys while an IME (e.g. Chinese pinyin) is composing candidates.
      if (ev.isComposing || ev.keyCode === 229) {
        return;
      }
      if (ev.key === "ArrowDown") {
        ev.preventDefault();
        setActive(activeIdx + 1);
      } else if (ev.key === "ArrowUp") {
        ev.preventDefault();
        setActive(activeIdx - 1);
      } else if (ev.key === "Enter") {
        var items = resultsEl.querySelectorAll("a.gsearch-item");
        if (activeIdx >= 0 && items[activeIdx]) {
          ev.preventDefault();
          location.href = items[activeIdx].href;
        } else if (input.value.trim()) {
          ev.preventDefault();
          location.href = "/search?q=" + encodeURIComponent(input.value.trim());
        }
      } else if (ev.key === "Escape") {
        ev.preventDefault();
        close();
      }
    });

    document.addEventListener("keydown", function (ev) {
      if ((ev.metaKey || ev.ctrlKey) && !ev.altKey && ev.key.toLowerCase() === "k") {
        ev.preventDefault();
        if (isOpen()) {
          close();
        } else {
          open();
        }
      } else if (ev.key === "Escape" && isOpen()) {
        ev.preventDefault();
        close();
      }
    });
  }

  function setupDiffWorkbench() {
    var root = document.querySelector(".diff-workbench");
    if (!root) {
      return;
    }
    var modeBtns = Array.from(document.querySelectorAll("[data-diff-mode-btn]"));
    var panels = {
      side: document.getElementById("diff-panel-side"),
      unified: document.getElementById("diff-panel-unified"),
      preview: document.getElementById("diff-panel-preview")
    };
    var prevBtn = document.getElementById("diff-prev-hunk");
    var nextBtn = document.getElementById("diff-next-hunk");
    var counter = document.getElementById("diff-hunk-counter");
    var collapseToggle = document.getElementById("diff-collapse-toggle");
    var ignoreWSToggle = document.getElementById("diff-ignore-ws");
    var fromSelect = document.getElementById("diff-from-select");
    var toSelect = document.getElementById("diff-to-select");
    var totalHunks = parseInt(root.getAttribute("data-changed-hunks") || "0", 10) || 0;
    var activeMode = "side";
    modeBtns.forEach(function (b) {
      if (b.classList.contains("active")) {
        activeMode = b.getAttribute("data-diff-mode-btn") || "side";
      }
    });
    var activeHunk = 0;

    function navigateWithParams(overrides) {
      var params = new URLSearchParams(location.search);
      Object.keys(overrides).forEach(function (k) {
        var val = overrides[k];
        if (val === "" || val === null || val === undefined) {
          params.delete(k);
        } else {
          params.set(k, val);
        }
      });
      location.href = location.pathname + "?" + params.toString();
    }

    function updateCounter() {
      if (counter) {
        counter.textContent = activeHunk + " / " + totalHunks;
      }
    }

    function setMode(mode) {
      if (!panels[mode]) {
        mode = "side";
      }
      activeMode = mode;
      Object.keys(panels).forEach(function (k) {
        if (panels[k]) {
          panels[k].style.display = k === mode ? "" : "none";
        }
      });
      modeBtns.forEach(function (b) {
        b.classList.toggle("active", b.getAttribute("data-diff-mode-btn") === mode);
      });
      if (window.history && window.history.replaceState) {
        var params = new URLSearchParams(location.search);
        params.set("mode", mode);
        window.history.replaceState(null, "", location.pathname + "?" + params.toString());
      }
      root.querySelectorAll(".rev-timeline a.rev-item").forEach(function (a) {
        try {
          var u = new URL(a.href, location.origin);
          u.searchParams.set("mode", mode);
          a.setAttribute("href", u.pathname + u.search);
        } catch (err) {
          return;
        }
      });
      highlightHunk(activeHunk, false);
    }

    function highlightHunk(idx, scroll) {
      root.querySelectorAll("tr.diff-hunk-active").forEach(function (tr) {
        tr.classList.remove("diff-hunk-active");
      });
      activeHunk = idx;
      updateCounter();
      if (idx <= 0) {
        return;
      }
      var panel = panels[activeMode];
      if (!panel) {
        return;
      }
      var rows = Array.from(panel.querySelectorAll('tr[data-hunk="' + idx + '"]'));
      rows.forEach(function (tr) { tr.classList.add("diff-hunk-active"); });
      if (scroll && rows.length > 0 && typeof rows[0].scrollIntoView === "function") {
        rows[0].scrollIntoView({ behavior: "smooth", block: "center" });
      }
    }

    function stepHunk(delta) {
      if (totalHunks <= 0 || activeMode === "preview") {
        return;
      }
      var next = activeHunk + delta;
      if (next < 1) {
        next = totalHunks;
      } else if (next > totalHunks) {
        next = 1;
      }
      highlightHunk(next, true);
    }

    modeBtns.forEach(function (b) {
      b.addEventListener("click", function () {
        setMode(b.getAttribute("data-diff-mode-btn") || "side");
      });
    });

    if (prevBtn) {
      prevBtn.addEventListener("click", function () { stepHunk(-1); });
    }
    if (nextBtn) {
      nextBtn.addEventListener("click", function () { stepHunk(1); });
    }

    root.querySelectorAll("[data-diff-expand]").forEach(function (btn) {
      btn.addEventListener("click", function () {
        var group = btn.getAttribute("data-diff-expand");
        if (!group) {
          return;
        }
        var gKey = cssEsc(group);
        root.querySelectorAll('[data-diff-group="' + gKey + '"]').forEach(function (tr) {
          tr.classList.remove("diff-hidden-row");
        });
        var triggerRow = btn.closest(".diff-collapse-row");
        if (triggerRow) {
          triggerRow.classList.add("diff-hidden-row");
        }
      });
    });

    if (collapseToggle) {
      collapseToggle.addEventListener("change", function () {
        var collapse = !!collapseToggle.checked;
        root.querySelectorAll(".diff-collapsed-row").forEach(function (tr) {
          tr.classList.toggle("diff-hidden-row", collapse);
        });
        root.querySelectorAll(".diff-collapse-row").forEach(function (tr) {
          tr.classList.toggle("diff-hidden-row", !collapse);
        });
      });
    }

    if (ignoreWSToggle) {
      ignoreWSToggle.addEventListener("change", function () {
        navigateWithParams({
          ignore_ws: ignoreWSToggle.checked ? "1" : "",
          mode: activeMode
        });
      });
    }
    if (fromSelect) {
      fromSelect.addEventListener("change", function () {
        navigateWithParams({ from: fromSelect.value, mode: activeMode });
      });
    }
    if (toSelect) {
      toSelect.addEventListener("change", function () {
        navigateWithParams({ to: toSelect.value, mode: activeMode });
      });
    }

    document.addEventListener("keydown", function (ev) {
      var t = ev.target;
      var tag = t && t.tagName ? t.tagName.toUpperCase() : "";
      if (ev.metaKey || ev.ctrlKey || ev.altKey) {
        return;
      }
      if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT" || (t && t.isContentEditable)) {
        return;
      }
      var lightbox = document.getElementById("lightbox");
      if (lightbox && lightbox.classList.contains("open")) {
        return;
      }
      if (ev.key === "n") {
        ev.preventDefault();
        stepHunk(1);
      } else if (ev.key === "p") {
        ev.preventDefault();
        stepHunk(-1);
      }
    });

    updateCounter();
  }

  function setupCopyButtons() {
    document.querySelectorAll("[data-copy-text]").forEach(function (btn) {
      btn.addEventListener("click", function () {
        var text = btn.getAttribute("data-copy-text") || "";
        var label = btn.getAttribute("data-copy-label") || "已复制";
        if (!text) return;
        var origText = btn.textContent;
        function done() {
          btn.textContent = label + " ✓";
          setTimeout(function () { btn.textContent = origText; }, 1600);
        }
        if (navigator.clipboard && typeof navigator.clipboard.writeText === "function") {
          navigator.clipboard.writeText(text).then(done).catch(function (err) {
            if (window.console && typeof window.console.warn === "function") {
              window.console.warn("clipboard write failed:", err);
            }
          });
          return;
        }
        var ta = document.createElement("textarea");
        ta.value = text;
        ta.style.position = "fixed";
        ta.style.opacity = "0";
        document.body.appendChild(ta);
        ta.select();
        try {
          if (document.execCommand("copy")) {
            done();
          }
        } catch (err) {
          if (window.console && typeof window.console.warn === "function") {
            window.console.warn("execCommand copy failed:", err);
          }
        }
        document.body.removeChild(ta);
      });
    });
  }
})();
