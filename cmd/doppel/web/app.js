"use strict";
// No framework and no build step: the page is embedded in the doppel binary.
// All text from the server goes through textContent (see h), never innerHTML:
// file names are chosen by whoever made the files.

const $ = (id) => document.getElementById(id);
const S = { home: "", stores: [], plans: [], runs: [] };
let filter = "all", openSnap = null, drawerRun = null, showAll = false;
const wide = new Set();       // routes showing every snapshot
const fresh = new Set();      // snapshots that just arrived: animate once
const lingering = new Map();  // finished jobs still shown under "now"
const calm = matchMedia("(prefers-reduced-motion: reduce)");

/* ---------- helpers ---------- */

function h(tag, props, ...kids) {
  const svg = tag === "svg" || tag === "path" || tag === "circle" || tag === "text" || tag === "line";
  const el = svg ? document.createElementNS("http://www.w3.org/2000/svg", tag) : document.createElement(tag);
  for (const [k, v] of Object.entries(props || {})) {
    if (v == null || v === false) continue;
    if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
    else if (k === "value") el.value = v;
    else if (k === "style") el.style.cssText = v;
    else el.setAttribute(k, v === true ? "" : v);
  }
  el.append(...kids.flat().filter((x) => x != null && x !== false));
  return el;
}

function bytes(n) {
  if (n == null || n < 0) return "unknown";
  const u = ["B", "KiB", "MiB", "GiB", "TiB"];
  let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return (i === 0 || n >= 100 ? Math.round(n) : n.toFixed(1)) + " " + u[i];
}
const num = (n) => Number(n || 0).toLocaleString();
const plural = (n, one, many) => num(n) + " " + (Number(n) === 1 ? one : many || one + "s");
function dur(s) {
  if (s < 0.0005) return "0 s";
  if (s < 1) return Math.max(1, Math.round(s * 1000)) + " ms";
  if (s < 60) return s.toFixed(1) + " s";
  if (s < 3600) return Math.floor(s / 60) + "m " + Math.round(s % 60) + "s";
  return Math.floor(s / 3600) + "h " + Math.round((s % 3600) / 60) + "m";
}
const ns = (v) => Number(v || 0) / 1e9;
const tidy = (p) => (S.home && (p === S.home || p.startsWith(S.home + "/")) ? "~" + p.slice(S.home.length) : p || "");
const base = (p) => p.replace(/\/+$/, "").split("/").pop() || p;
const parent = (p) => tidy(p.replace(/\/+$/, "").split("/").slice(0, -1).join("/") || "/");
function ago(t) {
  const s = (Date.now() - new Date(t)) / 1000;
  if (s < 45) return "just now";
  if (s < 3600) return plural(Math.max(1, Math.round(s / 60)), "minute") + " ago";
  if (s < 86400) return plural(Math.round(s / 3600), "hour") + " ago";
  if (s < 86400 * 14) return plural(Math.round(s / 86400), "day") + " ago";
  return new Date(t).toLocaleDateString(undefined, { day: "numeric", month: "short", year: "numeric" });
}
const when = (t) => new Date(t).toLocaleString(undefined, { day: "numeric", month: "short", hour: "2-digit", minute: "2-digit" });
const facts = (rows) => h("dl", { class: "facts" }, rows.filter(Boolean).map(([k, v]) => h("div", {}, h("dt", {}, k), h("dd", {}, v))));

async function api(method, url, body) {
  const res = await fetch(url, { method, headers: { "X-Doppel": "1", "Content-Type": "application/json" }, body: body && JSON.stringify(body) });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || "The server answered " + res.status);
  return data;
}
function toast(text) {
  const t = h("div", { class: "toast" }, text);
  $("toasts").append(t);
  setTimeout(() => t.remove(), 5000);
}
const attempt = (p) => p.catch((e) => toast(e.message));

/* ---------- words for jobs ---------- */

