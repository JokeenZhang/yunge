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

  function setupQueueAutoRefresh() {
    var badge = document.getElementById("sidebar-job-count");
    if (!badge) {
      return;
    }
    var initial = parseInt(badge.textContent || "0", 10);
    if (!initial || initial <= 0) {
      return;
    }
    var timer = setInterval(function () {
      fetch("/api/v1/jobs?status=running", { credentials: "same-origin" })
        .then(function (r) { return r.ok ? r.json() : null; })
        .then(function (running) {
          return fetch("/api/v1/jobs?status=queued", { credentials: "same-origin" })
            .then(function (r) { return r.ok ? r.json() : null; })
            .then(function (queued) {
              var rc = running && running.items ? running.items.length : 0;
              var qc = queued && queued.items ? queued.items.length : 0;
              var total = rc + qc;
              badge.textContent = String(total);
              if (total === 0) {
                clearInterval(timer);
                if (location.pathname === "/" || location.pathname === "/jobs") {
                  location.reload();
                }
              }
            });
        })
        .catch(function () {});
    }, 2000);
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

  document.addEventListener("DOMContentLoaded", function () {
    setupModeSwitch();
    setupLightbox();
    setupQueueAutoRefresh();
    setupPrefixSelection();
  });
})();
