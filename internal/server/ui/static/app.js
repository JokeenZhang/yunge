(function () {
  "use strict";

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
      var pctEl = document.querySelector('[data-host-pct="' + h.host + '"]');
      if (pctEl) {
        pctEl.textContent = String(h.percent_done || 0) + "%";
      }
      var barEl = document.querySelector('[data-host-bar="' + h.host + '"]');
      if (barEl) {
        barEl.style.width = String(h.percent_done || 0) + "%";
        if ((h.active_count || 0) === 0) {
          barEl.classList.add("done");
        } else {
          barEl.classList.remove("done");
        }
      }
      var statsEl = document.querySelector('[data-host-stats="' + h.host + '"]');
      if (statsEl) {
        var parts = ["完成 " + (h.done || 0), "排队 " + (h.queued || 0)];
        if (h.running > 0) parts.push("执行中 " + h.running);
        if (h.retrying > 0) parts.push("重试 " + h.retrying);
        if (h.dead_letter > 0) parts.push("死信 " + h.dead_letter);
        if (h.canceled > 0) parts.push("已取消 " + h.canceled);
        statsEl.textContent = parts.join(" · ");
      }
      var curEl = document.querySelector('[data-host-current="' + h.host + '"]');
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

  function setupQueueAutoRefresh() {
    var badge = document.getElementById("sidebar-job-count");
    if (!badge) {
      return;
    }
    var initial = parseInt(badge.textContent || "0", 10);
    if (!initial || initial <= 0) {
      return;
    }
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
      var pending = 0;
      boxes.forEach(function (cb) {
        if (cb.checked) {
          count += 1;
          pending += parseInt(cb.getAttribute("data-pending") || "0", 10);
        }
      });
      summary.textContent = "已选 " + count + " 个前缀（约 " + pending + " 篇待抓）";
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
    var forms = document.querySelectorAll('form[action="/discover"], form[action="/capture"]');
    forms.forEach(function (form) {
      form.addEventListener("submit", function (ev) {
        var btn = form.querySelector('button[type="submit"]');
        if (!btn) {
          return;
        }
        if (btn.disabled) {
          ev.preventDefault();
          return;
        }
        if (!btn.dataset.origText) {
          btn.dataset.origText = btn.textContent;
        }
        btn.disabled = true;
        btn.textContent = form.getAttribute("action") === "/discover" ? "探测中…" : "处理中…";
      });
    });
    window.addEventListener("pageshow", function () {
      forms.forEach(function (form) {
        var btn = form.querySelector('button[type="submit"]');
        if (btn && btn.dataset.origText) {
          btn.disabled = false;
          btn.textContent = btn.dataset.origText;
        }
      });
    });
  }

  document.addEventListener("DOMContentLoaded", function () {
    setupModeSwitch();
    setupLightbox();
    setupQueueAutoRefresh();
    setupPrefixSelection();
    setupFormSubmitLoading();
  });
})();