const active = (r) => r.status === "running" || r.status === "queued";
function title(r) {
  const s = r.spec, run = active(r), src = tidy(s.source || ""), st = base(s.store);
  switch (s.kind) {
    case "ingest": return (run ? "Backing up " : "Backed up ") + src;
    case "restore": return (run ? "Restoring " : "Restored ") + (s.only ? s.only + " from " : "") + src;
    case "gc": return s.dry_run ? (run ? "Measuring garbage in " : "Measured garbage in ") + st : (run ? "Reclaiming space in " : "Reclaimed space in ") + st;
    case "verify": return (run ? "Verifying " : "Verified ") + st;
    case "forget": return (run ? "Forgetting" : "Forgot") + " a snapshot of " + src;
  }
  return s.kind;
}
function heading(r) { // a job that didn't finish must not read as if it had
  const verb = { ingest: "Backup of ", restore: "Restore of ", gc: "Garbage collection in ", verify: "Verification of ", forget: "Forgetting a snapshot of " }[r.spec.kind];
  return active(r) || r.status === "done" ? title(r) : verb + (r.spec.source ? tidy(r.spec.source) : base(r.spec.store));
}
function outcome(r) {
  const x = r.result || {};
  if (r.status === "queued") return "Waiting for " + base(r.spec.store) + " to be free";
  if (r.status === "running") return phase(r);
  if (r.status === "canceled") return "Stopped";
  if (r.status !== "done") return (r.error || "Failed").replace(" (use -overwrite)", ""); // the form has a checkbox for that
  switch (r.spec.kind) {
    case "ingest": return (x.read ? bytes(x.new_bytes) + " new" : "Nothing changed") + ", " + plural(x.files, "file");
    case "restore": return plural(x.files, "file") + ", " + bytes(x.bytes);
    case "gc": {
      const free = (x.freed_bytes || 0) - (x.copied_bytes || 0);
      return r.spec.dry_run ? bytes(x.garbage_bytes) + " garbage, " + bytes(free) + " worth reclaiming" : bytes(free) + " freed";
    }
    case "verify": return "Every chunk intact, " + plural(x.snapshots, "snapshot") + " restorable";
  }
  return "Done";
}
function phase(r) {
  if (r.spec.kind === "gc") return r.phase === "checkpoint written" ? "Deleting old segments" : "Looking for chunks no snapshot needs";
  if (r.spec.kind === "verify") return "Re-reading and re-hashing every chunk";
  if (r.spec.kind === "restore") return r.phase === "restore started" ? "Writing files" : "Reading the snapshot";
  return { "ingest started": "Opening the store", "index ready": "Scanning folders", "previous snapshot loaded": "Scanning folders",
    "walk done": "Reading changed files", "files read": "Writing the snapshot", "snapshot saved": "Saving the index",
    "checkpoint written": "Finishing" }[r.phase] || "Starting";
}
function mark(status) {
  const paths = { done: "M4 10l4 4 8-9", failed: "M5 5l10 10M15 5L5 15", canceled: "M5 10h10", interrupted: "M5 10h10", running: "M10 3a7 7 0 1 1-7 7", queued: "M10 6v4l3 2" };
  const names = { done: "Done", failed: "Failed", canceled: "Stopped", interrupted: "Interrupted", running: "Running", queued: "Waiting" };
  return h("svg", { class: "mark " + status + (status === "failed" ? " bad" : ""), viewBox: "0 0 20 20", role: "img", "aria-label": names[status] },
    h("path", { d: paths[status] }), status === "queued" && h("circle", { cx: 10, cy: 10, r: 7 }));
}
const runTime = (r) => (r.started ? (new Date(r.finished || Date.now()) - new Date(r.started)) / 1000 : 0);

/* ---------- sections ---------- */

function render() {
  const key = document.activeElement && document.activeElement.dataset ? document.activeElement.dataset.key : null;
  renderHeadline(); renderNow(); renderBackups(); renderStores(); renderActivity();
  if (key && !document.querySelector("dialog[open]")) {
    const el = document.querySelector(`[data-key="${CSS.escape(key)}"]`);
    if (el) el.focus({ preventScroll: true });
  }
}

function renderHeadline() {
  let would = 0, does = 0, n = 0;
  for (const s of S.stores) { would += s.snapshot_bytes; does += s.log_bytes; n += s.snapshots; }
  $("headline").textContent = n ? `${plural(n, "snapshot")} worth ${bytes(would)}, kept in ${bytes(does)}.` : "Backups that store every chunk of data once.";
}

const jobViews = new Map(); // run id -> live view, updated in place so the animation never restarts
function renderNow() {
  const list = S.runs.filter((r) => active(r) || lingering.has(r.id)).reverse();
  for (const [id, v] of jobViews) if (!list.some((r) => r.id === id)) { v.stop(); v.el.remove(); jobViews.delete(id); }
  for (const r of list) {
    if (!jobViews.has(r.id)) { const v = jobView(r); jobViews.set(r.id, v); $("now").append(v.el); }
    jobViews.get(r.id).update(r);
  }
}

function jobView(r) {
  const canvas = h("canvas", { "aria-hidden": "true" });
  const fill = h("i"), track = h("div", { class: "track" }, fill);
  const name = h("h3"), step = h("p", { class: "soft" }), foot = h("div", { class: "job-foot" });
  const stop = h("button", { onclick: () => attempt(api("POST", `/api/runs/${r.id}/cancel`)) }, "Stop");
  const el = h("article", { class: "job" },
    h("div", { class: "job-head" }, name, step, h("div", { class: "actions" }, h("button", { onclick: () => openDrawer(r.id) }, "Details"), stop)),
    canvas, track, foot);
  const stream = chunkStream(canvas, r);
  let last = null, rate = 0;
  return {
    el, stop: stream.stop,
    update(r) {
      name.textContent = heading(r);
      step.textContent = r.status === "running" ? phase(r) : outcome(r);
      step.className = r.status === "failed" ? "bad" : "soft";
      stop.hidden = !active(r) || r.spec.kind === "gc" || r.spec.kind === "forget";
      const p = r.progress, frac = p && p.bytes_total ? p.bytes_done / p.bytes_total : null;
      const reading = r.status === "running" && frac != null && (r.phase === "walk done" || r.phase === "restore started");
      track.classList.toggle("unknown", r.status === "running" && !reading);
      fill.style.width = r.status === "done" ? "100%" : reading ? 100 * frac + "%" : r.status === "running" ? "" : "0";
      if (p && last && p.bytes_done >= last.p.bytes_done) {
        const dt = (performance.now() - last.t) / 1000;
        if (dt > 0.2) {
          const now = (p.bytes_done - last.p.bytes_done) / dt;
          rate = rate ? rate * 0.6 + now * 0.4 : now;
          const d = p.bytes_done - last.p.bytes_done;
          stream.feed(rate, d ? (p.bytes_new - last.p.bytes_new) / d : null); // null: no news, keep the mix
          last = { p, t: performance.now() };
        }
      } else if (p) last = { p, t: performance.now() };
      canvas.hidden = r.status !== "running"; track.hidden = foot.hidden = r.status === "queued" || (r.status !== "running" && !r.progress);
      stream.state(r.status, reading);
      foot.replaceChildren(...jobFacts(r, p, rate));
    },
  };
}
function jobFacts(r, p, rate) {
  const out = [], b = (...x) => h("span", {}, ...x);
  if (r.status === "running" && p) {
    out.push(b(h("b", {}, num(p.files_done)), " of ", plural(p.files_total, "file")), b(h("b", {}, bytes(p.bytes_done)), " of ", bytes(p.bytes_total)), b(h("b", {}, bytes(rate)), " per second"));
    if (rate > 0 && p.bytes_done < p.bytes_total) out.push(b("about ", h("b", {}, dur((p.bytes_total - p.bytes_done) / rate)), " left"));
  }
  if (r.spec.kind === "ingest") {
    const x = r.result, nw = x ? x.new_bytes : p ? p.bytes_new : null, all = x ? x.bytes_read : p ? p.bytes_done : null;
    if (all) out.push(h("span", { class: "key", style: "--c:var(--new)" }, bytes(nw), " new"), h("span", { class: "key", style: "--c:var(--dup)" }, bytes(all - nw), " already stored"));
  }
  return out;
}

