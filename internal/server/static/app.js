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

  // Hover (or focus) a point for its details; click it to pin them, in full,
  // until a click elsewhere. pinned is the data-row of the pinned point: the
  // point itself is replaced by live refreshes.
  var tip = null, tipTimer = null, tipFor = null, pinned = null;
  function showTip(el, x, y) {
    if (!tip) {
      tip = document.createElement("div");
      tip.className = "graph-tip";
      tip.setAttribute("role", "tooltip");
      document.body.appendChild(tip);
    }
    clearTimeout(tipTimer);
    var text = el.getAttribute("data-tip"), list = el.classList.contains("folded");
    if (list && !pinned && !tip.hidden && tip.textContent === text) return; // stays put, to be moved into
    tipFor = el;
    tip.textContent = text;
    tip.classList.toggle("list", list);
    tip.classList.toggle("pinned", !!pinned);
    tip.hidden = false;
    tip.style.left = tip.style.top = "0"; // measured with the whole window's room
    tip.style.maxHeight = "";
    tip.scrollTop = 0;
    var w = tip.offsetWidth, h = tip.offsetHeight;
    var left = Math.min(x + 14, window.innerWidth - w - 8);
    var top = y + 14 + h > window.innerHeight ? y - h - 10 : y + 14;
    tip.style.left = Math.max(8, left) + "px";
    tip.style.top = Math.max(8, top) + "px";
  }
  function hideTip() { clearTimeout(tipTimer); if (tip && !pinned) tip.hidden = true; }
  function pinTip(el, x, y) {
    var shown = tip && !tip.hidden && !pinned && tipFor.getAttribute("data-row") === el.getAttribute("data-row");
    pinned = el.getAttribute("data-row");
    if (shown) growTip(); else showTip(el, x, y);
    markPinned();
  }
  // Pins what is already shown where it is: only taller, each way there is
  // more to see, so the line being read doesn't move.
  function growTip() {
    var r = tip.getBoundingClientRect(), above = tip.scrollTop, below = tip.scrollHeight - tip.clientHeight - above;
    var up = Math.max(0, Math.min(above, r.top - 8));
    var down = Math.max(0, Math.min(below, window.innerHeight - 8 - r.bottom));
    tip.classList.add("pinned");
    tip.style.top = r.top - up + "px";
    tip.style.maxHeight = Math.ceil(r.height + up + down) + "px";
    tip.scrollTop = above - up;
  }
  function closeTip() { pinned = null; hideTip(); markPinned(); }
  // Rings the pinned point, again after the graph is redrawn.
  function markPinned() {
    document.querySelectorAll("circle[data-row]").forEach(function (c) {
      c.classList.toggle("pinned", c.getAttribute("data-row") === pinned);
    });
  }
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
    return pointOf(el, el.getAttribute("data-tip-of"));
  }
  function pointOf(el, row) {
    var card = el.closest(".graph-card");
    return card && card.querySelector('circle[data-row="' + CSS.escape(row) + '"]');
  }
  // The point of the list row clicked, unless its text was being selected.
  function rowPoint(e) {
    var li = e.target.closest && e.target.closest(".graph-rows li[data-pin-of]");
    if (!li || !window.getSelection().isCollapsed) return null;
    return pointOf(li, li.getAttribute("data-pin-of"));
  }
  // Hover is for mice and pens; a finger taps instead (below), and its
  // pointerout on lifting would hide the tip at once.
  function hovers(e) { return e.pointerType !== "touch"; }
  document.addEventListener("pointerover", function (e) {
    if (inTip(e)) { clearTimeout(tipTimer); return; }
    var el = tipTarget(e);
    if (el && !pinned && hovers(e)) showTip(el, e.clientX, e.clientY);
  });
  document.addEventListener("pointermove", function (e) {
    var el = tipTarget(e);
    if (el && !pinned && hovers(e) && tip && !tip.hidden) showTip(el, e.clientX, e.clientY);
  });
  document.addEventListener("pointerout", function (e) {
    if ((inTip(e) || tipTarget(e)) && hovers(e)) leaveTip();
  });

  // Click or tap a point to pin its details; again, or anywhere else, to
  // close them. Points are small for a finger, so a tap near one counts.
  var lastPointer = "mouse", downInTip = false;
  document.addEventListener("pointerdown", function (e) { lastPointer = e.pointerType; downInTip = inTip(e); }, true);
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
    if (downInTip) { // reading or selecting in it, even if the drag ended outside
      if (!pinned && tip && !tip.hidden) pinTip(tipFor);
      return;
    }
    var el = tipTarget(e) || rowPoint(e) || (lastPointer === "touch" ? nearestPoint(e) : null);
    if (!el || pinned === el.getAttribute("data-row")) { closeTip(); return; }
    if (lastPointer !== "touch" && e.detail) { pinTip(el, e.clientX, e.clientY); return; }
    var r = (e.target.closest("[data-tip-of]") || el).getBoundingClientRect();
    pinTip(el, r.x + r.width / 2, r.y + r.height / 2);
  });
  document.addEventListener("keydown", function (e) {
    if (e.key === "Escape") { closeTip(); return; }
    var el = e.target;
    if (e.key !== "Enter" && e.key !== " " || !el.matches || !el.matches("circle[data-tip]")) return;
    e.preventDefault(); // Space would scroll
    if (pinned === el.getAttribute("data-row")) { closeTip(); return; }
    var r = el.getBoundingClientRect();
    pinTip(el, r.right, r.bottom);
  });
  document.addEventListener("focusin", function (e) {
    if (pinned || !e.target.getAttribute || !e.target.getAttribute("data-tip")) return;
    if (tip && !tip.hidden && tipFor === e.target) return; // hovered, and now pressed
    var r = e.target.getBoundingClientRect();
    showTip(e.target, r.right, r.bottom);
  });
  document.addEventListener("focusout", function (e) {
    if (tipFor === e.target && !downInTip) hideTip();
  });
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
        markPinned();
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

  // --- Sections that open ---

  // A "?" closes on a click elsewhere, or Escape.
  function closeHelp(except) {
    document.querySelectorAll("details.help[open]").forEach(function (d) { if (d !== except) d.open = false; });
  }
  document.addEventListener("click", function (e) { closeHelp(e.target.closest && e.target.closest("details.help")); });
  document.addEventListener("keydown", function (e) { if (e.key === "Escape") closeHelp(null); });

  // Names each <details> of the page, the same after a live refresh even if
  // others came or went.
  function eachDetails(f) {
    var seen = {};
    document.querySelectorAll("main details").forEach(function (d) {
      var sum = d.querySelector("summary");
      var k = d.dataset.key || d.id || (sum ? sum.textContent.replace(/[\d\s]+/g, " ") : "");
      seen[k] = (seen[k] || 0) + 1;
      f(d, k + "#" + seen[k]);
    });
  }
  // As the server sent them, to tell which the viewer opened or closed.
  function markDetails() {
    eachDetails(function (d) { if (d.wasOpen === undefined) d.wasOpen = d.open; });
  }
  function toggledDetails() {
    var m = { open: {}, focus: null }, a = document.activeElement;
    eachDetails(function (d, k) {
      if (d.open !== d.wasOpen) m.open[k] = d.open;
      if (a && a.tagName === "SUMMARY" && a.parentNode === d) m.focus = k;
    });
    return m;
  }
  function restoreDetails(m) {
    markDetails();
    eachDetails(function (d, k) {
      if (k in m.open) d.open = m.open[k];
      if (k === m.focus) d.querySelector("summary").focus({ preventScroll: true });
    });
  }

  // --- History (repo page) ---

  // Older days load as their link scrolls into view, or is clicked.
  var historyLoading = false, historySeen = null;
  function historyLink() { return document.querySelector("[data-history-more]"); }
  function watchHistory() {
    if (historySeen) historySeen.disconnect();
    var a = historyLink();
    if (!a || !window.IntersectionObserver) return;
    historySeen = new IntersectionObserver(function (es) {
      if (es.some(function (e) { return e.isIntersecting; })) loadHistory();
    }, { rootMargin: "0px 0px 200px 0px" });
    historySeen.observe(a);
  }
  function loadHistory() {
    var a = historyLink();
    if (!a || historyLoading) return;
    historyLoading = true;
    var url = a.dataset.historyMore, ok = false;
    fetch(url, { credentials: "same-origin" })
      .then(function (r) { return r.ok ? r.text() : null; })
      .then(function (html) {
        var next = html && new DOMParser().parseFromString(html, "text/html").getElementById("history-days");
        a = historyLink(); // a live refresh may have replaced it meanwhile
        if (!next || !a || a.dataset.historyMore !== url) return;
        ok = true;
        appendHistory(Array.prototype.slice.call(next.children));
      })
      .catch(function () { /* the link stays, to click */ })
      .finally(function () {
        historyLoading = false;
        if (ok) { markDetails(); watchHistory(); }
      });
  }
  // Puts older days, and the link to those before them if any, in place of
  // the current link.
  function appendHistory(nodes) {
    var box = document.getElementById("history-days"), a = historyLink();
    if (a) a.closest(".history-more").remove();
    nodes.forEach(function (n) { box.appendChild(n); });
  }
  document.addEventListener("click", function (e) {
    var a = e.target.closest && e.target.closest("[data-history-more]");
    if (!a || e.ctrlKey || e.metaKey || e.shiftKey) return;
    e.preventDefault();
    loadHistory();
  });
  // A live refresh brings the newest days only: the loaded older ones stay.
  function olderHistory() {
    var box = document.getElementById("history-days");
    return box ? Array.prototype.slice.call(box.children) : [];
  }
  function keepOlderHistory(had) {
    var box = document.getElementById("history-days"), a = historyLink();
    if (!box || !a) return;
    var before = +box.dataset.before;
    var days = had.filter(function (n) { return n.dataset.day && +n.dataset.day < before; });
    if (!days.length) return;
    appendHistory(days.concat(had.filter(function (n) { return !n.dataset.day; })));
  }

  // On a phone the menu scrolls sideways: show the current page's link.
  var here = document.querySelector("header nav a.on"), nav = here && here.closest("nav");
  if (nav && here.offsetLeft + here.offsetWidth > nav.offsetLeft + nav.clientWidth - 32) {
    nav.scrollLeft = here.offsetLeft - nav.offsetLeft - 32;
  }

  markDetails();
  watchHistory();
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

  function refresh() {
    var reading = tip && !tip.hidden && !pinned && tip.classList.contains("list");
    if (busy || reading || userIsEditing()) { schedule(2000); return; }
    busy = true;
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
        var keep = toggledDetails(), older = olderHistory();
        document.getElementById("main").innerHTML = next.innerHTML;
        miniScroll(minis);
        hideTip();
        markPinned();
        if (top && (g = document.getElementById("graph"))) g.scrollTop = top;
        applyGraphMode(savedMode(), false);
        if ((gh = document.getElementById("graph-h"))) gh.scrollLeft = gh.scrollWidth - gh.clientWidth - fromRight;
        tickActivity();
        keepOlderHistory(older);
        restoreDetails(keep);
        watchHistory();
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
