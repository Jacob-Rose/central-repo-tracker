// Live updates: the server pushes "changed" over SSE; we re-fetch the current
// page and swap <main>. No framework, no build step.
(function () {
  "use strict";

  // Confirm dangerous forms.
  document.addEventListener("submit", function (e) {
    var msg = e.target.getAttribute("data-confirm");
    if (msg && !window.confirm(msg)) e.preventDefault();
  });

  // Controls that apply as soon as they change (dashboard sort, whose work to show).
  document.addEventListener("change", function (e) {
    if (e.target.matches && e.target.matches("[data-autosubmit]") && e.target.form) e.target.form.submit();
  });

  // --- Commit graph (repo page) ---

  // List or timeline layout, remembered per browser.
  function savedMode() {
    try { return localStorage.getItem("graphMode") || "timeline"; } catch (e) { return "timeline"; }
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

  // The agents page's graphs start at their newest end; a refresh keeps
  // where each was scrolled to, as the distance from it.
  function miniScroll(set) {
    return Array.prototype.map.call(document.querySelectorAll(".graph-mini"), function (card) {
      var h = card.querySelector(".graph-h"), link = card.querySelector("h2 a").href;
      if (!h) return null;
      if (set) h.scrollLeft = h.scrollWidth - h.clientWidth - (set[link] || 0);
      return [link, h.scrollWidth - h.clientWidth - h.scrollLeft];
    }).reduce(function (m, x) { if (x) m[x[0]] = x[1]; return m; }, {});
  }

  // Hover (or focus) a point for its details.
  var tip = null, tipTimer = null;
  function showTip(el, x, y) {
    if (!tip) {
      tip = document.createElement("div");
      tip.className = "graph-tip";
      tip.setAttribute("role", "tooltip");
      document.body.appendChild(tip);
    }
    clearTimeout(tipTimer);
    var text = el.getAttribute("data-tip"), list = el.classList.contains("folded");
    if (list && !tip.hidden && tip.textContent === text) return; // stays put, to be moved into
    tip.textContent = text;
    tip.classList.toggle("list", list);
    tip.hidden = false;
    tip.scrollTop = 0;
    var w = tip.offsetWidth, h = tip.offsetHeight;
    var left = Math.min(x + 14, window.innerWidth - w - 8);
    var top = y + 14 + h > window.innerHeight ? y - h - 10 : y + 14;
    tip.style.left = Math.max(8, left) + "px";
    tip.style.top = Math.max(8, top) + "px";
  }
  function hideTip() { clearTimeout(tipTimer); if (tip) tip.hidden = true; }
  // A list of commits lingers so the pointer can reach it.
  function leaveTip() {
    if (!tip || !tip.classList.contains("list")) { hideTip(); return; }
    clearTimeout(tipTimer);
    tipTimer = setTimeout(hideTip, 250);
  }
  function inTip(e) { return !!tip && tip.contains(e.target); }
  // The point itself, or the point a description or badge belongs to.
  function tipTarget(e) {
    var el = e.target.closest ? e.target.closest("[data-tip], [data-tip-of]") : null;
    if (!el || el.hasAttribute("data-tip")) return el;
    var card = el.closest(".graph-card");
    return card && card.querySelector('circle[data-row="' + CSS.escape(el.getAttribute("data-tip-of")) + '"]');
  }
  // Hover is for mice and pens; a finger taps instead (below), and its
  // pointerout on lifting would hide the tip at once.
  function hovers(e) { return e.pointerType !== "touch"; }
  document.addEventListener("pointerover", function (e) {
    if (inTip(e)) { clearTimeout(tipTimer); return; }
    var el = tipTarget(e);
    if (el && hovers(e)) showTip(el, e.clientX, e.clientY);
  });
  document.addEventListener("pointermove", function (e) {
    var el = tipTarget(e);
    if (el && hovers(e) && tip && !tip.hidden) showTip(el, e.clientX, e.clientY);
  });
  document.addEventListener("pointerout", function (e) {
    if ((inTip(e) || tipTarget(e)) && hovers(e)) leaveTip();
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
    if (lastPointer !== "touch" || inTip(e)) return;
    var el = tipTarget(e) || nearestPoint(e);
    if (!el) { hideTip(); return; }
    if (tip && !tip.hidden && tip.dataset.for === el.getAttribute("data-tip")) { hideTip(); return; } // second tap closes
    var r = (e.target.closest("[data-tip-of]") || el).getBoundingClientRect();
    showTip(el, r.x + r.width / 2, r.y + r.height / 2);
    tip.dataset.for = el.getAttribute("data-tip");
  });
  document.addEventListener("focusin", function (e) {
    if (!e.target.getAttribute || !e.target.getAttribute("data-tip")) return;
    var r = e.target.getBoundingClientRect();
    showTip(e.target, r.right, r.bottom);
  });
  document.addEventListener("focusout", hideTip);
  window.addEventListener("scroll", function (e) { if (!inTip(e)) hideTip(); }, true);

  // Working or idle: ages between renders without waiting for new data.
  function age(s) {
    if (s < 60) return "just now";
    if (s < 3600) return Math.floor(s / 60) + "m";
    if (s < 48 * 3600) return Math.floor(s / 3600) + "h";
    if (s < 60 * 86400) return Math.floor(s / 86400) + "d";
    return Math.floor(s / 86400 / 30) + "mo";
  }
  function tickActivity() {
    var card = document.querySelector("[data-active-for]");
    if (!card) return;
    var activeFor = +card.dataset.activeFor || 600, now = Date.now() / 1000;
    document.querySelectorAll("[data-active-for] [data-act-at]").forEach(function (el) {
      var at = +el.getAttribute("data-act-at"), working = at > 0 && now - at < activeFor;
      el.classList.toggle("is-working", working);
      el.classList.toggle("is-idle", !working);
      var act = el.querySelector(".act");
      if (act) act.textContent = working ? "working" : "idle " + (at ? age(now - at) : "never");
    });
  }
  // Older history loads as the graph is scrolled to its old end (the left
  // of the timeline, the bottom of the list): the card is fetched again with
  // more rows and swapped in, keeping the view where it was.
  var loadingMore = false;
  function graphAnchors() {
    var v = document.getElementById("graph"), h = document.getElementById("graph-h");
    return { top: v ? v.scrollTop : 0, fromRight: h ? h.scrollWidth - h.clientWidth - h.scrollLeft : 0 };
  }
  function restoreAnchors(a) {
    var v = document.getElementById("graph"), h = document.getElementById("graph-h");
    if (v) v.scrollTop = a.top;
    if (h) h.scrollLeft = h.scrollWidth - h.clientWidth - a.fromRight;
  }
  function nearOldEnd() {
    var card = document.getElementById("graph-card");
    if (!card || !card.dataset.moreUrl) return false;
    if (card.dataset.mode === "timeline") {
      var h = document.getElementById("graph-h");
      return h && h.scrollLeft < 160;
    }
    var v = document.getElementById("graph");
    return v && v.scrollTop + v.clientHeight > v.scrollHeight - 160;
  }
  function loadMore() {
    var card = document.getElementById("graph-card");
    if (loadingMore || !card || !card.dataset.moreUrl) return;
    loadCard(card.dataset.moreUrl, false);
  }
  // Fetches the card and swaps it in; toNewest: showing its newest end.
  var cardLoads = 0;
  function loadCard(url, toNewest) {
    var n = ++cardLoads;
    loadingMore = true;
    fetch(url, { credentials: "same-origin" })
      .then(function (r) { return r.ok ? r.text() : null; })
      .then(function (html) {
        var cur = document.getElementById("graph-card");
        if (!html || !cur || n !== cardLoads) return; // or overtaken by a later one
        var next = new DOMParser().parseFromString(html, "text/html").getElementById("graph-card");
        if (!next) return;
        var a = graphAnchors();
        hideTip();
        cur.replaceWith(next);
        applyGraphMode(savedMode(), toNewest);
        if (!toNewest) restoreAnchors(a);
        tickActivity();
      })
      .finally(function () {
        if (n !== cardLoads) return;
        loadingMore = false;
        if (nearOldEnd()) setTimeout(loadMore, 100); // still at the end (a short graph)
      });
  }
  // Squashed or every commit: drawn by the server, which reads the choice
  // from a cookie, so scrolling back and live refreshes keep it.
  document.addEventListener("click", function (e) {
    var b = e.target.closest && e.target.closest("[data-graph-squash]");
    var card = document.getElementById("graph-card");
    if (!b || !card) return;
    var on = b.getAttribute("aria-pressed") !== "true";
    document.cookie = "graphSquash=" + (on ? "1" : "0") + "; path=/; max-age=31536000; samesite=lax";
    b.setAttribute("aria-pressed", String(on));
    loadCard(card.dataset.url, true);
  });
  document.addEventListener("scroll", function (e) {
    var id = e.target && e.target.id;
    if ((id === "graph" || id === "graph-h") && nearOldEnd()) loadMore();
  }, true);
  // The live refresh asks for as many rows as are loaded.
  function liveURL() {
    var card = document.getElementById("graph-card");
    if (!card || !card.dataset.rows) return location.href;
    var u = new URL(location.href);
    u.searchParams.set("graph_rows", card.dataset.rows);
    return u.toString();
  }

  applyGraphMode(savedMode(), true);
  miniScroll({});
  if (nearOldEnd()) loadMore();
  setInterval(tickActivity, 30000);

  if (!document.body.dataset.live || !window.EventSource) return;
  var dot = document.getElementById("live");
  var pending = null, busy = false;

  function userIsEditing() {
    var a = document.activeElement;
    if (a && (a.tagName === "INPUT" || a.tagName === "TEXTAREA" || a.tagName === "SELECT")) return true;
    // Choices made but not saved yet.
    return Array.prototype.some.call(document.querySelectorAll("form[data-keep] option"), function (o) {
      return o.selected !== o.defaultSelected;
    });
  }

  function openDetails() {
    var open = [];
    document.querySelectorAll("main details[open]").forEach(function (d, i) { open.push(i); });
    return open;
  }

  function refresh() {
    var reading = tip && !tip.hidden && tip.classList.contains("list");
    if (busy || reading || userIsEditing()) { schedule(2000); return; }
    busy = true;
    var keep = openDetails();
    fetch(liveURL(), { headers: { "X-Live": "1" }, credentials: "same-origin" })
      .then(function (r) { return r.ok ? r.text() : null; })
      .then(function (html) {
        if (!html) return;
        var doc = new DOMParser().parseFromString(html, "text/html");
        var next = doc.getElementById("main");
        if (!next) return;
        var g = document.getElementById("graph"), top = g ? g.scrollTop : 0;
        var gh = document.getElementById("graph-h");
        var fromRight = gh ? gh.scrollWidth - gh.clientWidth - gh.scrollLeft : 0;
        var minis = miniScroll();
        document.getElementById("main").innerHTML = next.innerHTML;
        miniScroll(minis);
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