function renderBackups() {
  const box = $("backups");
  if (!S.plans.length) {
    box.replaceChildren(h("div", { class: "empty" }, "No backups yet. Pick a folder and where to keep it. The first run reads everything; later runs only open files that changed.",
      h("button", { onclick: () => backupDialog() }, "Back up a folder")));
    return;
  }
  const last = (p) => (p.snapshots.length ? new Date(p.snapshots[p.snapshots.length - 1].time).getTime() : Infinity);
  box.replaceChildren(...[...S.plans].sort((a, b) => last(b) - last(a)).map(route));
}
function route(p) {
  const id = p.source + "\n" + p.store, all = p.snapshots, live = S.runs.find((r) => active(r) && r.spec.kind === "ingest" && r.spec.source === p.source && r.spec.store === p.store);
  const shown = wide.has(id) ? all : all.slice(-8), picked = all.find((s) => openSnap === p.store + s.id);
  const dots = shown.map((s) => {
    const key = p.store + s.id, isNew = fresh.delete(key);
    return h("button", { class: "snap" + (s === all[all.length - 1] ? " latest" : "") + (isNew ? " fresh" : ""), "data-key": key, title: when(s.time),
      "aria-label": "Snapshot from " + when(s.time), "aria-expanded": String(openSnap === key),
      onclick: () => { openSnap = openSnap === key ? null : key; render(); } }, h("i"));
  });
  const wire = h("div", { class: "wire" + (live && live.status === "running" ? " live" : ""), style: wide.has(id) ? "flex-wrap:wrap" : null },
    all.length > shown.length && h("button", { class: "more", onclick: () => { wide.add(id); render(); } }, plural(all.length - shown.length, "earlier one", "earlier")),
    all.length ? dots : h("span", { class: "none" }, live ? "First backup" : "No snapshot yet"));
  const newest = all[all.length - 1];
  return h("article", { class: "route" },
    h("div", { class: "route-main" },
      h("div", { class: "end", title: p.source }, h("b", {}, base(p.source)), h("span", {}, parent(p.source))),
      wire,
      h("div", { class: "end", title: p.store }, h("b", {}, base(p.store)), h("span", {}, newest ? "Backed up " + ago(newest.time) : "Never backed up")),
      h("div", { class: "actions" },
        h("button", { "data-key": "bk" + id, disabled: !!live, onclick: () => attempt(submit({ kind: "ingest", store: p.store, source: p.source })) }, live ? "Backing up" : "Back up now"),
        h("button", { "data-key": "rs" + id, disabled: !all.length, onclick: () => restoreDialog(p, newest) }, "Restore"))),
    picked && snapPanel(p, picked, all[all.indexOf(picked) - 1]));
}
function snapPanel(p, s, before) {
  const diff = before ? s.files - before.files : 0;
  return h("div", { class: "snap-panel" },
    facts([["Taken", when(s.time)], ["Files", num(s.files) + (diff ? ` (${diff > 0 ? "+" : "\u2212"}${num(Math.abs(diff))})` : "")], ["Size", bytes(s.bytes)], ["File list", bytes(s.manifest_bytes)]]),
    h("div", { class: "actions" },
      h("button", { class: "primary", onclick: () => restoreDialog(p, s) }, "Restore"),
      h("button", { onclick: () => confirmDialog("Forget this snapshot?", `You won't be able to restore ${tidy(p.source)} as it was on ${when(s.time)}. Other snapshots aren't affected. Its space comes back when you reclaim space in the store.`, "Forget snapshot",
        () => submit({ kind: "forget", store: p.store, snapshot: s.id })) }, "Forget")));
}

