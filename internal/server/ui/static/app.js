(function () {
  "use strict";

  function prefersReducedMotion() {
    return !!(window.matchMedia && window.matchMedia("(prefers-reduced-motion: reduce)").matches);
  }

  function smoothScrollBehavior() {
    return prefersReducedMotion() ? "auto" : "smooth";
  }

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
    function applyMode(mode, shouldSync) {
      var isClean = mode === "clean";
      mdBtn.classList.toggle("active", !isClean);
      cleanBtn.classList.toggle("active", isClean);
      mdPanel.style.display = isClean ? "none" : "block";
      cleanPanel.style.display = isClean ? "block" : "none";
      if (isClean) {
        cancelReaderTOCJump();
        var frame = cleanPanel.querySelector("iframe[data-src]");
        if (frame && !frame.getAttribute("src")) {
          frame.setAttribute("src", frame.getAttribute("data-src"));
        }
      } else if (shouldSync) {
        syncReaderTOC({ forceScrollPanel: true });
      }
    }
    setReaderDisplayMode = applyMode;
    mdBtn.addEventListener("click", function () {
      applyMode("md", true);
    });
    cleanBtn.addEventListener("click", function () {
      applyMode("clean", true);
    });
  }

  function syncModalBodyLock() {
    var hasOpen = anyBlockingModalOpen();
    document.body.classList.toggle("modal-open", hasOpen);
  }

  function openUIModal(modal, focusEl) {
    if (!modal) return;
    modal._prevFocus = document.activeElement;
    modal.classList.add("open");
    modal.setAttribute("aria-hidden", "false");
    syncModalBodyLock();
    setTimeout(function () {
      if (focusEl && typeof focusEl.focus === "function") {
        focusEl.focus();
      } else {
        var first = modal.querySelector("button, [href], input, select, textarea, [tabindex]:not([tabindex='-1'])");
        if (first && typeof first.focus === "function") first.focus();
      }
    }, 20);
  }

  function closeUIModal(modal) {
    if (!modal) return;
    modal.classList.remove("open");
    modal.setAttribute("aria-hidden", "true");
    syncModalBodyLock();
    var prev = modal._prevFocus;
    modal._prevFocus = null;
    if (prev && prev.isConnected && typeof prev.focus === "function") {
      try { prev.focus(); } catch (_) {}
    }
  }

  function setupLightbox() {
    var box = document.getElementById("lightbox");
    if (!box) {
      return;
    }
    var boxImg = document.getElementById("lightbox-img") || box.querySelector("img");
    var closeBtn = document.getElementById("lightbox-close");
    var prevBtn = document.getElementById("lightbox-prev");
    var nextBtn = document.getElementById("lightbox-next");
    var captionEl = document.getElementById("lightbox-caption");
    var imgs = Array.from(document.querySelectorAll(".reader-body img"));
    var curIdx = -1;

    function showAt(idx) {
      if (imgs.length === 0) return;
      curIdx = (idx + imgs.length) % imgs.length;
      var img = imgs[curIdx];
      boxImg.classList.remove("is-zoomed");
      boxImg.src = img.currentSrc || img.src;
      boxImg.alt = img.alt || "预览图片";
      var multi = imgs.length > 1;
      if (prevBtn) prevBtn.classList.toggle("hidden", !multi);
      if (nextBtn) nextBtn.classList.toggle("hidden", !multi);
      if (captionEl) {
        var parts = [];
        if (multi) parts.push((curIdx + 1) + " / " + imgs.length);
        if (img.alt) parts.push(img.alt);
        captionEl.textContent = parts.join(" · ");
      }
    }

    function openAt(idx) {
      box._prevFocus = document.activeElement;
      showAt(idx);
      box.classList.add("open");
      box.setAttribute("aria-hidden", "false");
      syncModalBodyLock();
      if (closeBtn) closeBtn.focus();
    }

    closeLightbox = function () {
      if (!box.classList.contains("open")) return;
      box.classList.remove("open");
      box.setAttribute("aria-hidden", "true");
      boxImg.classList.remove("is-zoomed");
      boxImg.src = "";
      syncModalBodyLock();
      var prev = box._prevFocus;
      box._prevFocus = null;
      if (prev && prev.isConnected && typeof prev.focus === "function") {
        try { prev.focus(); } catch (_) {}
      }
    };

    imgs.forEach(function (img, idx) {
      img.addEventListener("click", function () {
        openAt(idx);
      });
    });

    boxImg.addEventListener("click", function (ev) {
      ev.stopPropagation();
      boxImg.classList.toggle("is-zoomed");
    });
    if (closeBtn) {
      closeBtn.addEventListener("click", function (ev) {
        ev.stopPropagation();
        closeLightbox();
      });
    }
    if (prevBtn) {
      prevBtn.addEventListener("click", function (ev) {
        ev.stopPropagation();
        showAt(curIdx - 1);
      });
    }
    if (nextBtn) {
      nextBtn.addEventListener("click", function (ev) {
        ev.stopPropagation();
        showAt(curIdx + 1);
      });
    }
    box.addEventListener("click", closeLightbox);
    document.addEventListener("keydown", function (ev) {
      if (!box.classList.contains("open")) return;
      if (ev.key === "ArrowLeft" && imgs.length > 1) {
        ev.preventDefault();
        showAt(curIdx - 1);
      } else if (ev.key === "ArrowRight" && imgs.length > 1) {
        ev.preventDefault();
        showAt(curIdx + 1);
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
      var isPaused = Boolean(h.paused);
      var cardEl = document.querySelector('[data-host-card="' + hostKey + '"]');
      if (cardEl) {
        cardEl.classList.toggle("is-paused", isPaused);
      }
      var pausedBadgeEl = document.querySelector('[data-host-paused="' + hostKey + '"]');
      if (pausedBadgeEl) {
        pausedBadgeEl.style.display = isPaused ? "inline-flex" : "none";
      }
      var isWaiting = !isPaused && h.slot_state === "waiting";
      var waitingBadgeEl = document.querySelector('[data-host-waiting="' + hostKey + '"]');
      if (waitingBadgeEl) {
        waitingBadgeEl.style.display = isWaiting ? "inline-flex" : "none";
      }
      var toggleFormEl = document.querySelector('[data-host-toggle-form="' + hostKey + '"]');
      var toggleBtnEl = document.querySelector('[data-host-toggle-btn="' + hostKey + '"]');
      if (toggleFormEl && toggleBtnEl) {
        toggleFormEl.setAttribute("action", isPaused ? "/jobs/resume-host" : "/jobs/pause-host");
        toggleBtnEl.textContent = isPaused ? "恢复该站" : "暂停该站";
        toggleBtnEl.classList.toggle("btn-primary", isPaused);
      }
      var pctEl = document.querySelector('[data-host-pct="' + hostKey + '"]');
      if (pctEl) {
        pctEl.textContent = String(h.percent_done || 0) + "%";
      }
      var barEl = document.querySelector('[data-host-bar="' + hostKey + '"]');
      if (barEl) {
        barEl.style.width = String(h.percent_done || 0) + "%";
        if ((h.active_count || 0) === 0) {
          barEl.classList.add("done");
          barEl.classList.remove("paused");
        } else {
          barEl.classList.remove("done");
          barEl.classList.toggle("paused", isPaused);
        }
      }
      var statsEl = document.querySelector('[data-host-stats="' + hostKey + '"]');
      if (statsEl) {
        var parts = ["完成 " + (h.done || 0), "排队 " + (h.queued || 0)];
        if (h.running > 0) parts.push("执行中 " + h.running);
        if (h.retrying > 0) parts.push("重试 " + h.retrying);
        if (h.dead_letter > 0) parts.push("多次失败 " + h.dead_letter);
        if (h.canceled > 0) parts.push("已取消 " + h.canceled);
        if (h.eta_minutes > 0) parts.push("预计约 " + h.eta_minutes + " 分钟");
        statsEl.textContent = parts.join(" · ");
      }
      var curEl = document.querySelector('[data-host-current="' + hostKey + '"]');
      if (curEl) {
        if (isPaused) {
          if (h.current_url && h.current_status === "running") {
            curEl.textContent = "正在收尾 #" + h.current_job_id + "：" + h.current_url + "（完成后暂停）";
          } else if ((h.active_count || 0) > 0) {
            curEl.textContent = "已暂停（剩余 " + h.active_count + " 条等待恢复）";
          } else {
            curEl.textContent = "已暂停";
          }
        } else if (isWaiting) {
          curEl.textContent = "等待槽位（前序站点完成或暂停后自动接替）";
        } else if (h.current_url) {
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
    if (!btn.classList.contains("is-loading")) {
      btn.dataset.origText = btn.textContent;
      btn._yungeOrigNodes = Array.from(btn.childNodes);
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

  function resetButtonLoading(btn, nextText) {
    if (!btn) {
      return;
    }
    btn.disabled = false;
    btn.classList.remove("is-loading");
    if (nextText !== undefined) {
      btn.textContent = nextText;
    } else if (Array.isArray(btn._yungeOrigNodes)) {
      btn.textContent = "";
      btn._yungeOrigNodes.forEach(function (node) {
        btn.appendChild(node);
      });
    } else if (btn.dataset.origText !== undefined) {
      btn.textContent = btn.dataset.origText;
    }
    delete btn._yungeOrigNodes;
    delete btn.dataset.origText;
  }

  function setupQueueAutoRefresh() {
    var badge = document.getElementById("sidebar-job-count");
    if (!badge) {
      return;
    }
    var doneBanner = document.getElementById("list-queue-done-banner");
    var refreshBtn = document.getElementById("list-queue-refresh-btn");
    var dismissBtn = document.getElementById("list-queue-dismiss-btn");
    if (refreshBtn) {
      refreshBtn.addEventListener("click", function () {
        location.reload();
      });
    }
    if (dismissBtn && doneBanner) {
      dismissBtn.addEventListener("click", function () {
        doneBanner.classList.remove("open");
      });
    }

    var timer = null;
    var pollFailCount = 0;

    function pollOnce() {
      var doneEl = document.querySelector('[data-job-count="done"]');
      var deadEl = document.querySelector('[data-job-count="dead_letter"]');
      var initDone = doneEl ? parseInt(doneEl.textContent || "0", 10) : null;
      var initDead = deadEl ? parseInt(deadEl.textContent || "0", 10) : null;
      var stalePill = document.getElementById("jobs-stale-pill");
      return function () {
        fetch("/api/v1/jobs?limit=1", { credentials: "same-origin" })
          .then(function (r) {
            if (!r.ok) {
              throw new Error("HTTP " + r.status);
            }
            return r.json();
          })
          .then(function (data) {
            if (!data || !data.counts) {
              return;
            }
            pollFailCount = 0;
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
                  if (deltaDead > 0) parts.push("多次失败 +" + deltaDead);
                  stalePill.textContent = "进度更新（" + parts.join("，") + "）· 点击刷新列表";
                  stalePill.style.display = "inline-flex";
                } else {
                  stalePill.style.display = "none";
                }
              }
            }
            if (total === 0) {
              if (timer !== null) {
                clearInterval(timer);
                timer = null;
              }
              if (location.pathname === "/" && doneBanner) {
                doneBanner.classList.add("open");
              }
            }
          })
          .catch(function (err) {
            pollFailCount += 1;
            if ((pollFailCount === 1 || pollFailCount % 10 === 0) && typeof console !== "undefined" && console.warn) {
              console.warn("[yunge] queue status poll failed:", err && err.message ? err.message : err);
            }
          });
      };
    }

    ensureQueuePolling = function () {
      if (timer !== null) {
        return;
      }
      if (doneBanner) {
        doneBanner.classList.remove("open");
      }
      var intervalMs = location.pathname === "/jobs" ? 3000 : 2000;
      timer = setInterval(pollOnce(), intervalMs);
    };

    var initial = parseInt(badge.textContent || "0", 10);
    if (initial > 0) {
      ensureQueuePolling();
    }
  }

  function setupDiscoveryStatusPolling() {
    var badge = document.getElementById("sidebar-discover-badge");
    if (!badge) {
      return;
    }
    var prevRunning = parseInt(badge.getAttribute("data-running") || "0", 10) || 0;
    var prevReady = parseInt(badge.getAttribute("data-ready") || "0", 10) || 0;
    var prevFailed = parseInt(badge.getAttribute("data-failed") || "0", 10) || 0;
    var timer = null;
    var inFlight = false;
    var pollFailCount = 0;

    function applySummary(summary) {
      var running = summary.running || 0;
      var ready = summary.ready || 0;
      var failed = summary.failed || 0;
      badge.setAttribute("data-running", String(running));
      badge.setAttribute("data-ready", String(ready));
      badge.setAttribute("data-failed", String(failed));
      badge.classList.remove("is-running", "is-ready", "is-failed", "is-empty");
      if (running > 0) {
        badge.classList.add("is-running");
        badge.textContent = "探测中";
      } else if (ready > 0) {
        badge.classList.add("is-ready");
        badge.textContent = "待确认 " + ready;
      } else if (failed > 0) {
        badge.classList.add("is-failed");
        badge.textContent = "失败";
      } else {
        badge.classList.add("is-empty");
        badge.textContent = "";
      }
    }

    function stop() {
      if (timer !== null) {
        clearInterval(timer);
        timer = null;
      }
    }

    function pollOnce() {
      if (inFlight) {
        return;
      }
      inFlight = true;
      fetch("/api/v1/discover/tasks", { credentials: "same-origin" })
        .then(function (r) {
          var ct = r.headers.get("content-type") || "";
          if (!r.ok || ct.indexOf("application/json") === -1) {
            throw new Error("HTTP " + r.status);
          }
          return r.json();
        })
        .then(function (data) {
          if (!data || !data.summary) {
            return;
          }
          pollFailCount = 0;
          var summary = data.summary;
          var tasks = Array.isArray(data.tasks) ? data.tasks : [];
          var running = summary.running || 0;
          var ready = summary.ready || 0;
          var failed = summary.failed || 0;
          applySummary(summary);

          if (location.pathname === "/discover") {
            var card = document.getElementById("discover-tasks-card");
            var activeID = card ? (card.getAttribute("data-discover-active-task") || "") : "";
            var activeStatus = card ? (card.getAttribute("data-discover-active-status") || "") : "";
            if (activeID && activeStatus === "running") {
              var updated = tasks.find(function (t) { return t.id === activeID; });
              if (updated && updated.status !== "running") {
                stop();
                window.location.href = "/discover?task_id=" + encodeURIComponent(activeID);
                return;
              }
            }
            if (running === 0 && prevRunning > 0) {
              stop();
              if (activeStatus !== "ready") {
                var nextTask = tasks.find(function (t) { return t.status === "ready"; }) || tasks[0];
                window.location.href = nextTask ? ("/discover?task_id=" + encodeURIComponent(nextTask.id)) : "/discover";
                return;
              }
              if (ready > prevReady) {
                showToast("另一项站点探测已完成，可在上方任务列表切换查看", { type: "success" });
              }
              if (failed > prevFailed) {
                showToast("另一项站点探测失败，可在上方任务列表查看原因", { type: "error" });
              }
            }
          } else {
            if (ready > prevReady) {
              showToast("站点探测已完成，可点击左侧「发现」查看并入队", { type: "success" });
            }
            if (failed > prevFailed) {
              showToast("站点探测失败，可点击左侧「发现」查看原因", { type: "error" });
            }
            if (running === 0) {
              stop();
            }
          }
          prevRunning = running;
          prevReady = ready;
          prevFailed = failed;
        })
        .catch(function (err) {
          pollFailCount += 1;
          if ((pollFailCount === 1 || pollFailCount % 10 === 0) && typeof console !== "undefined" && console.warn) {
            console.warn("[yunge] discovery status poll failed:", err && err.message ? err.message : err);
          }
          if (pollFailCount >= 5) {
            stop();
          }
        })
        .finally(function () {
          inFlight = false;
        });
    }

    if (prevRunning > 0) {
      timer = setInterval(pollOnce, 2500);
    }
  }

  function setupPrefixSelection() {
    var boxes = Array.from(document.querySelectorAll("input.prefix-cb"));
    var summary = document.getElementById("prefix-selected-summary");
    var onlyUnarchived = document.getElementById("prefix-only-unarchived");
    var includeIncomplete = document.getElementById("discover-include-incomplete");
    if (boxes.length === 0) {
      return;
    }
    function effectiveCounts(cb) {
      var baseActionable = parseInt(cb.getAttribute("data-actionable") || "0", 10);
      var incomplete = parseInt(cb.getAttribute("data-incomplete") || "0", 10);
      var archived = parseInt(cb.getAttribute("data-archived") || "0", 10);
      var withIncomplete = !!(includeIncomplete && includeIncomplete.checked);
      var effActionable = baseActionable + (withIncomplete ? incomplete : 0);
      var effArchived = Math.max(0, archived - (withIncomplete ? incomplete : 0));
      return { baseActionable: baseActionable, actionable: effActionable, archived: effArchived, incomplete: incomplete, withIncomplete: withIncomplete };
    }
    function syncAutoIncompleteChecks() {
      var withIncomplete = !!(includeIncomplete && includeIncomplete.checked);
      boxes.forEach(function (cb) {
        var baseActionable = parseInt(cb.getAttribute("data-actionable") || "0", 10);
        var incomplete = parseInt(cb.getAttribute("data-incomplete") || "0", 10);
        var defaultExcluded = cb.getAttribute("data-default-excluded") === "1";
        if (withIncomplete) {
          if (baseActionable === 0 && incomplete > 0 && !defaultExcluded && !cb.checked) {
            cb.checked = true;
            cb.setAttribute("data-auto-incomplete", "1");
          }
        } else if (cb.getAttribute("data-auto-incomplete") === "1") {
          cb.checked = false;
          cb.removeAttribute("data-auto-incomplete");
        }
      });
    }
    function updateViewAndSummary() {
      var hideDone = !!(onlyUnarchived && onlyUnarchived.checked);
      var count = 0;
      var actionable = 0;
      var archived = 0;
      boxes.forEach(function (cb) {
        var eff = effectiveCounts(cb);
        var row = cb.closest("tr.prefix-row");
        var shouldHide = hideDone && eff.actionable === 0;
        if (row) {
          var cell = row.querySelector(".js-prefix-actionable");
          if (cell) {
            cell.textContent = String(eff.actionable);
          }
          var archCell = row.querySelector(".js-prefix-archived");
          if (archCell) {
            archCell.textContent = String(eff.archived);
            if (!eff.withIncomplete && eff.incomplete > 0) {
              var span = document.createElement("span");
              span.className = "muted";
              span.textContent = "（含缺图/异常/失败 " + eff.incomplete + "）";
              archCell.appendChild(document.createTextNode(" "));
              archCell.appendChild(span);
            }
          }
          row.classList.toggle("is-hidden", shouldHide);
        }
        if (shouldHide && cb.checked) {
          cb.checked = false;
          cb.removeAttribute("data-auto-incomplete");
        }
        if (cb.checked) {
          count += 1;
          actionable += eff.actionable;
          archived += eff.archived;
        }
      });
      if (!summary) {
        return;
      }
      var text = "已选 " + count + " 个前缀：预计入队 " + actionable + " 篇";
      if (archived > 0) {
        text += "（自动跳过已归档 " + archived + " 篇）";
      }
      summary.textContent = text;
    }
    boxes.forEach(function (cb) {
      cb.addEventListener("change", function () {
        cb.removeAttribute("data-auto-incomplete");
        updateViewAndSummary();
      });
    });
    if (onlyUnarchived) {
      onlyUnarchived.addEventListener("change", updateViewAndSummary);
    }
    if (includeIncomplete) {
      includeIncomplete.addEventListener("change", function () {
        syncAutoIncompleteChecks();
        updateViewAndSummary();
      });
    }
    var btnAll = document.getElementById("prefix-select-all");
    var btnNone = document.getElementById("prefix-select-none");
    var btnDef = document.getElementById("prefix-select-default");
    if (btnAll) {
      btnAll.addEventListener("click", function () {
        var hideDone = !!(onlyUnarchived && onlyUnarchived.checked);
        boxes.forEach(function (cb) {
          var row = cb.closest("tr.prefix-row");
          var hidden = hideDone && row && row.classList.contains("is-hidden");
          cb.checked = !hidden;
          cb.removeAttribute("data-auto-incomplete");
        });
        updateViewAndSummary();
      });
    }
    if (btnNone) {
      btnNone.addEventListener("click", function () {
        boxes.forEach(function (cb) {
          cb.checked = false;
          cb.removeAttribute("data-auto-incomplete");
        });
        updateViewAndSummary();
      });
    }
    if (btnDef) {
      btnDef.addEventListener("click", function () {
        var withIncomplete = !!(includeIncomplete && includeIncomplete.checked);
        boxes.forEach(function (cb) {
          var baseActionable = parseInt(cb.getAttribute("data-actionable") || "0", 10);
          var incomplete = parseInt(cb.getAttribute("data-incomplete") || "0", 10);
          var defaultExcluded = cb.getAttribute("data-default-excluded") === "1";
          var isDef = cb.getAttribute("data-default") === "1";
          var autoInc = withIncomplete && baseActionable === 0 && incomplete > 0 && !defaultExcluded;
          cb.checked = isDef || autoInc;
          if (autoInc && !isDef) {
            cb.setAttribute("data-auto-incomplete", "1");
          } else {
            cb.removeAttribute("data-auto-incomplete");
          }
        });
        updateViewAndSummary();
      });
    }
    updateViewAndSummary();
  }

  function setupFormSubmitLoading() {
    var selector = [
      'form[action="/discover"]',
      'form[action="/capture"]',
      'form[action^="/discover/"][action$="/commit"]',
      'form[action="/manage/triage/rescan"]',
      'form[action="/import/bookmarks"]',
      'form[action="/import/linkding"]',
      'form[action^="/manage/sites/"]',
      'form[action^="/sites/"][action$="/sync"]'
    ].join(", ");
    var forms = document.querySelectorAll(selector);
    function loadingLabel(action) {
      if (action === "/discover") return "探测中…";
      if (action === "/capture") return "剪藏中…";
      if (action.indexOf("/discover/") === 0 && action.slice(-7) === "/commit") return "入队中…";
      if (action === "/manage/triage/rescan") return "重扫中…";
      if (action === "/import/bookmarks") return "导入中…";
      if (action === "/import/linkding") return "拉取中…";
      if (action.slice(-8) === "/migrate") return "迁移中…";
      if (action.slice(-5) === "/sync") return "提交中…";
      if (action.slice(-7) === "/delete") return "删除中…";
      if (action.indexOf("/manage/sites/") === 0) return "保存中…";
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

  var THEME_ORDER = ["light", "sepia", "dark", "auto"];
  var THEME_META = {
    light: { label: "素笺", icon: "◐" },
    sepia: { label: "芸纸", icon: "▤" },
    dark: { label: "松烟", icon: "☾" },
    auto: { label: "跟随系统", icon: "◐" }
  };

  function resolveEffectiveTheme(theme) {
    if (theme === "auto") {
      if (window.matchMedia && window.matchMedia("(prefers-color-scheme: dark)").matches) {
        return "dark";
      }
      return "light";
    }
    return theme === "dark" || theme === "sepia" ? theme : "light";
  }

  function currentTheme() {
    var stored = safeStorageGet("yunge_theme", "");
    if (stored === "auto" || stored === "dark" || stored === "sepia" || stored === "light") {
      return stored;
    }
    var attr = document.documentElement.getAttribute("data-theme");
    if (attr === "dark" || attr === "sepia") {
      return attr;
    }
    return "light";
  }

  function applyTheme(theme, persist) {
    var pref = theme === "dark" || theme === "sepia" || theme === "auto" ? theme : "light";
    var effective = resolveEffectiveTheme(pref);
    var root = document.documentElement;
    if (effective === "light") {
      root.removeAttribute("data-theme");
    } else {
      root.setAttribute("data-theme", effective);
    }
    var meta = THEME_META[pref];
    document.querySelectorAll("[data-theme-toggle]").forEach(function (btn) {
      if (!btn.querySelector("svg")) {
        if (btn.getAttribute("data-theme-show-label") === "1") {
          btn.textContent = meta.icon + " " + meta.label;
        } else {
          btn.textContent = meta.icon;
        }
      }
      btn.setAttribute("title", "当前主题：" + meta.label + "（点击切换：素笺 / 芸纸 / 松烟 / 跟随系统）");
      btn.setAttribute("aria-label", "切换主题，当前为" + meta.label);
    });
    document.querySelectorAll("[data-theme-set]").forEach(function (btn) {
      var active = btn.getAttribute("data-theme-set") === pref;
      btn.classList.toggle("active", active);
      btn.setAttribute("aria-pressed", active ? "true" : "false");
    });
    if (persist) {
      safeStorageSet("yunge_theme", pref);
      scheduleUIPrefsSync();
    }
  }

  function showToast(message, opts) {
    opts = opts || {};
    var container = document.getElementById("toast-container");
    if (!container) {
      if (opts.type === "error") {
        showInlineError(message);
      }
      return;
    }
    // Cap simultaneous visible toasts at 3, dismissing oldest non-error toast first.
    var existing = Array.from(container.querySelectorAll(".toast:not(.is-leaving)"));
    while (existing.length >= 3) {
      var candidate = existing.find(function (el) { return !el.classList.contains("toast-err"); }) || existing[0];
      if (!candidate) break;
      candidate.remove();
      existing = existing.filter(function (el) { return el !== candidate; });
    }

    var toast = document.createElement("div");
    var typeCls = "";
    if (opts.type === "error") typeCls = " toast-err";
    else if (opts.type === "success") typeCls = " toast-ok";
    else if (opts.type === "warn") typeCls = " toast-warn";
    toast.className = "toast" + typeCls;
    toast.setAttribute("role", opts.type === "error" ? "alert" : "status");

    var textEl = document.createElement("span");
    textEl.textContent = String(message || "");
    toast.appendChild(textEl);

    var dismissed = false;
    var timer = null;
    var defaultDur = opts.type === "error" ? 6500 : (opts.onUndo ? 5000 : 3000);
    var duration = typeof opts.duration === "number" ? opts.duration : defaultDur;

    function dismiss() {
      if (dismissed) return;
      dismissed = true;
      if (timer) {
        clearTimeout(timer);
        timer = null;
      }
      if (prefersReducedMotion()) {
        toast.remove();
        return;
      }
      toast.classList.add("is-leaving");
      setTimeout(function () {
        toast.remove();
      }, 130);
    }

    function startTimer() {
      if (timer) clearTimeout(timer);
      timer = setTimeout(dismiss, duration);
    }

    if (typeof opts.onUndo === "function") {
      var undoBtn = document.createElement("button");
      undoBtn.type = "button";
      undoBtn.className = "toast-undo";
      undoBtn.textContent = opts.undoLabel || "撤销";
      undoBtn.addEventListener("click", function () {
        dismiss();
        opts.onUndo();
      });
      toast.appendChild(undoBtn);
    }

    if (opts.type === "error") {
      var closeBtn = document.createElement("button");
      closeBtn.type = "button";
      closeBtn.className = "toast-close";
      closeBtn.setAttribute("aria-label", "关闭提示");
      var svgNS = "http://www.w3.org/2000/svg";
      var svg = document.createElementNS(svgNS, "svg");
      svg.setAttribute("viewBox", "0 0 24 24");
      svg.setAttribute("width", "14");
      svg.setAttribute("height", "14");
      svg.setAttribute("fill", "none");
      svg.setAttribute("stroke", "currentColor");
      svg.setAttribute("stroke-width", "1.75");
      svg.setAttribute("stroke-linecap", "round");
      svg.setAttribute("stroke-linejoin", "round");
      svg.setAttribute("aria-hidden", "true");
      svg.classList.add("ui-icon");
      var p1 = document.createElementNS(svgNS, "path");
      p1.setAttribute("d", "M18 6 6 18");
      var p2 = document.createElementNS(svgNS, "path");
      p2.setAttribute("d", "m6 6 12 12");
      svg.appendChild(p1);
      svg.appendChild(p2);
      closeBtn.appendChild(svg);
      closeBtn.addEventListener("click", dismiss);
      toast.appendChild(closeBtn);
    }

    toast.addEventListener("mouseenter", function () {
      if (timer) {
        clearTimeout(timer);
        timer = null;
      }
    });
    toast.addEventListener("mouseleave", function () {
      if (!dismissed) startTimer();
    });

    container.appendChild(toast);
    startTimer();
  }

  function setupThemeToggle() {
    applyTheme(currentTheme(), false);
    if (window.matchMedia) {
      var darkMQ = window.matchMedia("(prefers-color-scheme: dark)");
      var onSchemeChange = function () {
        if (currentTheme() === "auto") {
          applyTheme("auto", false);
        }
      };
      if (typeof darkMQ.addEventListener === "function") {
        darkMQ.addEventListener("change", onSchemeChange);
      } else if (typeof darkMQ.addListener === "function") {
        darkMQ.addListener(onSchemeChange);
      }
    }
    document.querySelectorAll("[data-theme-toggle]").forEach(function (btn) {
      btn.addEventListener("click", function () {
        var cur = currentTheme();
        var idx = THEME_ORDER.indexOf(cur);
        var next = THEME_ORDER[(idx + 1) % THEME_ORDER.length];
        applyTheme(next, true);
        showToast("已切换至「" + THEME_META[next].label + "」主题");
      });
    });
    document.querySelectorAll("[data-theme-set]").forEach(function (btn) {
      btn.addEventListener("click", function () {
        var target = btn.getAttribute("data-theme-set");
        if (!THEME_META[target]) return;
        applyTheme(target, true);
        showToast("已切换至「" + THEME_META[target].label + "」主题");
      });
    });
  }

  function setupFlashDismiss() {
    document.querySelectorAll(".flash:not([data-flash-managed])").forEach(function (box) {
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
      if (params.has("msg") || params.has("err") || params.has("recapture_site")) {
        params.delete("msg");
        params.delete("err");
        params.delete("recapture_site");
        var next = location.pathname + (params.toString() ? "?" + params.toString() : "") + location.hash;
        window.history.replaceState(null, "", next);
      }
    }
    document.querySelectorAll(".js-dismiss-managed-banner").forEach(function (btn) {
      btn.addEventListener("click", function () {
        var box = btn.closest("[data-flash-managed]");
        if (box) box.remove();
      });
    });
  }

  function bumpSidebarJobCount(delta) {
    if (!delta || delta <= 0) return;
    var badge = document.getElementById("sidebar-job-count");
    if (badge) {
      var cur = parseInt((badge.textContent || "0").trim(), 10);
      if (!Number.isFinite(cur) || cur < 0) cur = 0;
      badge.textContent = String(cur + delta);
    }
    ensureQueuePolling();
  }

  function setupManageRecaptureBanner() {
    document.querySelectorAll(".manage-recapture-form").forEach(function (form) {
      form.addEventListener("submit", function (ev) {
        var btn = form.querySelector(".js-site-recapture-btn");
        if (!btn) return;
        ev.preventDefault();
        var runSubmit = function () {
          setButtonLoading(btn, "入队中…");
          var fd = new FormData(form);
          fetch(form.action, {
            method: "POST",
            credentials: "same-origin",
            headers: {
              "Accept": "application/json",
              "X-Requested-With": "fetch",
              "Content-Type": "application/x-www-form-urlencoded;charset=UTF-8"
            },
            body: new URLSearchParams(fd).toString()
          })
            .then(function (r) {
              return r.json().then(function (data) { return { ok: r.ok, status: r.status, data: data }; });
            })
            .then(function (res) {
              if (!res.ok || !res.data || res.data.ok === false) {
                showToast((res.data && res.data.error) || ("重抓入队失败（HTTP " + res.status + "）"), { type: "error" });
                resetButtonLoading(btn);
                return;
              }
              var box = form.closest(".manage-recapture-banner");
              if (box) box.remove();
              if (res.data.enqueued > 0) {
                bumpSidebarJobCount(res.data.enqueued);
              }
              showToast(res.data.message || "已加入重抓队列");
            })
            .catch(function () {
              resetButtonLoading(btn);
              showToast("网络错误，重抓入队失败", { type: "error" });
            });
        };
        var confirmMsg = form.getAttribute("data-confirm");
        if (confirmMsg) {
          yungeConfirm({
            title: form.getAttribute("data-confirm-title") || "请确认操作",
            message: confirmMsg,
            confirmText: form.getAttribute("data-confirm-ok") || "确认",
            danger: form.getAttribute("data-confirm-danger") === "1"
          }).then(function (ok) {
            if (ok) runSubmit();
          });
        } else {
          runSubmit();
        }
      });
    });
  }

  function setupDegradationBanner() {
    var banner = document.getElementById("degradation-banner");
    if (!banner) return;
    var actionsWrap = banner.querySelector(".degradation-banner-actions");
    var allBtns = Array.from(banner.querySelectorAll("button"));
    var busy = false;

    function lockAll(activeBtn, loadingLabel) {
      busy = true;
      allBtns.forEach(function (b) {
        if (b !== activeBtn) b.disabled = true;
      });
      if (activeBtn && loadingLabel) {
        setButtonLoading(activeBtn, loadingLabel);
      }
    }

    function unlockAll(activeBtn) {
      busy = false;
      if (activeBtn) resetButtonLoading(activeBtn);
      allBtns.forEach(function (b) {
        if (b.getAttribute("data-permanently-disabled") !== "1") {
          b.disabled = false;
        }
      });
    }

    function showWaitingState(msg) {
      if (!actionsWrap) return;
      actionsWrap.textContent = "";
      var span = document.createElement("span");
      span.className = "degradation-banner-status";
      span.textContent = msg || "已加入重抓队列，完成后刷新页面查看最新内容";
      actionsWrap.appendChild(span);
    }

    function enqueueRecapture(btn, url, params) {
      lockAll(btn, "入队中…");
      fetch(url, {
        method: "POST",
        credentials: "same-origin",
        headers: {
          "Accept": "application/json",
          "X-Requested-With": "fetch",
          "Content-Type": "application/x-www-form-urlencoded;charset=UTF-8"
        },
        body: new URLSearchParams(params).toString()
      })
        .then(function (r) {
          return r.json().then(function (data) { return { ok: r.ok, status: r.status, data: data }; });
        })
        .then(function (res) {
          if (!res.ok || !res.data || res.data.ok === false) {
            unlockAll(btn);
            showToast((res.data && res.data.error) || ("重抓入队失败（HTTP " + res.status + "）"), { type: "error" });
            return;
          }
          ensureQueuePolling();
          showWaitingState("已加入重抓队列，完成后刷新页面查看最新内容");
          showToast(res.data.message || "已加入重抓队列");
        })
        .catch(function () {
          unlockAll(btn);
          showToast("网络错误，重抓入队失败", { type: "error" });
        });
    }

    var browserBtn = banner.querySelector(".js-guard-browser-recapture");
    if (browserBtn) {
      browserBtn.addEventListener("click", function () {
        if (busy) return;
        enqueueRecapture(browserBtn, browserBtn.getAttribute("data-recapture-url"), { engine: "browser" });
      });
    }

    var forceBtn = banner.querySelector(".js-guard-force-recapture");
    if (forceBtn) {
      forceBtn.addEventListener("click", function () {
        if (busy || forceBtn.disabled) return;
        var targetURL = forceBtn.getAttribute("data-recapture-url");
        var guardEngine = forceBtn.getAttribute("data-guard-engine") || "static";
        yungeConfirm({
          title: "强制覆写这篇文章？",
          message: "将忽略质量检测拦截并用新抓取结果替换当前正文；当前版本会自动归入「历史版本」，可随时对比或恢复。",
          confirmText: "确认强制覆写",
          danger: true
        }).then(function (confirmed) {
          if (!confirmed) return;
          enqueueRecapture(forceBtn, targetURL, { engine: guardEngine, force: "1" });
        });
      });
    }

    var dismissBtn = banner.querySelector(".js-guard-dismiss");
    if (dismissBtn) {
      dismissBtn.addEventListener("click", function () {
        if (busy) return;
        lockAll(dismissBtn, "处理中…");
        fetch(dismissBtn.getAttribute("data-dismiss-url"), {
          method: "POST",
          credentials: "same-origin",
          headers: {
            "Accept": "application/json",
            "X-Requested-With": "fetch"
          }
        })
          .then(function (r) {
            return r.json().then(function (data) { return { ok: r.ok, status: r.status, data: data }; });
          })
          .then(function (res) {
            if (!res.ok || (res.data && res.data.ok === false)) {
              unlockAll(dismissBtn);
              showToast((res.data && res.data.error) || ("忽略失败（HTTP " + res.status + "）"), { type: "error" });
              return;
            }
            banner.remove();
            showToast("已忽略拦截提示");
          })
          .catch(function () {
            unlockAll(dismissBtn);
            showToast("网络错误，忽略提示失败", { type: "error" });
          });
      });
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
      window.scrollTo({ top: 0, behavior: smoothScrollBehavior() });
    });
  }

  function setupAjaxArticleActions() {
    function patchArticle(id, payload, cb, onErr, onFinally) {
      return fetch("/api/v1/articles/" + encodeURIComponent(id), {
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
          showToast("操作失败，请稍后重试（" + (err && err.message ? err.message : "网络错误") + "）", { type: "error" });
        })
        .finally(function () {
          if (typeof onFinally === "function") onFinally();
        });
    }

    function applyStarUI(btn, on) {
      btn.setAttribute("data-starred", on ? "1" : "0");
      btn.classList.toggle("active", on);
      if (btn.getAttribute("data-icon-toggle") === "1") {
        btn.setAttribute("title", on ? "取消星标 (s)" : "星标 (s)");
        btn.setAttribute("aria-label", on ? "取消星标" : "星标");
      } else {
        var onLbl = btn.getAttribute("data-label-on") || "★";
        var offLbl = btn.getAttribute("data-label-off") || "☆";
        btn.textContent = on ? onLbl : offLbl;
      }
      var row = btn.closest("[data-article-row]");
      if (row) {
        var starBadge = row.querySelector(".js-star-badge");
        if (starBadge) starBadge.style.display = on ? "" : "none";
      }
      var artID = btn.getAttribute("data-ajax-star");
      if (artID) {
        var listItem = document.querySelector('.reader-list-item[data-reader-list-item="' + cssEsc(artID) + '"] .reader-list-star');
        if (listItem) listItem.classList.toggle("is-starred", on);
      }
    }

    document.querySelectorAll("[data-ajax-star]").forEach(function (btn) {
      btn.addEventListener("click", function () {
        if (btn.dataset.busy === "1") return;
        var id = btn.getAttribute("data-ajax-star");
        var prev = btn.getAttribute("data-starred") === "1";
        var next = !prev;
        btn.dataset.busy = "1";
        patchArticle(id, { is_starred: next }, function (art) {
          var on = !!art.is_starred;
          applyStarUI(btn, on);
          if (on && art.triage_status === "normal") {
            syncTriageUI(id, "normal", true);
          }
          showToast(on ? "已加入星标精选" : "已取消星标", {
            onUndo: function () {
              patchArticle(id, { is_starred: prev }, function (reverted) {
                applyStarUI(btn, !!reverted.is_starred);
              });
            }
          });
        }, null, function () {
          btn.dataset.busy = "0";
        });
      });
    });

    function syncTriageUI(id, status, fromStar, onUndoRestore) {
      var idKey = cssEsc(id);
      var isLow = status === "low_value";
      var removedInfo = null;
      document.querySelectorAll('[data-ajax-triage="' + idKey + '"]').forEach(function (tBtn) {
        var wasLow = tBtn.getAttribute("data-triage-next") === "normal";
        if (fromStar && !wasLow) {
          return;
        }
        var shouldRemove = tBtn.getAttribute("data-triage-remove") === "1";
        if (shouldRemove) {
          var tRow = tBtn.closest("[data-article-row]");
          if (tRow) {
            var parent = tRow.parentNode;
            var nextSibling = tRow.nextSibling;
            tRow.classList.add("triage-leaving");
            removedInfo = {
              row: tRow,
              parent: parent,
              nextSibling: nextSibling,
              timer: setTimeout(function () {
                if (tRow.parentNode) {
                  tRow.remove();
                }
              }, 200)
            };
            if (typeof onUndoRestore === "function") {
              onUndoRestore(removedInfo);
            }
            return;
          }
        }
        tBtn.setAttribute("data-triage-next", isLow ? "normal" : "low_value");
        tBtn.classList.toggle("active", isLow);
        if (tBtn.getAttribute("data-icon-toggle") === "1") {
          tBtn.setAttribute("title", isLow ? "恢复到正常清单 (e)" : "移入不重要清单 (e)");
          tBtn.setAttribute("aria-label", isLow ? "恢复到正常清单" : "移入不重要清单");
        } else {
          var normalText = tBtn.getAttribute("data-triage-text-normal");
          var lowText = tBtn.getAttribute("data-triage-text-low");
          if (normalText && lowText) {
            tBtn.textContent = isLow ? normalText : lowText;
          } else {
            tBtn.textContent = isLow ? "↩" : "⊘";
            tBtn.setAttribute("title", isLow ? "恢复到正常清单 (e)" : "移入不重要清单 (e)");
            tBtn.setAttribute("aria-label", isLow ? "恢复到正常清单" : "移入不重要清单");
          }
        }
      });
      var badge = document.querySelector(".js-triage-badge");
      if (badge && !isLow) {
        badge.remove();
      }
    }

    document.querySelectorAll("[data-ajax-triage]").forEach(function (btn) {
      btn.addEventListener("click", function () {
        if (btn.dataset.busy === "1") return;
        var id = btn.getAttribute("data-ajax-triage");
        var next = btn.getAttribute("data-triage-next") || "low_value";
        var prev = next === "low_value" ? "normal" : "low_value";
        btn.dataset.busy = "1";
        patchArticle(id, { triage_status: next }, function (art) {
          var finalStatus = art.triage_status || next;
          var detached = null;
          syncTriageUI(id, finalStatus, false, function (info) {
            detached = info;
          });
          showToast(finalStatus === "low_value" ? "已移入「不重要」清单" : "已恢复到正常清单", {
            onUndo: function () {
              patchArticle(id, { triage_status: prev }, function (reverted) {
                if (detached) {
                  clearTimeout(detached.timer);
                  detached.row.classList.remove("triage-leaving");
                  if (!detached.row.parentNode && detached.parent) {
                    detached.parent.insertBefore(detached.row, detached.nextSibling);
                  }
                } else {
                  syncTriageUI(id, reverted.triage_status || prev, false);
                }
              });
            }
          });
        }, null, function () {
          btn.dataset.busy = "0";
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
    closeMobileDrawer = closeDrawer;
    openBtn.addEventListener("click", function () {
      sidebar.classList.add("drawer-open");
      backdrop.classList.add("open");
    });
    backdrop.addEventListener("click", closeDrawer);
  }

  var closeLightbox = function () {};
  var closeConfirmModal = function () { return false; };
  var closeMobileDrawer = function () {};
  var closeGlobalSearchModal = function () {};
  var openQuickCaptureModal = function () {};
  var ensureQueuePolling = function () {};
  var openSettingsModal = function () {};
  var openShortcutsModal = function () {};
  var openOrganizeForArticle = function () {};
  var clearBulkSelection = function () {};
  var toggleFocusMode = function () {};
  var toggleReaderSidebar = function () {};
  var toggleReaderList = function () {};
  var openReaderDrawer = function () {};
  var closeReaderDrawer = function () {};
  var toggleReaderDrawer = function () {};
  var isReaderDrawerOpen = function () { return false; };
  var saveReaderListScroll = function () {};
  var syncReaderTOC = function () {};
  var setReaderDisplayMode = function () {};
  var cancelReaderTOCJump = function () {};

  function anyBlockingModalOpen() {
    if (document.querySelector(".ui-modal.open")) return true;
    var gsearchModal = document.getElementById("global-search-modal");
    if (gsearchModal && gsearchModal.classList.contains("open")) return true;
    var lightbox = document.getElementById("lightbox");
    if (lightbox && lightbox.classList.contains("open")) return true;
    return false;
  }

  function setupKeyboardShortcuts() {
    var focusedRowIdx = -1;

    function getVisibleRows() {
      return Array.from(document.querySelectorAll(".article-row[data-article-row]")).filter(function (row) {
        return !row.classList.contains("is-filtered-out") && !row.classList.contains("triage-leaving") && row.offsetParent !== null;
      });
    }

    function setFocusedRow(idx) {
      var rows = getVisibleRows();
      document.querySelectorAll(".article-row.is-focused").forEach(function (r) {
        r.classList.remove("is-focused");
      });
      if (rows.length === 0) {
        focusedRowIdx = -1;
        return null;
      }
      if (idx < 0) idx = 0;
      if (idx >= rows.length) idx = rows.length - 1;
      focusedRowIdx = idx;
      var target = rows[focusedRowIdx];
      target.classList.add("is-focused");
      if (typeof target.scrollIntoView === "function") {
        target.scrollIntoView({ block: "nearest" });
      }
      return target;
    }

    function getFocusedRow() {
      var rows = getVisibleRows();
      if (focusedRowIdx >= 0 && focusedRowIdx < rows.length && rows[focusedRowIdx].classList.contains("is-focused")) {
        return rows[focusedRowIdx];
      }
      return document.querySelector(".article-row.is-focused") || null;
    }

    document.addEventListener("keydown", function (ev) {
      if (ev.isComposing || ev.keyCode === 229) {
        return;
      }
      var t = ev.target;
      var tag = t && t.tagName ? t.tagName.toUpperCase() : "";
      if (ev.key === "Tab") {
        var activeTrap = document.getElementById("confirm-modal");
        if (!activeTrap || !activeTrap.classList.contains("open")) {
          activeTrap = document.getElementById("global-search-modal");
        }
        if (!activeTrap || !activeTrap.classList.contains("open")) {
          activeTrap = document.querySelector(".ui-modal.open");
        }
        if (!activeTrap || !activeTrap.classList.contains("open")) {
          activeTrap = document.querySelector(".reader-list-pane.is-open, .reader-drawer.is-open");
        }
        if (activeTrap && (activeTrap.classList.contains("open") || activeTrap.classList.contains("is-open"))) {
          var focusables = Array.from(activeTrap.querySelectorAll("button:not(:disabled), [href], input:not(:disabled), select:not(:disabled), textarea:not(:disabled), [tabindex]:not([tabindex='-1'])")).filter(function (el) {
            return el.offsetParent !== null;
          });
          if (focusables.length > 0) {
            var firstF = focusables[0];
            var lastF = focusables[focusables.length - 1];
            if (ev.shiftKey && document.activeElement === firstF) {
              ev.preventDefault();
              lastF.focus();
            } else if (!ev.shiftKey && document.activeElement === lastF) {
              ev.preventDefault();
              firstF.focus();
            }
          }
        }
        return;
      }
      if (ev.key === "Escape") {
        var lbEl = document.getElementById("lightbox");
        if (lbEl && lbEl.classList.contains("open")) {
          ev.preventDefault();
          closeLightbox();
          return;
        }
        var confirmEl = document.getElementById("confirm-modal");
        if (confirmEl && confirmEl.classList.contains("open")) {
          ev.preventDefault();
          if (closeConfirmModal()) return;
        }
        var gsEl = document.getElementById("global-search-modal");
        if (gsEl && gsEl.classList.contains("open")) {
          ev.preventDefault();
          closeGlobalSearchModal();
          return;
        }
        var openModal = document.querySelector(".ui-modal.open");
        if (openModal) {
          ev.preventDefault();
          if (openModal.dataset.busy === "1") {
            return;
          }
          closeUIModal(openModal);
          return;
        }
        var openDropdowns = document.querySelectorAll("details.dropdown[open]");
        if (openDropdowns.length > 0) {
          ev.preventDefault();
          openDropdowns.forEach(function (d) { d.removeAttribute("open"); });
          return;
        }
        var selPop = document.getElementById("selection-popover");
        if (selPop && selPop.classList.contains("open")) {
          ev.preventDefault();
          selPop.classList.remove("open");
          selPop.setAttribute("aria-hidden", "true");
          return;
        }
        var tipPop = document.getElementById("ui-popover-tooltip");
        if (tipPop && tipPop.classList.contains("is-open")) {
          ev.preventDefault();
          hideActivePopoverTooltip();
          return;
        }
        if (!document.body.classList.contains("focus-mode")) {
          if (window.innerWidth <= 960 && isReaderDrawerOpen()) {
            ev.preventDefault();
            closeReaderDrawer();
            return;
          }
          var listDrawerOpen = document.querySelector(".reader-list-pane.is-open");
          if (listDrawerOpen) {
            ev.preventDefault();
            toggleReaderList(false);
            return;
          }
        }
        var drawerOpen = document.querySelector(".sidebar.drawer-open");
        if (drawerOpen) {
          ev.preventDefault();
          closeMobileDrawer();
          return;
        }
        if (document.body.classList.contains("focus-mode")) {
          ev.preventDefault();
          toggleFocusMode(false);
          return;
        }
        if (document.querySelector(".article-select-cb:checked")) {
          ev.preventDefault();
          clearBulkSelection();
        }
        return;
      }
      if (ev.metaKey || ev.ctrlKey || ev.altKey) {
        return;
      }
      if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT" || (t && t.isContentEditable)) {
        return;
      }
      if (anyBlockingModalOpen()) {
        return;
      }

      var pageKind = (document.body && document.body.getAttribute("data-page")) || "";
      var inReader = pageKind === "reader";
      var inDiff = pageKind === "diff";
      var hasListRows = !inReader && document.querySelectorAll(".article-row[data-article-row]").length > 0;

      if (ev.key === "/") {
        var readerListPane = inReader ? document.getElementById("reader-list-pane") : null;
        var readerListFilter = inReader ? document.getElementById("reader-list-filter") : null;
        var readerListVisible = !!(
          readerListPane &&
          readerListFilter &&
          !document.body.classList.contains("focus-mode") &&
          (window.innerWidth <= 960
            ? readerListPane.classList.contains("is-open")
            : document.documentElement.getAttribute("data-reader-list") !== "collapsed")
        );
        var localFilter = document.getElementById("list-local-filter");
        var searchInput = document.querySelector('.main-pane input[name="q"]');
        if (readerListVisible) {
          ev.preventDefault();
          readerListFilter.focus();
          readerListFilter.select();
        } else if (localFilter) {
          ev.preventDefault();
          localFilter.focus();
          localFilter.select();
        } else if (searchInput) {
          ev.preventDefault();
          searchInput.focus();
          searchInput.select();
        } else {
          ev.preventDefault();
          openGlobalSearchModal();
        }
        return;
      }

      if (ev.key === "?") {
        ev.preventDefault();
        openShortcutsModal();
        return;
      }

      if (ev.key === "n" && !inDiff) {
        ev.preventDefault();
        openQuickCaptureModal();
        return;
      }

      if (ev.key === ",") {
        ev.preventDefault();
        openSettingsModal();
        return;
      }

      if (inReader) {
        if (ev.key === "f") {
          ev.preventDefault();
          toggleFocusMode();
        } else if (ev.key === "[") {
          ev.preventDefault();
          toggleReaderSidebar();
        } else if (ev.key === "]") {
          if (!document.body.classList.contains("focus-mode")) {
            ev.preventDefault();
            toggleReaderList();
          }
        } else if (ev.key === "o") {
          if (!document.body.classList.contains("focus-mode")) {
            ev.preventDefault();
            toggleReaderDrawer("toc");
          }
        } else if (ev.key === "s") {
          var starBtn = document.querySelector("[data-ajax-star]");
          if (starBtn) {
            ev.preventDefault();
            starBtn.click();
          }
        } else if (ev.key === "t" || ev.key === "c") {
          var rCtx = document.getElementById("reader-context");
          var rID = rCtx ? rCtx.getAttribute("data-article-id") : "";
          if (rID) {
            ev.preventDefault();
            openOrganizeForArticle(rID);
          }
        } else if (ev.key === "e") {
          var triageBtn = document.querySelector("[data-ajax-triage]");
          if (triageBtn) {
            ev.preventDefault();
            triageBtn.click();
          }
        } else if (ev.key === "j" || ev.key === "k") {
          var visibleItems = Array.from(document.querySelectorAll(".reader-list-item[data-reader-list-item]")).filter(function (el) {
            return !el.classList.contains("is-filtered-out");
          });
          var activeIdx = visibleItems.findIndex(function (el) { return el.classList.contains("active"); });
          if (activeIdx >= 0) {
            var nextIdx = ev.key === "j" ? activeIdx + 1 : activeIdx - 1;
            if (nextIdx >= 0 && nextIdx < visibleItems.length && visibleItems[nextIdx].href) {
              ev.preventDefault();
              saveReaderListScroll();
              location.href = visibleItems[nextIdx].href;
            }
          }
        }
        return;
      }

      if (!hasListRows) {
        return;
      }

      if (ev.key === "j") {
        ev.preventDefault();
        setFocusedRow(focusedRowIdx < 0 ? 0 : focusedRowIdx + 1);
      } else if (ev.key === "k") {
        ev.preventDefault();
        setFocusedRow(focusedRowIdx < 0 ? 0 : focusedRowIdx - 1);
      } else if (ev.key === "x") {
        var rowX = getFocusedRow();
        if (rowX) {
          var cb = rowX.querySelector(".article-select-cb");
          if (cb) {
            ev.preventDefault();
            cb.checked = !cb.checked;
            cb.dispatchEvent(new Event("change", { bubbles: true }));
          }
        }
      } else if (ev.key === "Enter" || ev.key === "o") {
        if (tag === "A" || tag === "BUTTON") return;
        var rowO = getFocusedRow();
        if (rowO) {
          var link = rowO.querySelector("a.article-link");
          if (link && link.href) {
            ev.preventDefault();
            location.href = link.href;
          }
        }
      } else if (ev.key === "s") {
        var rowS = getFocusedRow();
        if (rowS) {
          var sBtn = rowS.querySelector("[data-ajax-star]");
          if (sBtn) {
            ev.preventDefault();
            sBtn.click();
          }
        }
      } else if (ev.key === "t" || ev.key === "c") {
        var rowT = getFocusedRow();
        if (rowT) {
          var artId = rowT.getAttribute("data-article-row");
          if (artId) {
            ev.preventDefault();
            openOrganizeForArticle(artId);
          }
        }
      } else if (ev.key === "e") {
        var rowE = getFocusedRow();
        if (rowE) {
          var tBtn = rowE.querySelector("[data-ajax-triage]");
          if (tBtn) {
            ev.preventDefault();
            tBtn.click();
          }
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

  var hideActivePopoverTooltip = function () {};

  function setupPopoverTooltips() {
    var tip = document.getElementById("ui-popover-tooltip");
    if (!tip) {
      return;
    }
    var activeAnchor = null;
    var pinnedByClick = false;

    function hide() {
      activeAnchor = null;
      pinnedByClick = false;
      tip.classList.remove("is-open");
      tip.setAttribute("aria-hidden", "true");
    }
    hideActivePopoverTooltip = hide;

    function positionFor(el) {
      var rect = el.getBoundingClientRect();
      var tipRect = tip.getBoundingClientRect();
      var margin = 10;
      var gap = 8;
      var left = rect.left + (rect.width - tipRect.width) / 2;
      if (left < margin) {
        left = margin;
      }
      if (left + tipRect.width > window.innerWidth - margin) {
        left = Math.max(margin, window.innerWidth - margin - tipRect.width);
      }
      var top = rect.bottom + gap;
      if (top + tipRect.height > window.innerHeight - margin) {
        top = rect.top - tipRect.height - gap;
      }
      if (top < margin) {
        top = margin;
      }
      tip.style.left = Math.round(left) + "px";
      tip.style.top = Math.round(top) + "px";
    }

    function show(el, pinned) {
      var text = el.getAttribute("data-tooltip") || "";
      if (!text) {
        return;
      }
      activeAnchor = el;
      pinnedByClick = Boolean(pinned);
      tip.textContent = text;
      tip.setAttribute("aria-hidden", "false");
      tip.classList.add("is-open");
      positionFor(el);
    }

    document.addEventListener("mouseenter", function (ev) {
      var el = ev.target && ev.target.closest ? ev.target.closest("[data-tooltip]") : null;
      if (!el) {
        return;
      }
      show(el, false);
    }, true);

    document.addEventListener("mouseleave", function (ev) {
      var el = ev.target && ev.target.closest ? ev.target.closest("[data-tooltip]") : null;
      if (!el || ev.target !== el || el !== activeAnchor || pinnedByClick) {
        return;
      }
      hide();
    }, true);

    document.addEventListener("focusin", function (ev) {
      var el = ev.target && ev.target.closest ? ev.target.closest("[data-tooltip]") : null;
      if (!el) {
        return;
      }
      show(el, false);
    });

    document.addEventListener("focusout", function (ev) {
      var el = ev.target && ev.target.closest ? ev.target.closest("[data-tooltip]") : null;
      if (!el || el !== activeAnchor) {
        return;
      }
      hide();
    });

    document.addEventListener("click", function (ev) {
      var badge = ev.target && ev.target.closest ? ev.target.closest(".status-tip-badge[data-tooltip]") : null;
      if (badge) {
        ev.preventDefault();
        ev.stopPropagation();
        if (activeAnchor === badge && pinnedByClick) {
          hide();
        } else {
          show(badge, true);
        }
        return;
      }
      if (activeAnchor && !activeAnchor.contains(ev.target)) {
        hide();
      }
    });

    window.addEventListener("scroll", function () {
      if (activeAnchor) {
        hide();
      }
    }, { passive: true });
    window.addEventListener("resize", function () {
      if (activeAnchor) {
        positionFor(activeAnchor);
      }
    }, { passive: true });
  }

  function setupReaderStickyHeader() {
    var topbar = document.querySelector(".reader-topbar");
    var titleEl = document.querySelector(".reader-article .reader-title");
    var ctxEl = document.getElementById("reader-topbar-context");
    if (!topbar || !titleEl || !ctxEl) {
      return;
    }
    function setScrolled(scrolled) {
      topbar.classList.toggle("is-scrolled", scrolled);
      ctxEl.setAttribute("aria-hidden", scrolled ? "false" : "true");
    }
    if (typeof window.IntersectionObserver === "function") {
      var observer = new IntersectionObserver(function (entries) {
        if (!entries || entries.length === 0) {
          return;
        }
        var entry = entries[0];
        var scrolled = !entry.isIntersecting && entry.boundingClientRect.bottom <= 64;
        setScrolled(scrolled);
      }, {
        root: null,
        rootMargin: "-48px 0px 0px 0px",
        threshold: 0
      });
      observer.observe(titleEl);
      return;
    }
    function updateFallback() {
      setScrolled(titleEl.getBoundingClientRect().bottom <= 48);
    }
    window.addEventListener("scroll", updateFallback, { passive: true });
    window.addEventListener("resize", updateFallback, { passive: true });
    updateFallback();
  }

  function getArticleLocalizeURL() {
    var existing = document.querySelector(".js-localize-images-btn[data-localize-url]");
    if (existing) {
      return existing.getAttribute("data-localize-url") || "";
    }
    var ctxEl = document.getElementById("reader-context");
    if (!ctxEl) {
      return "";
    }
    var pubID = ctxEl.getAttribute("data-article-public-id") || ctxEl.getAttribute("data-article-id") || "";
    return pubID ? "/articles/" + encodeURIComponent(pubID) + "/localize-images" : "";
  }

  function isSafeHTTPURL(raw) {
    return /^https?:\/\//i.test(String(raw || "").trim());
  }

  function markBrokenReaderImage(img) {
    if (!img || img.dataset.brokenHandled === "1") {
      return;
    }
    img.dataset.brokenHandled = "1";
    img.classList.add("is-broken-img");

    var src = (img.getAttribute("src") || "").trim();
    var alt = (img.getAttribute("alt") || "").trim();
    var isExt = img.getAttribute("data-ext-img") === "1" && isSafeHTTPURL(src);

    var box = document.createElement("div");
    box.className = "broken-img-fallback";
    box.setAttribute("role", "note");

    var title = document.createElement("div");
    title.className = "broken-img-title";
    if (isExt) {
      title.textContent = alt ? "外链图片加载失败：" + alt : "外链图片加载失败";
    } else {
      title.textContent = alt ? "本地图片缺失：" + alt : "本地图片缺失，可尝试重新抓取文章";
    }
    box.appendChild(title);

    if (isExt) {
      var actions = document.createElement("div");
      actions.className = "broken-img-actions";

      var viewLink = document.createElement("a");
      viewLink.className = "btn btn-sm";
      viewLink.href = src;
      viewLink.target = "_blank";
      viewLink.rel = "noopener noreferrer";
      viewLink.textContent = "查看原图";
      actions.appendChild(viewLink);

      var localizeURL = getArticleLocalizeURL();
      if (localizeURL) {
        var locBtn = document.createElement("button");
        locBtn.type = "button";
        locBtn.className = "btn btn-sm js-localize-images-btn";
        locBtn.setAttribute("data-localize-url", localizeURL);
        locBtn.textContent = "重试保存配图";
        actions.appendChild(locBtn);
      }
      box.appendChild(actions);
    }

    if (img.parentNode) {
      img.parentNode.insertBefore(box, img.nextSibling);
    }
  }

  function setupReaderBrokenImages() {
    var bodyEl = document.querySelector("#mode-md-panel .reader-body");
    if (!bodyEl) {
      return;
    }
    var imgs = Array.from(bodyEl.querySelectorAll("img"));
    imgs.forEach(function (img) {
      img.addEventListener("error", function () {
        markBrokenReaderImage(img);
      });
      if (img.complete && img.naturalWidth === 0) {
        markBrokenReaderImage(img);
      }
    });
  }

  function renderLocalizeBanner(data, opts) {
    opts = opts || {};
    var banner = document.getElementById("localize-result-banner");
    if (!banner) {
      return;
    }
    while (banner.firstChild) {
      banner.removeChild(banner.firstChild);
    }
    banner.hidden = false;
    banner.classList.remove("flash-err", "flash-warn");
    if (opts.warn || (data.failed_count > 0 && data.localized_count > 0)) {
      banner.classList.add("flash-warn");
      banner.setAttribute("role", "alert");
    } else if (data.failed_count > 0) {
      banner.classList.add("flash-err");
      banner.setAttribute("role", "alert");
    } else {
      banner.setAttribute("role", "status");
    }

    var head = document.createElement("div");
    head.className = "localize-result-head";
    var summary = document.createElement("span");
    var msgText = data.message || "配图处理完成";
    if (data.localized_count > 0 && data.failed_count > 0) {
      var remTotal = typeof data.remaining_count === "number" ? data.remaining_count : data.failed_count;
      msgText = "已保存 " + data.localized_count + " 张，仍有 " + remTotal + " 张未完成 · 点击刷新查看已恢复配图";
    } else if (data.localized_count > 0 && (data.truncated || (typeof data.remaining_count === "number" && data.remaining_count > 0))) {
      msgText = "本批已保存 " + data.localized_count + " 张，仍有 " + data.remaining_count + " 张待下批处理 · 点击刷新查看已恢复配图";
    }
    summary.textContent = msgText;
    head.appendChild(summary);

    var btns = document.createElement("span");
    btns.className = "broken-img-actions";
    if (opts.recaptureURL) {
      var recBtn = document.createElement("button");
      recBtn.type = "button";
      recBtn.className = "btn btn-sm";
      recBtn.textContent = "重新抓取";
      recBtn.addEventListener("click", function () {
        if (recBtn.disabled) {
          return;
        }
        setButtonLoading(recBtn, "入队中…");
        fetch(opts.recaptureURL, {
          method: "POST",
          credentials: "same-origin",
          redirect: "follow"
        }).then(function (r) {
          if (r.redirected) {
            location.href = r.url;
            return;
          }
          showToast(r.ok ? "已加入重新抓取队列" : "重抓入队失败，请稍后重试", { type: r.ok ? "success" : "error" });
          resetButtonLoading(recBtn);
        }).catch(function () {
          showToast("网络异常，重抓入队失败", { type: "error" });
          resetButtonLoading(recBtn);
        });
      });
      btns.appendChild(recBtn);
    }
    if (data.localized_count > 0) {
      var refreshBtn = document.createElement("button");
      refreshBtn.type = "button";
      refreshBtn.className = "btn btn-sm btn-primary";
      refreshBtn.textContent = "刷新查看已恢复配图";
      refreshBtn.addEventListener("click", function () {
        location.reload();
      });
      btns.appendChild(refreshBtn);
    }
    var closeBtn = document.createElement("button");
    closeBtn.type = "button";
    closeBtn.className = "btn btn-sm";
    closeBtn.textContent = "关闭";
    closeBtn.addEventListener("click", function () {
      banner.hidden = true;
    });
    btns.appendChild(closeBtn);
    head.appendChild(btns);
    banner.appendChild(head);

    if (Array.isArray(data.failures) && data.failures.length > 0) {
      var list = document.createElement("ul");
      list.className = "localize-failure-list";
      data.failures.forEach(function (f) {
        var li = document.createElement("li");
        li.textContent = (f.reason || "下载失败") + " — " + (f.url || "");
        list.appendChild(li);
      });
      banner.appendChild(list);
    }
  }

  function restoreLocalizeButton(btn, nextCount) {
    if (!btn) {
      return;
    }
    btn.disabled = false;
    btn.classList.remove("is-loading");
    var savedCount = btn.dataset.origCount;
    var hasCountEl = btn.dataset.hasCountEl === "1";
    delete btn.dataset.origText;
    delete btn.dataset.origCount;
    delete btn.dataset.hasCountEl;
    btn.textContent = "重试保存配图";
    if (hasCountEl) {
      var finalCount = nextCount !== undefined ? nextCount : (savedCount !== undefined ? parseInt(savedCount, 10) : 0);
      if (finalCount > 0) {
        btn.appendChild(document.createTextNode(" "));
        var pill = document.createElement("span");
        pill.className = "nav-count js-localize-count";
        pill.textContent = String(finalCount);
        btn.appendChild(pill);
      }
    }
  }

  function setupLocalizeExternalImages() {
    var running = false;
    document.addEventListener("click", function (ev) {
      var btn = ev.target && ev.target.closest ? ev.target.closest(".js-localize-images-btn") : null;
      if (!btn || running) {
        return;
      }
      var url = btn.getAttribute("data-localize-url") || "";
      if (!url) {
        return;
      }
      ev.preventDefault();
      running = true;

      var allBtns = Array.from(document.querySelectorAll(".js-localize-images-btn"));
      var recaptureURL = btn.getAttribute("data-recapture-url") || "";
      if (!recaptureURL) {
        var ctxEl = document.getElementById("reader-context");
        var pubID = ctxEl ? (ctxEl.getAttribute("data-article-public-id") || ctxEl.getAttribute("data-article-id") || "") : "";
        if (pubID) {
          recaptureURL = "/articles/" + encodeURIComponent(pubID) + "/recapture";
        }
      }
      allBtns.forEach(function (b) {
        var pill = b.querySelector(".js-localize-count");
        var keepCount = "";
        if (pill) {
          b.dataset.hasCountEl = "1";
          keepCount = pill.textContent.trim();
          b.dataset.origCount = keepCount;
        }
        setButtonLoading(b, "保存配图中…");
        if (keepCount) {
          b.appendChild(document.createTextNode(" "));
          var livePill = document.createElement("span");
          livePill.className = "nav-count js-localize-count";
          livePill.textContent = keepCount;
          b.appendChild(livePill);
        }
      });

      fetch(url, {
        method: "POST",
        credentials: "same-origin",
        headers: {
          "Accept": "application/json",
          "X-Requested-With": "fetch"
        }
      })
        .then(function (r) {
          var ct = r.headers.get("content-type") || "";
          if (ct.indexOf("application/json") === -1) {
            return { ok: false, data: { error: r.redirected ? "登录已过期，请刷新页面后重试" : ("服务返回异常响应（HTTP " + r.status + "）") } };
          }
          return r.json().then(function (data) {
            return { ok: r.ok, data: data };
          });
        })
        .then(function (res) {
          if (!res.ok || !res.data || res.data.ok === false) {
            var errMsg = (res.data && res.data.error) || "保存配图失败，请稍后重试";
            showToast(errMsg, { type: "error" });
            allBtns.forEach(function (b) { restoreLocalizeButton(b); });
            return;
          }
          var d = res.data;
          var remaining = typeof d.remaining_count === "number" ? d.remaining_count : d.failed_count;
          if (d.total_external === 0) {
            if (d.archive_status !== "archived") {
              var warnMsg = d.message || "未发现可原地恢复的原图链接（可能为旧版归档），请点击「重新抓取」恢复配图";
              showToast(warnMsg, { type: "warn" });
              renderLocalizeBanner({ message: warnMsg, failed_count: 0, localized_count: 0 }, { warn: true, recaptureURL: recaptureURL });
              allBtns.forEach(function (b) { restoreLocalizeButton(b, 0); });
            } else {
              showToast(d.message || "本文已无需要保存的配图", { type: "info" });
              setTimeout(function () { location.reload(); }, 500);
            }
            return;
          }
          if (d.failed_count === 0 && remaining === 0 && !d.truncated) {
            showToast(d.message || "全部配图已保存到本地", { type: "success" });
            setTimeout(function () { location.reload(); }, 600);
            return;
          }
          var hasMoreBatch = !!(d.truncated || remaining > d.failed_count);
          showToast(d.message || (hasMoreBatch ? "本批已保存部分配图，仍有待处理配图" : "部分配图保存失败"), { type: "warn" });
          renderLocalizeBanner(d, { warn: d.localized_count > 0 || hasMoreBatch });
          allBtns.forEach(function (b) { restoreLocalizeButton(b, remaining); });
        })
        .catch(function () {
          showToast("网络异常，保存配图失败", { type: "error" });
          allBtns.forEach(function (b) { restoreLocalizeButton(b); });
        })
        .finally(function () {
          running = false;
        });
    });
  }

  function setupTOCScrollSpy() {
    var bodyEl = document.querySelector("#mode-md-panel .reader-body");
    var links = Array.from(document.querySelectorAll("[data-toc-link]"));
    if (!bodyEl && links.length === 0) {
      return;
    }

    var mdPanel = document.getElementById("mode-md-panel");
    var tocPanel = document.getElementById("reader-tab-toc");

    function isModifiedClick(ev) {
      return !!(ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey || ev.button !== 0);
    }

    function safeDecodeFragment(raw) {
      try {
        return decodeURIComponent(raw);
      } catch (err) {
        if (window.console && typeof window.console.warn === "function") {
          window.console.warn("[yunge] decode anchor fragment failed:", raw, err);
        }
        return raw;
      }
    }

    function findBodyTarget(id) {
      if (!id) return null;
      if (bodyEl) {
        return bodyEl.querySelector('[id="' + cssEsc(id) + '"]');
      }
      return document.getElementById(id);
    }

    function ensurePureMarkdownMode() {
      if (!mdPanel) return false;
      if (window.getComputedStyle(mdPanel).display !== "none") {
        return false;
      }
      setReaderDisplayMode("md", false);
      return true;
    }

    function getAnchorOffset(el) {
      if (document.body.classList.contains("focus-mode")) {
        return 24;
      }
      var marginTop = el ? parseFloat(window.getComputedStyle(el).scrollMarginTop) : 0;
      if (!marginTop || isNaN(marginTop)) {
        marginTop = 74;
      }
      var maxStickyBottom = 0;
      [".mobile-header", ".reader-topbar"].forEach(function (sel) {
        var hdr = document.querySelector(sel);
        if (!hdr) return;
        var cs = window.getComputedStyle(hdr);
        if (cs.display === "none" || cs.visibility === "hidden") return;
        if (cs.position !== "sticky" && cs.position !== "fixed") return;
        var r = hdr.getBoundingClientRect();
        if (r.height > 0 && r.bottom > maxStickyBottom) {
          maxStickyBottom = r.bottom;
        }
      });
      return Math.max(marginTop, maxStickyBottom > 0 ? Math.ceil(maxStickyBottom + 16) : 0);
    }

    var items = links.map(function (a) {
      var id = a.getAttribute("data-toc-link") || "";
      return { id: id, link: a, heading: findBodyTarget(id) };
    }).filter(function (item) {
      return item.id && item.heading;
    });

    var itemById = Object.create(null);
    items.forEach(function (item) {
      itemById[item.id] = item;
    });

    var activeId = "";
    var clickLockId = "";
    var clickLockTarget = null;
    var clickLockRetries = 0;
    var clickLockTimer = null;
    var waitingForSmoothEnd = false;
    var manualTOCScrollUntil = 0;
    var rafPending = false;

    function clearClickLock() {
      clickLockId = "";
      clickLockTarget = null;
      clickLockRetries = 0;
      waitingForSmoothEnd = false;
      if (clickLockTimer) {
        clearTimeout(clickLockTimer);
        clickLockTimer = null;
      }
    }
    cancelReaderTOCJump = clearClickLock;

    if (tocPanel) {
      // Only pause TOC panel auto-follow when the user actively scrolls the panel itself.
      var markManualTOCScroll = function () {
        manualTOCScrollUntil = Date.now() + 2500;
      };
      tocPanel.addEventListener("wheel", markManualTOCScroll, { passive: true });
      tocPanel.addEventListener("touchmove", markManualTOCScroll, { passive: true });
    }

    function scrollTOCPanelToLink(link, force) {
      if (!tocPanel || !link || !tocPanel.classList.contains("active")) return;
      if (tocPanel.scrollHeight <= tocPanel.clientHeight + 2) return;
      if (!force && Date.now() < manualTOCScrollUntil) return;
      var panelRect = tocPanel.getBoundingClientRect();
      var linkRect = link.getBoundingClientRect();
      var pad = 32;
      if (linkRect.top >= panelRect.top + pad && linkRect.bottom <= panelRect.bottom - pad) {
        return;
      }
      var targetTop = tocPanel.scrollTop + (linkRect.top - panelRect.top) - (tocPanel.clientHeight / 2) + (linkRect.height / 2);
      var maxTop = Math.max(0, tocPanel.scrollHeight - tocPanel.clientHeight);
      targetTop = Math.max(0, Math.min(maxTop, targetTop));
      tocPanel.scrollTo({ top: targetTop, behavior: force ? "auto" : smoothScrollBehavior() });
    }

    function setActive(id, opts) {
      if (items.length === 0 || !id) return;
      var forcePanel = !!(opts && opts.forceScrollPanel);
      var shouldScrollPanel = !!(opts && opts.scrollPanel);
      var changed = id !== activeId;
      if (changed) {
        activeId = id;
        items.forEach(function (item) {
          var on = item.id === id;
          item.link.classList.toggle("active", on);
          if (on) {
            item.link.setAttribute("aria-current", "location");
          } else {
            item.link.removeAttribute("aria-current");
          }
        });
      }
      if ((forcePanel || (shouldScrollPanel && changed)) && itemById[id]) {
        scrollTOCPanelToLink(itemById[id].link, forcePanel);
      }
    }

    function finalizeLockedScroll() {
      waitingForSmoothEnd = false;
      if (mdPanel && window.getComputedStyle(mdPanel).display === "none") {
        clearClickLock();
        return;
      }
      var target = clickLockTarget;
      var lockId = clickLockId;
      if (!lockId && !target) return;
      // Re-align once or twice if lazy-loaded images expanded the document height mid-jump.
      if (target && clickLockRetries < 2) {
        var offset = getAnchorOffset(target);
        var maxScroll = Math.max(0, document.documentElement.scrollHeight - window.innerHeight);
        var delta = target.getBoundingClientRect().top - offset;
        var desiredY = Math.max(0, Math.min(maxScroll, Math.round(window.scrollY + delta)));
        if (Math.abs(desiredY - window.scrollY) > 4) {
          clickLockRetries++;
          window.scrollTo({ top: desiredY, behavior: "auto" });
          if (clickLockTimer) clearTimeout(clickLockTimer);
          clickLockTimer = setTimeout(finalizeLockedScroll, 180);
          return;
        }
      }
      clearClickLock();
      if (lockId && itemById[lockId]) {
        setActive(lockId, { scrollPanel: true });
      } else {
        syncNow({ forceScrollPanel: false });
      }
    }

    function scrollToTarget(targetEl, tocId) {
      if (!targetEl) return;
      ensurePureMarkdownMode();
      manualTOCScrollUntil = 0;
      var offset = getAnchorOffset(targetEl);
      var targetY = Math.max(0, Math.round(window.scrollY + targetEl.getBoundingClientRect().top - offset));
      var distance = Math.abs(targetY - window.scrollY);
      var behavior = distance > window.innerHeight * 2.5 ? "auto" : smoothScrollBehavior();
      clearClickLock();
      clickLockTarget = targetEl;
      waitingForSmoothEnd = behavior === "smooth";
      if (tocId && itemById[tocId]) {
        clickLockId = tocId;
        setActive(tocId, { scrollPanel: true, forceScrollPanel: true });
      }
      window.scrollTo({ top: targetY, behavior: behavior });
      if (targetEl.id && window.history && typeof window.history.replaceState === "function") {
        try {
          window.history.replaceState(null, "", "#" + targetEl.id);
        } catch (err) {
          if (window.console && typeof window.console.warn === "function") {
            window.console.warn("[yunge] update anchor hash failed:", err);
          }
        }
      }
      if (behavior === "auto") {
        clickLockTimer = setTimeout(finalizeLockedScroll, 120);
      } else {
        clickLockTimer = setTimeout(finalizeLockedScroll, 1600);
      }
    }

    function computeCurrentHeadingId() {
      if (items.length === 0) return "";
      if (mdPanel && window.getComputedStyle(mdPanel).display === "none") {
        return activeId;
      }
      var last = items[items.length - 1];
      if (window.scrollY > 0 && window.scrollY + window.innerHeight >= document.documentElement.scrollHeight - 4) {
        if (last.heading.getBoundingClientRect().top < window.innerHeight) {
          return last.id;
        }
      }
      var thresholdY = getAnchorOffset(items[0].heading) + 24;
      var current = items[0].id;
      for (var i = 0; i < items.length; i++) {
        if (items[i].heading.getBoundingClientRect().top <= thresholdY) {
          current = items[i].id;
        } else {
          break;
        }
      }
      return current;
    }

    function syncNow(opts) {
      if (items.length === 0) return;
      var forcePanel = !!(opts && opts.forceScrollPanel);
      if (clickLockId && !forcePanel) {
        return;
      }
      var nextId = computeCurrentHeadingId();
      if (nextId) {
        setActive(nextId, { scrollPanel: true, forceScrollPanel: forcePanel });
      }
    }

    function scheduleSync() {
      if (items.length === 0 || rafPending) return;
      rafPending = true;
      window.requestAnimationFrame(function () {
        rafPending = false;
        syncNow({ forceScrollPanel: false });
      });
    }

    items.forEach(function (item) {
      item.link.addEventListener("click", function (ev) {
        if (isModifiedClick(ev)) {
          return;
        }
        ev.preventDefault();
        scrollToTarget(item.heading, item.id);
        if (window.innerWidth <= 960) {
          closeReaderDrawer();
        }
      });
    });

    if (bodyEl) {
      bodyEl.addEventListener("click", function (ev) {
        if (isModifiedClick(ev)) {
          return;
        }
        var anchor = ev.target && ev.target.closest ? ev.target.closest('a[href^="#"]') : null;
        if (!anchor) return;
        var rawHref = anchor.getAttribute("href") || "";
        if (rawHref.length <= 1) return;
        var rawFrag = rawHref.slice(1);
        var decoded = safeDecodeFragment(rawFrag);
        var target = findBodyTarget(rawFrag) || (decoded !== rawFrag ? findBodyTarget(decoded) : null);
        if (!target) return;
        ev.preventDefault();
        var matchedTocId = itemById[target.id] ? target.id : "";
        scrollToTarget(target, matchedTocId);
      });
    }

    // Register jump cancellation listeners even without sidebar TOC items so in-body anchor jumps never snap back.
    window.addEventListener("scrollend", function () {
      if (waitingForSmoothEnd && (clickLockId || clickLockTarget)) {
        finalizeLockedScroll();
      }
    }, { passive: true });
    window.addEventListener("wheel", clearClickLock, { passive: true });
    window.addEventListener("touchstart", clearClickLock, { passive: true });
    window.addEventListener("pointerdown", function (ev) {
      if (!tocPanel || !tocPanel.contains(ev.target)) {
        clearClickLock();
      }
    }, { passive: true });
    window.addEventListener("keydown", function (ev) {
      if (ev.key === "ArrowDown" || ev.key === "ArrowUp" || ev.key === "PageDown" || ev.key === "PageUp" || ev.key === "Home" || ev.key === "End" || ev.key === " ") {
        clearClickLock();
      }
    }, { passive: true });

    if (items.length > 0) {
      window.addEventListener("scroll", scheduleSync, { passive: true });
      window.addEventListener("resize", scheduleSync, { passive: true });

      syncReaderTOC = function (opts) {
        clearClickLock();
        syncNow(opts);
      };

      var initHash = window.location.hash || "";
      if (initHash && initHash.indexOf("#hl-") !== 0 && initHash.length > 1) {
        var initFrag = safeDecodeFragment(initHash.slice(1));
        if (itemById[initFrag]) {
          setActive(initFrag, { forceScrollPanel: true });
        } else {
          syncNow({ forceScrollPanel: true });
        }
      } else {
        syncNow({ forceScrollPanel: true });
      }
    }
  }

  function setupFontSizeControl() {
    var body = document.querySelector("#mode-md-panel .reader-body");
    var btns = Array.from(document.querySelectorAll("[data-font-size]"));
    if (btns.length === 0) {
      return;
    }
    function apply(size, fromInit) {
      if (size !== "sm" && size !== "md" && size !== "lg" && size !== "xl") {
        size = "md";
      }
      if (body) {
        body.classList.remove("font-sm", "font-md", "font-lg", "font-xl");
        body.classList.add("font-" + size);
      }
      if (size === "md") {
        document.documentElement.removeAttribute("data-font-size");
      } else {
        document.documentElement.setAttribute("data-font-size", size);
      }
      btns.forEach(function (b) {
        b.classList.toggle("active", b.getAttribute("data-font-size") === size);
      });
      safeStorageSet("yunge_font_size", size);
      if (!fromInit) {
        scheduleUIPrefsSync();
      }
    }
    apply(safeStorageGet("yunge_font_size", "md"), true);
    btns.forEach(function (b) {
      b.addEventListener("click", function () {
        apply(b.getAttribute("data-font-size"), false);
      });
    });
  }

  function setupReaderTypographyControls() {
    var ffBtns = Array.from(document.querySelectorAll("[data-font-family]"));
    function applyFontFamily(ff, fromInit) {
      var next = ff === "serif" ? "serif" : "sans";
      if (next === "serif") {
        document.documentElement.setAttribute("data-font-family", "serif");
      } else {
        document.documentElement.removeAttribute("data-font-family");
      }
      ffBtns.forEach(function (b) {
        b.classList.toggle("active", b.getAttribute("data-font-family") === next);
      });
      safeStorageSet("yunge_font_family", next);
      if (!fromInit) {
        scheduleUIPrefsSync();
      }
    }
    if (ffBtns.length > 0) {
      applyFontFamily(safeStorageGet("yunge_font_family", "sans"), true);
      ffBtns.forEach(function (b) {
        b.addEventListener("click", function () {
          applyFontFamily(b.getAttribute("data-font-family"), false);
        });
      });
    }

    var rwBtns = Array.from(document.querySelectorAll("[data-reader-width]"));
    function applyReaderWidth(rw, fromInit) {
      var next = (rw === "narrow" || rw === "wide" || rw === "full") ? rw : "standard";
      if (next === "standard") {
        document.documentElement.removeAttribute("data-reader-width");
      } else {
        document.documentElement.setAttribute("data-reader-width", next);
      }
      rwBtns.forEach(function (b) {
        b.classList.toggle("active", b.getAttribute("data-reader-width") === next);
      });
      safeStorageSet("yunge_reader_width", next);
      if (!fromInit) {
        scheduleUIPrefsSync();
      }
    }
    if (rwBtns.length > 0) {
      applyReaderWidth(safeStorageGet("yunge_reader_width", "standard"), true);
      rwBtns.forEach(function (b) {
        b.addEventListener("click", function () {
          applyReaderWidth(b.getAttribute("data-reader-width"), false);
        });
      });
    }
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
    if (theme === "light" || theme === "sepia" || theme === "dark" || theme === "auto") {
      web.theme = theme;
    }
    var sw = parseInt(safeStorageGet("yunge_sidebar_width", ""), 10);
    if (sw >= 200 && sw <= 480) {
      web.sidebar_width = sw;
    }
    var rlw = parseInt(safeStorageGet("yunge_reader_list_width", ""), 10);
    if (rlw >= 220 && rlw <= 520) {
      web.reader_list_width = rlw;
    }
    var fs = safeStorageGet("yunge_font_size", "");
    if (fs === "sm" || fs === "md" || fs === "lg" || fs === "xl") {
      web.font_size = fs;
    }
    var ff = safeStorageGet("yunge_font_family", "");
    if (ff === "sans" || ff === "serif") {
      web.font_family = ff;
    }
    var rw = safeStorageGet("yunge_reader_width", "");
    if (rw === "narrow" || rw === "standard" || rw === "wide" || rw === "full") {
      web.reader_width = rw;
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
    if (web.theme === "dark" || web.theme === "sepia" || web.theme === "light" || web.theme === "auto") {
      safeStorageSet("yunge_theme", web.theme);
      applyTheme(web.theme, false);
    }
    if (typeof web.sidebar_width === "number" && web.sidebar_width >= 200 && web.sidebar_width <= 480) {
      document.documentElement.style.setProperty("--sidebar-width", Math.round(web.sidebar_width) + "px");
      safeStorageSet("yunge_sidebar_width", String(Math.round(web.sidebar_width)));
    }
    if (typeof web.reader_list_width === "number" && web.reader_list_width >= 220 && web.reader_list_width <= 520) {
      document.documentElement.style.setProperty("--reader-list-width", Math.round(web.reader_list_width) + "px");
      safeStorageSet("yunge_reader_list_width", String(Math.round(web.reader_list_width)));
    }
    if (web.font_size === "sm" || web.font_size === "md" || web.font_size === "lg" || web.font_size === "xl") {
      safeStorageSet("yunge_font_size", web.font_size);
    }
    if (web.font_family === "serif" || web.font_family === "sans") {
      safeStorageSet("yunge_font_family", web.font_family);
      if (web.font_family === "serif") {
        document.documentElement.setAttribute("data-font-family", "serif");
      } else {
        document.documentElement.removeAttribute("data-font-family");
      }
    }
    if (web.reader_width === "narrow" || web.reader_width === "standard" || web.reader_width === "wide" || web.reader_width === "full") {
      safeStorageSet("yunge_reader_width", web.reader_width);
      if (web.reader_width === "standard") {
        document.documentElement.removeAttribute("data-reader-width");
      } else {
        document.documentElement.setAttribute("data-reader-width", web.reader_width);
      }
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
    if (path === "/" || path.indexOf("/sites/") === 0 || path === "/search" || path === "/highlights" || path === "/manage") {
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
    setupDiscoveryStatusPolling();
    setupPrefixSelection();
    setupFormSubmitLoading();
    setupBackToTop();
    setupAjaxArticleActions();
    setupSelectorTester();
    setupMobileDrawer();
    setupKeyboardShortcuts();
    setupCodeCopy();
    setupPopoverTooltips();
    setupReaderStickyHeader();
    setupReaderBrokenImages();
    setupLocalizeExternalImages();
    setupManageRecaptureBanner();
    setupDegradationBanner();
    setupTOCScrollSpy();
    setupFontSizeControl();
    setupListViewSwitch();
    setupInternalLinkToggle();
    setupReaderBackNavigation();
    setupBackupUIPrefsButtons();
    setupTriageDryRun();
    setupConfirmModal();
    setupTabGroup("manage", "sites", function () {
      var hash = window.location.hash || "";
      if (hash.indexOf("#site-") === 0) {
        return "sites";
      }
      var params = new URLSearchParams(window.location.search || "");
      return params.get("tab") || "sites";
    }, "#site-");
    setupSiteManageCards();
    setupTabGroup("backup", "sync", function () {
      var params = new URLSearchParams(window.location.search || "");
      if (params.get("tab") === "integrations" || window.location.hash === "#siyuan") {
        return "integrations";
      }
      return "sync";
    });
    setupManageTagFilter();
    setupOrganizeDryRun();
    setupHighlightsHub();
    setupDiffWorkbench();
    setupGlobalSearchModal();
    setupCopyButtons();
    setupSidebarEnhancements();
    setupQuickCaptureModal();
    setupSettingsModal();
    setupAdminMaintenance();
    setupShortcutsModal();
    setupListLocalFilter();
    setupBulkSelectionAndOrganize();
    setupReaderTypographyControls();
    setupReaderExperience();
  });

  function setupReaderExperience() {
    var ctxEl = document.getElementById("reader-context");
    var bodyEl = document.querySelector("#mode-md-panel .reader-body");
    if (!ctxEl || !bodyEl) {
      return;
    }
    var articleID = ctxEl.getAttribute("data-article-id") || "";
    var articlePublicID = ctxEl.getAttribute("data-article-public-id") || articleID;
    var articleTitle = ctxEl.getAttribute("data-article-title") || "";
    var articleURL = ctxEl.getAttribute("data-article-url") || location.href;
    var highlights = [];
    try {
      var parsed = JSON.parse(ctxEl.getAttribute("data-highlights") || "[]");
      if (Array.isArray(parsed)) {
        highlights = parsed;
      }
    } catch (e) {
      highlights = [];
    }

    var focusBtn = document.getElementById("focus-mode-btn");
    var focusExitBtn = document.getElementById("focus-exit-btn");
    toggleFocusMode = function (force) {
      var next = typeof force === "boolean" ? force : !document.body.classList.contains("focus-mode");
      document.body.classList.toggle("focus-mode", next);
      if (focusBtn) {
        focusBtn.classList.toggle("active", next);
        focusBtn.setAttribute("aria-pressed", next ? "true" : "false");
        focusBtn.setAttribute("title", next ? "退出全屏 (f / Esc)" : "全屏阅读 (f)");
        focusBtn.setAttribute("aria-label", next ? "退出全屏" : "全屏阅读");
      }
      if (next) {
        if (window.innerWidth <= 960) {
          closeReaderDrawer();
          toggleReaderList(false);
        }
      }
      document.querySelectorAll("details.dropdown[open]").forEach(function (d) { d.removeAttribute("open"); });
      if (!next) {
        syncReaderTOC({ forceScrollPanel: true });
      }
    };
    if (focusBtn) {
      focusBtn.addEventListener("click", function () { toggleFocusMode(); });
    }
    if (focusExitBtn) {
      focusExitBtn.addEventListener("click", function () { toggleFocusMode(false); });
    }

    var readerSidebarBtn = document.getElementById("reader-sidebar-toggle");
    function applyReaderSidebarState(collapsed) {
      if (collapsed) {
        document.documentElement.setAttribute("data-reader-sidebar", "collapsed");
      } else {
        document.documentElement.removeAttribute("data-reader-sidebar");
      }
      if (readerSidebarBtn) {
        readerSidebarBtn.classList.toggle("active", collapsed);
        readerSidebarBtn.setAttribute("aria-pressed", collapsed ? "true" : "false");
        readerSidebarBtn.setAttribute("title", collapsed ? "展开左侧导航 ([)" : "收起左侧导航 ([)");
        readerSidebarBtn.setAttribute("aria-label", collapsed ? "展开左侧导航" : "收起左侧导航");
      }
    }
    toggleReaderSidebar = function (force) {
      var cur = document.documentElement.getAttribute("data-reader-sidebar") === "collapsed";
      var next = typeof force === "boolean" ? force : !cur;
      applyReaderSidebarState(next);
      safeStorageSet("yunge_reader_sidebar_collapsed", next ? "1" : "0");
    };
    var storedSidebarState = safeStorageGet("yunge_reader_sidebar_collapsed", "");
    var initialSidebarCollapsed = storedSidebarState === "1"
      ? true
      : (storedSidebarState === "0" ? false : window.innerWidth < 1520);
    applyReaderSidebarState(initialSidebarCollapsed);
    if (readerSidebarBtn) {
      readerSidebarBtn.addEventListener("click", function () { toggleReaderSidebar(); });
    }

    // Middle article list pane toggle (desktop collapse + mobile slide-in drawer)
    var listPane = document.getElementById("reader-list-pane");
    var listBackdrop = document.getElementById("reader-list-backdrop");
    var listToggleBtn = document.getElementById("reader-list-toggle");
    var listCloseBtn = document.getElementById("reader-list-close");
    var listScroll = document.getElementById("reader-list-scroll");
    var listItemsWrap = document.getElementById("reader-list-items");
    var listFilterInput = document.getElementById("reader-list-filter");
    var listEmptyEl = document.getElementById("reader-list-empty");
    var listTotalEl = document.getElementById("reader-list-total");
    var listContext = listPane ? (listPane.getAttribute("data-list-context") || "default") : "default";
    var listScrollKey = "yunge_reader_list_scroll:" + listContext;

    function isMobileReaderViewport() {
      return window.innerWidth <= 960;
    }

    function applyReaderListDesktopState(collapsed) {
      if (collapsed) {
        document.documentElement.setAttribute("data-reader-list", "collapsed");
      } else {
        document.documentElement.removeAttribute("data-reader-list");
      }
      if (listToggleBtn && !isMobileReaderViewport()) {
        listToggleBtn.classList.toggle("active", collapsed);
        listToggleBtn.setAttribute("aria-pressed", collapsed ? "true" : "false");
        listToggleBtn.setAttribute("title", collapsed ? "展开文章列表 (])" : "收起文章列表 (])");
        listToggleBtn.setAttribute("aria-label", collapsed ? "展开文章列表" : "收起文章列表");
      }
    }

    var lastReaderListTrigger = null;
    var lastReaderDrawerTrigger = null;
    function focusFirstInContainer(container) {
      if (!container) return;
      var target = container.querySelector("button:not(:disabled), [href], input:not(:disabled), select:not(:disabled), textarea:not(:disabled), [tabindex]:not([tabindex='-1'])");
      if (target && typeof target.focus === "function") {
        setTimeout(function () { target.focus(); }, 20);
      }
    }

    function setMobileReaderListOpen(open) {
      if (!listPane) return;
      var wasOpen = listPane.classList.contains("is-open");
      if (open && !wasOpen) {
        lastReaderListTrigger = document.activeElement;
      }
      listPane.classList.toggle("is-open", open);
      if (listBackdrop) {
        listBackdrop.classList.toggle("is-open", open);
        listBackdrop.setAttribute("aria-hidden", open ? "false" : "true");
      }
      if (listToggleBtn && isMobileReaderViewport()) {
        listToggleBtn.classList.toggle("active", open);
        listToggleBtn.setAttribute("aria-pressed", open ? "true" : "false");
        listToggleBtn.setAttribute("title", open ? "关闭文章列表" : "打开文章列表");
        listToggleBtn.setAttribute("aria-label", open ? "关闭文章列表" : "打开文章列表");
      }
      if (open && !wasOpen) {
        focusFirstInContainer(listPane);
      } else if (!open && wasOpen && lastReaderListTrigger && typeof lastReaderListTrigger.focus === "function") {
        var restoreEl = lastReaderListTrigger;
        lastReaderListTrigger = null;
        restoreEl.focus();
      }
    }

    toggleReaderList = function (force) {
      if (!listPane) return;
      if (isMobileReaderViewport()) {
        var nextOpen = typeof force === "boolean" ? force : !listPane.classList.contains("is-open");
        if (nextOpen) {
          closeReaderDrawer();
        }
        setMobileReaderListOpen(nextOpen);
        return;
      }
      var curCollapsed = document.documentElement.getAttribute("data-reader-list") === "collapsed";
      var nextCollapsed = typeof force === "boolean" ? force : !curCollapsed;
      applyReaderListDesktopState(nextCollapsed);
      safeStorageSet("yunge_reader_list_collapsed", nextCollapsed ? "1" : "0");
    };
    var storedListState = safeStorageGet("yunge_reader_list_collapsed", "");
    var initialListCollapsed = storedListState === "1"
      ? true
      : (storedListState === "0" ? false : window.innerWidth < 1180);
    applyReaderListDesktopState(initialListCollapsed);
    if (listToggleBtn) {
      listToggleBtn.addEventListener("click", function () { toggleReaderList(); });
    }
    if (listCloseBtn) {
      listCloseBtn.addEventListener("click", function () { setMobileReaderListOpen(false); });
    }
    if (listBackdrop) {
      listBackdrop.addEventListener("click", function () { setMobileReaderListOpen(false); });
    }
    var listResizer = document.getElementById("reader-list-resizer");
    if (listResizer && listPane) {
      var RL_MIN_W = 220;
      var RL_MAX_W = 520;
      var RL_DEFAULT_W = 300;
      var RL_MIN_MAIN_W = 320;
      var rlDragging = false;

      function clampReaderListWidth(rawWidth) {
        var paneLeft = listPane.getBoundingClientRect().left;
        var drawerEl = document.getElementById("reader-drawer");
        var drawerW = (!isMobileReaderViewport() && drawerEl && document.documentElement.getAttribute("data-reader-drawer") !== "collapsed")
          ? drawerEl.getBoundingClientRect().width
          : 0;
        var viewportCap = window.innerWidth - paneLeft - drawerW - RL_MIN_MAIN_W;
        var maxAllowed = Math.max(RL_MIN_W, Math.min(RL_MAX_W, Math.round(viewportCap)));
        return Math.max(RL_MIN_W, Math.min(maxAllowed, Math.round(rawWidth)));
      }

      function applyReaderListWidth(rawWidth, persist) {
        var clamped = clampReaderListWidth(rawWidth);
        document.documentElement.style.setProperty("--reader-list-width", clamped + "px");
        if (persist) {
          safeStorageSet("yunge_reader_list_width", String(clamped));
          scheduleUIPrefsSync();
        }
      }

      listResizer.addEventListener("pointerdown", function (ev) {
        if (ev.button !== 0 || isMobileReaderViewport() || document.body.classList.contains("focus-mode")) {
          return;
        }
        rlDragging = true;
        document.body.classList.add("reader-list-resizing");
        if (typeof listResizer.setPointerCapture === "function") {
          try { listResizer.setPointerCapture(ev.pointerId); } catch (e) {}
        }
        ev.preventDefault();
      });

      listResizer.addEventListener("pointermove", function (ev) {
        if (!rlDragging) {
          return;
        }
        var paneLeft = listPane.getBoundingClientRect().left;
        applyReaderListWidth(ev.clientX - paneLeft, false);
      });

      function stopReaderListDrag(ev) {
        if (!rlDragging) {
          return;
        }
        rlDragging = false;
        document.body.classList.remove("reader-list-resizing");
        if (ev && typeof ev.clientX === "number") {
          var paneLeft = listPane.getBoundingClientRect().left;
          applyReaderListWidth(ev.clientX - paneLeft, true);
        }
      }

      listResizer.addEventListener("pointerup", stopReaderListDrag);
      listResizer.addEventListener("pointercancel", function () {
        rlDragging = false;
        document.body.classList.remove("reader-list-resizing");
      });
      listResizer.addEventListener("dblclick", function () {
        document.documentElement.style.removeProperty("--reader-list-width");
        try { localStorage.removeItem("yunge_reader_list_width"); } catch (e) {}
        scheduleUIPrefsSync({ reader_list_width: RL_DEFAULT_W });
      });
    }
    window.addEventListener("resize", function () {
      if (!isMobileReaderViewport() && listPane && listPane.classList.contains("is-open")) {
        setMobileReaderListOpen(false);
      }
    }, { passive: true });

    // Persist and restore middle list scroll position without moving window scroll
    saveReaderListScroll = function () {
      if (!listScroll) return;
      try {
        sessionStorage.setItem(listScrollKey, String(Math.round(listScroll.scrollTop)));
      } catch (err) {
        if (window.console && typeof window.console.warn === "function") {
          window.console.warn("[yunge] save reader list scroll failed:", err);
        }
      }
    };

    if (listScroll) {
      var savedListTop = 0;
      try {
        savedListTop = parseInt(sessionStorage.getItem(listScrollKey) || "0", 10) || 0;
      } catch (err) {
        savedListTop = 0;
      }
      if (savedListTop > 0) {
        listScroll.scrollTop = savedListTop;
      }
      var activeListItem = listScroll.querySelector(".reader-list-item.active");
      if (activeListItem) {
        var scRect = listScroll.getBoundingClientRect();
        var itemRect = activeListItem.getBoundingClientRect();
        if (scRect.height > 0 && (itemRect.top < scRect.top || itemRect.bottom > scRect.bottom)) {
          activeListItem.scrollIntoView({ block: "nearest" });
        }
      }
      var listScrollTimer = null;
      listScroll.addEventListener("scroll", function () {
        if (listScrollTimer) return;
        listScrollTimer = setTimeout(function () {
          listScrollTimer = null;
          saveReaderListScroll();
        }, 180);
      }, { passive: true });
      listScroll.addEventListener("click", function (ev) {
        var itemLink = ev.target && ev.target.closest ? ev.target.closest(".reader-list-item") : null;
        if (itemLink) {
          saveReaderListScroll();
        }
      });
    }

    // Instant client-side filter over loaded items in the reader list pane
    function applyReaderListFilter() {
      if (!listFilterInput || !listItemsWrap) return;
      var query = (listFilterInput.value || "").trim().toLowerCase();
      var tokens = query ? query.split(/\s+/).filter(Boolean) : [];
      var rows = Array.from(listItemsWrap.querySelectorAll(".reader-list-item"));
      var visible = 0;
      rows.forEach(function (el) {
        var hay = (el.getAttribute("data-filter-text") || el.textContent || "").toLowerCase();
        var matched = tokens.every(function (tok) { return hay.indexOf(tok) !== -1; });
        el.classList.toggle("is-filtered-out", !matched);
        if (matched) visible++;
      });
      if (listEmptyEl) {
        listEmptyEl.hidden = !(tokens.length > 0 && visible === 0);
      }
    }
    if (listFilterInput) {
      listFilterInput.addEventListener("input", applyReaderListFilter);
      listFilterInput.addEventListener("keydown", function (ev) {
        if (ev.key === "Escape") {
          ev.stopPropagation();
          if (listFilterInput.value) {
            ev.preventDefault();
            listFilterInput.value = "";
            applyReaderListFilter();
          }
          listFilterInput.blur();
        }
      });
    }

    // Safe DOM construction for bidirectional cursor pagination in the middle list column
    function createReaderListItemNode(it, showSite) {
      var a = document.createElement("a");
      a.className = "reader-list-item" + (it.is_active ? " active" : "");
      a.href = it.href || ("/articles/" + encodeURIComponent(it.public_id || it.id || ""));
      a.setAttribute("data-reader-list-item", it.id || "");
      a.setAttribute("data-filter-text", (it.title || "") + " " + (it.site_display_name || ""));
      if (it.is_active) {
        a.setAttribute("aria-current", "page");
      }

      var titleDiv = document.createElement("div");
      titleDiv.className = "reader-list-item-title";
      var starSpan = document.createElement("span");
      starSpan.className = "reader-list-star" + (it.is_starred ? " is-starred" : "");
      starSpan.setAttribute("aria-hidden", "true");
      var starSvg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
      starSvg.setAttribute("class", "ui-icon");
      starSvg.setAttribute("viewBox", "0 0 24 24");
      starSvg.setAttribute("fill", "currentColor");
      starSvg.setAttribute("aria-hidden", "true");
      var starPath = document.createElementNS("http://www.w3.org/2000/svg", "path");
      starPath.setAttribute("d", "M12 2l3.09 6.26L22 9.27l-5 4.87 1.18 6.88L12 17.77l-6.18 3.25L7 14.14 2 9.27l6.91-1.01L12 2z");
      starSvg.appendChild(starPath);
      starSpan.appendChild(starSvg);
      titleDiv.appendChild(starSpan);
      var titleText = document.createElement("span");
      titleText.textContent = it.title || "";
      titleDiv.appendChild(titleText);
      a.appendChild(titleDiv);

      var metaDiv = document.createElement("div");
      metaDiv.className = "reader-list-item-meta";
      if (showSite && it.site_display_name) {
        var siteSpan = document.createElement("span");
        siteSpan.className = "reader-list-meta-site";
        siteSpan.textContent = it.site_display_name;
        metaDiv.appendChild(siteSpan);
      }
      if (it.date_label) {
        var dateSpan = document.createElement("span");
        dateSpan.textContent = it.date_label;
        metaDiv.appendChild(dateSpan);
      }
      var wcSpan = document.createElement("span");
      wcSpan.textContent = String(it.word_count || 0) + " 字";
      metaDiv.appendChild(wcSpan);
      if (it.has_note) {
        var noteSpan = document.createElement("span");
        noteSpan.className = "reader-list-meta-tag";
        noteSpan.textContent = "笔记";
        metaDiv.appendChild(noteSpan);
      }
      if (it.highlight_count > 0) {
        var hlSpan = document.createElement("span");
        hlSpan.className = "reader-list-meta-tag";
        hlSpan.textContent = String(it.highlight_count) + " 摘录";
        metaDiv.appendChild(hlSpan);
      }
      if (it.archive_status === "partial") {
        var warnSpan = document.createElement("span");
        warnSpan.className = "reader-list-meta-warn";
        warnSpan.textContent = it.archive_label || "部分缺图";
        metaDiv.appendChild(warnSpan);
      } else if (it.archive_status === "needs_manual" || it.archive_status === "failed") {
        var dangerSpan = document.createElement("span");
        dangerSpan.className = "reader-list-meta-danger";
        dangerSpan.textContent = it.archive_label || (it.archive_status === "failed" ? "抓取失败" : "待处理异常");
        metaDiv.appendChild(dangerSpan);
      }
      if (it.origin_status === "dead_404" || it.origin_status === "dead_dns") {
        var rescueSpan = document.createElement("span");
        rescueSpan.className = "reader-list-meta-rescue";
        rescueSpan.textContent = it.origin_label || (it.origin_status === "dead_dns" ? "原站域名失效" : "原站已失联 (404)");
        metaDiv.appendChild(rescueSpan);
      }
      a.appendChild(metaDiv);
      return a;
    }

    function bindReaderListLoadMore(btnId, dir) {
      var btn = document.getElementById(btnId);
      if (!btn || !listItemsWrap) return;
      var origLabel = btn.textContent;
      var inFlight = false;
      btn.addEventListener("click", function () {
        if (inFlight) return;
        var cursor = btn.getAttribute("data-cursor") || "";
        if (!cursor) return;
        inFlight = true;
        btn.disabled = true;
        btn.textContent = "加载中…";
        var url = "/articles/list-items?list=" + encodeURIComponent(listContext) +
          "&cursor=" + encodeURIComponent(cursor) +
          "&dir=" + encodeURIComponent(dir) +
          "&active_id=" + encodeURIComponent(articleID);
        fetch(url, { credentials: "same-origin" })
          .then(function (r) {
            if (r.redirected) {
              throw new Error("登录已过期，请刷新页面重新登录");
            }
            if (!r.ok) {
              throw new Error("HTTP " + r.status);
            }
            var ct = r.headers.get("content-type") || "";
            if (ct.indexOf("application/json") === -1) {
              throw new Error("登录已过期，请刷新页面重新登录");
            }
            return r.json();
          })
          .then(function (data) {
            var items = Array.isArray(data && data.items) ? data.items : [];
            var showSite = typeof data.show_site_name === "boolean"
              ? data.show_site_name
              : (listItemsWrap.getAttribute("data-show-site") === "1");
            if (typeof data.total === "number" && listTotalEl && data.total > 0) {
              listTotalEl.textContent = "共 " + String(data.total) + " 篇";
            }
            var seen = Object.create(null);
            Array.from(listItemsWrap.querySelectorAll(".reader-list-item[data-reader-list-item]")).forEach(function (el) {
              seen[el.getAttribute("data-reader-list-item")] = true;
            });
            var frag = document.createDocumentFragment();
            items.forEach(function (it) {
              if (!it || !it.id || seen[it.id]) return;
              seen[it.id] = true;
              frag.appendChild(createReaderListItemNode(it, showSite));
            });
            if (dir === "newer") {
              var prevHeight = listScroll ? listScroll.scrollHeight : 0;
              var prevTop = listScroll ? listScroll.scrollTop : 0;
              listItemsWrap.insertBefore(frag, listItemsWrap.firstChild);
              if (listScroll) {
                listScroll.scrollTop = prevTop + (listScroll.scrollHeight - prevHeight);
              }
              if (data.has_prev && data.prev_cursor) {
                btn.setAttribute("data-cursor", data.prev_cursor);
                btn.disabled = false;
                btn.textContent = origLabel;
              } else {
                btn.remove();
              }
            } else {
              listItemsWrap.appendChild(frag);
              if (data.has_more && data.next_cursor) {
                btn.setAttribute("data-cursor", data.next_cursor);
                btn.disabled = false;
                btn.textContent = origLabel;
              } else {
                btn.remove();
              }
            }
            applyReaderListFilter();
          })
          .catch(function (err) {
            btn.disabled = false;
            btn.textContent = origLabel;
            showToast("加载文章列表失败（" + (err && err.message ? err.message : "网络错误") + "）", { type: "error" });
          })
          .finally(function () {
            inFlight = false;
          });
      });
    }
    bindReaderListLoadMore("reader-list-load-newer", "newer");
    bindReaderListLoadMore("reader-list-load-older", "older");

    // Right panel: docked sticky column on desktop (>= 961px), slide-over drawer on mobile (<= 960px)
    var readerDrawer = document.getElementById("reader-drawer");
    var readerDrawerBackdrop = document.getElementById("reader-drawer-backdrop");
    var readerDrawerClose = document.getElementById("reader-drawer-close");
    var drawerBtns = Array.from(document.querySelectorAll("[data-open-drawer]"));
    var tabBtns = Array.from(document.querySelectorAll("[data-reader-tab]"));
    var currentDrawerTab = (function () {
      var activeBtn = tabBtns.find(function (b) { return b.classList.contains("active"); });
      return activeBtn ? activeBtn.getAttribute("data-reader-tab") : "toc";
    })();

    function syncDrawerAriaAndButtons() {
      var open = isReaderDrawerOpen();
      if (readerDrawer) {
        readerDrawer.setAttribute("aria-hidden", open ? "false" : "true");
      }
      drawerBtns.forEach(function (b) {
        var tab = b.getAttribute("data-open-drawer");
        var isActive = open && tab === currentDrawerTab;
        b.classList.toggle("active", isActive);
        b.setAttribute("aria-expanded", isActive ? "true" : "false");
      });
    }

    function switchReaderTab(name) {
      currentDrawerTab = name;
      tabBtns.forEach(function (b) {
        var on = b.getAttribute("data-reader-tab") === name;
        b.classList.toggle("active", on);
        b.setAttribute("aria-selected", on ? "true" : "false");
      });
      var tocPanel = document.getElementById("reader-tab-toc");
      var notesPanel = document.getElementById("reader-tab-notes");
      if (tocPanel) tocPanel.classList.toggle("active", name === "toc");
      if (notesPanel) notesPanel.classList.toggle("active", name === "notes");
      if (name === "toc") {
        syncReaderTOC({ forceScrollPanel: true });
      }
      syncDrawerAriaAndButtons();
    }

    isReaderDrawerOpen = function () {
      if (!readerDrawer) return false;
      if (isMobileReaderViewport()) {
        return readerDrawer.classList.contains("is-open");
      }
      return document.documentElement.getAttribute("data-reader-drawer") !== "collapsed";
    };

    openReaderDrawer = function (tabName, opts) {
      if (!readerDrawer) return;
      var persist = !(opts && opts.persist === false);
      if (isMobileReaderViewport()) {
        var wasOpen = readerDrawer.classList.contains("is-open");
        if (!wasOpen) {
          lastReaderDrawerTrigger = document.activeElement;
        }
        setMobileReaderListOpen(false);
        if (tabName) {
          switchReaderTab(tabName);
        }
        readerDrawer.classList.add("is-open");
        if (readerDrawerBackdrop) {
          readerDrawerBackdrop.classList.add("is-open");
          readerDrawerBackdrop.setAttribute("aria-hidden", "false");
        }
        if (!wasOpen) {
          focusFirstInContainer(readerDrawer);
        }
      } else {
        document.documentElement.removeAttribute("data-reader-drawer");
        if (persist) {
          safeStorageSet("yunge_reader_drawer_collapsed", "0");
        }
        if (tabName) {
          switchReaderTab(tabName);
        }
      }
      syncDrawerAriaAndButtons();
      if (currentDrawerTab === "toc") {
        syncReaderTOC({ forceScrollPanel: true });
      }
    };

    closeReaderDrawer = function (opts) {
      if (!readerDrawer) return;
      var persist = !(opts && opts.persist === false);
      if (isMobileReaderViewport()) {
        var wasOpen = readerDrawer.classList.contains("is-open");
        readerDrawer.classList.remove("is-open");
        if (readerDrawerBackdrop) {
          readerDrawerBackdrop.classList.remove("is-open");
          readerDrawerBackdrop.setAttribute("aria-hidden", "true");
        }
        if (wasOpen && lastReaderDrawerTrigger && typeof lastReaderDrawerTrigger.focus === "function") {
          var restoreTrigger = lastReaderDrawerTrigger;
          lastReaderDrawerTrigger = null;
          restoreTrigger.focus();
        }
      } else {
        document.documentElement.setAttribute("data-reader-drawer", "collapsed");
        if (persist) {
          safeStorageSet("yunge_reader_drawer_collapsed", "1");
        }
      }
      syncDrawerAriaAndButtons();
    };

    toggleReaderDrawer = function (tabName) {
      var targetTab = tabName || currentDrawerTab || "toc";
      if (isReaderDrawerOpen() && currentDrawerTab === targetTab) {
        closeReaderDrawer();
      } else {
        openReaderDrawer(targetTab);
      }
    };

    drawerBtns.forEach(function (b) {
      b.addEventListener("click", function () {
        toggleReaderDrawer(b.getAttribute("data-open-drawer"));
      });
    });
    if (readerDrawerClose) {
      readerDrawerClose.addEventListener("click", function () { closeReaderDrawer(); });
    }
    if (readerDrawerBackdrop) {
      readerDrawerBackdrop.addEventListener("click", function () { closeReaderDrawer(); });
    }
    tabBtns.forEach(function (b) {
      b.addEventListener("click", function () {
        switchReaderTab(b.getAttribute("data-reader-tab"));
      });
    });
    window.addEventListener("resize", function () {
      if (!isMobileReaderViewport() && readerDrawer && readerDrawer.classList.contains("is-open")) {
        readerDrawer.classList.remove("is-open");
        if (readerDrawerBackdrop) {
          readerDrawerBackdrop.classList.remove("is-open");
          readerDrawerBackdrop.setAttribute("aria-hidden", "true");
        }
      }
      syncDrawerAriaAndButtons();
    }, { passive: true });
    if (safeStorageGet("yunge_reader_drawer_collapsed", "0") === "1") {
      document.documentElement.setAttribute("data-reader-drawer", "collapsed");
    } else {
      document.documentElement.removeAttribute("data-reader-drawer");
    }
    syncDrawerAriaAndButtons();

    function copyPlainText(text, successMsg) {
      if (navigator.clipboard && typeof navigator.clipboard.writeText === "function") {
        navigator.clipboard.writeText(text).then(function () {
          showToast(successMsg);
        }).catch(function () {
          fallbackCopy(text, successMsg);
        });
        return;
      }
      fallbackCopy(text, successMsg);
    }

    function fallbackCopy(text, successMsg) {
      var ta = document.createElement("textarea");
      ta.value = text;
      ta.style.position = "fixed";
      ta.style.opacity = "0";
      document.body.appendChild(ta);
      ta.select();
      try {
        if (document.execCommand("copy")) {
          showToast(successMsg);
        }
      } catch (e) {
        showToast("复制失败", { type: "error" });
      }
      document.body.removeChild(ta);
    }

    // Auto-save personal note (debounced + blur + Cmd/Ctrl+S + leave flush)
    var noteTA = document.getElementById("reader-note-textarea");
    var noteStatus = document.getElementById("note-save-status");
    var notePreviewToggle = document.getElementById("note-preview-toggle");
    var notePreviewBox = document.getElementById("note-preview-box");
    var noteTimer = null;
    var noteInitialVal = noteTA ? noteTA.value : "";
    var noteLastSaved = noteInitialVal;
    var noteLastRendered = noteInitialVal;
    var noteSaving = false;
    var notePendingToast = false;
    var dirtyHLNoteFlushers = new Map();
    var focusedHLNoteSaver = null;

    function setNoteStatus(text, cls) {
      if (!noteStatus) return;
      noteStatus.textContent = text;
      noteStatus.className = "note-save-status" + (cls ? " " + cls : "");
    }

    function syncPreviewToggleState() {
      if (!notePreviewToggle || !noteTA) return;
      var hasText = noteTA.value.trim().length > 0;
      notePreviewToggle.style.display = hasText || notePreviewBox.style.display !== "none" ? "" : "none";
      notePreviewToggle.disabled = false;
      notePreviewToggle.setAttribute("title", "切换 Markdown 预览");
    }

    function saveNoteNow(forceToast, keepalive) {
      if (!noteTA || !articleID) return Promise.resolve();
      if (noteTimer) {
        clearTimeout(noteTimer);
        noteTimer = null;
      }
      var currentVal = noteTA.value;
      if (currentVal === noteLastSaved && !forceToast) {
        setNoteStatus("已同步 meta.json", "is-saved");
        return Promise.resolve();
      }
      if (noteSaving) {
        if (forceToast) notePendingToast = true;
        return Promise.resolve();
      }
      noteSaving = true;
      setNoteStatus("保存中…", "is-dirty");
      return fetch("/api/v1/articles/" + encodeURIComponent(articleID), {
        method: "PATCH",
        credentials: "same-origin",
        keepalive: !!keepalive,
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ user_note: currentVal })
      })
        .then(function (r) {
          if (!r.ok) throw new Error("HTTP " + r.status);
          return r.json();
        })
        .then(function () {
          noteLastSaved = currentVal;
          var shouldToast = forceToast || notePendingToast;
          notePendingToast = false;
          if (noteTA.value !== noteLastSaved) {
            noteSaving = false;
            saveNoteNow(shouldToast, keepalive);
            return;
          }
          setNoteStatus("已同步 meta.json", "is-saved");
          if (shouldToast) showToast("笔记已保存并同步 meta.json");
        })
        .catch(function (err) {
          notePendingToast = false;
          setNoteStatus("保存失败", "is-error");
          if (!keepalive) {
            showToast("笔记保存失败：" + (err && err.message ? err.message : "网络错误"), { type: "error" });
          }
        })
        .finally(function () {
          noteSaving = false;
        });
    }

    var noteSaveBtn = document.getElementById("note-save-btn");
    if (noteSaveBtn) {
      noteSaveBtn.addEventListener("click", function () {
        saveNoteNow(true, false);
      });
    }

    if (noteTA) {
      syncPreviewToggleState();
      noteTA.addEventListener("input", function () {
        syncPreviewToggleState();
        if (noteTA.value === noteLastSaved) {
          setNoteStatus("已同步 meta.json", "is-saved");
          return;
        }
        setNoteStatus("未保存…", "is-dirty");
        if (noteTimer) clearTimeout(noteTimer);
        noteTimer = setTimeout(function () {
          saveNoteNow(false, false);
        }, 900);
      });
      noteTA.addEventListener("blur", function () {
        if (noteTA.value !== noteLastSaved) {
          saveNoteNow(false, false);
        }
      });
    }

    document.addEventListener("keydown", function (ev) {
      if (ev.isComposing || ev.keyCode === 229) return;
      if ((ev.metaKey || ev.ctrlKey) && ev.key && ev.key.toLowerCase() === "s") {
        var active = document.activeElement;
        if (typeof focusedHLNoteSaver === "function" && active && active.classList && active.classList.contains("hl-card-note")) {
          ev.preventDefault();
          focusedHLNoteSaver(true, false);
        } else if (noteTA && (active === noteTA || noteTA.value !== noteLastSaved)) {
          ev.preventDefault();
          saveNoteNow(true, false);
        } else if (dirtyHLNoteFlushers.size > 0) {
          ev.preventDefault();
          dirtyHLNoteFlushers.forEach(function (fn) { fn(true, false); });
        }
      }
    });

    window.addEventListener("pagehide", function () {
      if (noteTA && noteTA.value !== noteLastSaved) {
        saveNoteNow(false, true);
      }
      dirtyHLNoteFlushers.forEach(function (fn) {
        fn(false, true);
      });
    });

    window.addEventListener("beforeunload", function (ev) {
      var noteDirty = noteTA && noteTA.value !== noteLastSaved;
      if (noteDirty || dirtyHLNoteFlushers.size > 0) {
        ev.preventDefault();
        ev.returnValue = "";
      }
    });

    if (notePreviewToggle && notePreviewBox && noteTA) {
      notePreviewToggle.addEventListener("click", function () {
        var showingPreview = notePreviewBox.style.display !== "none";
        if (showingPreview) {
          notePreviewBox.style.display = "none";
          noteTA.style.display = "";
          notePreviewToggle.textContent = "预览";
          return;
        }
        var currentMD = noteTA.value;
        if (currentMD === noteLastRendered) {
          notePreviewBox.style.display = "block";
          noteTA.style.display = "none";
          notePreviewToggle.textContent = "编辑";
          return;
        }
        var succeeded = false;
        setButtonLoading(notePreviewToggle, "渲染中…");
        fetch("/articles/" + encodeURIComponent(articlePublicID) + "/note-preview", {
          method: "POST",
          credentials: "same-origin",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ markdown: currentMD })
        })
          .then(function (r) {
            if (!r.ok) throw new Error("HTTP " + r.status);
            return r.json();
          })
          .then(function (data) {
            notePreviewBox.innerHTML = (data && data.html) ? data.html : "";
            noteLastRendered = currentMD;
            notePreviewBox.style.display = "block";
            noteTA.style.display = "none";
            succeeded = true;
          })
          .catch(function () {
            showToast("渲染预览失败，请稍后重试", { type: "error" });
          })
          .finally(function () {
            resetButtonLoading(notePreviewToggle, succeeded ? "编辑" : undefined);
          });
      });
    }

    // AJAX save tags, collections, and SiYuan block binding inside collapsible section
    var metaForm = document.getElementById("reader-meta-form");
    var metaSaveBtn = document.getElementById("reader-meta-save-btn");
    if (metaForm && articleID) {
      metaForm.addEventListener("submit", function (ev) {
        ev.preventDefault();
        var tagsInput = document.getElementById("reader-tags-input");
        var syInput = document.getElementById("reader-siyuan-input");
        var tags = tagsInput
          ? tagsInput.value.split(/[,\uFF0C]/).map(function (s) { return s.trim(); }).filter(Boolean)
          : [];
        var colIDs = Array.from(metaForm.querySelectorAll(".reader-col-cb:checked")).map(function (cb) {
          return cb.value;
        });
        var payload = {
          tags: tags,
          collection_ids: colIDs,
          siyuan_block_id: syInput ? syInput.value.trim() : ""
        };
        setButtonLoading(metaSaveBtn, "保存中…");
        fetch("/api/v1/articles/" + encodeURIComponent(articleID), {
          method: "PATCH",
          credentials: "same-origin",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(payload)
        })
          .then(function (r) {
            return r.json().then(function (d) { return { ok: r.ok, status: r.status, data: d }; });
          })
          .then(function (res) {
            if (!res.ok) {
              showToast("保存归类失败：" + ((res.data && res.data.error) || ("HTTP " + res.status)), { type: "error" });
              return;
            }
            showToast("已保存标签、合集与思源绑定");
          })
          .catch(function () {
            showToast("网络错误，保存归类失败", { type: "error" });
          })
          .finally(function () {
            resetButtonLoading(metaSaveBtn);
          });
      });
    }

    // W3C TextQuoteSelector DOM Highlighting Engine (zero innerHTML)
    var hlListEl = document.getElementById("reader-highlights-list");
    var hlBadgeEl = document.getElementById("hl-count-badge");
    var exportBtn = document.getElementById("export-highlights-btn");
    var selPopover = document.getElementById("selection-popover");
    var pendingSelection = null;

    function shouldSkipNode(node) {
      var p = node.parentElement;
      while (p && p !== bodyEl) {
        var tag = p.tagName ? p.tagName.toUpperCase() : "";
        if (tag === "SCRIPT" || tag === "STYLE" || tag === "NOSCRIPT") return true;
        if (p.classList && (
          p.classList.contains("code-block-header") ||
          p.classList.contains("math-block-header") ||
          p.classList.contains("yunge-failed-img-card") ||
          p.classList.contains("yunge-failed-img-inline-card") ||
          p.classList.contains("yunge-media-fallback") ||
          p.classList.contains("broken-img-fallback")
        )) {
          return true;
        }
        p = p.parentElement;
      }
      return false;
    }

    function buildTextIndex() {
      var nodes = [];
      var fullText = "";
      var walker = document.createTreeWalker(bodyEl, NodeFilter.SHOW_TEXT, {
        acceptNode: function (node) {
          if (!node.nodeValue || node.nodeValue.length === 0) return NodeFilter.FILTER_REJECT;
          if (shouldSkipNode(node)) return NodeFilter.FILTER_REJECT;
          return NodeFilter.FILTER_ACCEPT;
        }
      });
      var n;
      while ((n = walker.nextNode())) {
        var start = fullText.length;
        fullText += n.nodeValue;
        nodes.push({ node: n, start: start, end: fullText.length });
      }
      return { text: fullText, nodes: nodes };
    }

    function findQuoteOffsets(indexText, hl) {
      var quote = hl.quote || "";
      if (!quote) return null;
      var prefix = hl.prefix || "";
      var suffix = hl.suffix || "";

      if (prefix || suffix) {
        var search = prefix + quote + suffix;
        var pos = indexText.indexOf(search);
        if (pos !== -1) {
          return { start: pos + prefix.length, end: pos + prefix.length + quote.length };
        }
      }
      var posExact = indexText.indexOf(quote);
      if (posExact !== -1) {
        return { start: posExact, end: posExact + quote.length };
      }
      return null;
    }

    function clearAllMarkNodes() {
      var marks = Array.from(bodyEl.querySelectorAll("mark.yunge-hl"));
      var parents = new Set();
      marks.forEach(function (m) {
        var parent = m.parentNode;
        if (!parent) return;
        parents.add(parent);
        while (m.firstChild) {
          parent.insertBefore(m.firstChild, m);
        }
        parent.removeChild(m);
      });
      parents.forEach(function (p) {
        if (typeof p.normalize === "function") p.normalize();
      });
    }

    function unwrapHighlight(hlID) {
      var marks = Array.from(bodyEl.querySelectorAll('mark.yunge-hl[data-hl-id="' + cssEsc(hlID) + '"]'));
      var parents = new Set();
      marks.forEach(function (m) {
        var parent = m.parentNode;
        if (!parent) return;
        parents.add(parent);
        while (m.firstChild) {
          parent.insertBefore(m.firstChild, m);
        }
        parent.removeChild(m);
      });
      parents.forEach(function (p) {
        if (typeof p.normalize === "function") p.normalize();
      });
    }

    function wrapRangeWithMark(hl, start, end) {
      var idx = buildTextIndex();
      var slices = [];
      for (var i = 0; i < idx.nodes.length; i++) {
        var entry = idx.nodes[i];
        if (entry.end <= start) continue;
        if (entry.start >= end) break;
        var s = Math.max(0, start - entry.start);
        var e = Math.min(entry.node.nodeValue.length, end - entry.start);
        if (e > s) {
          slices.push({ node: entry.node, s: s, e: e });
        }
      }
      for (var j = slices.length - 1; j >= 0; j--) {
        var sl = slices[j];
        var target = sl.node;
        if (sl.e < target.nodeValue.length) {
          target.splitText(sl.e);
        }
        if (sl.s > 0) {
          target = target.splitText(sl.s);
        }
        var mark = document.createElement("mark");
        mark.className = "yunge-hl yunge-hl-" + (hl.color || "yellow");
        mark.setAttribute("data-hl-id", hl.id);
        if (hl.note) {
          mark.setAttribute("title", hl.note);
        }
        target.parentNode.insertBefore(mark, target);
        mark.appendChild(target);
        mark.addEventListener("click", function (ev) {
          ev.stopPropagation();
          focusHighlightCard(hl.id);
        });
      }
    }

    function applyAllHighlightsToDOM() {
      clearAllMarkNodes();
      if (highlights.length === 0) return;
      var located = [];
      var baseIdx = buildTextIndex();
      highlights.forEach(function (hl) {
        var span = findQuoteOffsets(baseIdx.text, hl);
        if (span) {
          located.push({ hl: hl, start: span.start, end: span.end });
        }
      });
      located.sort(function (a, b) {
        return b.start - a.start;
      });
      located.forEach(function (item) {
        wrapRangeWithMark(item.hl, item.start, item.end);
      });
    }

    function focusHighlightCard(hlID, focusNote) {
      openReaderDrawer("notes");
      if (!hlListEl) return;
      hlListEl.querySelectorAll(".hl-card.active").forEach(function (c) { c.classList.remove("active"); });
      var card = hlListEl.querySelector('.hl-card[data-hl-card="' + cssEsc(hlID) + '"]');
      if (card) {
        card.classList.add("active");
        if (typeof card.scrollIntoView === "function") {
          card.scrollIntoView({ behavior: smoothScrollBehavior(), block: "nearest" });
        }
        if (focusNote) {
          var ta = card.querySelector("textarea.hl-card-note");
          if (ta) {
            ta.style.display = "block";
            ta.focus();
          }
        }
      }
    }

    function jumpToHighlightMark(hlID) {
      var mark = bodyEl.querySelector('mark.yunge-hl[data-hl-id="' + cssEsc(hlID) + '"]');
      if (!mark) {
        showToast("原文位置未精确匹配，可能是内容已修订");
        return;
      }
      if (typeof mark.scrollIntoView === "function") {
        mark.scrollIntoView({ behavior: smoothScrollBehavior(), block: "center" });
      }
      var all = bodyEl.querySelectorAll('mark.yunge-hl[data-hl-id="' + cssEsc(hlID) + '"]');
      all.forEach(function (m) { m.classList.add("yunge-hl-pulse"); });
      setTimeout(function () {
        all.forEach(function (m) { m.classList.remove("yunge-hl-pulse"); });
      }, 1200);
    }

    function updateHighlightBadge() {
      var countStr = String(highlights.length);
      if (hlBadgeEl) {
        hlBadgeEl.textContent = countStr;
      }
      var topbarBadge = document.getElementById("hl-count-topbar-badge");
      if (topbarBadge) {
        topbarBadge.textContent = countStr;
        topbarBadge.classList.toggle("is-empty", highlights.length === 0);
      }
    }

    function renderHighlightsList() {
      updateHighlightBadge();
      if (!hlListEl) return;
      hlListEl.textContent = "";
      if (highlights.length === 0) {
        var empty = document.createElement("div");
        empty.className = "hl-empty";
        empty.textContent = "选中正文任意段落即可高亮或记批注。";
        hlListEl.appendChild(empty);
        return;
      }
      highlights.forEach(function (hl) {
        var card = document.createElement("div");
        card.className = "hl-card hl-card-" + (hl.color || "yellow");
        card.setAttribute("data-hl-card", hl.id);

        var quoteEl = document.createElement("p");
        quoteEl.className = "hl-card-quote";
        quoteEl.textContent = hl.quote;
        quoteEl.title = "点击定位到原文";
        quoteEl.addEventListener("click", function () {
          jumpToHighlightMark(hl.id);
        });
        card.appendChild(quoteEl);

        var hlNoteTA = document.createElement("textarea");
        hlNoteTA.className = "hl-card-note";
        hlNoteTA.rows = 2;
        hlNoteTA.placeholder = "添加这条摘录的批注…";
        hlNoteTA.value = hl.note || "";
        hlNoteTA.style.display = hl.note ? "block" : "none";
        var hlNoteTimer = null;
        var lastSavedNote = hl.note || "";
        var hlSaveSeq = 0;

        function saveHLNote(forceToast, keepalive) {
          if (hlNoteTimer) {
            clearTimeout(hlNoteTimer);
            hlNoteTimer = null;
          }
          var val = hlNoteTA.value;
          if (val === lastSavedNote) {
            dirtyHLNoteFlushers.delete(hl.id);
            if (forceToast) showToast("批注已保存");
            return;
          }
          var seq = ++hlSaveSeq;
          fetch("/api/v1/articles/" + encodeURIComponent(articleID) + "/highlights/" + encodeURIComponent(hl.id), {
            method: "PATCH",
            credentials: "same-origin",
            keepalive: !!keepalive,
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ note: val })
          })
            .then(function (r) {
              if (!r.ok) throw new Error("HTTP " + r.status);
              return r.json();
            })
            .then(function (updated) {
              if (seq !== hlSaveSeq) return;
              lastSavedNote = updated.note || "";
              hl.note = lastSavedNote;
              if (hlNoteTA.value === lastSavedNote) {
                dirtyHLNoteFlushers.delete(hl.id);
              }
              bodyEl.querySelectorAll('mark.yunge-hl[data-hl-id="' + cssEsc(hl.id) + '"]').forEach(function (m) {
                if (hl.note) m.setAttribute("title", hl.note);
                else m.removeAttribute("title");
              });
              if (forceToast) showToast("批注已保存并同步 meta.json");
            })
            .catch(function () {
              if (seq !== hlSaveSeq) return;
              if (!keepalive) {
                showToast("批注保存失败", { type: "error" });
              }
            });
        }

        hlNoteTA.addEventListener("focus", function () {
          focusedHLNoteSaver = saveHLNote;
        });
        hlNoteTA.addEventListener("input", function () {
          if (hlNoteTA.value === lastSavedNote) {
            dirtyHLNoteFlushers.delete(hl.id);
          } else {
            dirtyHLNoteFlushers.set(hl.id, saveHLNote);
          }
          if (hlNoteTimer) clearTimeout(hlNoteTimer);
          hlNoteTimer = setTimeout(function () { saveHLNote(false, false); }, 700);
        });
        hlNoteTA.addEventListener("blur", function () {
          saveHLNote(false, false);
          if (focusedHLNoteSaver === saveHLNote) {
            focusedHLNoteSaver = null;
          }
        });
        card.appendChild(hlNoteTA);

        var foot = document.createElement("div");
        foot.className = "hl-card-foot";

        var dots = document.createElement("div");
        dots.className = "hl-color-dots";
        ["yellow", "teal", "rose"].forEach(function (c) {
          var db = document.createElement("button");
          db.type = "button";
          db.className = "hl-dot-btn hl-dot-" + c + (hl.color === c ? " active" : "");
          db.setAttribute("aria-label", "切换为" + c);
          db.addEventListener("click", function () {
            if (hl.color === c) return;
            fetch("/api/v1/articles/" + encodeURIComponent(articleID) + "/highlights/" + encodeURIComponent(hl.id), {
              method: "PATCH",
              credentials: "same-origin",
              headers: { "Content-Type": "application/json" },
              body: JSON.stringify({ color: c })
            })
              .then(function (r) {
                if (!r.ok) throw new Error("HTTP " + r.status);
                return r.json();
              })
              .then(function (updated) {
                hl.color = updated.color || c;
                card.className = "hl-card hl-card-" + hl.color;
                dots.querySelectorAll(".hl-dot-btn").forEach(function (b) {
                  b.classList.toggle("active", b.classList.contains("hl-dot-" + hl.color));
                });
                bodyEl.querySelectorAll('mark.yunge-hl[data-hl-id="' + cssEsc(hl.id) + '"]').forEach(function (m) {
                  m.className = "yunge-hl yunge-hl-" + hl.color;
                });
              })
              .catch(function () {
                showToast("更新高亮颜色失败", { type: "error" });
              });
          });
          dots.appendChild(db);
        });
        foot.appendChild(dots);

        var rightBtns = document.createElement("div");
        rightBtns.style.display = "flex";
        rightBtns.style.gap = "4px";
        var noteToggleBtn = document.createElement("button");
        noteToggleBtn.type = "button";
        noteToggleBtn.className = "hl-del-btn";
        noteToggleBtn.textContent = "批注";
        noteToggleBtn.addEventListener("click", function () {
          hlNoteTA.style.display = "block";
          hlNoteTA.focus();
        });
        var delBtn = document.createElement("button");
        delBtn.type = "button";
        delBtn.className = "hl-del-btn";
        delBtn.textContent = "删除";
        delBtn.addEventListener("click", function () {
          if (delBtn.disabled) return;
          delBtn.disabled = true;
          var snapshot = Object.assign({}, hl);
          fetch("/api/v1/articles/" + encodeURIComponent(articleID) + "/highlights/" + encodeURIComponent(hl.id), {
            method: "DELETE",
            credentials: "same-origin"
          })
            .then(function (r) {
              if (!r.ok && r.status !== 204) throw new Error("HTTP " + r.status);
              highlights = highlights.filter(function (item) { return item.id !== hl.id; });
              unwrapHighlight(hl.id);
              renderHighlightsList();
              showToast("已删除划词摘录", {
                onUndo: function () {
                  fetch("/api/v1/articles/" + encodeURIComponent(articleID) + "/highlights", {
                    method: "POST",
                    credentials: "same-origin",
                    headers: { "Content-Type": "application/json" },
                    body: JSON.stringify({
                      quote: snapshot.quote,
                      prefix: snapshot.prefix || "",
                      suffix: snapshot.suffix || "",
                      color: snapshot.color || "yellow",
                      note: snapshot.note || ""
                    })
                  })
                    .then(function (rr) {
                      if (!rr.ok) throw new Error("HTTP " + rr.status);
                      return rr.json();
                    })
                    .then(function (restored) {
                      highlights.push(restored);
                      applyAllHighlightsToDOM();
                      renderHighlightsList();
                      showToast("已撤销删除");
                    })
                    .catch(function () {
                      showToast("撤销删除失败，请稍后重试", { type: "error" });
                    });
                }
              });
            })
            .catch(function () {
              delBtn.disabled = false;
              showToast("删除摘录失败", { type: "error" });
            });
        });
        rightBtns.appendChild(noteToggleBtn);
        rightBtns.appendChild(delBtn);
        foot.appendChild(rightBtns);
        card.appendChild(foot);
        hlListEl.appendChild(card);
      });
    }

    function hideSelPopover() {
      if (!selPopover) return;
      selPopover.classList.remove("open");
      selPopover.setAttribute("aria-hidden", "true");
    }

    function computeRangeOffsetsInIndex(range, idx) {
      var startOff = -1;
      var endOff = -1;
      for (var i = 0; i < idx.nodes.length; i++) {
        var entry = idx.nodes[i];
        var nodeLen = entry.node.nodeValue.length;
        try {
          if (startOff === -1) {
            var cmpEnd = range.comparePoint(entry.node, nodeLen);
            if (cmpEnd >= 0) {
              if (range.startContainer === entry.node) {
                startOff = entry.start + range.startOffset;
              } else {
                startOff = entry.start;
              }
            }
          }
          if (startOff !== -1) {
            var cmpStart = range.comparePoint(entry.node, 0);
            if (cmpStart <= 0) {
              if (range.endContainer === entry.node) {
                endOff = entry.start + range.endOffset;
                break;
              }
              endOff = entry.end;
            }
          }
        } catch (e) {
          continue;
        }
      }
      if (startOff === -1 || endOff <= startOff) {
        return null;
      }
      return { start: startOff, end: endOff };
    }

    function captureCurrentSelection() {
      var sel = window.getSelection();
      if (!sel || sel.isCollapsed || sel.rangeCount === 0) return null;
      var range = sel.getRangeAt(0);
      if (!bodyEl.contains(range.commonAncestorContainer)) return null;

      // Use the exact same TreeWalker text index as applyAllHighlightsToDOM so
      // cross-paragraph selections and text adjacent to code/math headers always match.
      var idx = buildTextIndex();
      var offsets = computeRangeOffsetsInIndex(range, idx);
      if (!offsets) return null;

      var rawSlice = idx.text.slice(offsets.start, offsets.end);
      var leadTrim = rawSlice.length - rawSlice.replace(/^\s+/, "").length;
      var trailTrim = rawSlice.length - rawSlice.replace(/\s+$/, "").length;
      var qStart = offsets.start + leadTrim;
      var qEnd = offsets.end - trailTrim;
      if (qEnd <= qStart) return null;

      var quote = idx.text.slice(qStart, qEnd);
      if (!quote || quote.length > 3500) return null;
      var prefix = idx.text.slice(Math.max(0, qStart - 64), qStart);
      var suffix = idx.text.slice(qEnd, Math.min(idx.text.length, qEnd + 64));

      var rect = range.getBoundingClientRect();
      if (!rect || (rect.width === 0 && rect.height === 0)) return null;
      return { quote: quote, prefix: prefix, suffix: suffix, rect: rect };
    }

    function showSelPopoverForCurrent() {
      if (!selPopover) return;
      var info = captureCurrentSelection();
      if (!info) {
        pendingSelection = null;
        hideSelPopover();
        return;
      }
      pendingSelection = info;
      var cx = Math.max(140, Math.min(window.innerWidth - 140, info.rect.left + info.rect.width / 2));
      var topY = info.rect.top - 10;
      if (topY < 48) {
        topY = info.rect.bottom + 42;
      }
      selPopover.style.left = Math.round(cx) + "px";
      selPopover.style.top = Math.round(topY) + "px";
      selPopover.classList.add("open");
      selPopover.setAttribute("aria-hidden", "false");
    }

    function createHighlightFromPending(color, openNoteAfter) {
      if (!pendingSelection) return;
      var selCopy = pendingSelection;
      hideSelPopover();
      var sel = window.getSelection();
      if (sel) sel.removeAllRanges();
      pendingSelection = null;

      fetch("/api/v1/articles/" + encodeURIComponent(articleID) + "/highlights", {
        method: "POST",
        credentials: "same-origin",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          quote: selCopy.quote,
          prefix: selCopy.prefix,
          suffix: selCopy.suffix,
          color: color,
          note: ""
        })
      })
        .then(function (r) {
          return r.json().then(function (d) { return { ok: r.ok, status: r.status, data: d }; });
        })
        .then(function (res) {
          if (!res.ok) {
            showToast("创建高亮失败：" + ((res.data && res.data.error) || ("HTTP " + res.status)), { type: "error" });
            return;
          }
          var hl = res.data;
          highlights.push(hl);
          applyAllHighlightsToDOM();
          renderHighlightsList();
          if (openNoteAfter) {
            focusHighlightCard(hl.id, true);
          } else {
            showToast("已高亮并同步 meta.json");
          }
        })
        .catch(function () {
          showToast("网络错误，高亮保存失败", { type: "error" });
        });
    }

    if (selPopover) {
      selPopover.addEventListener("mousedown", function (ev) {
        ev.preventDefault();
      });
      selPopover.querySelectorAll("[data-sel-color]").forEach(function (btn) {
        btn.addEventListener("click", function () {
          createHighlightFromPending(btn.getAttribute("data-sel-color") || "yellow", false);
        });
      });
      var selNoteBtn = document.getElementById("sel-note-btn");
      if (selNoteBtn) {
        selNoteBtn.addEventListener("click", function () {
          createHighlightFromPending("yellow", true);
        });
      }
      var selQuoteBtn = document.getElementById("sel-quote-btn");
      if (selQuoteBtn) {
        selQuoteBtn.addEventListener("click", function () {
          if (!pendingSelection) return;
          var md = "> " + pendingSelection.quote.replace(/\n/g, "\n> ") + "\n\n— [" + articleTitle + "](" + articleURL + ")";
          hideSelPopover();
          copyPlainText(md, "已复制 Markdown 引用");
        });
      }
      var selChangeTimer = null;
      document.addEventListener("mouseup", function () {
        setTimeout(showSelPopoverForCurrent, 15);
      });
      bodyEl.addEventListener("keyup", function () {
        setTimeout(showSelPopoverForCurrent, 15);
      });
      document.addEventListener("selectionchange", function () {
        if (selChangeTimer) clearTimeout(selChangeTimer);
        selChangeTimer = setTimeout(function () {
          selChangeTimer = null;
          showSelPopoverForCurrent();
        }, 180);
      });
      document.addEventListener("mousedown", function (ev) {
        if (!selPopover.contains(ev.target) && !bodyEl.contains(ev.target)) {
          hideSelPopover();
        }
      });
      window.addEventListener("scroll", hideSelPopover, { passive: true });
    }

    if (exportBtn) {
      exportBtn.addEventListener("click", function () {
        var lines = ["# " + articleTitle, "", "来源：" + articleURL, ""];
        if (highlights.length > 0) {
          lines.push("## 划词摘录", "");
          highlights.forEach(function (hl) {
            lines.push("> " + String(hl.quote || "").replace(/\n/g, "\n> "));
            if (hl.note) {
              lines.push("", "批注：" + hl.note);
            }
            lines.push("");
          });
        }
        var noteVal = noteTA ? noteTA.value.trim() : "";
        if (noteVal) {
          lines.push("## 个人笔记", "", noteVal, "");
        }
        if (highlights.length === 0 && !noteVal) {
          showToast("暂无可导出的摘录或笔记");
          return;
        }
        copyPlainText(lines.join("\n"), "已复制全部摘录与笔记（Markdown）");
      });
    }

    applyAllHighlightsToDOM();
    renderHighlightsList();

    // Support direct deep link jump from /highlights to /articles/{id}#hl-<highlightID>.
    if (window.location.hash && window.location.hash.indexOf("#hl-") === 0) {
      var targetHLID = "";
      try {
        targetHLID = decodeURIComponent(window.location.hash.slice(4));
      } catch (e) {
        targetHLID = "";
      }
      if (targetHLID) {
        setTimeout(function () {
          jumpToHighlightMark(targetHLID);
          focusHighlightCard(targetHLID, false);
        }, 120);
      }
    }

    // Reading scroll progress resume (LRU capped at 200 articles)
    var POS_KEY = "yunge_read_positions";
    var resumeBar = document.getElementById("read-resume-bar");
    var resumeText = document.getElementById("read-resume-text");
    var resumeJump = document.getElementById("read-resume-jump");
    var resumeDismiss = document.getElementById("read-resume-dismiss");

    function readPositions() {
      try {
        return JSON.parse(safeStorageGet(POS_KEY, "{}")) || {};
      } catch (e) {
        return {};
      }
    }

    function savePosition(pct, y) {
      var map = readPositions();
      map[articleID] = { pct: pct, y: y, ts: Date.now() };
      var keys = Object.keys(map);
      if (keys.length > 200) {
        keys.sort(function (a, b) { return (map[a].ts || 0) - (map[b].ts || 0); });
        keys.slice(0, keys.length - 200).forEach(function (k) { delete map[k]; });
      }
      try {
        safeStorageSet(POS_KEY, JSON.stringify(map));
      } catch (e) {}
    }

    var savedPos = readPositions()[articleID];
    if (resumeBar && resumeText && resumeJump && savedPos && savedPos.pct >= 8 && savedPos.pct <= 92) {
      resumeText.textContent = "上次读到 " + Math.round(savedPos.pct) + "%";
      resumeBar.style.display = "inline-flex";
      resumeJump.addEventListener("click", function () {
        var maxScroll = Math.max(0, document.documentElement.scrollHeight - window.innerHeight);
        var targetY = maxScroll > 0 ? Math.round((savedPos.pct / 100) * maxScroll) : (savedPos.y || 0);
        window.scrollTo({ top: targetY, behavior: smoothScrollBehavior() });
        resumeBar.style.display = "none";
      });
      if (resumeDismiss) {
        resumeDismiss.addEventListener("click", function () {
          resumeBar.style.display = "none";
        });
      }
    }

    var scrollTimer = null;
    window.addEventListener("scroll", function () {
      if (scrollTimer) return;
      scrollTimer = setTimeout(function () {
        scrollTimer = null;
        var maxScroll = document.documentElement.scrollHeight - window.innerHeight;
        if (maxScroll < 1000) return;
        var pct = Math.max(0, Math.min(100, (window.scrollY / maxScroll) * 100));
        if (pct >= 5) {
          savePosition(pct, Math.round(window.scrollY));
        }
      }, 400);
    }, { passive: true });
  }

  function setupSidebarEnhancements() {
    var STORAGE_KEY = "yunge_group_folds";
    var saved = {};
    try {
      saved = JSON.parse(safeStorageGet(STORAGE_KEY, "{}")) || {};
    } catch (e) {
      saved = {};
    }
    document.querySelectorAll("details.group-details[data-group-id]").forEach(function (det) {
      var gid = det.getAttribute("data-group-id");
      if (!gid) return;
      if (Object.prototype.hasOwnProperty.call(saved, gid)) {
        det.open = !!saved[gid];
      }
      det.addEventListener("toggle", function () {
        saved[gid] = !!det.open;
        try {
          safeStorageSet(STORAGE_KEY, JSON.stringify(saved));
        } catch (e) {}
      });
    });

    var filterInput = document.getElementById("sidebar-site-filter");
    if (filterInput) {
      filterInput.addEventListener("input", function () {
        var q = (filterInput.value || "").trim().toLowerCase();
        var items = Array.from(document.querySelectorAll(".sidebar-site-item"));
        items.forEach(function (el) {
          var hay = ((el.getAttribute("data-site-name") || el.textContent || "")).toLowerCase();
          el.classList.toggle("is-filtered-out", q !== "" && hay.indexOf(q) === -1);
        });
        document.querySelectorAll("details.group-details").forEach(function (det) {
          var groupItems = Array.from(det.querySelectorAll(".sidebar-site-item"));
          var anyMatch = groupItems.some(function (el) {
            return !el.classList.contains("is-filtered-out");
          });
          if (q !== "") {
            det.style.display = anyMatch ? "" : "none";
            if (anyMatch) det.open = true;
          } else {
            det.style.display = "";
          }
        });
      });
    }

    var tagToggle = document.getElementById("sidebar-tag-toggle");
    var tagCloud = document.getElementById("sidebar-tag-cloud");
    if (tagToggle && tagCloud) {
      tagToggle.addEventListener("click", function () {
        var expanded = tagCloud.classList.toggle("expanded");
        var total = tagToggle.getAttribute("data-total") || "";
        tagToggle.textContent = expanded ? "收起标签" : ("展开全部 (" + total + ")");
      });
    }
  }

  function setupQuickCaptureModal() {
    var modal = document.getElementById("quick-capture-modal");
    var form = document.getElementById("qcap-form");
    var textarea = document.getElementById("qcap-urls");
    var singleURL = document.getElementById("qcap-single-url");
    var modeSel = document.getElementById("qcap-mode");
    var hintEl = document.getElementById("qcap-hint");
    var submitBtn = document.getElementById("qcap-submit");
    if (!modal || !form || !textarea || !singleURL || !modeSel) {
      return;
    }

    function parseURLs() {
      return String(textarea.value || "")
        .split(/\r?\n/)
        .map(function (s) { return s.trim(); })
        .filter(function (s) { return s.length > 0; });
    }

    function syncHint() {
      var list = parseURLs();
      if (list.length >= 2) {
        modeSel.disabled = true;
        if (hintEl) hintEl.textContent = "检测到 " + list.length + " 条链接，将直接批量加入单篇抓取队列";
      } else {
        modeSel.disabled = false;
        if (hintEl) hintEl.textContent = "单条支持自动识别整站/专栏/仓库发现";
      }
    }

    function openModal() {
      syncHint();
      openUIModal(modal, textarea);
    }

    function closeModal() {
      closeUIModal(modal);
    }

    openQuickCaptureModal = openModal;

    document.querySelectorAll("[data-open-capture]").forEach(function (btn) {
      btn.addEventListener("click", function () {
        var sidebar = document.querySelector(".sidebar");
        var backdrop = document.getElementById("sidebar-backdrop");
        if (sidebar) sidebar.classList.remove("drawer-open");
        if (backdrop) backdrop.classList.remove("open");
        openModal();
      });
    });

    modal.querySelectorAll("[data-close-capture]").forEach(function (el) {
      el.addEventListener("click", closeModal);
    });

    textarea.addEventListener("input", syncHint);

    form.addEventListener("submit", function (ev) {
      var urls = parseURLs();
      if (urls.length === 0) {
        ev.preventDefault();
        showToast("请先输入至少一条链接", { type: "error" });
        return;
      }
      if (urls.length === 1) {
        singleURL.value = urls[0];
        return;
      }
      ev.preventDefault();
      setButtonLoading(submitBtn, "提交中…");
      fetch("/api/v1/articles", {
        method: "POST",
        credentials: "same-origin",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ urls: urls })
      })
        .then(function (r) {
          return r.json().then(function (data) { return { ok: r.ok, status: r.status, data: data }; });
        })
        .then(function (res) {
          if (!res.ok) {
            showToast("批量提交失败：" + ((res.data && res.data.error) || ("HTTP " + res.status)), { type: "error" });
            return;
          }
          var queued = (res.data && res.data.queued) || urls.length;
          var badge = document.getElementById("sidebar-job-count");
          if (badge) {
            var cur = parseInt(badge.textContent || "0", 10) || 0;
            badge.textContent = String(cur + queued);
          }
          ensureQueuePolling();
          textarea.value = "";
          syncHint();
          closeModal();
          showToast("已将 " + queued + " 条链接加入抓取队列");
        })
        .catch(function () {
          showToast("网络错误，批量提交失败", { type: "error" });
        })
        .finally(function () {
          resetButtonLoading(submitBtn);
        });
    });
  }

  function setupSettingsModal() {
    var modal = document.getElementById("settings-modal");
    if (!modal) {
      return;
    }
    function openModal() {
      closeMobileDrawer();
      openUIModal(modal);
    }
    function closeModal() {
      closeUIModal(modal);
    }
    openSettingsModal = openModal;
    document.querySelectorAll("[data-open-settings]").forEach(function (btn) {
      btn.addEventListener("click", openModal);
    });
    modal.querySelectorAll("[data-close-settings]").forEach(function (el) {
      el.addEventListener("click", closeModal);
    });

    var settingsIL = document.getElementById("settings-internal-links-toggle");
    var readerIL = document.getElementById("internal-links-toggle");
    if (settingsIL) {
      settingsIL.checked = safeStorageGet("yunge_rewrite_internal_links", "1") !== "0";
      settingsIL.addEventListener("change", function () {
        var enabled = !!settingsIL.checked;
        if (readerIL) {
          readerIL.checked = enabled;
          readerIL.dispatchEvent(new Event("change", { bubbles: true }));
        } else {
          safeStorageSet("yunge_rewrite_internal_links", enabled ? "1" : "0");
          scheduleUIPrefsSync();
        }
      });
      if (readerIL) {
        readerIL.addEventListener("change", function () {
          settingsIL.checked = !!readerIL.checked;
        });
      }
    }
  }

  function setupShortcutsModal() {
    var modal = document.getElementById("shortcuts-modal");
    var settingsModal = document.getElementById("settings-modal");
    if (!modal) {
      return;
    }
    function openModal() {
      if (settingsModal && settingsModal.classList.contains("open")) {
        closeUIModal(settingsModal);
      }
      openUIModal(modal);
    }
    function closeModal() {
      closeUIModal(modal);
    }
    openShortcutsModal = openModal;
    document.querySelectorAll("[data-open-shortcuts]").forEach(function (btn) {
      btn.addEventListener("click", openModal);
    });
    modal.querySelectorAll("[data-close-shortcuts]").forEach(function (el) {
      el.addEventListener("click", closeModal);
    });
  }

  function setupListLocalFilter() {
    var input = document.getElementById("list-local-filter");
    var countEl = document.getElementById("list-filter-count");
    var emptyBox = document.getElementById("list-local-empty");
    var globalLink = document.getElementById("list-local-global-link");
    if (!input) {
      return;
    }
    var rows = Array.from(document.querySelectorAll(".article-row[data-article-row]"));

    function applyFilter() {
      var q = (input.value || "").trim().toLowerCase();
      var visible = 0;
      rows.forEach(function (row) {
        var hay = (row.getAttribute("data-filter-text") || row.textContent || "").toLowerCase();
        var match = q === "" || hay.indexOf(q) !== -1;
        row.classList.toggle("is-filtered-out", !match);
        if (match) visible++;
      });
      if (countEl) {
        if (q !== "") {
          countEl.style.display = "";
          countEl.textContent = visible + "/" + rows.length;
        } else {
          countEl.style.display = "none";
        }
      }
      if (emptyBox) {
        emptyBox.style.display = (q !== "" && visible === 0) ? "block" : "none";
      }
      if (globalLink && q !== "") {
        globalLink.href = "/search?q=" + encodeURIComponent(input.value.trim());
      }
    }

    input.addEventListener("input", applyFilter);
    input.addEventListener("keydown", function (ev) {
      if (ev.key === "Escape") {
        ev.preventDefault();
        ev.stopPropagation();
        input.value = "";
        applyFilter();
        input.blur();
      } else if (ev.key === "Enter") {
        var raw = (input.value || "").trim();
        var visibleCount = rows.filter(function (r) { return !r.classList.contains("is-filtered-out"); }).length;
        if (raw && visibleCount === 0) {
          ev.preventDefault();
          location.href = "/search?q=" + encodeURIComponent(raw);
        }
      }
    });
  }

  function setupBulkSelectionAndOrganize() {
    var checkboxes = Array.from(document.querySelectorAll(".article-select-cb"));
    var bulkBar = document.getElementById("bulk-action-bar");
    var bulkCount = document.getElementById("bulk-count");
    var selectAllBtn = document.getElementById("bulk-select-all");
    var topSelectAllBtn = document.getElementById("list-select-all-btn");
    var clearBtn = document.getElementById("bulk-clear");
    var triageBtn = document.getElementById("bulk-triage-btn");

    var orgModal = document.getElementById("organize-popover");
    var orgTitle = document.getElementById("org-title");
    var orgTagsSection = document.getElementById("org-tags-section");
    var orgTagsLabel = document.getElementById("org-tags-label");
    var orgChipEditor = document.getElementById("org-chip-editor");
    var orgTagInput = document.getElementById("org-tag-input");
    var orgTagSuggest = document.getElementById("org-tag-suggest");
    var orgColsSection = document.getElementById("org-cols-section");
    var orgColsLabel = document.getElementById("org-cols-label");
    var orgColList = document.getElementById("org-col-list");
    var orgStatusMsg = document.getElementById("org-status-msg");
    var orgSaveBtn = document.getElementById("org-save-btn");
    var orgRemoveBtn = document.getElementById("org-remove-btn");

    var listRoot = document.getElementById("article-list-root");
    var activeView = (listRoot && listRoot.getAttribute("data-active-view")) || "";
    var isLowView = activeView === "low_value";
    if (!isLowView) {
      var anySiteLowRow = document.querySelector('.article-row[data-active-view="low_value"]');
      if (anySiteLowRow) isLowView = true;
    }

    if (triageBtn) {
      if (isLowView) {
        triageBtn.setAttribute("data-bulk-action", "triage_normal");
        triageBtn.classList.add("active");
        triageBtn.setAttribute("title", "批量恢复正常");
        triageBtn.setAttribute("aria-label", "批量恢复正常");
      } else {
        triageBtn.setAttribute("data-bulk-action", "triage_low");
        triageBtn.classList.remove("active");
        triageBtn.setAttribute("title", "批量移入不重要");
        triageBtn.setAttribute("aria-label", "批量移入不重要");
      }
    }

    var lastCheckedIdx = -1;
    var cachedTags = null;
    var cachedCols = null;

    var orgState = {
      mode: "single",
      articleID: "",
      articleIDs: [],
      tags: [],
      collectionIDs: []
    };

    function getSelectedIDs() {
      return Array.from(document.querySelectorAll(".article-select-cb:checked")).map(function (cb) {
        return cb.value;
      });
    }

    function syncBulkBar() {
      var allBoxes = Array.from(document.querySelectorAll(".article-select-cb"));
      var visibleBoxes = allBoxes.filter(function (cb) {
        var row = cb.closest(".article-row");
        return !row || !row.classList.contains("is-filtered-out");
      });
      var selected = 0;
      allBoxes.forEach(function (cb) {
        var row = cb.closest(".article-row");
        if (row) row.classList.toggle("is-selected", cb.checked);
        if (cb.checked) selected++;
      });
      if (topSelectAllBtn) {
        var allVisibleChecked = visibleBoxes.length > 0 && visibleBoxes.every(function (cb) { return cb.checked; });
        topSelectAllBtn.setAttribute("title", allVisibleChecked ? "取消全选" : "全选当前页");
        topSelectAllBtn.setAttribute("aria-label", allVisibleChecked ? "取消全选" : "全选当前页");
        topSelectAllBtn.classList.toggle("active", allVisibleChecked);
      }
      if (!bulkBar || !bulkCount) return;
      bulkCount.textContent = "已选 " + selected + " 篇";
      bulkBar.classList.toggle("open", selected > 0);
      bulkBar.setAttribute("aria-hidden", selected > 0 ? "false" : "true");
    }

    clearBulkSelection = function () {
      document.querySelectorAll(".article-select-cb").forEach(function (cb) {
        cb.checked = false;
      });
      lastCheckedIdx = -1;
      syncBulkBar();
    };

    checkboxes.forEach(function (cb, idx) {
      cb.addEventListener("click", function (ev) {
        if (ev.shiftKey && lastCheckedIdx >= 0 && lastCheckedIdx !== idx) {
          var start = Math.min(lastCheckedIdx, idx);
          var end = Math.max(lastCheckedIdx, idx);
          var targetState = cb.checked;
          for (var i = start; i <= end; i++) {
            var box = checkboxes[i];
            var row = box.closest(".article-row");
            if (row && !row.classList.contains("is-filtered-out")) {
              box.checked = targetState;
            }
          }
        }
        lastCheckedIdx = idx;
        syncBulkBar();
      });
      cb.addEventListener("change", syncBulkBar);
    });

    if (selectAllBtn) {
      selectAllBtn.addEventListener("click", function () {
        document.querySelectorAll(".article-select-cb").forEach(function (cb) {
          var row = cb.closest(".article-row");
          if (!row || !row.classList.contains("is-filtered-out")) {
            cb.checked = true;
          }
        });
        syncBulkBar();
      });
    }

    if (topSelectAllBtn) {
      topSelectAllBtn.addEventListener("click", function () {
        var visibleBoxes = Array.from(document.querySelectorAll(".article-select-cb")).filter(function (cb) {
          var row = cb.closest(".article-row");
          return !row || !row.classList.contains("is-filtered-out");
        });
        var shouldSelectAll = !visibleBoxes.every(function (cb) { return cb.checked; });
        visibleBoxes.forEach(function (cb) {
          cb.checked = shouldSelectAll;
        });
        syncBulkBar();
      });
    }

    if (clearBtn) {
      clearBtn.addEventListener("click", clearBulkSelection);
    }

    function callBatch(payload, onSuccess) {
      return fetch("/api/v1/articles/batch", {
        method: "POST",
        credentials: "same-origin",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload)
      })
        .then(function (r) {
          return r.json().then(function (data) { return { ok: r.ok, status: r.status, data: data }; });
        })
        .then(function (res) {
          if (!res.ok) {
            showToast("批量操作失败：" + ((res.data && res.data.error) || ("HTTP " + res.status)), { type: "error" });
            return false;
          }
          if (typeof onSuccess === "function") {
            onSuccess(res.data || {});
          }
          return true;
        })
        .catch(function () {
          showToast("网络错误，批量操作失败", { type: "error" });
          return false;
        });
    }

    function ensureCatalogs() {
      var tagsPromise = cachedTags
        ? Promise.resolve(cachedTags)
        : fetch("/api/v1/tags", { credentials: "same-origin" })
            .then(function (r) {
              if (!r.ok) throw new Error("HTTP " + r.status);
              return r.json();
            })
            .then(function (d) {
              cachedTags = Array.isArray(d.tags) ? d.tags : [];
              return cachedTags;
            });
      var colsPromise = cachedCols
        ? Promise.resolve(cachedCols)
        : fetch("/api/v1/collections", { credentials: "same-origin" })
            .then(function (r) {
              if (!r.ok) throw new Error("HTTP " + r.status);
              return r.json();
            })
            .then(function (d) {
              cachedCols = Array.isArray(d.items) ? d.items : [];
              return cachedCols;
            });
      return Promise.all([tagsPromise, colsPromise]);
    }

    function renderChips() {
      if (!orgChipEditor || !orgTagInput) return;
      Array.from(orgChipEditor.querySelectorAll(".chip-item")).forEach(function (el) { el.remove(); });
      orgState.tags.forEach(function (tag, idx) {
        var chip = document.createElement("span");
        chip.className = "chip-item";
        var lbl = document.createElement("span");
        lbl.textContent = "#" + tag;
        var rm = document.createElement("button");
        rm.type = "button";
        rm.className = "chip-remove";
        rm.setAttribute("aria-label", "移除标签 " + tag);
        rm.textContent = "×";
        rm.addEventListener("click", function () {
          orgState.tags.splice(idx, 1);
          renderChips();
          renderTagSuggestions();
        });
        chip.appendChild(lbl);
        chip.appendChild(rm);
        orgChipEditor.insertBefore(chip, orgTagInput);
      });
    }

    function addTagValue(raw) {
      var clean = String(raw || "").trim();
      if (!clean) return;
      var exists = orgState.tags.some(function (t) { return t.toLowerCase() === clean.toLowerCase(); });
      if (!exists) {
        orgState.tags.push(clean);
        renderChips();
        renderTagSuggestions();
      }
    }

    function renderTagSuggestions() {
      if (!orgTagSuggest) return;
      orgTagSuggest.textContent = "";
      var q = ((orgTagInput && orgTagInput.value) || "").trim().toLowerCase();
      var list = (cachedTags || []).filter(function (t) {
        var name = t.name || "";
        var already = orgState.tags.some(function (x) { return x.toLowerCase() === name.toLowerCase(); });
        if (already) return false;
        return q === "" || name.toLowerCase().indexOf(q) !== -1;
      }).slice(0, 12);
      list.forEach(function (t) {
        var b = document.createElement("button");
        b.type = "button";
        b.className = "tag-suggest-btn";
        b.textContent = "+ " + t.name;
        b.addEventListener("click", function () {
          addTagValue(t.name);
          if (orgTagInput) {
            orgTagInput.value = "";
            orgTagInput.focus();
          }
          renderTagSuggestions();
        });
        orgTagSuggest.appendChild(b);
      });
    }

    function renderCollections(singleMode) {
      if (!orgColList) return;
      orgColList.textContent = "";
      var cols = cachedCols || [];
      if (cols.length === 0) {
        var empty = document.createElement("div");
        empty.className = "muted";
        empty.style.fontSize = "12.5px";
        empty.textContent = "暂无专题合集，可前往「管理」创建。";
        orgColList.appendChild(empty);
        return;
      }
      cols.forEach(function (col) {
        var label = document.createElement("label");
        label.className = "org-col-option";
        var input = document.createElement("input");
        input.type = singleMode ? "checkbox" : "radio";
        input.name = singleMode ? "org_col_multi" : "org_col_single";
        input.value = col.id;
        if (singleMode) {
          input.checked = orgState.collectionIDs.indexOf(col.id) !== -1;
          input.addEventListener("change", function () {
            if (input.checked) {
              if (orgState.collectionIDs.indexOf(col.id) === -1) {
                orgState.collectionIDs.push(col.id);
              }
            } else {
              orgState.collectionIDs = orgState.collectionIDs.filter(function (id) { return id !== col.id; });
            }
          });
        } else {
          input.checked = orgState.collectionIDs[0] === col.id;
          input.addEventListener("change", function () {
            if (input.checked) orgState.collectionIDs = [col.id];
          });
        }
        var nameSpan = document.createElement("span");
        nameSpan.textContent = col.name;
        label.appendChild(input);
        label.appendChild(nameSpan);
        orgColList.appendChild(label);
      });
    }

    function closeOrganize() {
      if (!orgModal) return;
      closeUIModal(orgModal);
    }

    function openOrganizeModal(mode, articleID, ids) {
      if (!orgModal) return;
      orgState.mode = mode;
      orgState.articleID = articleID || "";
      orgState.articleIDs = ids || [];
      orgState.tags = [];
      orgState.collectionIDs = [];
      if (orgTagInput) orgTagInput.value = "";
      if (orgStatusMsg) orgStatusMsg.textContent = "加载中…";

      if (mode === "single") {
        orgTitle.textContent = "标签与合集";
        orgTagsSection.style.display = "block";
        orgColsSection.style.display = "block";
        orgTagsLabel.textContent = "标签";
        orgColsLabel.textContent = "专题合集";
        orgSaveBtn.textContent = "保存";
        orgRemoveBtn.style.display = "none";
      } else if (mode === "bulk_tags") {
        orgTitle.textContent = "批量管理标签（已选 " + orgState.articleIDs.length + " 篇）";
        orgTagsSection.style.display = "block";
        orgColsSection.style.display = "none";
        orgTagsLabel.textContent = "输入标签（回车添加，可批量追加或移除）";
        orgSaveBtn.textContent = "批量添加";
        orgRemoveBtn.textContent = "批量移除";
        orgRemoveBtn.style.display = "inline-flex";
      } else if (mode === "bulk_collection") {
        orgTitle.textContent = "批量归入/移出合集（已选 " + orgState.articleIDs.length + " 篇）";
        orgTagsSection.style.display = "none";
        orgColsSection.style.display = "block";
        orgColsLabel.textContent = "选择一个专题合集";
        orgSaveBtn.textContent = "批量加入";
        orgRemoveBtn.textContent = "批量移出";
        orgRemoveBtn.style.display = "inline-flex";
      }

      openUIModal(orgModal, mode !== "bulk_collection" ? orgTagInput : null);

      var tasks = [ensureCatalogs()];
      if (mode === "single") {
        tasks.push(
          fetch("/api/v1/articles/" + encodeURIComponent(articleID), { credentials: "same-origin" })
            .then(function (r) {
              if (!r.ok) throw new Error("HTTP " + r.status);
              return r.json();
            })
        );
      }

      Promise.all(tasks)
        .then(function (results) {
          if (mode === "single") {
            var art = (results[1] && results[1].article) || {};
            orgState.tags = Array.isArray(art.tags) ? art.tags.slice() : [];
            orgState.collectionIDs = Array.isArray(art.collection_ids) ? art.collection_ids.slice() : [];
          }
          if (orgStatusMsg) orgStatusMsg.textContent = "";
          renderChips();
          renderTagSuggestions();
          renderCollections(mode === "single");
          if (mode !== "bulk_collection" && orgTagInput) {
            setTimeout(function () { orgTagInput.focus(); }, 20);
          }
        })
        .catch(function (err) {
          if (orgStatusMsg) orgStatusMsg.textContent = "加载失败：" + (err && err.message ? err.message : "网络错误");
        });
    }

    openOrganizeForArticle = function (articleID) {
      openOrganizeModal("single", articleID, [articleID]);
    };

    document.querySelectorAll("[data-open-organize]").forEach(function (btn) {
      btn.addEventListener("click", function () {
        var id = btn.getAttribute("data-open-organize");
        if (id) openOrganizeForArticle(id);
      });
    });

    if (orgModal) {
      orgModal.querySelectorAll("[data-close-organize]").forEach(function (el) {
        el.addEventListener("click", closeOrganize);
      });
    }

    if (orgTagInput) {
      orgTagInput.addEventListener("input", renderTagSuggestions);
      orgTagInput.addEventListener("keydown", function (ev) {
        if (ev.isComposing || ev.keyCode === 229) {
          return;
        }
        if (ev.key === "Enter" || ev.key === ",") {
          ev.preventDefault();
          addTagValue(orgTagInput.value.replace(/,+$/, ""));
          orgTagInput.value = "";
          renderTagSuggestions();
        } else if (ev.key === "Backspace" && orgTagInput.value === "" && orgState.tags.length > 0) {
          orgState.tags.pop();
          renderChips();
          renderTagSuggestions();
        }
      });
    }

    function reportBatchOutcome(res, successMsg, fallbackIDs) {
      var okIDs = Array.isArray(res.succeeded_ids) ? res.succeeded_ids : fallbackIDs;
      var updated = typeof res.updated === "number" ? res.updated : okIDs.length;
      var failed = typeof res.failed === "number" ? res.failed : 0;
      if (failed > 0) {
        showToast(successMsg + "（成功 " + updated + " 篇，失败 " + failed + " 篇）", { type: "error", duration: 4500 });
      } else {
        showToast(successMsg);
      }
      return okIDs;
    }

    function commitBulkFromOrg(isRemove) {
      if (orgState.mode === "bulk_tags") {
        if (orgTagInput && orgTagInput.value.trim()) {
          addTagValue(orgTagInput.value);
          orgTagInput.value = "";
        }
        if (orgState.tags.length === 0) {
          showToast("请先输入至少一个标签", { type: "error" });
          return;
        }
        var btn = isRemove ? orgRemoveBtn : orgSaveBtn;
        setButtonLoading(btn, "处理中…");
        callBatch({
          article_ids: orgState.articleIDs,
          action: isRemove ? "remove_tags" : "add_tags",
          tags: orgState.tags
        }, function (res) {
          cachedTags = null;
          closeOrganize();
          clearBulkSelection();
          reportBatchOutcome(res, "已为 " + (res.updated || 0) + " 篇文章" + (isRemove ? "移除标签" : "添加标签"), orgState.articleIDs);
        }).finally(function () { resetButtonLoading(btn); });
      } else if (orgState.mode === "bulk_collection") {
        var colID = orgState.collectionIDs[0] || "";
        if (!colID) {
          showToast("请先选择一个专题合集", { type: "error" });
          return;
        }
        var cBtn = isRemove ? orgRemoveBtn : orgSaveBtn;
        setButtonLoading(cBtn, "处理中…");
        callBatch({
          article_ids: orgState.articleIDs,
          action: isRemove ? "remove_collection" : "add_collection",
          collection_id: colID
        }, function (res) {
          cachedCols = null;
          closeOrganize();
          clearBulkSelection();
          reportBatchOutcome(res, "已为 " + (res.updated || 0) + " 篇文章" + (isRemove ? "移出合集" : "加入合集"), orgState.articleIDs);
        }).finally(function () { resetButtonLoading(cBtn); });
      }
    }

    if (orgSaveBtn) {
      orgSaveBtn.addEventListener("click", function () {
        if (orgState.mode === "single") {
          if (orgTagInput && orgTagInput.value.trim()) {
            addTagValue(orgTagInput.value);
            orgTagInput.value = "";
          }
          setButtonLoading(orgSaveBtn, "保存中…");
          fetch("/api/v1/articles/" + encodeURIComponent(orgState.articleID), {
            method: "PATCH",
            credentials: "same-origin",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({
              tags: orgState.tags,
              collection_ids: orgState.collectionIDs
            })
          })
            .then(function (r) {
              if (!r.ok) throw new Error("HTTP " + r.status);
              return r.json();
            })
            .then(function () {
              cachedTags = null;
              cachedCols = null;
              var readerMetaForm = document.getElementById("reader-meta-form");
              var readerCtx = document.getElementById("reader-context");
              if (readerMetaForm && readerCtx && readerCtx.getAttribute("data-article-id") === orgState.articleID) {
                var readerTagsInput = document.getElementById("reader-tags-input");
                if (readerTagsInput) {
                  readerTagsInput.value = orgState.tags.join(", ");
                }
                readerMetaForm.querySelectorAll(".reader-col-cb").forEach(function (cb) {
                  cb.checked = orgState.collectionIDs.indexOf(cb.value) !== -1;
                });
              }
              var row = document.querySelector('.article-row[data-article-row="' + cssEsc(orgState.articleID) + '"]');
              if (row && orgState.tags.length > 0) {
                var ft = row.getAttribute("data-filter-text") || "";
                orgState.tags.forEach(function (tg) {
                  if (ft.indexOf(tg) === -1) ft += " " + tg;
                });
                row.setAttribute("data-filter-text", ft);
              }
              closeOrganize();
              showToast("已更新标签与合集");
            })
            .catch(function (err) {
              showToast("保存失败：" + (err && err.message ? err.message : "网络错误"), { type: "error" });
            })
            .finally(function () { resetButtonLoading(orgSaveBtn); });
        } else {
          commitBulkFromOrg(false);
        }
      });
    }

    if (orgRemoveBtn) {
      orgRemoveBtn.addEventListener("click", function () {
        commitBulkFromOrg(true);
      });
    }

    if (bulkBar) {
      var repairModal = document.getElementById("bulk-repair-modal");
      var repairTitle = document.getElementById("bulk-repair-title");
      var repairCloseBtn = document.getElementById("bulk-repair-close-btn");
      var repairOptionBtns = repairModal ? Array.from(repairModal.querySelectorAll("[data-bulk-repair-action]")) : [];
      var repairIDs = [];
      var repairBusy = false;

      if (repairModal) {
        repairModal.querySelectorAll("[data-close-bulk-repair]").forEach(function (el) {
          el.addEventListener("click", function () {
            if (repairBusy) return;
            closeUIModal(repairModal);
          });
        });

        repairOptionBtns.forEach(function (optBtn) {
          optBtn.addEventListener("click", function () {
            if (repairBusy || optBtn.disabled || repairIDs.length === 0) return;
            var repairAction = optBtn.getAttribute("data-bulk-repair-action");
            if (!repairAction) return;
            repairBusy = true;
            repairModal.dataset.busy = "1";
            repairOptionBtns.forEach(function (b) {
              if (b !== optBtn) b.disabled = true;
            });
            setButtonLoading(optBtn, "入队中…");
            callBatch({ article_ids: repairIDs, action: repairAction }, function (res) {
              var enqueued = typeof res.enqueued === "number" ? res.enqueued : 0;
              var alreadyQueued = typeof res.already_queued === "number" ? res.already_queued : 0;
              var skipped = typeof res.skipped === "number" ? res.skipped : 0;
              var failed = typeof res.failed === "number" ? res.failed : 0;
              closeUIModal(repairModal);
              clearBulkSelection();
              if (enqueued > 0) {
                bumpSidebarJobCount(enqueued);
              }
              var msg = "";
              if (enqueued > 0 && alreadyQueued > 0) {
                msg = "已入队 " + enqueued + " 篇（" + alreadyQueued + " 篇已在队列中）";
              } else if (enqueued > 0) {
                msg = "已入队 " + enqueued + " 篇";
              } else if (alreadyQueued > 0) {
                msg = "所选 " + alreadyQueued + " 篇文章已在队列中，无需重复入队";
              } else {
                msg = "未入队任何任务";
              }
              if (skipped > 0) {
                msg += "，另有 " + skipped + " 篇无离线文件已跳过";
              }
              if (failed > 0) {
                msg += "，" + failed + " 篇失败";
              }
              showToast(msg, { type: (failed > 0 || enqueued === 0) ? "warn" : "info", duration: 4000 });
            }).finally(function () {
              repairBusy = false;
              delete repairModal.dataset.busy;
              resetButtonLoading(optBtn);
              repairOptionBtns.forEach(function (b) {
                if (b.getAttribute("data-permanently-disabled") !== "1") {
                  b.disabled = false;
                }
              });
            });
          });
        });
      }

      bulkBar.querySelectorAll("[data-bulk-action]").forEach(function (btn) {
        btn.addEventListener("click", function () {
          var action = btn.getAttribute("data-bulk-action");
          var ids = getSelectedIDs();
          if (ids.length === 0) return;

          if (action === "repair" && repairModal) {
            repairIDs = ids.slice();
            if (repairTitle) {
              repairTitle.textContent = "批量修复与检测（已选 " + ids.length + " 篇）";
            }
            var firstEnabled = repairOptionBtns.find(function (b) { return !b.disabled; }) || repairCloseBtn;
            openUIModal(repairModal, firstEnabled);
            return;
          }
          if (action === "tags") {
            openOrganizeModal("bulk_tags", "", ids);
            return;
          }
          if (action === "collection") {
            openOrganizeModal("bulk_collection", "", ids);
            return;
          }
          if (action === "delete") {
            yungeConfirm({
              title: "永久删除这 " + ids.length + " 篇文章？",
              message: "删除后将同时移除本地离线文件与配图，且无法恢复。",
              confirmText: "永久删除 " + ids.length + " 篇文章",
              danger: true
            }).then(function (confirmed) {
              if (!confirmed) return;
              callBatch({ article_ids: ids, action: "delete" }, function (res) {
                var okIDs = reportBatchOutcome(res, "已删除 " + (res.updated || 0) + " 篇文章", ids);
                okIDs.forEach(function (id) {
                  var row = document.querySelector('.article-row[data-article-row="' + cssEsc(id) + '"]');
                  if (row) row.remove();
                });
                clearBulkSelection();
              });
            });
            return;
          }
          if (action === "star") {
            callBatch({ article_ids: ids, action: "star" }, function (res) {
              var okIDs = Array.isArray(res.succeeded_ids) ? res.succeeded_ids : ids;
              okIDs.forEach(function (id) {
                var row = document.querySelector('.article-row[data-article-row="' + cssEsc(id) + '"]');
                if (!row) return;
                var sb = row.querySelector(".js-star-badge");
                if (sb) sb.style.display = "";
                var starBtn = row.querySelector("[data-ajax-star]");
                if (starBtn) {
                  starBtn.setAttribute("data-starred", "1");
                  starBtn.classList.add("active");
                  if (starBtn.getAttribute("data-icon-toggle") === "1") {
                    starBtn.setAttribute("title", "取消星标 (s)");
                    starBtn.setAttribute("aria-label", "取消星标");
                  } else {
                    starBtn.textContent = "★";
                  }
                }
              });
              clearBulkSelection();
              if (res.failed > 0) {
                reportBatchOutcome(res, "已星标 " + (res.updated || 0) + " 篇文章", ids);
              } else if (okIDs.length > 0) {
                showToast("已星标 " + okIDs.length + " 篇文章", {
                  onUndo: function () {
                    callBatch({ article_ids: okIDs, action: "unstar" }, function () {
                      okIDs.forEach(function (id) {
                        var row = document.querySelector('.article-row[data-article-row="' + cssEsc(id) + '"]');
                        if (!row) return;
                        var sb = row.querySelector(".js-star-badge");
                        if (sb) sb.style.display = "none";
                        var starBtn = row.querySelector("[data-ajax-star]");
                        if (starBtn) {
                          starBtn.setAttribute("data-starred", "0");
                          starBtn.classList.remove("active");
                          if (starBtn.getAttribute("data-icon-toggle") === "1") {
                            starBtn.setAttribute("title", "星标 (s)");
                            starBtn.setAttribute("aria-label", "星标");
                          }
                        }
                      });
                    });
                  }
                });
              }
            });
            return;
          }
          if (action === "triage_low" || action === "triage_normal") {
            var undoAction = action === "triage_low" ? "triage_normal" : "triage_low";
            callBatch({ article_ids: ids, action: action }, function (res) {
              var okIDs = Array.isArray(res.succeeded_ids) ? res.succeeded_ids : ids;
              var isLow = action === "triage_low";
              okIDs.forEach(function (id) {
                var row = document.querySelector('.article-row[data-article-row="' + cssEsc(id) + '"]');
                if (!row) return;
                var tBtn = row.querySelector("[data-ajax-triage]");
                var shouldRemove = tBtn && tBtn.getAttribute("data-triage-remove") === "1";
                if (shouldRemove) {
                  row.classList.add("triage-leaving");
                  setTimeout(function () { row.remove(); }, 200);
                } else if (tBtn) {
                  tBtn.setAttribute("data-triage-next", isLow ? "normal" : "low_value");
                  tBtn.classList.toggle("active", isLow);
                  if (tBtn.getAttribute("data-icon-toggle") !== "1") {
                    tBtn.textContent = isLow ? "↩" : "⊘";
                  }
                  tBtn.setAttribute("title", isLow ? "恢复到正常清单 (e)" : "移入不重要清单 (e)");
                  tBtn.setAttribute("aria-label", isLow ? "恢复到正常清单" : "移入不重要清单");
                }
              });
              clearBulkSelection();
              var label = (isLow ? "已移入不重要：" : "已恢复正常：") + (res.updated || 0) + " 篇";
              if (res.failed > 0) {
                reportBatchOutcome(res, label, ids);
              } else if (okIDs.length > 0) {
                showToast(label, {
                  onUndo: function () {
                    callBatch({ article_ids: okIDs, action: undoAction }, function () {
                      location.reload();
                    });
                  }
                });
              }
            });
          }
        });
      });
    }
  }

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
        emptyMsg.textContent = "未找到匹配的文章、作者、站点、合集或标签。";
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
      appendGroup("站点", (data.sites || []).slice(0, 4).map(function (s) {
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
      resultsEl.textContent = "";
      var skList = document.createElement("div");
      skList.className = "yunge-skeleton-list";
      ["", "is-short", ""].forEach(function (cls) {
        var bar = document.createElement("div");
        bar.className = "yunge-skeleton" + (cls ? " " + cls : "");
        skList.appendChild(bar);
      });
      resultsEl.appendChild(skList);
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
      modal._prevFocus = document.activeElement;
      modal.classList.add("open");
      modal.setAttribute("aria-hidden", "false");
      syncModalBodyLock();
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
      syncModalBodyLock();
      if (debounceTimer) {
        clearTimeout(debounceTimer);
        debounceTimer = null;
      }
      if (activeController && typeof activeController.abort === "function") {
        activeController.abort();
        activeController = null;
      }
      var prev = modal._prevFocus;
      modal._prevFocus = null;
      if (prev && prev.isConnected && typeof prev.focus === "function") {
        try { prev.focus(); } catch (_) {}
      }
    }

    openGlobalSearchModal = open;
    closeGlobalSearchModal = close;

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
        ev.stopPropagation();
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
        rows[0].scrollIntoView({ behavior: smoothScrollBehavior(), block: "center" });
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
      if (anyBlockingModalOpen()) {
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
          setTimeout(function () { btn.textContent = origText; }, 1800);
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

  var yungeConfirm = function (opts) {
    return Promise.resolve(false);
  };

  function setupConfirmModal() {
    var modal = document.getElementById("confirm-modal");
    var titleEl = document.getElementById("confirm-modal-title");
    var msgEl = document.getElementById("confirm-modal-msg");
    var okBtn = document.getElementById("confirm-modal-ok");
    var cancelBtn = document.getElementById("confirm-modal-cancel");
    if (!modal || !titleEl || !msgEl || !okBtn || !cancelBtn) {
      return;
    }
    var activeResolve = null;
    function finish(val) {
      if (!activeResolve) return;
      var fn = activeResolve;
      activeResolve = null;
      modal.classList.remove("open");
      modal.setAttribute("aria-hidden", "true");
      syncModalBodyLock();
      var prev = modal._prevFocus;
      modal._prevFocus = null;
      if (prev && prev.isConnected && typeof prev.focus === "function") {
        try { prev.focus(); } catch (_) {}
      }
      fn(val);
    }

    closeConfirmModal = function () {
      if (!activeResolve) return false;
      finish(false);
      return true;
    };

    yungeConfirm = function (opts) {
      opts = opts || {};
      if (activeResolve) finish(false);
      modal._prevFocus = document.activeElement;
      titleEl.textContent = opts.title || "请确认操作";
      msgEl.textContent = opts.message || "";
      okBtn.textContent = opts.confirmText || "确认";
      var isDanger = opts.danger !== false;
      okBtn.classList.toggle("btn-danger", isDanger);
      okBtn.classList.toggle("btn-primary", !isDanger);
      modal.classList.add("open");
      modal.setAttribute("aria-hidden", "false");
      syncModalBodyLock();
      setTimeout(function () {
        if (isDanger) cancelBtn.focus();
        else okBtn.focus();
      }, 20);
      return new Promise(function (resolve) {
        activeResolve = resolve;
      });
    };

    okBtn.addEventListener("click", function () { finish(true); });
    modal.querySelectorAll("[data-close-confirm]").forEach(function (el) {
      el.addEventListener("click", function () { finish(false); });
    });

    document.addEventListener("submit", function (ev) {
      var form = ev.target;
      if (!form || !form.getAttribute) return;
      var msg = form.getAttribute("data-confirm");
      if (!msg) return;
      if (form.dataset.confirmBypass === "1") {
        delete form.dataset.confirmBypass;
        return;
      }
      ev.preventDefault();
      var submitter = ev.submitter || null;
      yungeConfirm({
        title: form.getAttribute("data-confirm-title") || "请确认操作",
        message: msg,
        confirmText: form.getAttribute("data-confirm-ok") || "确认",
        danger: form.getAttribute("data-confirm-danger") === "1"
      }).then(function (ok) {
        if (!ok) return;
        form.dataset.confirmBypass = "1";
        if (typeof form.requestSubmit === "function") {
          form.requestSubmit(submitter || undefined);
        } else {
          form.submit();
        }
      });
    }, true);
  }

  function setupTabGroup(prefix, defaultTab, resolveInitial, clearHashPrefix) {
    var tabAttr = "data-" + prefix + "-tab";
    var panelAttr = "data-" + prefix + "-panel";
    var tabs = Array.from(document.querySelectorAll("[" + tabAttr + "]"));
    var panels = Array.from(document.querySelectorAll("[" + panelAttr + "]"));
    if (tabs.length === 0 || panels.length === 0) {
      return;
    }
    function activate(name, pushURL) {
      tabs.forEach(function (btn) {
        var on = btn.getAttribute(tabAttr) === name;
        btn.classList.toggle("active", on);
        btn.setAttribute("aria-selected", on ? "true" : "false");
      });
      panels.forEach(function (panel) {
        var on = panel.getAttribute(panelAttr) === name;
        panel.classList.toggle("active", on);
      });
      if (pushURL && window.history && typeof window.history.replaceState === "function") {
        var u = new URL(window.location.href);
        if (name === defaultTab) {
          u.searchParams.delete("tab");
        } else {
          u.searchParams.set("tab", name);
        }
        var nextHash = u.hash;
        if (clearHashPrefix && name !== defaultTab && nextHash.indexOf(clearHashPrefix) === 0) {
          nextHash = "";
        }
        window.history.replaceState({}, "", u.pathname + (u.search ? u.search : "") + nextHash);
      }
    }
    tabs.forEach(function (btn) {
      btn.addEventListener("click", function () {
        activate(btn.getAttribute(tabAttr) || defaultTab, true);
      });
    });
    if (typeof resolveInitial === "function") {
      activate(resolveInitial() || defaultTab, false);
    }
  }

  function setupSiteManageCards() {
    var cards = document.querySelectorAll(".site-manage-card");
    if (cards.length === 0) {
      return;
    }
    cards.forEach(function (card) {
      var modeSel = card.querySelector(".js-site-mode-select");
      var syncLabel = card.querySelector(".js-site-sync-label");
      var syncCb = card.querySelector(".js-site-sync-toggle");
      var intervalInput = card.querySelector(".js-site-sync-interval");
      var modeHint = card.querySelector(".js-site-mode-hint");
      if (!modeSel || !syncCb) {
        return;
      }
      function syncState() {
        var isAdhoc = modeSel.value === "adhoc";
        if (isAdhoc) {
          syncCb.checked = false;
        }
        syncCb.disabled = isAdhoc;
        if (syncLabel) {
          syncLabel.classList.toggle("is-disabled", isAdhoc);
        }
        if (intervalInput) {
          intervalInput.disabled = isAdhoc || !syncCb.checked;
        }
        if (modeHint) {
          modeHint.hidden = !isAdhoc;
        }
      }
      modeSel.addEventListener("change", syncState);
      syncCb.addEventListener("change", syncState);
      syncState();
    });
    if (window.location.hash && window.location.hash.indexOf("#site-") === 0) {
      var target = document.getElementById(window.location.hash.slice(1));
      if (target && typeof target.scrollIntoView === "function") {
        setTimeout(function () {
          target.scrollIntoView({ behavior: smoothScrollBehavior(), block: "start" });
        }, 40);
      }
    }
  }

  function setupManageTagFilter() {
    var input = document.getElementById("manage-tag-filter");
    var list = document.getElementById("manage-tag-list");
    if (!input || !list) {
      return;
    }
    input.addEventListener("input", function () {
      var q = (input.value || "").trim().toLowerCase();
      list.querySelectorAll(".tag-manage-row").forEach(function (row) {
        var name = (row.getAttribute("data-tag-name") || "").toLowerCase();
        row.classList.toggle("is-filtered-out", Boolean(q) && name.indexOf(q) === -1);
      });
    });
  }

  function setupOrganizeDryRun() {
    var btn = document.getElementById("organize-dryrun-btn");
    var box = document.getElementById("organize-preview-box");
    if (!btn || !box) {
      return;
    }
    btn.addEventListener("click", function () {
      setButtonLoading(btn, "扫描中…");
      box.style.display = "block";
      box.textContent = "正在预览存量文章自动归类结果…";
      fetch("/api/v1/organize/rescan", {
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
          summary.textContent = "扫描 " + (d.scanned || 0) + " 篇正常文章，命中 " + (d.matched || 0) + " 篇，拟更新 " + (d.changed || 0) + " 篇（+" + (d.tags_added || 0) + " 标签 / +" + (d.collections_added || 0) + " 合集 / +" + (d.starred_count || 0) + " 星标）。";
          box.appendChild(summary);
          if (Array.isArray(d.samples) && d.samples.length > 0) {
            var ul = document.createElement("ul");
            ul.className = "triage-preview-list";
            d.samples.forEach(function (s) {
              var li = document.createElement("li");
              var acts = [];
              if (Array.isArray(s.add_tags) && s.add_tags.length > 0) {
                acts.push("+#" + s.add_tags.join(" #"));
              }
              if (Array.isArray(s.collection_ids) && s.collection_ids.length > 0) {
                acts.push("+合集×" + s.collection_ids.length);
              }
              if (s.mark_starred) {
                acts.push("+星标");
              }
              var rules = Array.isArray(s.rule_names) ? s.rule_names.join("/") : "";
              li.textContent = (s.title || s.article_id) + " [" + (s.site_host || "") + "] → " + acts.join(" ") + (rules ? "（" + rules + "）" : "");
              ul.appendChild(li);
            });
            box.appendChild(ul);
          }
        })
        .catch(function (err) {
          box.textContent = "预览请求失败：" + (err && err.message ? err.message : String(err));
          if (window.console && typeof window.console.warn === "function") {
            window.console.warn("[yunge] organize dry-run failed:", err);
          }
        })
        .finally(function () {
          resetButtonLoading(btn);
        });
    });
  }

  function setupHighlightsHub() {
    var refreshBtn = document.getElementById("hl-review-refresh");
    var reviewGrid = document.getElementById("hl-review-grid");
    if (refreshBtn && reviewGrid) {
      refreshBtn.addEventListener("click", function () {
        refreshBtn.disabled = true;
        refreshBtn.classList.add("is-loading");
        fetch("/api/v1/highlights?random=3", { credentials: "same-origin" })
          .then(function (r) {
            if (!r.ok) throw new Error("HTTP " + r.status);
            return r.json();
          })
          .then(function (data) {
            var items = (data && Array.isArray(data.items)) ? data.items : [];
            reviewGrid.textContent = "";
            var reviewCard = document.getElementById("hl-review-card");
            if (items.length === 0) {
              if (reviewCard) reviewCard.style.display = "none";
              return;
            }
            if (reviewCard) reviewCard.style.display = "";
            items.forEach(function (it) {
              var safeColor = (it.color === "teal" || it.color === "rose") ? it.color : "yellow";
              var a = document.createElement("a");
              a.className = "hl-review-item hl-card-" + safeColor;
              a.href = "/articles/" + encodeURIComponent(it.article_public_id || it.article_id) + "#hl-" + encodeURIComponent(it.id);

              var q = document.createElement("p");
              q.className = "hl-review-quote";
              q.textContent = it.quote || "";
              a.appendChild(q);

              if (it.note) {
                var n = document.createElement("div");
                n.className = "hl-review-note";
                n.textContent = it.note;
                a.appendChild(n);
              }

              var m = document.createElement("div");
              m.className = "hl-review-meta";
              m.textContent = (it.article_title || "") + " · " + (it.site_host || "");
              a.appendChild(m);
              reviewGrid.appendChild(a);
            });
          })
          .catch(function (err) {
            showToast("刷新重温失败：" + (err && err.message ? err.message : String(err)), { type: "error" });
            if (window.console && typeof window.console.warn === "function") {
              window.console.warn("[yunge] refresh review highlights failed:", err);
            }
          })
          .finally(function () {
            refreshBtn.disabled = false;
            refreshBtn.classList.remove("is-loading");
          });
      });
    }

    var listEl = document.getElementById("global-highlights-list");
    if (!listEl) {
      return;
    }
    var totalEl = document.getElementById("hl-hub-total");

    listEl.querySelectorAll(".hl-feed-card").forEach(function (card) {
      var hlID = card.getAttribute("data-hl-feed-card") || "";
      var artID = card.getAttribute("data-article-id") || "";
      var statusEl = card.querySelector("[data-hl-save-status]");
      var noteEl = card.querySelector("textarea.hl-feed-note");
      var savedNote = noteEl ? noteEl.value : "";
      var noteTimer = null;
      var seqByField = { color: 0, note: 0 };
      var inFlightCount = 0;

      function setStatus(text, cls) {
        if (!statusEl) return;
        statusEl.textContent = text;
        statusEl.className = "note-save-status" + (cls ? " " + cls : "");
      }

      function patchHighlight(field, payload, onOk, keepalive) {
        seqByField[field] += 1;
        var curSeq = seqByField[field];
        inFlightCount += 1;
        setStatus("保存中…", "is-dirty");
        fetch("/api/v1/articles/" + encodeURIComponent(artID) + "/highlights/" + encodeURIComponent(hlID), {
          method: "PATCH",
          credentials: "same-origin",
          keepalive: !!keepalive,
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(payload)
        })
          .then(function (r) {
            if (!r.ok) {
              return r.text().then(function (t) {
                throw new Error((t || "").trim().slice(0, 120) || ("HTTP " + r.status));
              });
            }
            return r.json();
          })
          .then(function (updated) {
            if (curSeq === seqByField[field] && typeof onOk === "function") {
              onOk(updated);
            }
            if (inFlightCount <= 1) {
              setStatus("已同步", "is-saved");
            }
          })
          .catch(function (err) {
            if (curSeq === seqByField[field]) {
              setStatus("保存失败", "is-error");
            }
            if (!keepalive) {
              showToast("更新摘录失败：" + (err && err.message ? err.message : String(err)), { type: "error" });
            }
            if (window.console && typeof window.console.warn === "function") {
              window.console.warn("[yunge] patch highlight failed:", err);
            }
          })
          .finally(function () {
            inFlightCount = Math.max(0, inFlightCount - 1);
          });
      }

      card.querySelectorAll("[data-hl-feed-color]").forEach(function (btn) {
        btn.addEventListener("click", function () {
          var nextColor = btn.getAttribute("data-hl-feed-color") || "yellow";
          patchHighlight("color", { color: nextColor }, function () {
            card.classList.remove("hl-card-yellow", "hl-card-teal", "hl-card-rose");
            card.classList.add("hl-card-" + nextColor);
            card.querySelectorAll("[data-hl-feed-color]").forEach(function (b) {
              var on = b.getAttribute("data-hl-feed-color") === nextColor;
              b.classList.toggle("active", on);
              b.setAttribute("aria-pressed", on ? "true" : "false");
            });
          });
        });
      });

      function flushNote(keepalive) {
        if (!noteEl || !card.isConnected) return;
        if (noteTimer) {
          clearTimeout(noteTimer);
          noteTimer = null;
        }
        if (noteEl.value === savedNote) return;
        var nextNote = noteEl.value;
        patchHighlight("note", { note: nextNote }, function () {
          savedNote = nextNote;
        }, keepalive);
      }

      if (noteEl) {
        noteEl.addEventListener("input", function () {
          if (noteEl.value === savedNote) {
            setStatus("已同步", "is-saved");
            return;
          }
          setStatus("待保存…", "is-dirty");
          if (noteTimer) clearTimeout(noteTimer);
          noteTimer = setTimeout(function () {
            flushNote(false);
          }, 700);
        });
        noteEl.addEventListener("blur", function () {
          flushNote(false);
        });
        noteEl.addEventListener("keydown", function (ev) {
          if ((ev.metaKey || ev.ctrlKey) && ev.key.toLowerCase() === "s") {
            ev.preventDefault();
            flushNote(false);
          }
        });
        window.addEventListener("pagehide", function () {
          if (!card.isConnected) return;
          if (noteEl.value !== savedNote) {
            flushNote(true);
          }
        });
        window.addEventListener("beforeunload", function (ev) {
          if (!card.isConnected) return;
          if (noteEl.value !== savedNote) {
            ev.preventDefault();
            ev.returnValue = "";
          }
        });
      }

      var delBtn = card.querySelector("[data-hl-feed-delete]");
      if (delBtn) {
        delBtn.addEventListener("click", function () {
          if (delBtn.disabled) return;
          delBtn.disabled = true;
          if (noteTimer) {
            clearTimeout(noteTimer);
            noteTimer = null;
          }
          var quoteEl = card.querySelector(".hl-feed-quote");
          var quoteText = quoteEl ? quoteEl.textContent : "";
          var curColor = card.classList.contains("hl-card-teal") ? "teal" : (card.classList.contains("hl-card-rose") ? "rose" : "yellow");
          var curNote = noteEl ? noteEl.value : "";
          var parent = card.parentNode;
          var nextSibling = card.nextSibling;
          fetch("/api/v1/articles/" + encodeURIComponent(artID) + "/highlights/" + encodeURIComponent(hlID), {
            method: "DELETE",
            credentials: "same-origin"
          })
            .then(function (r) {
              if (!r.ok && r.status !== 204) {
                throw new Error("HTTP " + r.status);
              }
              card.remove();
              if (totalEl) {
                var m = (totalEl.textContent || "").match(/\d+/);
                if (m) {
                  var nextCount = Math.max(0, parseInt(m[0], 10) - 1);
                  totalEl.textContent = "共 " + nextCount + " 条";
                }
              }
              showToast("已删除划词摘录", {
                onUndo: function () {
                  fetch("/api/v1/articles/" + encodeURIComponent(artID) + "/highlights", {
                    method: "POST",
                    credentials: "same-origin",
                    headers: { "Content-Type": "application/json" },
                    body: JSON.stringify({ quote: quoteText, color: curColor, note: curNote })
                  })
                    .then(function (rr) {
                      if (!rr.ok) throw new Error("HTTP " + rr.status);
                      return rr.json();
                    })
                    .then(function (restored) {
                      if (restored && restored.id) {
                        hlID = restored.id;
                        card.setAttribute("data-hl-feed-card", hlID);
                      }
                      if (parent && parent.isConnected) {
                        var refNode = (nextSibling && nextSibling.parentNode === parent) ? nextSibling : null;
                        parent.insertBefore(card, refNode);
                      }
                      savedNote = curNote;
                      setStatus("已同步", "is-saved");
                      delBtn.disabled = false;
                      if (totalEl) {
                        var mm = (totalEl.textContent || "").match(/\d+/);
                        if (mm) totalEl.textContent = "共 " + (parseInt(mm[0], 10) + 1) + " 条";
                      }
                      showToast("已撤销删除");
                    })
                    .catch(function () {
                      showToast("撤销删除失败，请稍后重试", { type: "error" });
                    });
                }
              });
            })
            .catch(function (err) {
              delBtn.disabled = false;
              showToast("删除摘录失败：" + (err && err.message ? err.message : String(err)), { type: "error" });
              if (window.console && typeof window.console.warn === "function") {
                window.console.warn("[yunge] delete highlight failed:", err);
              }
            });
        });
      }
    });
  }

  function setupAdminMaintenance() {
    var root = document.getElementById("admin-maintenance-root");
    if (!root) {
      return;
    }
    var usersTbody = document.getElementById("maint-users-tbody");
    var tasksTbody = document.getElementById("maint-tasks-tbody");
    var verifyAllBtn = document.getElementById("maint-verify-all-btn");
    var pollErrBox = document.getElementById("maint-poll-error");
    var pollErrText = document.getElementById("maint-poll-error-text");
    var pollRetryBtn = document.getElementById("maint-poll-retry-btn");

    var modal = document.getElementById("maintenance-modal");
    var modalTargetName = document.getElementById("maint-modal-target-name");
    var deepCheck = document.getElementById("maint-verify-deep");
    var graceInput = document.getElementById("maint-cleanup-grace");
    var daysInput = document.getElementById("maint-pack-days");
    var submitVerifyBtn = document.getElementById("maint-submit-verify");
    var submitCleanupPreviewBtn = document.getElementById("maint-submit-cleanup-preview");
    var submitPackPreviewBtn = document.getElementById("maint-submit-pack-preview");
    var submitRebuildBtn = document.getElementById("maint-submit-rebuild");

    var activeModalUserID = "";
    var activeModalUserName = "";
    var pollTimer = null;
    var pollInFlight = false;
    var pollFailures = 0;
    var hadActive = root.getAttribute("data-has-active") === "1";

    function fmtBytes(b) {
      var n = Number(b || 0);
      if (n < 0 || !isFinite(n)) n = 0;
      var kb = 1024;
      var mb = kb * 1024;
      var gb = mb * 1024;
      var tb = gb * 1024;
      if (n < kb) return Math.round(n) + " B";
      if (n < mb) return (n / kb).toFixed(1) + " KB";
      if (n < gb) return (n / mb).toFixed(1) + " MB";
      if (n < tb) return (n / gb).toFixed(2) + " GB";
      return (n / tb).toFixed(2) + " TB";
    }

    function fmtShortTime(raw) {
      if (!raw) return "";
      var d = new Date(raw);
      if (isNaN(d.getTime())) return String(raw).slice(5, 16).replace("T", " ");
      var pad = function (v) { return v < 10 ? "0" + v : String(v); };
      return pad(d.getMonth() + 1) + "-" + pad(d.getDate()) + " " + pad(d.getHours()) + ":" + pad(d.getMinutes());
    }

    function clearPollErr() {
      if (pollErrBox) pollErrBox.hidden = true;
    }

    function showPollErr(msg) {
      if (pollErrText) pollErrText.textContent = msg;
      if (pollErrBox) pollErrBox.hidden = false;
    }

    function stopPolling() {
      if (pollTimer) {
        clearTimeout(pollTimer);
        pollTimer = null;
      }
    }

    function schedulePoll() {
      stopPolling();
      if (document.hidden) return;
      pollTimer = setTimeout(refreshState, 2000);
    }

    function el(tag, cls, text) {
      var node = document.createElement(tag);
      if (cls) node.className = cls;
      if (text !== undefined && text !== null) node.textContent = String(text);
      return node;
    }

    function renderUsers(users) {
      if (!usersTbody) return;
      usersTbody.innerHTML = "";
      if (verifyAllBtn) {
        verifyAllBtn.disabled = !users || users.length === 0;
      }
      if (!users || users.length === 0) {
        var tr = el("tr");
        var td = el("td", "maint-empty-cell");
        td.colSpan = 5;
        td.appendChild(el("span", "muted", "暂无普通用户空间。"));
        var link = el("a", "btn btn-sm", "前往用户管理");
        link.href = "/admin/users";
        td.appendChild(link);
        tr.appendChild(td);
        usersTbody.appendChild(tr);
        return;
      }
      users.forEach(function (u) {
        var tr = el("tr");
        tr.setAttribute("data-user-id", u.user_id || "");

        var tdUser = el("td");
        var nameRow = el("div", "maint-cell-primary");
        nameRow.appendChild(el("span", "", u.display_name || u.username || ""));
        if (u.disabled) {
          nameRow.appendChild(el("span", "badge badge-warn", "已禁用"));
        }
        tdUser.appendChild(nameRow);
        tdUser.appendChild(el("div", "muted maint-cell-sub", u.username || ""));
        tr.appendChild(tdUser);

        var tdArt = el("td", "maint-num-cell");
        tdArt.appendChild(el("div", "maint-cell-primary", (u.articles || 0) + " 篇"));
        tdArt.appendChild(el("div", "muted maint-cell-sub", "热 " + (u.hot_articles || 0) + " · 冷 " + (u.cold_articles || 0)));
        tr.appendChild(tdArt);

        var tdSize = el("td", "maint-num-cell");
        tdSize.appendChild(el("div", "maint-cell-primary", fmtBytes(u.total_bytes || 0)));
        var subText = "归档 " + fmtBytes(u.article_bytes || 0) + " · 索引 " + fmtBytes(u.db_bytes || 0);
        if ((u.staging_count || 0) > 0) {
          subText += " · 临时缓存 " + u.staging_count + " 项";
        }
        tdSize.appendChild(el("div", "muted maint-cell-sub", subText));
        tr.appendChild(tdSize);

        var tdHealth = el("td");
        var healthRow = el("div", "maint-health-cell");
        var tipBtn = el("button", "badge " + (u.health_badge || "") + " status-tip-badge maint-tip-btn", u.health_label || "未体检");
        tipBtn.type = "button";
        tipBtn.setAttribute("data-tooltip", u.health_tooltip || "尚未执行空间体检");
        healthRow.appendChild(tipBtn);
        healthRow.appendChild(el("span", "muted maint-cell-sub", u.last_verify_at ? fmtShortTime(u.last_verify_at) : "尚未体检"));
        tdHealth.appendChild(healthRow);
        if (u.active_task_id) {
          var actRow = el("div", "maint-active-hint");
          var stWord = u.active_task_status === "queued" ? "排队中" : "执行中";
          actRow.appendChild(el("span", "badge badge-accent", stWord + "：" + (u.active_type_label || "存储维护") + "…"));
          var cBtn = el("button", "btn btn-sm maint-inline-cancel", "取消");
          cBtn.type = "button";
          cBtn.setAttribute("data-maint-cancel", u.active_task_id);
          actRow.appendChild(cBtn);
          tdHealth.appendChild(actRow);
        }
        tr.appendChild(tdHealth);

        var tdOps = el("td");
        var opsWrap = el("div", "maint-row-actions");
        var qBtn = el("button", "btn btn-sm", "体检");
        qBtn.type = "button";
        qBtn.setAttribute("data-maint-quick-verify", u.user_id || "");
        qBtn.setAttribute("data-maint-username", u.display_name || u.username || "");
        if (u.active_task_id) qBtn.disabled = true;
        var mBtn = el("button", "btn btn-sm", "维护…");
        mBtn.type = "button";
        mBtn.setAttribute("data-maint-open-modal", u.user_id || "");
        mBtn.setAttribute("data-maint-username", u.display_name || u.username || "");
        if (u.active_task_id) mBtn.disabled = true;
        opsWrap.appendChild(qBtn);
        opsWrap.appendChild(mBtn);
        tdOps.appendChild(opsWrap);
        tr.appendChild(tdOps);

        usersTbody.appendChild(tr);
      });
    }

    function renderTasks(tasks) {
      if (!tasksTbody) return;
      tasksTbody.innerHTML = "";
      if (!tasks || tasks.length === 0) {
        var tr = el("tr");
        var td = el("td", "maint-empty-cell muted", "暂无维护任务记录。");
        td.colSpan = 7;
        tr.appendChild(td);
        tasksTbody.appendChild(tr);
        return;
      }
      tasks.forEach(function (t) {
        var tr = el("tr");
        tr.setAttribute("data-task-id", t.id || "");
        tr.appendChild(el("td", "", t.task_type_label || ""));
        tr.appendChild(el("td", "", t.username || ""));
        tr.appendChild(el("td", "muted", t.mode_label || ""));

        var tdSt = el("td");
        tdSt.appendChild(el("span", "badge " + (t.status_badge || ""), t.status_label || ""));
        tr.appendChild(tdSt);

        var summary = t.summary_text || "";
        if (!summary) {
          if (t.status === "running") summary = "正在处理，请稍候…";
          else if (t.status === "queued") summary = "等待并发槽位…";
          else summary = "—";
        }
        tr.appendChild(el("td", "maint-summary-cell", summary));
        tr.appendChild(el("td", "muted maint-num-cell", t.duration_text || "—"));

        var tdOp = el("td");
        if (t.can_cancel) {
          var cb = el("button", "btn btn-sm btn-danger", "取消");
          cb.type = "button";
          cb.setAttribute("data-maint-cancel", t.id || "");
          tdOp.appendChild(cb);
        } else if (t.can_apply) {
          var ab = el("button", "btn btn-sm", t.apply_label || "按此结果执行");
          ab.type = "button";
          ab.setAttribute("data-maint-apply", t.task_type || "");
          ab.setAttribute("data-user-id", t.user_id || "");
          ab.setAttribute("data-username", t.username || "");
          ab.setAttribute("data-grace", String(t.apply_grace_hours || 24));
          ab.setAttribute("data-days", String(t.apply_older_days || 90));
          tdOp.appendChild(ab);
        } else if (t.apply_note) {
          tdOp.appendChild(el("span", "muted maint-cell-sub", t.apply_note));
        } else {
          tdOp.appendChild(el("span", "muted", "—"));
        }
        tr.appendChild(tdOp);
        tasksTbody.appendChild(tr);
      });
    }

    function refreshState() {
      if (pollInFlight) return;
      pollInFlight = true;
      Promise.all([
        fetch("/api/v1/admin/maintenance/overview", { credentials: "same-origin" }),
        fetch("/api/v1/admin/maintenance/tasks?limit=50", { credentials: "same-origin" })
      ])
        .then(function (responses) {
          if (responses[0].status === 401 || responses[1].status === 401) {
            stopPolling();
            showPollErr("登录状态已过期，请重新登录后再查看维护状态。");
            return null;
          }
          if (!responses[0].ok || !responses[1].ok) {
            throw new Error("HTTP error");
          }
          return Promise.all([responses[0].json(), responses[1].json()]);
        })
        .then(function (payloads) {
          if (!payloads) return;
          pollFailures = 0;
          clearPollErr();
          var ov = payloads[0];
          var taskResp = payloads[1];
          renderUsers(ov.users || []);
          renderTasks(taskResp.items || []);
          var isActive = !!(ov.has_active || taskResp.has_active);
          root.setAttribute("data-has-active", isActive ? "1" : "0");
          if (isActive) {
            hadActive = true;
            schedulePoll();
          } else {
            stopPolling();
            if (hadActive) {
              hadActive = false;
              showToast("维护任务已全部完成", { type: "success" });
            }
          }
        })
        .catch(function () {
          pollFailures++;
          if (pollFailures >= 5) {
            stopPolling();
            showPollErr("维护状态连续刷新失败，请检查网络连接或服务状态后重试。");
          } else {
            schedulePoll();
          }
        })
        .finally(function () {
          pollInFlight = false;
        });
    }

    function startTaskRequest(payload, triggerBtn, onDone) {
      if (triggerBtn) setButtonLoading(triggerBtn, "提交中…");
      return fetch("/api/v1/admin/maintenance/tasks", {
        method: "POST",
        credentials: "same-origin",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload)
      })
        .then(function (r) {
          return r.json().catch(function () { return {}; }).then(function (data) {
            if (!r.ok) {
              throw new Error(data.error || ("请求失败（HTTP " + r.status + "）"));
            }
            return data;
          });
        })
        .then(function (data) {
          hadActive = true;
          showToast("已启动" + (data.task_type_label || "维护任务"), { type: "success" });
          if (typeof onDone === "function") onDone();
          refreshState();
        })
        .catch(function (err) {
          showToast(err && err.message ? err.message : "启动维护任务失败", { type: "error" });
        })
        .finally(function () {
          if (triggerBtn) resetButtonLoading(triggerBtn);
        });
    }

    function switchModalTab(tabKey) {
      if (!modal) return;
      modal.querySelectorAll("[data-maint-tab]").forEach(function (btn) {
        var active = btn.getAttribute("data-maint-tab") === tabKey;
        btn.classList.toggle("active", active);
        btn.setAttribute("aria-selected", active ? "true" : "false");
      });
      modal.querySelectorAll("[data-maint-panel]").forEach(function (panel) {
        panel.hidden = panel.getAttribute("data-maint-panel") !== tabKey;
      });
    }

    function openMaintModal(userID, username) {
      if (!modal) return;
      activeModalUserID = userID;
      activeModalUserName = username || userID;
      if (modalTargetName) modalTargetName.textContent = activeModalUserName;
      switchModalTab("verify");
      openUIModal(modal);
    }

    if (modal) {
      modal.querySelectorAll("[data-close-maint-modal]").forEach(function (elBtn) {
        elBtn.addEventListener("click", function () {
          closeUIModal(modal);
        });
      });
      modal.querySelectorAll("[data-maint-tab]").forEach(function (btn) {
        btn.addEventListener("click", function () {
          switchModalTab(btn.getAttribute("data-maint-tab"));
        });
      });
    }

    if (submitVerifyBtn) {
      submitVerifyBtn.addEventListener("click", function () {
        startTaskRequest({
          user_id: activeModalUserID,
          task_type: "verify",
          deep_blob_hash: !!(deepCheck && deepCheck.checked)
        }, submitVerifyBtn, function () { closeUIModal(modal); });
      });
    }

    if (submitCleanupPreviewBtn) {
      submitCleanupPreviewBtn.addEventListener("click", function () {
        var grace = Number(graceInput ? graceInput.value : "24");
        if (!Number.isInteger(grace) || grace < 1 || grace > 720) {
          showToast("宽限期必须是 1 到 720 之间的整数小时", { type: "error" });
          return;
        }
        startTaskRequest({
          user_id: activeModalUserID,
          task_type: "cleanup",
          dry_run: true,
          grace_hours: grace
        }, submitCleanupPreviewBtn, function () { closeUIModal(modal); });
      });
    }

    if (submitPackPreviewBtn) {
      submitPackPreviewBtn.addEventListener("click", function () {
        var days = Number(daysInput ? daysInput.value : "90");
        if (!Number.isInteger(days) || days < 7 || days > 3650) {
          showToast("归档年限必须是 7 到 3650 之间的整数天", { type: "error" });
          return;
        }
        startTaskRequest({
          user_id: activeModalUserID,
          task_type: "pack_cold",
          dry_run: true,
          older_days: days
        }, submitPackPreviewBtn, function () { closeUIModal(modal); });
      });
    }

    if (submitRebuildBtn) {
      submitRebuildBtn.addEventListener("click", function () {
        yungeConfirm({
          title: "确认重建索引？",
          message: "将为「" + activeModalUserName + "」从归档文件重新生成元数据与搜索索引（保留备份与外部联动配置）。执行期间该用户将短暂无法访问阅读区，排队抓取任务会自动延后不丢失。",
          confirmText: "确认重建索引",
          danger: true
        }).then(function (ok) {
          if (!ok) return;
          startTaskRequest({
            user_id: activeModalUserID,
            task_type: "rebuild_index",
            dry_run: false
          }, submitRebuildBtn, function () { closeUIModal(modal); });
        });
      });
    }

    if (verifyAllBtn) {
      verifyAllBtn.addEventListener("click", function () {
        setButtonLoading(verifyAllBtn, "启动中…");
        fetch("/api/v1/admin/maintenance/verify-all", {
          method: "POST",
          credentials: "same-origin"
        })
          .then(function (r) {
            return r.json().catch(function () { return {}; }).then(function (data) {
              if (!r.ok) throw new Error(data.error || "启动全部体检失败");
              return data;
            });
          })
          .then(function (res) {
            var parts = [];
            if (res.started > 0) parts.push("已启动 " + res.started + " 个");
            if (res.queued > 0) parts.push("已排队 " + res.queued + " 个");
            if (res.skipped > 0) parts.push("已跳过 " + res.skipped + " 个忙碌空间");
            showToast(parts.length > 0 ? ("全部体检：" + parts.join("，")) : "当前没有可体检的空闲空间", { type: "info" });
            if ((res.started || 0) + (res.queued || 0) > 0) {
              hadActive = true;
            }
            refreshState();
          })
          .catch(function (err) {
            showToast(err && err.message ? err.message : "启动全部体检失败", { type: "error" });
          })
          .finally(function () {
            resetButtonLoading(verifyAllBtn);
          });
      });
    }

    if (pollRetryBtn) {
      pollRetryBtn.addEventListener("click", function () {
        pollFailures = 0;
        clearPollErr();
        refreshState();
      });
    }

    root.addEventListener("click", function (ev) {
      var quickBtn = ev.target.closest("[data-maint-quick-verify]");
      if (quickBtn && !quickBtn.disabled) {
        startTaskRequest({
          user_id: quickBtn.getAttribute("data-maint-quick-verify"),
          task_type: "verify",
          deep_blob_hash: false
        }, quickBtn);
        return;
      }
      var openBtn = ev.target.closest("[data-maint-open-modal]");
      if (openBtn && !openBtn.disabled) {
        openMaintModal(openBtn.getAttribute("data-maint-open-modal"), openBtn.getAttribute("data-maint-username"));
        return;
      }
      var cancelBtn = ev.target.closest("[data-maint-cancel]");
      if (cancelBtn && !cancelBtn.disabled) {
        var taskID = cancelBtn.getAttribute("data-maint-cancel");
        setButtonLoading(cancelBtn, "取消中…");
        fetch("/api/v1/admin/maintenance/tasks/" + encodeURIComponent(taskID) + "/cancel", {
          method: "POST",
          credentials: "same-origin"
        })
          .then(function (r) {
            return r.json().catch(function () { return {}; }).then(function (data) {
              if (!r.ok) throw new Error(data.error || "取消任务失败");
              return data;
            });
          })
          .then(function () {
            showToast("已请求取消，任务将在安全点停止", { type: "info" });
            refreshState();
          })
          .catch(function (err) {
            resetButtonLoading(cancelBtn);
            showToast(err && err.message ? err.message : "取消任务失败", { type: "error" });
          });
        return;
      }
      var applyBtn = ev.target.closest("[data-maint-apply]");
      if (applyBtn && !applyBtn.disabled) {
        var tType = applyBtn.getAttribute("data-maint-apply");
        var uid = applyBtn.getAttribute("data-user-id");
        var uname = applyBtn.getAttribute("data-username") || uid;
        if (tType === "cleanup") {
          var g = parseInt(applyBtn.getAttribute("data-grace") || "24", 10);
          yungeConfirm({
            title: "确认清理冗余文件？",
            message: "将按宽限期 " + g + " 小时清理「" + uname + "」的未引用媒体与过期临时缓存。执行期间该用户会短暂进入维护状态，最终清理结果以独占扫描为准。",
            confirmText: "确认清理",
            danger: true
          }).then(function (ok) {
            if (!ok) return;
            startTaskRequest({ user_id: uid, task_type: "cleanup", dry_run: false, grace_hours: g }, applyBtn);
          });
        } else if (tType === "pack_cold") {
          var d = parseInt(applyBtn.getAttribute("data-days") || "90", 10);
          yungeConfirm({
            title: "确认冷归档？",
            message: "将按年限阈值 " + d + " 天把「" + uname + "」符合条件的热归档文章压缩至冷归档包。执行期间该用户会短暂进入维护状态。",
            confirmText: "确认冷归档",
            danger: true
          }).then(function (ok) {
            if (!ok) return;
            startTaskRequest({ user_id: uid, task_type: "pack_cold", dry_run: false, older_days: d }, applyBtn);
          });
        }
      }
    });

    document.addEventListener("visibilitychange", function () {
      if (document.hidden) {
        stopPolling();
      } else if (root.getAttribute("data-has-active") === "1") {
        refreshState();
      }
    });

    if (hadActive) {
      schedulePoll();
    }
  }
})();
