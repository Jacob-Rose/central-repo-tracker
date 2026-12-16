// Live updates: the server pushes "changed" over SSE; we re-fetch the current
// page and swap <main>. No framework, no build step.
(function () {
  "use strict";

  // Confirm dangerous forms.
  document.addEventListener("submit", function (e) {
    var msg = e.target.getAttribute("data-confirm");
    if (msg && !window.confirm(msg)) e.preventDefault();
  });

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
        document.getElementById("main").innerHTML = next.innerHTML;
        if (top && (g = document.getElementById("graph"))) g.scrollTop = top;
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