function renderStores() {
  const box = $("stores");
  if (!S.stores.length) { box.replaceChildren(h("p", { class: "empty" }, "A store appears here once you back up into it. If you already made one from the terminal, add it.")); return; }
  const top = Math.max(1, ...S.stores.map((s) => Math.max(s.snapshot_bytes, s.log_bytes)));
  box.replaceChildren(...S.stores.map((s) => {
    const gc = S.runs.find((r) => r.spec.kind === "gc" && r.spec.store === s.path && r.status === "done" && r.result);
    const vf = S.runs.find((r) => r.spec.kind === "verify" && r.spec.store === s.path && (r.status === "done" || r.status === "failed"));
    const busy = S.runs.find((r) => r.status === "running" && r.spec.store === s.path);
    const garbage = gc && Math.max(0, gc.result.garbage_bytes - (gc.spec.dry_run ? 0 : (gc.result.freed_bytes || 0) - (gc.result.copied_bytes || 0)));
    const w = (n) => `width:${(100 * n) / top}%`;
    return h("article", { class: "store" },
      h("div", { class: "end", title: s.path }, h("b", {}, base(s.path)), h("span", {}, parent(s.path)), busy && h("p", { class: "soft" }, "In use: " + title(busy)[0].toLowerCase() + title(busy).slice(1))),
      s.error ? h("p", { class: "soft" }, "This store is " + s.error + ".") : h("div", {},
        h("div", { class: "twin", role: "img", "aria-label": `${bytes(s.snapshot_bytes)} of snapshots stored in ${bytes(s.log_bytes)}` }, h("i", { class: "would", style: w(s.snapshot_bytes) }), h("i", { class: "does", style: w(s.log_bytes) })),
        h("p", { class: "twin-key" }, h("span", { class: "key", style: "--c:var(--dup)" }, bytes(s.snapshot_bytes), " in ", plural(s.snapshots, "snapshot")), "\u2002 ", h("span", { class: "key", style: "--c:var(--new)" }, bytes(s.log_bytes), " on disk"),
          s.snapshot_bytes > s.log_bytes && `\u2002 ${(s.snapshot_bytes / s.log_bytes).toFixed(1)} times smaller`),
        facts([["Unique chunks", num(s.chunks)], ["Segments", num(s.segments)], ["Free on this disk", bytes(s.disk_free)],
          ["Garbage", gc ? `${bytes(garbage)}, ${ago(gc.finished)}` : "Not measured"], ["Last verified", vf ? (vf.status === "done" ? ago(vf.finished) : h("span", { class: "bad" }, "Problems found")) : "Never"]])),
      h("div", { class: "actions" },
        h("button", { "data-key": "gc" + s.path, disabled: !!s.error, onclick: () => gcDialog(s) }, "Reclaim space"),
        h("button", { "data-key": "vf" + s.path, disabled: !!s.error, onclick: () => attempt(submit({ kind: "verify", store: s.path })) }, "Verify"),
        h("button", { "data-key": "rm" + s.path, onclick: () => confirmDialog("Remove this store from the list?", `The store and its snapshots stay on disk at ${tidy(s.path)}. You can add it again at any time.`, "Remove from list",
          () => api("DELETE", "/api/stores?path=" + encodeURIComponent(s.path))) }, "Remove")));
  }));
}

const kinds = { all: "All", ingest: "Backups", restore: "Restores", gc: "Space", verify: "Checks", problems: "Problems" };
function renderActivity() {
  $("filters").replaceChildren(...Object.entries(kinds).map(([k, v]) => h("button", { "aria-pressed": String(filter === k), "data-key": "f" + k, onclick: () => { filter = k; showAll = false; render(); } }, v)));
  const match = (r) => filter === "all" || (filter === "problems" ? r.status === "failed" || r.status === "interrupted" : filter === "gc" ? r.spec.kind === "gc" || r.spec.kind === "forget" : r.spec.kind === filter);
  const rows = S.runs.filter(match), shown = showAll ? rows : rows.slice(0, 12);
  $("activity").replaceChildren(...(rows.length ? shown.map((r) => h("button", { class: "run", "data-key": "r" + r.id, onclick: () => openDrawer(r.id) },
    mark(r.status), h("span", {}, heading(r)), h("span", { class: "sum " + (r.status === "failed" ? "bad" : "soft") }, outcome(r)),
    h("span", { class: "soft r" }, ago(r.queued)), h("span", { class: "soft r dur" }, r.finished && r.started ? dur(runTime(r)) : ""))) : [h("p", { class: "empty" }, filter === "problems" ? "No failed jobs." : "Nothing here yet. Every backup, restore, check and cleanup is listed with its full output.")]),
    ...(rows.length > shown.length ? [h("button", { style: "margin-top:.75rem", onclick: () => { showAll = true; render(); } }, `Show all ${num(rows.length)}`)] : []));
}

/* ---------- dialogs ---------- */

