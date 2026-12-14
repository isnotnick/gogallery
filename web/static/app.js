// Keyboard navigation between items in the viewer: ← → to step, Esc to go back.
(function () {
  "use strict";
  var bar = document.getElementById("viewbar");
  if (!bar) return;
  document.addEventListener("keydown", function (e) {
    if (e.defaultPrevented || e.altKey || e.ctrlKey || e.metaKey) return;
    var t = e.target;
    if (t && (t.tagName === "INPUT" || t.tagName === "SELECT" || t.tagName === "TEXTAREA")) return;
    // The video player uses the arrow keys for seeking.
    if (document.getElementById("player") && (e.key === "ArrowLeft" || e.key === "ArrowRight")) {
      if (!e.shiftKey) return;
    }
    var go = null;
    if (e.key === "ArrowLeft" || e.key === "PageUp") go = bar.dataset.prev;
    else if (e.key === "ArrowRight" || e.key === "PageDown") go = bar.dataset.next;
    else if (e.key === "Escape" && !document.fullscreenElement) go = bar.dataset.back;
    if (go) {
      e.preventDefault();
      location.href = go;
    }
  });
})();
