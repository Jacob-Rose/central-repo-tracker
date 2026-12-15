// Open-in-file-manager buttons, and a quiet refresh every 30 s while the tab
// is visible (the agent rescans at most every 5 s however often it's asked).
document.addEventListener("click", async (e) => {
  const b = e.target.closest("button.open");
  if (!b) return;
  const body = new URLSearchParams({ key: b.dataset.key });
  await fetch("/open", { method: "POST", body });
});
setInterval(async () => {
  if (document.hidden || document.querySelector("details[open]") || document.activeElement?.name === "q") return;
  const r = await fetch(location.href, { credentials: "same-origin" });
  if (!r.ok) return;
  const doc = new DOMParser().parseFromString(await r.text(), "text/html");
  const fresh = doc.getElementById("main");
  if (fresh) document.getElementById("main").replaceWith(fresh);
  const hdr = doc.querySelector("header.top");
  if (hdr) document.querySelector("header.top").replaceWith(hdr);
}, 30000);