async function submit(spec) {
  const r = await api("POST", "/api/runs", spec);
  upsert(r); render();
  if (r.status === "queued") toast(`Queued: ${base(r.spec.store)} runs one job at a time`);
}
function dialog(...kids) {
  const d = $("dlg");
  d.replaceChildren(...kids);
  d.showModal();
  return d;
}
function form(head, body, button, onsubmit, extra) {
  const err = h("p", { class: "form-error", role: "alert", hidden: true });
  const ok = h("button", { class: "primary", type: "submit" }, button);
  const f = h("form", {}, h("h2", {}, head), ...body, err, h("div", { class: "actions" }, h("button", { type: "button", onclick: () => $("dlg").close() }, "Cancel"), extra, ok));
  f.addEventListener("submit", async (e) => {
    e.preventDefault(); ok.disabled = true; err.hidden = true;
    try { await onsubmit(f); $("dlg").close(); } catch (x) { err.textContent = x.message; err.hidden = false; }
    ok.disabled = false;
  });
  dialog(f);
  return { f, ok };
}
const confirmDialog = (head, text, button, fn) => form(head, [h("p", {}, text)], button, fn);
function folderInput(name, value, placeholder) {
  const i = h("input", { type: "text", name, value: value || "", placeholder, list: "folders", autocomplete: "off", spellcheck: "false", autocapitalize: "off", required: true });
  const suggest = async () => { try { $("folders").replaceChildren(...(await api("GET", "/api/folders?path=" + encodeURIComponent(i.value))).map((p) => h("option", { value: p }))); } catch { /* suggestions are optional */ } };
  i.addEventListener("input", suggest); i.addEventListener("focus", suggest);
  return i;
}
function backupDialog() {
  const store = folderInput("store", S.stores.length ? tidy(S.stores[0].path) : "~/doppel-store", "~/doppel-store");
  form("Back up a folder", [
    h("label", { class: "field" }, h("span", {}, "Folder to back up"), folderInput("source", "", "~/Documents")),
    h("label", { class: "field" }, h("span", {}, "Store to keep it in"), store, h("small", {}, "A new folder becomes a new store. Folders that share a store also share their duplicate data.")),
    h("label", { class: "choice" }, h("input", { type: "checkbox", name: "full" }), h("span", {}, "Read every file again"), h("small", {}, "Normally files whose size and dates haven't changed are skipped without opening them.")),
  ], "Back up", (f) => submit({ kind: "ingest", source: f.source.value, store: f.store.value, full: f.full.checked }));
}
function restoreDialog(p, snap) {
  const target = folderInput("to", "~/restored/" + base(p.source), "~/restored");
  const over = h("input", { type: "checkbox", name: "overwrite" });
  const elsewhere = h("div", { style: "display:grid;gap:.75rem;margin-left:1.6rem" }, target,
    h("label", { class: "choice" }, over, h("span", {}, "Replace files that already exist there"), h("small", {}, "Otherwise a file that already exists is left alone and reported.")));
  const pick = h("select", { name: "snapshot" }, [...p.snapshots].reverse().map((s) => h("option", { value: s.id }, `${when(s.time)}, ${plural(s.files, "file")}, ${bytes(s.bytes)}`)));
  pick.value = snap.id;
  const radio = (v, label, note) => h("label", { class: "choice" }, h("input", { type: "radio", name: "where", value: v, checked: v === "other" }), h("span", {}, label), h("small", {}, note));
  const { f, ok } = form("Restore " + base(p.source), [
    h("label", { class: "field" }, h("span", {}, "Snapshot"), pick),
    h("fieldset", {}, h("legend", {}, "Restore to"),
      radio("other", "Another folder", "Safest: nothing you have now changes."), elsewhere,
      radio("original", "The original place, " + tidy(p.source), "Replaces the current version of each file in the snapshot. Files added since then are left alone.")),
    h("label", { class: "field" }, h("span", {}, "Only part of it (optional)"), h("input", { type: "text", name: "only", placeholder: "photos/2026/", spellcheck: "false", autocapitalize: "off" }), h("small", {}, "A folder or file inside the snapshot. Leave empty to restore everything.")),
  ], "Restore", (f) => {
    const original = f.where.value === "original";
    return submit({ kind: "restore", store: p.store, snapshot: f.snapshot.value, only: f.only.value.trim(), original, to: original ? "" : f.to.value, overwrite: !original && f.overwrite.checked });
  });
  f.addEventListener("change", () => {
    const o = f.where.value === "original";
    elsewhere.hidden = o; target.disabled = o;
    ok.textContent = o ? "Replace files in " + base(p.source) : "Restore";
  });
}
function gcDialog(s) {
  const slider = h("input", { type: "range", name: "min", min: 1, max: 50, value: 20 });
  const say = h("small");
  const show = () => { const g = slider.value / 100; say.textContent = `Rewrites a segment when at least ${slider.value}% of it is garbage. That copies up to ${((1 - g) / g).toFixed(g < 0.1 ? 0 : 1)} bytes for each byte freed.`; };
  slider.addEventListener("input", show); show();
  const go = (dry) => submit({ kind: "gc", store: s.path, min_garbage: slider.value / 100, dry_run: dry });
  form("Reclaim space in " + base(s.path), [
    h("p", {}, "Removes chunks that no snapshot needs any more. Snapshots in the list are never affected."),
    h("label", { class: "field" }, h("span", {}, "How thorough"), slider, say),
  ], "Reclaim space", () => go(false), h("button", { type: "button", onclick: () => { $("dlg").close(); attempt(go(true)); } }, "Only measure"));
}
$("new-backup").addEventListener("click", () => backupDialog());
$("add-store").addEventListener("click", () => form("Add an existing store", [h("label", { class: "field" }, h("span", {}, "Store folder"), folderInput("path", "", "~/doppel-store"))], "Add store", (f) => api("POST", "/api/stores", { path: f.path.value })));
for (const d of [$("dlg"), $("drawer")]) d.addEventListener("click", (e) => { if (e.target === d) { const b = d.getBoundingClientRect(); if (e.clientX < b.left || e.clientX > b.right || e.clientY < b.top || e.clientY > b.bottom) d.close(); } });

/* ---------- job details ---------- */

