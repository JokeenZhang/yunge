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

  document.addEventListener("DOMContentLoaded", function () {
    setupModeSwitch();
    setupLightbox();
  });
})();
