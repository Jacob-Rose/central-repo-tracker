// Live updates: the server pushes "changed" over SSE; we re-fetch the current
// page and swap <main>. No framework, no build step.
(function () {
  "use strict";

  // Confirm dangerous forms.
  document.addEventListener("submit", function (e) {
    var msg = e.target.getAttribute("data-confirm");
    if (msg && !window.confirm(msg)) e.preventDefault();
  });

  // --- Commit graph (repo page) ---

  // List or timeline layout, remembered per browser.
  function savedMode() {
    try { return localStorage.getItem("graphMode") || "list"; } catch (e) { return "list"; }
  }
  function applyGraphMode(mode, scrollToNewest) {
    var card = document.getElementById("graph-card");
    if (!card) return;
    card.dataset.mode = mode;
    card.querySelectorAll("[data-graph-mode]").forEach(function (b) {
      b.setAttribute("aria-pressed", String(b.dataset.graphMode === mode));
    });
    var h = document.getElementById("graph-h");
    if (h && mode === "timeline" && scrollToNewest) h.scrollLeft = h.scrollWidth;
  }
  document.addEventListener("click", function (e) {
    var b = e.target.closest && e.target.closest("[data-graph-mode]");
    if (!b) return;
    try { localStorage.setItem("graphMode", b.dataset.graphMode); } catch (err) { /* not remembered */ }
    applyGraphMode(b.dataset.graphMode, true);
  });

  // Hover (or focus) a point for its details.
  var tip = null;
  function showTip(el, x, y) {
    if (!tip) {
      tip = document.createElement("div");
      tip.className = "graph-tip";
      tip.setAttribute("role", "tooltip");
      document.body.appendChild(tip);
    }
    tip.textContent = el.getAttribute("data-tip");
    tip.hidden = false;
    var w = tip.offsetWidth, h = tip.offsetHeight;
    var left = Math.min(x + 14, window.innerWidth - w - 8);
    var top = y + 14 + h > window.innerHeight ? y - h - 10 : y + 14;
    tip.style.left = Math.max(8, left) + "px";
    tip.style.top = Math.max(8, top) + "px";
  }
  function hideTip() { if (tip) tip.hidden = true; }
  function tipTarget(e) { return e.target.closest ? e.target.closest("[data-tip]") : null; }
  // Hover is for mice and pens; a finger taps instead (below), and its
  // pointerout on lifting would hide the tip at once.
  function hovers(e) { return e.pointerType !== "touch"; }
  document.addEventListener("pointerover", function (e) {
    var el = tipTarget(e);
    if (el && hovers(e)) showTip(el, e.clientX, e.clientY);
  });
  document.addEventListener("pointermove", function (e) {
    var el = tipTarget(e);
    if (el && hovers(e) && tip && !tip.hidden) showTip(el, e.clientX, e.clientY);
  });
  document.addEventListener("pointerout", function (e) {
    if (tipTarget(e) && hovers(e)) hideTip();
  });

  // Tap a point to show its details; tap anywhere else to hide them. Points
  // are small for a finger, so a tap near one counts.
  var lastPointer = "mouse";
  document.addEventListener("pointerdown", function (e) { lastPointer = e.pointerType; }, true);
  function nearestPoint(e) {
    var svg = e.target.closest && e.target.closest("svg.graph-svg");
    if (!svg) return null;
    var best = null, bestD = 22 * 22;
    svg.querySelectorAll("[data-tip]").forEach(function (c) {
      var r = c.getBoundingClientRect(), dx = r.x + r.width / 2 - e.clientX, dy = r.y + r.height / 2 - e.clientY;
      if (dx * dx + dy * dy < bestD) { bestD = dx * dx + dy * dy; best = c; }
    });
    return best;
  }
  document.addEventListener("click", function (e) {
    if (lastPointer !== "touch") return;
    var el = tipTarget(e) || nearestPoint(e);
    if (!el) { hideTip(); return; }
    if (tip && !tip.hidden && tip.dataset.for === el.getAttribute("data-tip")) { hideTip(); return; } // second tap closes
    var r = el.getBoundingClientRect();
    showTip(el, r.x + r.width / 2, r.y + r.height / 2);
    tip.dataset.for = el.getAttribute("data-tip");
  });
  document.addEventListener("focusin", function (e) {
    if (!e.target.getAttribute || !e.target.getAttribute("data-tip")) return;
    var r = e.target.getBoundingClientRect();
    showTip(e.target, r.right, r.bottom);
  });
  document.addEventListener("focusout", hideTip);
  window.addEventListener("scroll", hideTip, true);

  // Working or idle: ages between renders without waiting for new data.
  function age(s) {
    if (s < 60) return "just now";
    if (s < 3600) return Math.floor(s / 60) + "m";
    if (s < 48 * 3600) return Math.floor(s / 3600) + "h";
    if (s < 60 * 86400) return Math.floor(s / 86400) + "d";
    return Math.floor(s / 86400 / 30) + "mo";
  }
  function tickActivity() {
    var card = document.getElementById("graph-card");
    if (!card) return;
    var activeFor = +card.dataset.activeFor || 600, now = Date.now() / 1000;
    card.querySelectorAll("[data-act-at]").forEach(function (el) {
      var at = +el.getAttribute("data-act-at"), working = at > 0 && now - at < activeFor;
      el.classList.toggle("is-working", working);
      el.classList.toggle("is-idle", !working);
      var act = el.querySelector(".act");
      if (act) act.textContent = working ? "working" : "idle " + (at ? age(now - at) : "never");
    });
  }
  applyGraphMode(savedMode(), true);
  setInterval(tickActivity, 30000);

  if (!document.body.dataset.live || !window.EventSource) return;
  var dot = document.getElementById("live");
  var pending = null, busy = false;

  function userIsEditing() {
    var a = document.activeElement;
    return a && (a.tagName === "INPUT" || a.tagName === "TEXTAREA" || a.tagName === "SELECT");
  }

  function openDetails() {
    var open = [];
    document.querySelectorAll("main details[open]").forEach(function (d, i) { open.push(i); });
    return open;
  }

  function refresh() {
    if (busy || userIsEditing()) { schedule(2000); return; }
    busy = true;
    var keep = openDetails();
    fetch(location.href, { headers: { "X-Live": "1" }, credentials: "same-origin" })
      .then(function (r) { return r.ok ? r.text() : null; })
      .then(function (html) {
        if (!html) return;
        var doc = new DOMParser().parseFromString(html, "text/html");
        var next = doc.getElementById("main");
        if (!next) return;
        var g = document.getElementById("graph"), top = g ? g.scrollTop : 0;
        var gh = document.getElementById("graph-h");
        var fromRight = gh ? gh.scrollWidth - gh.clientWidth - gh.scrollLeft : 0;
        document.getElementById("main").innerHTML = next.innerHTML;
        hideTip();
        if (top && (g = document.getElementById("graph"))) g.scrollTop = top;
        applyGraphMode(savedMode(), false);
        if ((gh = document.getElementById("graph-h"))) gh.scrollLeft = gh.scrollWidth - gh.clientWidth - fromRight;
        tickActivity();
        var ds = document.querySelectorAll("main details");
        keep.forEach(function (i) { if (ds[i]) ds[i].open = true; });
      })
      .finally(function () { busy = false; });
  }

  function schedule(ms) {
    clearTimeout(pending);
    pending = setTimeout(refresh, ms);
  }

  var es = new EventSource("/ui/events");
  es.onopen = function () { dot && dot.classList.add("on"); };
  es.onerror = function () { dot && dot.classList.remove("on"); };
  es.onmessage = function () { schedule(400); };
})();