async function openDrawer(id) {
  try { drawerRun = await api("GET", "/api/runs/" + id); } catch (e) { toast(e.message); return; }
  renderDrawer();
  if (!$("drawer").open) $("drawer").showModal();
  const t = $("term"); if (t && active(drawerRun)) t.scrollTop = t.scrollHeight;
}
$("drawer").addEventListener("close", () => { drawerRun = null; });

const quote = (a) => (/^[\w./:=@%+,-]+$/.test(a) ? a : "'" + a.replaceAll("'", "'\\''") + "'");
function renderDrawer() {
  const r = drawerRun, x = r.result || {}, scroll = $("drawer").scrollTop, term = $("term"), pinned = !term || term.scrollTop + term.clientHeight > term.scrollHeight - 30, at = term ? term.scrollTop : 0;
  const cmd = r.command.map(quote).join(" ");
  const pre = h("pre", { class: "term", id: "term", tabindex: "0", "aria-label": "Output" }, (r.lines || []).map(termLine));
  const s = r.spec, rows = [["Started", r.started ? when(r.started) : "Not yet"], ["Took", r.started ? dur(runTime(r)) : "\u2013"], s.source && ["Source", h("span", { class: "path" }, tidy(s.source))], ["Store", h("span", { class: "path" }, tidy(s.store))], s.to && ["Target", h("span", { class: "path" }, tidy(s.to))]];
  $("drawer").replaceChildren(h("div", {},
    h("div", { class: "drawer-head" }, h("div", {}, h("h2", {}, heading(r)), h("p", { class: r.status === "failed" ? "bad" : "soft" }, outcome(r))), h("button", { onclick: () => $("drawer").close() }, "Close")),
    facts(rows), numbers(r, x), chart(r),
    s.kind === "ingest" && x.took && breakdown("Where the time went", [["Opening the store", ns(x.open_store)], ["Loading the last snapshot", ns(x.load_previous)], ["Scanning folders", ns(x.walk)], ["Reading files", ns(x.read_files)], ["Writing the snapshot", ns(x.write_snapshot)], ["Saving the index", ns(x.checkpoint)]]),
    x.stages && x.read > 0 && breakdown("What the workers did while reading files", [["Opening files", ns(x.stages.open)], ["Reading and chunking", ns(x.stages.read_chunk)], ["Hashing", ns(x.stages.hash)], ["Index lookups", ns(x.stages.index)], ["Appending to the log", ns(x.stages.append)], ["Waiting for fsync", ns(x.stages.fsync)], ["Checking for changes", ns(x.stages.check)], ["Idle", ns(x.stages.idle)]]),
    h("section", {}, h("h3", {}, "Same thing in the terminal"), h("div", { class: "cmd" }, h("code", {}, cmd), h("button", { onclick: (e) => navigator.clipboard.writeText(cmd).then(() => { e.target.textContent = "Copied"; }, () => toast("Couldn't copy. Select the command instead.")) }, "Copy"))),
    h("section", {}, h("h3", {}, "Output"), pre)));
  $("drawer").scrollTop = scroll;
  pre.scrollTop = pinned && active(r) ? pre.scrollHeight : at;
}
function numbers(r, x) {
  if (!r.result) return null;
  switch (r.spec.kind) {
    case "ingest": return facts([["Files", num(x.files)], ["Skipped, unchanged", num(x.skipped)], ["Read", `${num(x.read)}, ${bytes(x.bytes_read)}`], ["New data", bytes(x.new_bytes)], ["New chunks", num(x.new_chunks)], ["Double writes avoided", num(x.shared_in_flight)], ["fsyncs", num(x.fsyncs)], x.errors > 0 && ["Errors", h("span", { class: "bad" }, num(x.errors))]]);
    case "restore": return facts([["Files", num(x.files)], ["Size", bytes(x.bytes)], ["Errors", num(x.errors)]]);
    case "gc": return facts([["Live", bytes(x.live_bytes)], ["Garbage", bytes(x.garbage_bytes)], ["Segments", num(x.segments)], ["Rewritten", num(x.compacted)], ["Copied", bytes(x.copied_bytes)], [r.spec.dry_run ? "Would free" : "Freed", bytes((x.freed_bytes || 0) - (x.copied_bytes || 0))]]);
    case "verify": return facts([["Chunks checked", num(x.records)], ["Damaged", num(x.bad)], ["Missing", num(x.missing)], ["Garbage records", num(x.garbage)]]);
  }
  return null;
}
const shades = ["var(--both)", "color-mix(in oklab, var(--both) 62%, var(--sheet))", "color-mix(in oklab, var(--both) 38%, var(--sheet))", "color-mix(in oklab, var(--soft) 45%, var(--sheet))", "color-mix(in oklab, var(--soft) 28%, var(--sheet))", "var(--line)", "var(--line)", "var(--line)"];
function breakdown(name, rows) {
  const total = rows.reduce((a, [, v]) => a + v, 0) || 1;
  rows = rows.filter(([, v]) => v > 0).sort((a, b) => b[1] - a[1]);
  return h("section", {}, h("h3", {}, name),
    h("div", { class: "bar", "aria-hidden": "true" }, rows.map(([, v], i) => h("i", { style: `flex:${v / total} 1 0;--c:${shades[i]}` }))),
    h("ul", { class: "legend" }, rows.map(([k, v], i) => h("li", {}, h("span", { class: "key", style: `--c:${shades[i]}` }, k), h("span", {}, v / total < 0.001 ? "under 0.1%" : (100 * v / total).toFixed(1) + "%")))));
}
function chart(r) {
  const s = r.samples || [];
  if (s.length < 3) return null;
  const W = 640, H = 130, pts = [];
  for (let i = 1; i < s.length; i++) { const dt = s[i].sec - s[i - 1].sec; if (dt > 0) pts.push([s[i].sec, (s[i].bytes - s[i - 1].bytes) / dt, (s[i].new - s[i - 1].new) / dt]); }
  const t0 = pts[0][0], t1 = pts[pts.length - 1][0], max = Math.max(1, ...pts.map((p) => p[1]));
  const X = (t) => (t1 > t0 ? ((t - t0) / (t1 - t0)) * W : 0), Y = (v) => H - 4 - (v / max) * (H - 26);
  const area = (k) => `M${X(t0)} ${H - 4}` + pts.map((p) => `L${X(p[0]).toFixed(1)} ${Y(p[k]).toFixed(1)}`).join("") + `L${W} ${H - 4}Z`;
  const ingest = r.spec.kind === "ingest";
  return h("section", {}, h("h3", {}, "Speed"),
    h("svg", { class: "chart", viewBox: `0 0 ${W} ${H}`, preserveAspectRatio: "none", role: "img", "aria-label": `Peak ${bytes(max)} per second` }, h("path", { d: area(1), style: "fill:var(--dup);opacity:.85" }), ingest && h("path", { d: area(2), style: "fill:var(--new)" })),
    h("p", { class: "soft" }, ingest && h("span", { class: "key", style: "--c:var(--dup)" }, "Read"), ingest && "\u2002 ", ingest && h("span", { class: "key", style: "--c:var(--new)" }, "New data written"), ingest && "\u2002 ", `Peak ${bytes(max)} per second`));
}
const spans = new Set(["took", "open_store", "load_previous", "walk", "read_files", "write_snapshot", "checkpoint", "barrier_wait", "gc_pause_total", "open", "read", "hash", "fsync"]);
function termLine(l) {
  if (!l.log) return h("span", {}, l.text + "\n");
  let f; try { f = JSON.parse(l.text); } catch { return h("span", {}, l.text + "\n"); }
  const { time, level, msg, run_id, cmd, stages, raw, ...rest } = f;
  const val = (k, v) => (typeof v === "number" && spans.has(k) && v > 1000 ? dur(v / 1e9).replace(" ", "") : typeof v === "object" ? JSON.stringify(v) : String(v));
  return h("span", { class: level === "ERROR" ? "e" : level === "WARN" ? "w" : "" }, h("span", { class: "t" }, new Date(time).toLocaleTimeString([], { hour12: false }) + "  "), msg,
    h("span", { class: "t" }, Object.entries(rest).map(([k, v]) => `  ${k}=${val(k, v)}`).join("") + "\n"));
}

/* ---------- the chunk stream ---------- */

// Chunks travel from source to store. Speed and the pink/blue mix follow the
// job's real numbers. A blue chunk finds its twin already in the store and
// merges into it; a pink one adds a new cell.
function chunkStream(canvas, run) {
  const ctx = canvas.getContext("2d"), kind = run.spec.kind, back = kind === "restore", scan = kind === "gc" || kind === "verify" || kind === "forget";
  const css = (v) => getComputedStyle(document.documentElement).getPropertyValue(v).trim();
  let ink = {}, W = 0, H = 0, raf = 0, prev = 0, due = 0, rate = 0, mix = null, on = false, head = 0;
  const cell = 9, gap = 3, step = cell + gap, moving = [], grid = [];
  function size() {
    const d = devicePixelRatio || 1, b = canvas.getBoundingClientRect();
    if (!b.width) return;
    W = b.width; H = b.height; canvas.width = W * d; canvas.height = H * d; ctx.setTransform(d, 0, 0, d, 0, 0);
    ink = { new: css("--new"), dup: css("--dup"), both: css("--both"), line: css("--line") };
    const rows = Math.floor(H / step), cols = scan ? Math.floor(W / step) : Math.max(6, Math.floor((W * 0.3) / step)), n = rows * cols;
    while (grid.length < n) grid.push({ f: 0, c: "both", on: scan || back || Math.random() < 0.35 });
    grid.length = n; grid.rows = rows; grid.cols = cols;
    draw(0);
  }
  const place = (i) => [(scan ? 0 : W - grid.cols * step) + Math.floor(i / grid.rows) * step, (H - grid.rows * step) / 2 + (i % grid.rows) * step];
  function spawn() {
    const isNew = !back && Math.random() < mix;
    let i = -1;
    if (isNew) { const free = grid.map((g, k) => (g.on || g.taken ? -1 : k)).filter((k) => k >= 0); if (!free.length) { for (const g of grid) if (Math.random() < 0.5) g.on = false; return; } i = free[Math.floor(Math.random() * Math.min(free.length, grid.rows * 2))]; grid[i].taken = true; }
    else { const have = grid.map((g, k) => (g.on ? k : -1)).filter((k) => k >= 0); if (!have.length) return; i = have[Math.floor(Math.random() * have.length)]; }
    moving.push({ i, isNew, y: H * (0.15 + 0.7 * Math.random()), t: 0, v: 0.55 + Math.random() * 0.3 });
  }
  function box(x, y, s, color, a) { ctx.globalAlpha = a; ctx.fillStyle = color; ctx.beginPath(); ctx.roundRect(x, y, s, s, 2); ctx.fill(); }
  function draw(dt) {
    ctx.clearRect(0, 0, W, H);
    grid.forEach((g, i) => {
      const [x, y] = place(i);
      g.f = Math.max(0, g.f - dt * 1.4);
      let glow = g.f;
      if (scan && on) { const d = head - x; glow = Math.max(glow, d > 0 && d < 90 ? 1 - d / 90 : 0); }
      box(x, y, cell, g.on ? ink.both : ink.line, g.on ? 0.55 : 0.5);
      if (glow > 0) box(x, y, cell, g.c === "new" ? ink.new : ink.dup, glow);
    });
    for (const m of moving) {
      const [gx, gy] = place(m.i), e = m.t * m.t * (3 - 2 * m.t), t = back ? 1 - e : e;
      const x = -cell + (gx + cell) * t, y = m.y + (gy - m.y) * Math.pow(t, 3);
      box(x, y, cell, m.isNew ? ink.new : ink.dup, 1);
    }
    ctx.globalAlpha = 1;
  }
  function frame(now) {
    const dt = Math.min(0.05, (now - prev) / 1000 || 0); prev = now;
    if (on && !scan) { due += dt * (rate && mix != null ? Math.min(70, 6 + 7 * Math.log2(1 + rate / 1e6)) : 0); while (due > 1) { due--; if (moving.length < 160) spawn(); } }
    if (scan && on) { head += dt * W * 0.45; if (head > W + 90) head = 0; }
    for (let k = moving.length - 1; k >= 0; k--) {
      const m = moving[k]; m.t += dt * m.v;
      if (m.t >= 1) { moving.splice(k, 1); const g = grid[m.i]; if (g) { g.on = true; g.taken = false; g.f = 1; g.c = m.isNew ? "new" : "dup"; } }
    }
    draw(dt);
    raf = on || moving.length || grid.some((g) => g.f > 0) ? requestAnimationFrame(frame) : 0;
  }
  const wake = () => { if (!raf && !calm.matches) { prev = performance.now(); raf = requestAnimationFrame(frame); } };
  const ro = new ResizeObserver(size); ro.observe(canvas);
  return {
    feed(r, newShare) { rate = r; if (newShare != null) mix = Math.min(1, Math.max(0, newShare)); wake(); },
    state(st, reading) {
      on = st === "running" && (scan || reading);
      wake();
    },
    stop() { cancelAnimationFrame(raf); raf = 0; ro.disconnect(); },
  };
}

/* ---------- live connection ---------- */

function upsert(r) {
  const i = S.runs.findIndex((x) => x.id === r.id), old = S.runs[i];
  if (i < 0) S.runs.unshift(r); else S.runs[i] = r;
  if (old && active(old) && !active(r)) {
    lingering.set(r.id, true);
    setTimeout(() => { lingering.delete(r.id); renderNow(); }, 4000);
    toast(r.status === "done" ? title(r) + ". " + outcome(r) : heading(r) + ": " + outcome(r));
  }
  if (old && old.phase !== r.phase && active(r)) load(); // a first backup creates its store
  return !old || old.status !== r.status || old.phase !== r.phase;
}
let loading = null, again = false;
async function load() { // at most one request at a time, and always one after the last change
  if (loading) { again = true; return loading; }
  loading = (async () => {
    do {
      again = false;
      const before = new Set(S.plans.flatMap((p) => p.snapshots.map((s) => p.store + s.id))), first = !S.loaded;
      Object.assign(S, await api("GET", "/api/state"), { loaded: true });
      if (!first) for (const p of S.plans) for (const s of p.snapshots) if (!before.has(p.store + s.id)) fresh.add(p.store + s.id);
      render();
    } while (again);
  })();
  try { await loading; } catch { $("conn").hidden = false; } finally { loading = null; }
}
function connect() {
  const es = new EventSource("/api/events");
  es.addEventListener("hello", () => { $("conn").hidden = true; load(); if (drawerRun) openDrawer(drawerRun.id); }); // also after a reconnect: catch up on what was missed
  es.addEventListener("state", load);
  es.addEventListener("run", (e) => {
    const r = JSON.parse(e.data), changed = upsert(r);
    if (changed) render(); else renderNow();
    if (drawerRun && drawerRun.id === r.id) {
      const was = drawerRun.status;
      drawerRun = { ...drawerRun, ...r, lines: drawerRun.lines, samples: drawerRun.samples };
      if (was !== r.status) renderDrawer();
    }
  });
  es.addEventListener("line", (e) => {
    const d = JSON.parse(e.data);
    if (!drawerRun || drawerRun.id !== d.id) return;
    (drawerRun.lines ||= []).push(d.line);
    const t = $("term"); if (!t) return;
    const end = t.scrollTop + t.clientHeight > t.scrollHeight - 30;
    t.append(termLine(d.line)); if (end) t.scrollTop = t.scrollHeight;
  });
  let due = 0;
  es.addEventListener("sample", (e) => {
    const d = JSON.parse(e.data);
    if (!drawerRun || drawerRun.id !== d.id) return;
    (drawerRun.samples ||= []).push(d.sample);
    if (Date.now() > due) { due = Date.now() + 2000; renderDrawer(); }
  });
  es.onerror = () => { $("conn").hidden = false; if (es.readyState === EventSource.CLOSED) setTimeout(connect, 2000); };
}
setInterval(() => { if (!document.hidden && !document.querySelector("dialog[open]")) render(); }, 60000); // "5 minutes ago" moves on
connect();
