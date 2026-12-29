"use strict";
// No framework and no build step: the page is embedded in the doppel binary.
// All text from the server goes through textContent (see h), never innerHTML:
// file names are chosen by whoever made the files.

const $ = (id) => document.getElementById(id);
const S = { home: "", stores: [], plans: [], runs: [], health: [], clients: [], host: "" };
let filter = "all", openSnap = null, drawerRun = null, showAll = false;
const wide = new Set();       // routes showing every snapshot
const fresh = new Set();      // snapshots that just arrived: animate once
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
// placed names a folder, and its machine unless it is the server.
const placed = (s) => (s.client ? (s.source || "") + " on " + s.client : tidy(s.source || ""));
function title(r) {
  const s = r.spec, run = active(r), src = placed(s), st = base(s.store);
  switch (s.kind) {
    case "ingest": return (run ? "Backing up " : "Backed up ") + src;
    case "restore": return (run ? "Restoring " : "Restored ") + (s.only ? s.only + " from " : "") + src;
    case "gc": return s.dry_run ? (run ? "Measuring garbage in " : "Measured garbage in ") + st : (run ? "Reclaiming space in " : "Reclaimed space in ") + st;
    case "verify": return (run ? "Verifying " : "Verified ") + st;
    case "forget": return (run ? "Forgetting" : "Forgot") + " a snapshot of " + src;
    case "testdata": return (s.change ? (run ? "Changing files in " : "Changed files in ") : s.add ? (run ? "Adding data to " : "Added data to ") : run ? "Making test data in " : "Made test data in ") + src;
    case "damage": return (run ? "Damaging" : "Damaged") + " one byte of " + st;
  }
  return s.kind;
}
function heading(r) { // a job that didn't finish must not read as if it had
  const verb = { ingest: "Backup of ", restore: "Restore of ", gc: "Garbage collection in ", verify: "Verification of ", forget: "Forgetting a snapshot of ", testdata: "Test data in ", damage: "Damaging " }[r.spec.kind];
  return active(r) || r.status === "done" ? title(r) : verb + (r.spec.source ? placed(r.spec) : base(r.spec.store));
}
function outcome(r) {
  const x = r.result || {};
  if (r.status === "queued") return "Waiting for other jobs" + (r.spec.store ? " on " + base(r.spec.store) : "");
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
    case "testdata": return r.spec.change ? `${plural((x.appended || 0) + (x.inserted || 0), "file")} edited, ${bytes(x.unique_bytes)} new` : `${plural(x.files || x.added, "file")}, ${bytes(x.bytes)}`;
    case "damage": return `Segment ${x.segment}, in a chunk of ${tidy(x.path || "")}`;
    case "verify": return "Every chunk intact, " + plural(x.snapshots, "snapshot") + " restorable";
  }
  return "Done";
}
function phase(r) {
  if (r.spec.kind === "gc") return { "gc waiting": "Waiting for jobs that started earlier", "gc compacting": "Moving chunks that are in use", "checkpoint written": "Deleting old segments" }[r.phase] || "Looking for unused chunks";
  if (r.spec.kind === "verify") return "Checking every chunk";
  if (r.spec.kind === "testdata") return "Writing files";
  if (r.spec.kind === "damage") return "Choosing a chunk";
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
  $("practice-open").hidden = !S.practice;
  renderJoined(); renderHealthLine(); if ($("health").open) renderHealth();
  renderHeadline(); renderDock(); renderBackups(); renderStores(); renderActivity();
  if ($("practice").open) renderPractice();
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

/* Layout rule: a job never inserts anything above what the reader is looking
   at. Every job is drawn in a slot that exists, at the same size, when nothing
   runs: the backup's own line, the store's own row, and the dock. */

// speeds smooths the progress numbers, per job.
const speeds = new Map();
function measure(r) {
  let v = speeds.get(r.id);
  if (!v) speeds.set(r.id, (v = { rate: 0, mix: null, p: null, t: 0 }));
  const p = r.progress, t = performance.now();
  if (p && (!v.p || t - v.t > 200)) {
    if (v.p) {
      const now = Math.max(0, p.bytes_done - v.p.bytes_done) / ((t - v.t) / 1000), d = p.bytes_done - v.p.bytes_done;
      v.rate = v.rate ? v.rate * 0.6 + now * 0.4 : now;
      if (d > 0) v.mix = (p.bytes_new - v.p.bytes_new) / d;
    }
    v.p = p; v.t = t;
  }
  return v;
}
const moving = (r) => r.status === "running" && r.progress && r.progress.bytes_total > 0 && (r.phase === "walk done" || r.phase === "restore started");
const share = (r) => (moving(r) ? r.progress.bytes_done / r.progress.bytes_total : null);
function pace(r) { // one short line, for the narrow slots
  if (r.status === "queued") return "Waiting its turn";
  if (!moving(r)) return phase(r);
  const v = measure(r), left = r.progress.bytes_total - r.progress.bytes_done;
  return Math.floor(100 * share(r)) + "%" + (v.rate > 0 && left > 0 ? ", about " + dur(left / v.rate) + " left" : "");
}

// Canvases outlive re-rendering: the same element is put back into its slot,
// so the animation never restarts.
const streams = new Map(); // slot name + run id -> {canvas, stream}
function streamFor(slot, r) {
  const key = slot + r.id;
  if (!streams.has(key)) {
    const canvas = h("canvas", { class: slot + "-stream", "aria-hidden": "true" });
    streams.set(key, { canvas, stream: chunkStream(canvas, r, slot === "wire") });
  }
  feed(r);
  return streams.get(key).canvas;
}
function feed(r) {
  const v = measure(r);
  for (const slot of ["wire", "drawer"]) { const x = streams.get(slot + r.id); if (x) { x.stream.feed(v.rate, v.mix); x.stream.state(r.status, !!moving(r)); } }
}
function dropStreams() {
  for (const [key, x] of streams) if (!x.canvas.isConnected) { x.stream.stop(); streams.delete(key); }
}

// tick updates the numbers in place, without rebuilding any section.
function tick(r) {
  feed(r);
  renderDock();
  for (const el of document.querySelectorAll(`[data-pace="${CSS.escape(r.id)}"]`)) el.textContent = pace(r);
  if (drawerRun && drawerRun.id === r.id) liveBlock(r);
}

let dock = null;
function renderDock() {
  if (!dock) {
    const fill = h("i"), d = { fill, track: h("div", { class: "track" }, fill), icon: h("span", { class: "dock-icon" }), name: h("b", { role: "status" }), step: h("span", { class: "soft" }), nums: h("span", { class: "dock-nums" }), more: h("button", { class: "link", onclick: () => $("h-activity").scrollIntoView({ behavior: calm.matches ? "auto" : "smooth" }) }), details: h("button", {}, "Details"), stop: h("button", {}, "Stop") };
    d.details.onclick = () => d.run && openDrawer(d.run.id);
    d.stop.onclick = () => d.run && attempt(api("POST", `/api/runs/${d.run.id}/cancel`));
    dock = d;
    $("dock").append(d.track, h("div", { class: "dock-in" }, d.icon, h("div", { class: "dock-text" }, d.name, d.step), d.nums, d.more, h("div", { class: "actions" }, d.stop, d.details)));
  }
  const d = dock, going = S.runs.filter((r) => r.status === "running"), waiting = S.runs.filter((r) => r.status === "queued");
  const r = going[going.length - 1] || waiting[waiting.length - 1] || S.runs[0]; // the oldest running job keeps the dock until it ends
  d.run = r;
  const set = (el, t) => { if (el.textContent !== t) el.textContent = t; };
  const show = (el, on) => { el.style.visibility = on ? "" : "hidden"; }; // keeps its space
  show(d.details, !!r); show(d.stop, r && active(r) && !["forget", "testdata", "damage"].includes(r.spec.kind));
  if (!r) { set(d.name, "No jobs yet"); set(d.step, "Backups, restores and checks show their progress here."); show(d.more, false); show(d.track, false); return; }
  if (d.status !== r.id + r.status) { d.status = r.id + r.status; d.icon.replaceChildren(mark(r.status)); }
  set(d.name, heading(r));
  set(d.step, active(r) ? pace(r) : outcome(r) + ", " + ago(r.finished || r.queued));
  d.step.className = r.status === "failed" ? "bad" : "soft";
  const p = r.progress;
  set(d.nums, moving(r) ? `${bytes(p.bytes_done)} of ${bytes(p.bytes_total)}` + (measure(r).rate >= 1 ? `, ${bytes(measure(r).rate)}/s` : "") : "");
  const n = going.length + waiting.length - (active(r) ? 1 : 0);
  show(d.more, n > 0); set(d.more, n > 0 ? plural(n, "more job") : "0 more jobs");
  show(d.track, r.status === "running");
  d.track.classList.toggle("unknown", r.status === "running" && share(r) == null);
  d.fill.style.width = share(r) != null ? 100 * share(r) + "%" : "";
}

function renderBackups() {
  const box = $("backups"), byName = (a, b) => a.source.localeCompare(b.source) || a.store.localeCompare(b.store); // so that finishing a backup never moves a row
  const of = (name) => S.plans.filter((p) => p.client === name).sort(byName).map(route);
  const gone = [...new Set(S.plans.map((p) => p.client))].filter((n) => n && !S.clients.some((c) => c.name === n)).sort();
  const start = h("div", { class: "empty" }, "No backups yet. Pick a folder and where to keep it. The first run reads everything; later runs only open files that changed.", h("button", { onclick: () => backupDialog() }, "Back up a folder"));
  $("new-backup").hidden = !!(S.clients.length || gone.length); // each machine has its own button then
  if (!S.clients.length && !gone.length) { // one machine: nothing to group
    box.replaceChildren(...(S.plans.length ? of("") : [start]));
    dropStreams();
    return;
  }
  const machine = (key, name, on, about, actions, rows, none) => h("section", { class: "machine", "aria-label": name },
    h("div", { class: "machine-head" }, h("i", { class: "lamp" + (on ? " on" : ""), "aria-hidden": "true" }), h("div", {}, h("h3", {}, name), h("p", { class: "soft" }, about)), h("div", { class: "actions" }, actions)),
    rows.length ? rows : h("p", { class: "none" }, none));
  box.replaceChildren(
    machine("", "This server", true, S.host || "", h("button", { "data-key": "add-", onclick: () => backupDialog() }, "Back up a folder"), of(""), "Nothing on the server itself is backed up."),
    ...S.clients.map((c) => {
      const seen = !c.seen.startsWith("0001");
      return machine(c.name, c.name, c.online, c.online ? `Connected${c.host && c.host !== c.name ? " from " + c.host : ""}` : seen ? "Not connected since " + ago(c.seen) : "Waiting for its agent to connect", [
        h("button", { "data-key": "rmc" + c.name, onclick: () => removeClient(c) }, "Remove"),
        h("button", { "data-key": "add-" + c.name, disabled: !c.online, onclick: () => backupDialog(c) }, "Back up a folder")], of(c.name),
      c.online ? "No folders yet. Back one up, and it stays in this list." : seen ? "No folders yet. Start doppel agent on it to add some." : "Run the command from \u201cAdd a client\u201d on it. If you lost the token, remove the client and add it again.");
    }),
    ...gone.map((n) => machine(n, n, false, "Removed. Its snapshots are still in the store and can be restored.", null, of(n), "")));
  dropStreams();
}
function route(p) {
  const id = p.client + "\n" + p.source + "\n" + p.store, all = p.snapshots, mine = S.runs.filter((r) => active(r) && (((r.spec.kind === "ingest" || r.spec.kind === "restore") && r.spec.store === p.store) || r.spec.kind === "testdata") && r.spec.source === p.source && (r.spec.client || "") === p.client);
  const live = mine.find((r) => r.status === "running") || mine[mine.length - 1], busy = mine.some((r) => r.spec.kind === "ingest");
  const c = p.client && S.clients.find((x) => x.name === p.client), away = !!p.client && !(c && c.online);
  const shown = wide.has(id) ? all : all.slice(-8), picked = all.find((s) => openSnap === p.store + s.id);
  const dots = shown.map((s) => {
    const key = p.store + s.id, isNew = fresh.delete(key);
    return h("button", { class: "snap" + (s === all[all.length - 1] ? " latest" : "") + (isNew ? " fresh" : ""), "data-key": key, title: when(s.time),
      "aria-label": "Snapshot from " + when(s.time), "aria-expanded": String(openSnap === key),
      onclick: () => { openSnap = openSnap === key ? null : key; render(); } }, h("i"));
  });
  const wire = h("div", { class: "wire", style: wide.has(id) ? "flex-wrap:wrap" : null },
    live && live.status === "running" && live.spec.kind !== "testdata" && streamFor("wire", live),
    all.length > shown.length && h("button", { class: "more", onclick: () => { wide.add(id); render(); } }, plural(all.length - shown.length, "earlier one", "earlier")),
    all.length ? dots : h("span", { class: "none" }, "No snapshot yet"));
  const newest = all[all.length - 1];
  return h("article", { class: "route" },
    h("div", { class: "route-main" },
      h("div", { class: "end", title: p.source }, h("b", {}, base(p.source)), h("span", {}, parent(p.source))),
      wire,
      h("div", { class: "end", title: p.store }, h("b", {}, base(p.store)), live ? h("span", { "data-pace": live.id }, pace(live)) : h("span", {}, newest ? "Backed up " + ago(newest.time) : "Never backed up")),
      h("div", { class: "actions" },
        h("button", { "data-key": "bk" + id, disabled: busy || away, title: away ? p.client + " isn't connected" : null, onclick: () => attempt(submit({ kind: "ingest", client: p.client, store: p.store, source: p.source })) }, busy ? "Backing up" : "Back up now"),
        h("button", { "data-key": "rs" + id, disabled: !all.length, onclick: () => restoreDialog(p, newest) }, "Restore"))),
    S.practice && p.practice && h("p", { class: "tools" }, h("button", { class: "link", "data-key": "ch" + id, onclick: () => changeDialog(p) }, "Add or change test data")),
    picked && snapPanel(p, picked, all[all.indexOf(picked) - 1]));
}
function snapPanel(p, s, before) {
  const diff = before ? s.files - before.files : 0;
  return h("div", { class: "snap-panel" },
    facts([["Taken", when(s.time)], ["Files", num(s.files) + (diff ? ` (${diff > 0 ? "+" : "\u2212"}${num(Math.abs(diff))})` : "")], ["Size", bytes(s.bytes)], ["File list", bytes(s.manifest_bytes)]]),
    h("div", { class: "actions" },
      h("button", { class: "primary", onclick: () => restoreDialog(p, s) }, "Restore"),
      h("button", { onclick: () => browse(p, s.id, "") }, "Look inside"),
      h("button", { onclick: () => confirmDialog("Forget this snapshot?", `You won't be able to restore ${placed(p)} as it was on ${when(s.time)}. Other snapshots aren't affected. Its space comes back when you reclaim space in the store.`, "Forget snapshot",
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
    const own = busy && ["gc", "verify", "damage"].includes(busy.spec.kind), v = (x) => (s.error ? "\u2013" : x);
    return h("article", { class: "store" },
      h("div", { class: "end", title: s.path }, h("b", {}, base(s.path)), h("span", {}, parent(s.path)),
        busy ? h("span", { "data-pace": own ? busy.id : null }, own ? pace(busy) : "In use by a " + (busy.spec.kind === "ingest" ? "backup" : busy.spec.kind)) : h("span", {}, s.error ? "Not created yet, or not reachable" : "Ready")),
      h("div", {},
        h("div", { class: "twin" + (own ? " busy" : ""), role: "img", "aria-label": `${bytes(s.snapshot_bytes)} of snapshots stored in ${bytes(s.log_bytes)}` }, h("i", { class: "would", style: w(s.snapshot_bytes) }), h("i", { class: "does", style: w(s.log_bytes) })),
        h("p", { class: "twin-key" }, h("span", { class: "key", style: "--c:var(--dup)" }, bytes(s.snapshot_bytes), " in ", plural(s.snapshots, "snapshot")), h("span", { class: "key", style: "--c:var(--new)" }, bytes(s.log_bytes), " on disk"),
          s.snapshot_bytes > s.log_bytes && h("span", {}, `${(s.snapshot_bytes / s.log_bytes).toFixed(1)} times smaller`)),
        facts([["Unique chunks", v(num(s.chunks))], ["Segments", v(num(s.segments))], ["Free on this disk", s.disk_free < 0 ? "\u2013" : bytes(s.disk_free)],
          ["Garbage", gc ? bytes(garbage) : "Not measured"], ["Last verified", vf ? (vf.status === "done" ? ago(vf.finished) : h("span", { class: "bad" }, "Problems found")) : "Never"]])),
      h("div", { class: "actions" },
        h("button", { "data-key": "in" + s.path, disabled: !!s.error, onclick: () => segments(s) }, "Look inside"),
        h("button", { "data-key": "gc" + s.path, disabled: !!s.error, onclick: () => gcDialog(s) }, "Reclaim space"),
        h("button", { "data-key": "vf" + s.path, disabled: !!s.error, onclick: () => attempt(submit({ kind: "verify", store: s.path })) }, "Verify"),
        h("button", { "data-key": "rm" + s.path, onclick: () => confirmDialog("Remove this store from the list?", `The store and its snapshots stay on disk at ${tidy(s.path)}. You can add it again at any time.`, "Remove from list",
          () => api("DELETE", "/api/stores?path=" + encodeURIComponent(s.path))) }, "Remove")));
  }));
}

const kinds = { all: "All", ingest: "Backups", restore: "Restores", gc: "Space", verify: "Checks", problems: "Problems" };
function renderActivity() {
  $("filters").replaceChildren(...Object.entries(kinds).map(([k, v]) => h("button", { "aria-pressed": String(filter === k), "data-key": "f" + k, onclick: () => { filter = k; showAll = false; render(); } }, v)));
  const match = (r) => filter === "all" || (filter === "problems" ? r.status === "failed" || r.status === "interrupted" : filter === "gc" ? r.spec.kind === "gc" || r.spec.kind === "forget" : filter === "verify" ? r.spec.kind === "verify" || r.spec.kind === "damage" : r.spec.kind === filter);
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
function folderInput(name, value, placeholder, client) {
  const i = h("input", { type: "text", name, value: value || "", placeholder, list: "folders", autocomplete: "off", spellcheck: "false", autocapitalize: "off", required: true });
  const suggest = async () => { try { $("folders").replaceChildren(...(await api("GET", "/api/folders?path=" + encodeURIComponent(i.value))).map((p) => h("option", { value: p }))); } catch { /* suggestions are optional */ } };
  if (client) i.removeAttribute("list"); // the suggestions are folders of the server
  else { i.addEventListener("input", suggest); i.addEventListener("focus", suggest); }
  return h("span", { class: "with-browse" }, i, h("button", { type: "button", onclick: () => pickFolder(i, name, client) }, "Browse"));
}
// pickFolder lets the person click through the folders of the server, or of a
// client. The browser's own picker can't do that: it hides real paths.
function pickFolder(input, name, client) {
  const d = $("picker"), isNew = name !== "source" && name !== "path"; // these two must exist
  let here = "", hidden = false, mine = 0;
  const pick = h("button", { type: "button", class: "primary", onclick: () => choose() }, "Choose this folder");
  const where = h("nav", { class: "crumbs", "aria-label": "Folder" }), list = h("ul", { class: "tree folders" }), note = h("p", { class: "soft", role: "status" });
  const fresh = h("input", { type: "text", spellcheck: "false", autocapitalize: "off", placeholder: "Leave empty to use the folder above" });
  const choose = () => {
    const extra = isNew ? fresh.value.trim().replace(/^\/+|\/+$/g, "") : "";
    const full = extra ? here.replace(/\/$/, "") + "/" + extra : here;
    input.value = client ? full : tidy(full);
    input.dispatchEvent(new Event("change", { bubbles: true })); d.close(); input.focus();
  };
  async function go(path) {
    const turn = ++mine;
    let r;
    if (client) note.textContent = "Asking " + client.name;
    try { r = await api("GET", "/api/browse?path=" + encodeURIComponent(path) + (client ? "&client=" + client.name : "")); } catch (e) { if (turn === mine) note.textContent = e.message; return; }
    if (turn !== mine) return;
    here = r.path; pick.disabled = !here; // a client's list of allowed folders isn't a folder
    const parts = here.split("/").filter(Boolean);
    if (client) { // nothing above an allowed folder can be opened
      const inner = here ? here.slice(r.top.length).split("/").filter(Boolean) : [], at = (n) => [r.top.replace(/\/$/, ""), ...inner.slice(0, n)].join("/") || "/";
      const steps = [["Allowed folders", ""], ...(here ? [[r.top, r.top], ...inner.map((p, i) => [p, at(i + 1)])] : [])];
      where.replaceChildren(...steps.flatMap(([label, to], i) => i === steps.length - 1 ? [h("b", {}, label)] : [client.allow.length > 1 || i ? h("button", { type: "button", class: "link", onclick: () => go(to) }, label) : h("span", { class: "soft" }, label), h("span", { class: "soft" }, " / ")]));
    } else where.replaceChildren(...["", ...parts].flatMap((p, i) => {
      const label = i ? p : "Computer", at = "/" + parts.slice(0, i).join("/");
      return i === parts.length ? [h("b", {}, label)] : [h("button", { type: "button", class: "link", onclick: () => go(at) }, label), h("span", { class: "soft" }, " / ")];
    }));
    const shown = r.folders.filter((f) => hidden || !f.name.startsWith("."));
    list.replaceChildren(...shown.map((f) => h("li", {}, h("button", { type: "button", onclick: () => { if (f.store) fresh.value = ""; /* it is the store: no new folder in it */ go(here ? here.replace(/\/$/, "") + "/" + f.name : f.name); } },
      h("svg", { viewBox: "0 0 20 20", "aria-hidden": "true" }, h("path", { d: "M2.5 5.5h5l2 2h8v8.5h-15z" })), h("span", {}, f.name), h("span", { class: "soft r" }, f.store ? "doppel store" : "")))));
    list.scrollTop = 0;
    const left = r.folders.length - shown.length;
    note.textContent = r.error || (r.more ? "Only the first folders are shown. Type the path instead." : shown.length ? (left ? plural(left, "hidden folder") + " not shown" : "") : left ? `Only ${plural(left, "hidden folder")} in here` : "No folders in here");
  }
  d.replaceChildren(h("div", {}, h("h2", {}, client ? "Choose a folder on " + client.name : "Choose a folder"),
    h("div", { class: "tools-row" }, !client && h("button", { type: "button", onclick: () => go("~") }, "Home"), !client && h("button", { type: "button", onclick: () => go("/") }, "Computer"),
      h("label", { class: "choice" }, h("input", { type: "checkbox", onchange: (e) => { hidden = e.target.checked; go(here); } }), h("span", {}, "Show hidden folders"))),
    where, list, note, isNew && h("label", { class: "field" }, h("span", {}, "New folder inside it"), fresh),
    h("div", { class: "actions" }, h("button", { type: "button", onclick: () => d.close() }, "Cancel"), pick)));
  fresh.addEventListener("keydown", (e) => { if (e.key === "Enter") { e.preventDefault(); choose(); } });
  d.showModal();
  go(input.value || (client ? "" : "~")).then(() => { // a name that doesn't exist yet stays as the new folder
    const typed = input.value.trim().replace(/^~(?=\/|$)/, S.home || "~"), top = here.replace(/\/$/, "") + "/";
    if (isNew && typed.startsWith(top)) fresh.value = typed.slice(top.length);
  });
}
// backupDialog adds a folder of a client, or of the server itself.
function backupDialog(client) {
  const store = folderInput("store", S.stores.length ? tidy(S.stores[0].path) : "~/doppel-store", "~/doppel-store");
  const where = client ? " on " + client.name : S.clients.length ? " on this server" : "";
  form(client ? "Back up a folder of " + client.name : "Back up a folder" + (S.clients.length ? " of this server" : ""), [
    h("label", { class: "field" }, h("span", {}, "Folder" + where), folderInput("source", "", client ? client.allow[0] || "/home" : "~/Documents", client)),
    h("label", { class: "field" }, h("span", {}, "Store to keep it in" + (client ? ", on this server" : "")), store, h("small", {}, "A new folder becomes a new store. Folders that share a store also share their duplicate data.")),
    h("label", { class: "choice" }, h("input", { type: "checkbox", name: "full" }), h("span", {}, "Read every file again"), h("small", {}, "Normally files whose size and dates haven't changed are skipped without opening them.")),
  ], "Back up", (f) => submit({ kind: "ingest", client: client ? client.name : "", source: f.source.value, store: f.store.value, full: f.full.checked }));
}
const copyable = (text, label) => h("div", { class: "cmd" }, h("code", {}, text), h("button", { type: "button", "aria-label": "Copy " + label, onclick: (e) => navigator.clipboard.writeText(text).then(() => { e.target.textContent = "Copied"; }, () => toast("Couldn't copy. Select the text instead.")) }, "Copy"));
function clientDialog() {
  form("Add a client", [
    h("p", {}, "A client is another machine whose folders you back up to this server."),
    h("label", { class: "field" }, h("span", {}, "Name"), h("input", { type: "text", name: "name", placeholder: "my-laptop", required: true, maxlength: 40, spellcheck: "false", autocapitalize: "off", autocomplete: "off" }), h("small", {}, "Small letters, digits and hyphens.")),
  ], "Add client", async (f) => { const got = await api("POST", "/api/clients", { name: f.name.value.trim() }); setTimeout(() => connectDialog(got), 0); });
}
// connectDialog is the only time a token is shown: the server keeps a hash.
function connectDialog(got) {
  // The page's own address is no good if it leads through a tunnel, such as a
  // codespace's. S.listen is where this request reached the server itself.
  const near = /^(127\.|localhost|\[::1\])/, tunnel = near.test(S.listen) && !near.test(location.hostname);
  const local = near.test(S.listen), at = tunnel ? "http://" + S.listen : location.origin;
  // A codespace's web address needs a GitHub login, which an agent doesn't have.
  // Inside the codespace the port is on 127.0.0.1, also when kubectl forwards it.
  const space = location.hostname.match(/-(\d+)\.app\.github\.dev$/), inside = space && "http://127.0.0.1:" + space[1];
  const command = space ? "deploy/clients/laptop.sh " + got.name + (space[1] === "7420" ? "" : " " + inside) : "doppel agent -join " + at;
  dialog(h("form", { method: "dialog" }, h("h2", {}, "Connect " + got.name),
    h("ol", { class: "join" },
      h("li", {}, h("p", {}, space ? "Run this in a terminal of the codespace, in the repository's folder. It starts a container that plays " + got.name + "." : `Run this on ${got.name}. It needs the doppel program, nothing else.`), copyable(command, "command")),
      h("li", {}, h("p", {}, "Paste this token when it asks. It is shown only now."), copyable(got.token, "token"))),
    space && h("p", { class: "soft" }, "To back up the codespace's own files instead, run ", h("code", {}, "go run ./cmd/doppel agent -join " + inside), "."),
    !space && h("p", { class: "soft" }, "If doppel isn't installed there, use a copy of the repository and write ", h("code", {}, "go run ./cmd/doppel"), " instead of ", h("code", {}, "doppel"), "."),
    !space && h("p", { class: "soft" }, "It then lets this server read your home folder there. To allow only some folders, add ", h("code", {}, "-allow ~/Documents"), "."),
    local && !space && h("p", { class: "notice" }, "This address only works on the server's own machine, so for now the client can only be that same machine. For others, start the server with ", h("code", {}, "doppel serve -addr 0.0.0.0:7420 -token-file FILE"), "."),
    h("p", { id: "joined", class: "joined", role: "status", "data-client": got.name }, "Waiting for it to connect"),
    h("div", { class: "actions" }, h("button", { class: "primary", type: "submit" }, "Close"))));
  renderJoined();
}
function renderJoined() {
  const p = $("joined"); if (!p) return;
  const c = S.clients.find((x) => x.name === p.dataset.client);
  if (c && c.online) { p.textContent = c.name + " is connected"; p.classList.add("yes"); }
}
const removeClient = (c) => confirmDialog(`Remove ${c.name}?`, "Its token stops working, so its agent can't connect any more. Snapshots you already have stay in their stores and can be restored.", "Remove client", () => api("DELETE", "/api/clients/" + c.name));
const alsoBackUp = () => h("label", { class: "choice" }, h("input", { type: "checkbox", name: "then", checked: true }), h("span", {}, "Then back it up"), h("small", {}, "The backup waits until the files are ready."));
function testDialog() {
  const store = S.stores.find((s) => s.practice);
  const name = "~/doppel-practice/files-" + new Date().toTimeString().slice(0, 5).replace(":", "");
  form("Make test data", [
    h("p", {}, "Makes a folder of files with a known answer: exact copies, near copies and new data."),
    h("label", { class: "field" }, h("span", {}, "New folder"), folderInput("to", name, name)),
    h("label", { class: "field" }, h("span", {}, "Size"), h("input", { type: "text", name: "size", value: "200MiB", required: true, spellcheck: "false" })),
    h("label", { class: "field" }, h("span", {}, "Store to keep it in"), folderInput("store", store ? tidy(store.path) : "~/doppel-practice/store", "~/doppel-practice/store"), h("small", {}, "Keep it out of your real stores. Damage and faults only work on a store with nothing but test data.")),
    alsoBackUp(),
  ], "Make test data", async (f) => {
    await submit({ kind: "testdata", source: f.to.value, size: f.size.value });
    if (f.then.checked) await submit({ kind: "ingest", source: f.to.value, store: f.store.value });
  });
}
function changeDialog(p) {
  const pct = h("input", { type: "range", name: "pct", min: 1, max: 50, value: 5 }), say = h("small");
  const size = h("input", { type: "text", name: "size", value: "50MiB", spellcheck: "false", "aria-label": "How much" });
  const radio = (v, label, note) => h("label", { class: "choice" }, h("input", { type: "radio", name: "what", value: v, checked: v === "change" }), h("span", {}, label), h("small", {}, note));
  const show = () => { say.textContent = `${pct.value}% of the files`; }; pct.addEventListener("input", show); show();
  const a = h("label", { class: "field", style: "margin-left:1.6rem" }, pct, say), b = h("div", { style: "margin-left:1.6rem", hidden: true }, size);
  const { f } = form("Test data in " + base(p.source), [h("fieldset", {}, h("legend", {}, "What should happen"),
    radio("change", "A day of work", "Edits, renames and deletes some files, and adds a few."), a,
    radio("add", "Add new data", "New files. About 40% are copies or near copies of files already there."), b), alsoBackUp()],
  "Change the files", async (f) => {
    await submit(f.what.value === "add" ? { kind: "testdata", source: p.source, add: f.size.value } : { kind: "testdata", source: p.source, change: Number(pct.value) });
    if (f.then.checked) await submit({ kind: "ingest", source: p.source, store: p.store });
  });
  f.addEventListener("change", () => { const add = f.what.value === "add"; a.hidden = add; b.hidden = !add; });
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
      radio("other", p.client ? "A folder on this server" : "Another folder", p.client ? `Restoring straight to ${p.client} isn't possible yet.` : "Safest: nothing you have now changes."), elsewhere,
      !p.client && radio("original", "The original place, " + tidy(p.source), "Replaces the current version of each file in the snapshot. Files added since then are left alone.")),
    h("label", { class: "field" }, h("span", {}, "Only part of it (optional)"), h("input", { type: "text", name: "only", placeholder: "photos/2026/", spellcheck: "false", autocapitalize: "off" }), h("small", {}, "A folder or file inside the snapshot. Leave empty to restore everything.")),
  ], "Restore", (f) => {
    const original = f.where.value === "original";
    return submit({ kind: "restore", store: p.store, snapshot: f.snapshot.value, only: f.only.value.trim(), original, to: original ? "" : f.to.value, overwrite: !original && f.overwrite.checked });
  });
  f.addEventListener("change", () => {
    const o = f.where.value === "original";
    elsewhere.hidden = o; f.to.disabled = o;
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
$("add-client").addEventListener("click", clientDialog);
$("add-store").addEventListener("click", () => form("Add an existing store", [h("label", { class: "field" }, h("span", {}, "Store folder"), folderInput("path", "", "~/doppel-store"))], "Add store", (f) => api("POST", "/api/stores", { path: f.path.value })));
for (const d of [$("dlg"), $("drawer"), $("view"), $("practice"), $("health"), $("picker")]) d.addEventListener("click", (e) => { if (e.target === d) { const b = d.getBoundingClientRect(); if (e.clientX < b.left || e.clientX > b.right || e.clientY < b.top || e.clientY > b.bottom) d.close(); } });

/* ---------- looking inside ---------- */

let viewing = 0; // answers to an older click are dropped
const ids = new Map(); // store folder to the ID the API uses
async function storeURL(path) {
  if (!ids.has(path)) for (const s of (await api("GET", "/v1/stores")).stores) ids.set(s.path, s.id);
  return "/v1/stores/" + ids.get(path);
}
const escPath = (p) => p.split("/").map(encodeURIComponent).join("/");
const oct = (m) => m.toString(8).padStart(3, "0");
// lookAt fetches with get and draws with draw(data). The old content stays until
// the new one is there, so nothing jumps.
async function lookAt(get, draw) {
  const mine = ++viewing, v = $("view");
  if (!v.open) { v.replaceChildren(h("div", {}, h("p", { class: "soft" }, "Opening the store"))); v.showModal(); }
  v.classList.add("busy");
  let kids;
  try { kids = draw(await get()); } catch (e) { kids = [viewHead("That didn't work"), h("p", { class: "bad" }, e.message)]; }
  if (mine !== viewing || !v.open) return;
  v.classList.remove("busy");
  v.replaceChildren(h("div", {}, ...kids.filter(Boolean)));
  v.scrollTop = 0;
}
$("view").addEventListener("close", () => { viewing++; });
const viewHead = (title, note, ...extra) => h("div", { class: "drawer-head" }, h("div", {}, h("h2", {}, title), note && h("p", { class: "soft" }, note)), ...extra, h("button", { onclick: () => $("view").close() }, "Close"));

function crumbs(p, id, path) {
  const parts = path ? path.split("/") : [];
  return h("nav", { class: "crumbs", "aria-label": "Folder" }, [base(p.source), ...parts].flatMap((name, i) => i === parts.length ? h("b", {}, name)
    : [h("button", { class: "link", onclick: () => browse(p, id, parts.slice(0, i).join("/")) }, name), h("span", { class: "soft" }, " / ")]));
}
function browse(p, id, path) {
  const plan = S.plans.find((x) => x.client === p.client && x.source === p.source && x.store === p.store) || p;
  const pick = h("select", { "aria-label": "Snapshot", onchange: (e) => browse(p, e.target.value, path) }, [...plan.snapshots].reverse().map((s) => h("option", { value: s.id }, when(s.time))));
  pick.value = id;
  return lookAt(async () => api("GET", `${await storeURL(p.store)}/snapshots/${id}/tree?path=${encodeURIComponent(path)}`), (d) => [
    viewHead(base(p.source), "Snapshot contents", pick), crumbs(p, id, path),
    h("p", { class: "soft" }, `${plural(d.files, "file")}, ${bytes(d.size)}`),
    d.entries.length ? h("ul", { class: "tree" }, d.entries.map((e) => {
      const at = (path ? path + "/" : "") + e.name;
      return h("li", {}, h("button", { onclick: () => (e.dir ? browse(p, id, at) : file(p, id, at)) },
        h("svg", { viewBox: "0 0 20 20", "aria-hidden": "true" }, h("path", { d: e.dir ? "M2.5 5.5h5l2 2h8v8.5h-15z" : "M5 2.5h6.5l4 4v11H5zM11.5 2.5v4h4" })),
        h("span", {}, e.name), h("span", { class: "soft r" }, e.dir ? plural(e.files, "file") : when(e.mtime_ns / 1e6)), h("span", { class: "r" }, bytes(e.size))));
    })) : h("p", { class: "soft" }, "This snapshot holds no files."),
    d.count > d.entries.length && h("p", { class: "soft" }, `The first ${num(d.entries.length)} of ${num(d.count)}.`)]);
}

const strip = 600; // chunks drawn; more would only be noise
function file(p, id, path) {
  let url;
  return lookAt(async () => { url = await storeURL(p.store); return api("GET", `${url}/snapshots/${id}/layout/${escPath(path)}`); }, (d) => {
    const about = h("section", { class: "chunk", "aria-live": "polite" }, h("p", { class: "soft" }, "Select a chunk to see where it is and which files use it."));
    let on = null;
    const cells = d.chunks.slice(0, strip).map((c, i) => {
      const b = h("button", { class: c.missing ? "gone" : c.repeat ? "again" : "", style: `flex-basis:${Math.max(6, Math.round(c.size / 1024))}px`, title: bytes(c.size), "aria-label": `Chunk ${i + 1}, ${bytes(c.size)}${c.repeat ? ", seen before in this file" : ""}`,
        onclick: () => { if (on) on.removeAttribute("aria-current"); (on = b).setAttribute("aria-current", "true"); chunkInfo(about, url, c, i); } });
      return b;
    });
    return [viewHead(base(path), "", h("a", { class: "button", href: `${url}/snapshots/${id}/files/${escPath(path)}`, download: base(path) }, "Download")), crumbs(p, id, path),
      facts([["Size", bytes(d.size)], ["Changed", when(d.mtime_ns / 1e6)], ["Permissions", oct(d.mode)], ["Chunks", num(d.count)], ["Different chunks", num(d.different)], ["Lies in", plural(d.segments, "segment")]]),
      h("section", {}, h("h3", {}, "The file, chunk by chunk"),
        cells.length ? h("div", { class: "strip" }, cells) : h("p", { class: "soft" }, "The file is empty, so it has no chunks."),
        cells.length > 0 && h("p", { class: "soft" }, h("span", { class: "key", style: "--c:var(--new)" }, "First time in this file"), "\u2002 ", h("span", { class: "key", style: "--c:var(--dup)" }, "Same as an earlier chunk of it"), d.count > cells.length && `\u2002 The first ${num(cells.length)} of ${num(d.count)}.`)),
      cells.length > 0 && about];
  });
}
function chunkInfo(box, url, c, i) {
  const who = h("div", {}, h("button", { onclick: async (e) => {
    e.target.disabled = true; e.target.textContent = "Reading every snapshot's file list";
    try {
      const d = await api("GET", `${url}/chunks/${c.sha256}/users`), byFile = new Map();
      for (const u of d.users) { const k = u.root + "\n" + u.path; byFile.set(k, [...(byFile.get(k) || []), u]); }
      const n = byFile.size;
      who.replaceChildren(h("p", {}, d.count > d.users.length ? `Used ${num(d.count)} times. The newest ${num(d.users.length)}:` : `Stored once, used by ${plural(n, "file")} in ${plural(new Set(d.users.map((u) => u.snapshot)).size, "snapshot")}.`),
        h("ul", { class: "users" }, [...byFile.values()].map((us) => h("li", {}, h("span", { class: "path" }, us[0].path ? tidy(us[0].root) + "/" + us[0].path : "File list of " + tidy(us[0].root)), h("span", { class: "soft" }, plural(us.length, "snapshot"))))));
    } catch (x) { who.replaceChildren(h("p", { class: "bad" }, x.message)); }
  } }, "Which files use it?"));
  box.replaceChildren(h("h3", {}, "Chunk " + num(i + 1)),
    c.missing ? h("p", { class: "bad" }, "The store doesn't have this chunk. Run Verify to see how much is affected.") : facts([["Size", bytes(c.size)], ["Segment", num(c.segment)], ["At byte", num(c.segment_offset)]]),
    h("p", { class: "path soft" }, c.sha256), !c.missing && who);
}

function segments(s) {
  return lookAt(async () => api("GET", (await storeURL(s.path)) + "/segments"), (d) => {
    const g = d.segments, size = g.reduce((a, x) => a + x.size, 0), used = g.reduce((a, x) => a + x.used, 0);
    return [viewHead(base(s.path), "The files that hold the chunks"),
      facts([["Segments", num(g.length)], ["On disk", bytes(size)], ["In the index", bytes(used)], ["Chunks", num(g.reduce((a, x) => a + x.chunks, 0))]]),
      h("section", {}, h("h3", {}, "Every segment"),
        h("div", { class: "segs" }, g.map((x) => h("i", { class: x.active ? "now" : "", style: `--f:${x.size ? (100 * x.used) / x.size : 100}%`, title: `Segment ${x.id}: ${bytes(x.size)}, ${plural(x.chunks, "chunk")}, ${x.size ? Math.round((100 * x.used) / x.size) : 100}% in the index${x.active ? ", new data goes here" : ""}` }))),
        h("p", { class: "soft" }, h("span", { class: "key", style: "--c:var(--both)" }, "In the index"), "\u2002 ", h("span", { class: "key", style: "--c:var(--new)" }, "Left behind, garbage")),
        h("p", { class: "soft" }, "Chunks of forgotten snapshots stay in the index until you reclaim space. To see how much that is, choose Reclaim space, then Only measure."))];
  });
}

/* ---------- health ---------- */

const homely = (t) => (S.home ? t.replaceAll(S.home + "/", "~/") : t);
function sign(level) {
  const d = { ok: "M4 10l4 4 8-9", warn: "M10 4v7M10 15v.5", bad: "M5 5l10 10M15 5L5 15" }[level];
  return h("svg", { class: "mark " + level, viewBox: "0 0 20 20", role: "img", "aria-label": { ok: "Fine", warn: "Look at this", bad: "Problem" }[level] }, h("path", { d }));
}
let healthKey = null;
function renderHealthLine() {
  const real = S.health, wrong = real.filter((c) => c.level !== "ok");
  const dated = S.plans.filter((p) => !p.practice && !p.muted).length, verified = real.filter((c) => c.level === "ok" && c.title.endsWith("passed verify")).length;
  const text = wrong.length ? (wrong.length > 1 ? `${num(wrong.length)} things need attention. ` : "") + homely(wrong[0].title) + "."
    : real.length && !dated && !verified ? "Nothing is backed up yet."
    : real.length ? `All good. ${plural(dated, "folder")} backed up within 7 days, ${plural(verified, "store")} verified.` : "Nothing to check yet.";
  const key = text + (wrong[0] ? wrong[0].level : real.length ? "ok" : "");
  if (key === healthKey) return; // don't announce it again
  healthKey = key;
  $("health-line").textContent = text; $("health-line").title = text;
  $("health-mark").replaceChildren(...(real.length ? [sign(wrong[0] ? wrong[0].level : "ok")] : []));
}
let trendStore = null, trendData = null;
async function loadTrend() {
  if (!S.stores.some((s) => s.path === trendStore)) trendStore = S.stores.length ? (S.stores.find((s) => !s.practice) || S.stores[0]).path : null;
  const want = trendStore;
  let got = [];
  if (want) try { got = await api("GET", "/api/trend?store=" + encodeURIComponent(want)); } catch (e) { toast(e.message); }
  if (want !== trendStore) return;
  trendData = got;
  if ($("health").open) drawTrend();
}
function renderHealth() {
  const box = $("health"), scroll = box.scrollTop, wrong = S.health.filter((c) => c.level !== "ok"), fine = S.health.filter((c) => c.level === "ok");
  const kept = box.querySelector("#trend") || h("section", { id: "trend", class: "panel" });
  const row = (c) => {
    const go = { details: ["See the job", () => openDrawer(c.run)], verify: ["Verify", () => attempt(submit({ kind: "verify", store: c.store }))], ingest: ["Back up now", () => attempt(submit({ kind: "ingest", client: c.client, store: c.store, source: c.source }))] }[c.fix];
    const live = go && c.fix !== "details" && S.runs.some((r) => active(r) && r.spec.kind === c.fix && r.spec.store === c.store && (c.fix === "verify" || (r.spec.source === c.source && (r.spec.client || "") === (c.client || ""))));
    const plan = c.source && !["details"].includes(c.fix) && S.plans.find((p) => p.client === (c.client || "") && p.source === c.source && p.store === c.store);
    return h("li", {}, sign(c.level), h("div", {}, h("p", {}, homely(c.title)), c.detail && h("p", { class: "soft" }, homely(c.detail)),
      plan && h("button", { class: "link", onclick: () => attempt(api("POST", "/api/reminder", { Client: plan.client, Source: plan.source, Store: plan.store, Off: !plan.muted })) }, plan.muted ? "Remind me when it is old" : "Don't remind me about this folder")),
      go && h("button", { disabled: live, onclick: go[1] }, live ? "Working" : go[0]));
  };
  box.replaceChildren(h("div", {},
    h("div", { class: "drawer-head" }, h("div", {}, h("h2", {}, "Health"), h("p", { class: "soft" }, "The same checks as the Prometheus alerts" + (S.stores.some((s) => s.practice) ? ". Practice stores are left out." : "."))), h("button", { onclick: () => box.close() }, "Close")),
    h("section", {}, h("h3", {}, "Needs attention"), wrong.length ? h("ul", { class: "checks" }, wrong.map(row)) : h("p", { class: "soft" }, "Nothing.")),
    h("section", {}, h("h3", {}, "Fine"), fine.length ? h("ul", { class: "checks" }, fine.map(row)) : h("p", { class: "soft" }, "Nothing has been checked yet.")),
    kept));
  box.scrollTop = scroll;
}
function drawTrend() {
  const box = $("trend"); if (!box || !trendData) return;
  if (!trendStore) { box.replaceChildren(h("h3", {}, "Over time"), h("p", { class: "soft" }, "Charts appear once there is a store.")); return; }
  const pick = h("select", { onchange: (e) => { trendStore = e.target.value; loadTrend(); } }, S.stores.map((s) => h("option", { value: s.path }, tidy(s.path)))); pick.value = trendStore;
  const pts = trendData;
  const more = pts.length < 2 ? [h("p", { class: "soft" }, "The charts need two points at least an hour apart. doppel saves the sizes every hour while it runs, and after each job.")] : [
    lines("Store size", pts, [["disk", "On disk", "var(--new)"], ["logical", "Without dedupe", "var(--dup)"]]),
    pts.some((p) => p.disk_free >= 0) && lines("Free space on its disk", pts.filter((p) => p.disk_free >= 0), [["disk_free", "Free", "var(--both)"]])];
  box.replaceChildren(h("h3", {}, "Over time"), h("label", { class: "field" }, h("span", {}, "Store"), pick), ...more.filter(Boolean),
    h("p", { class: "soft" }, "For speed, fsync times and long history, there is a Grafana dashboard: see Monitoring in the README."));
}
// lines draws one chart with one axis, a readout for the point under the
// pointer, and the same numbers as a table.
function lines(name, pts, series) {
  const W = 600, H = 150, t0 = +new Date(pts[0].t), t1 = +new Date(pts[pts.length - 1].t), max = Math.max(1, ...pts.flatMap((p) => series.map(([k]) => p[k]))) * 1.05;
  const X = (p) => (t1 > t0 ? ((new Date(p.t) - t0) / (t1 - t0)) * W : W), Y = (v) => H - (v / max) * H, last = pts[pts.length - 1];
  const cross = h("line", { class: "cross", y1: 0, y2: H, visibility: "hidden" }), read = h("p", { class: "read soft", role: "status" });
  const say = (p, now) => { read.replaceChildren((now ? "Latest, " : "") + when(p.t) + ": ", ...series.flatMap(([k, label], i) => [i ? ", " : "", label.toLowerCase() + " ", h("b", {}, bytes(p[k]))])); };
  say(last, true);
  let at = pts.length - 1;
  const show = (i) => { at = Math.max(0, Math.min(pts.length - 1, i)); const x = X(pts[at]); cross.setAttribute("x1", x); cross.setAttribute("x2", x); cross.setAttribute("visibility", "visible"); say(pts[at]); };
  const hide = () => { cross.setAttribute("visibility", "hidden"); at = pts.length - 1; say(last, true); };
  const svg = h("svg", { viewBox: `0 0 ${W} ${H}`, preserveAspectRatio: "none", tabindex: 0, role: "img", "aria-label": `${name}: ` + series.map(([k, l]) => `${l} from ${bytes(pts[0][k])} to ${bytes(last[k])}`).join(", ") + ". Arrow keys read out points.",
    onpointermove: (e) => { const b = svg.getBoundingClientRect(), x = ((e.clientX - b.left) / b.width) * W; let best = 0; pts.forEach((p, i) => { if (Math.abs(X(p) - x) < Math.abs(X(pts[best]) - x)) best = i; }); show(best); },
    onpointerleave: hide, onblur: hide, onkeydown: (e) => { const d = { ArrowLeft: -1, ArrowRight: 1 }[e.key]; if (d) { e.preventDefault(); show(at + d); } } },
    [0, 0.5, 1].map((f) => h("line", { x1: 0, x2: W, y1: H * f, y2: H * f })), cross,
    series.map(([k, , c]) => h("path", { d: pts.map((p, i) => (i ? "L" : "M") + X(p).toFixed(1) + " " + Y(p[k]).toFixed(1)).join(""), style: "stroke:" + c })));
  const ends = series.map(([k, label, c]) => ({ label, c, v: last[k], y: (100 * Y(last[k])) / H })).sort((a, b) => a.y - b.y);
  if (ends.length > 1 && ends[1].y - ends[0].y < 26) { const mid = Math.min(87, Math.max(13, (ends[0].y + ends[1].y) / 2)); ends[0].y = mid - 13; ends[1].y = mid + 13; }
  const some = pts.length > 12 ? pts.filter((_, i) => i % Math.ceil(pts.length / 12) === 0 || i === pts.length - 1) : pts;
  return h("div", { class: "trend" }, h("h4", { style: "margin:0;font-weight:600" }, name),
    h("div", { class: "plot" }, svg, h("small", { style: "top:0" }, bytes(max)), h("small", { style: "top:50%" }, bytes(max / 2)), ends.map((e) => h("b", { style: `top:${e.y}%` }, h("span", { class: "key", style: "--c:" + e.c }, e.label)))),
    h("div", { class: "ends" }, h("span", {}, when(pts[0].t)), h("span", {}, when(last.t))), read,
    h("details", {}, h("summary", {}, "As a table"), h("table", {}, h("tr", {}, h("th", {}, "Time"), series.map(([, l]) => h("th", {}, l))), some.map((p) => h("tr", {}, h("td", {}, when(p.t)), series.map(([k]) => h("td", {}, bytes(p[k]))))))));
}
$("health-open").addEventListener("click", () => { renderHealth(); $("health").showModal(); drawTrend(); loadTrend(); });

/* ---------- logs ---------- */

function showLogs() {
  let only = false;
  const list = () => lookAt(() => api("GET", "/api/logs"), (d) => {
    if (d.off) return [viewHead("Logs"), h("p", {}, "Logs are off, because DOPPEL_LOG_DIR is set to off.")];
    const rows = d.runs.filter((r) => !only || r.state !== "ok" || r.warnings);
    const about = { ok: "done", failed: "failed", crashed: "failed", unfinished: "interrupted" };
    return [viewHead("Logs", `Every command of the last ${d.days} days, from here and from the terminal`, h("a", { class: "button", href: "/api/logs.zip", download: "doppel-logs.zip" }, "Download all")),
      h("p", { class: "soft" }, "The download is for a bug report. It holds folder and file names, so look through it before you share it."),
      h("label", { class: "choice" }, h("input", { type: "checkbox", checked: only, onchange: (e) => { only = e.target.checked; list(); } }), h("span", {}, "Only runs with problems")),
      rows.length ? h("ul", { class: "tree logs" }, rows.map((r) => h("li", {}, h("button", { onclick: () => oneLog(r, list) }, mark(about[r.state]),
        h("span", {}, "doppel " + r.command.replace(/ -log-format json| -progress 400ms/g, "").replaceAll(S.home + "/", "~/"), r.error && h("small", { class: "bad" }, r.error), r.state === "unfinished" && h("small", { class: "soft" }, "Still running, or killed"), r.warnings > 0 && h("small", { class: "soft" }, plural(r.warnings, "warning"))),
        h("span", { class: "soft r" }, when(r.time)), h("span", { class: "r" }, r.took || ""))))) : h("p", { class: "soft" }, only ? "No problems." : "Nothing logged yet."),
      d.count > d.runs.length && h("p", { class: "soft" }, `The newest ${num(d.runs.length)} of ${num(d.count)}.`), h("p", { class: "soft path" }, "Files: " + tidy(d.dir))];
  });
  list();
}
const oneLog = (r, back) => lookAt(() => api("GET", "/api/logs/" + encodeURIComponent(r.id)), (lines) => [viewHead("doppel " + r.command.split(" ")[0], `${when(r.time)}, run ${r.id}`, h("button", { onclick: back }, "All runs")),
  h("p", { class: "path soft" }, "doppel " + r.command), h("pre", { class: "term", style: "height:auto;max-height:70vh", tabindex: "0" }, lines.map((l) => termLine({ log: true, text: JSON.stringify(l) })))]);
$("logs-open").addEventListener("click", showLogs);

/* ---------- practice ---------- */

// The guided run is found again in the job history, so it survives a reload:
// a step is done when its job ran after the job of the step before.
const guide = /\/doppel-practice\/(\d[\d-]*)\/files$/;
let faultData = null, faultStore = null;
function practiceSteps(root, store, plan) {
  const oldest = plan && plan.snapshots[0], used = (r) => r.spec.store === store, x = (r) => (r && r.result) || {};
  const chunk = "A single new byte costs a whole chunk, about 16 KiB.";
  return [
    { name: "Make test data", button: "Make 200 MiB", go: () => submit({ kind: "testdata", source: root, size: "200MiB" }), is: (r) => r.spec.kind === "testdata",
      ask: "Files with a known answer: copies, near copies and new data.", say: (r) => `${plural(x(r).files, "file")}. Keeping each different file once would take ${bytes(x(r).whole_bytes)}. Perfect chunking would take ${bytes(x(r).unique_bytes)}.` },
    { name: "Back it up", button: "Back up", go: () => submit({ kind: "ingest", source: root, store }), is: (r) => r.spec.kind === "ingest" && used(r),
      ask: "Predict: how much will the store hold? Compare it with the two numbers above.", say: (r) => `${bytes(x(r).new_bytes)} stored for ${bytes(x(r).bytes_read)} read.` },
    { name: "Do a day of work", button: "Change 5%", go: () => submit({ kind: "testdata", source: root, change: 5 }), is: (r) => r.spec.kind === "testdata" && r.spec.change,
      ask: "Edits, renames and deletes some files, and adds a few.", say: (r) => `${plural((x(r).appended || 0) + (x(r).inserted || 0), "file")} edited, ${num(x(r).renamed)} renamed, ${num(x(r).deleted)} deleted, ${num(x(r).added)} new. ${bytes(x(r).unique_bytes)} of it is new data.` },
    { name: "Back up again", button: "Back up", go: () => submit({ kind: "ingest", source: root, store }), is: (r) => r.spec.kind === "ingest" && used(r),
      ask: "Predict: will it store more or less than the new data above? Why?", say: (r) => `${bytes(x(r).new_bytes)} stored, and ${plural(x(r).skipped, "unchanged file")} not even opened. ${chunk}` },
    { name: "Damage one byte", button: "Damage a byte", go: () => submit({ kind: "damage", store }), is: (r) => r.spec.kind === "damage" && used(r),
      ask: "Flips one byte in the store, like a failing disk.", say: (r) => `Changed a byte in segment ${x(r).segment}. It is in a chunk that ${x(r).path} needs.` },
    { name: "Verify", button: "Verify", go: () => submit({ kind: "verify", store }), is: (r) => r.spec.kind === "verify" && used(r), mayFail: true,
      ask: "Predict: how many chunks are lost?", say: (r) => `${num(x(r).bad)} damaged and ${num(x(r).missing)} missing, of ${num(x(r).records)}. The job counts as failed, because a backup can't be restored completely.` },
    { name: "Back up once more", button: "Back up", go: () => submit({ kind: "ingest", source: root, store }), is: (r) => r.spec.kind === "ingest" && used(r),
      ask: "No file has changed since the last backup. Predict: will anything be stored?", say: (r) => `${bytes(x(r).new_bytes)} stored. A chunk of an unchanged file was gone, so that file was read again and the chunk repaired.` },
    { name: "Verify again", button: "Verify", go: () => submit({ kind: "verify", store }), is: (r) => r.spec.kind === "verify" && used(r), mayFail: true,
      ask: "Predict: is everything fine now?", say: (r) => `${num(x(r).bad)} damaged, ${num(x(r).missing)} missing. The bad bytes are still on disk, but nothing uses them.` },
    { name: "Restore the oldest snapshot", button: "Restore", go: () => submit({ kind: "restore", store, snapshot: oldest.id, to: root.replace(/files$/, "restored"), overwrite: true }), is: (r) => r.spec.kind === "restore" && used(r),
      ask: "It was made before the damage. Predict: does it work?", say: (r) => `${plural(x(r).files, "file")} restored, ${num(x(r).errors)} errors. The new chunk has the same hash, so old snapshots use it too.` },
    { name: "Remove the bad bytes", button: "Reclaim space", go: () => submit({ kind: "gc", store, min_garbage: 1e-6 }), is: (r) => r.spec.kind === "gc" && used(r) && !r.spec.dry_run,
      ask: "Copies what is in use to a new segment and deletes the damaged one.", say: (r) => `Freed ${bytes((x(r).freed_bytes || 0) - (x(r).copied_bytes || 0))}.` },
    { name: "Verify one last time", button: "Verify", go: () => submit({ kind: "verify", store }), is: (r) => r.spec.kind === "verify" && used(r), mayFail: true,
      ask: "This should be clean now.", say: (r) => (r.status === "done" ? `${num(x(r).records)} chunks, all intact.` : outcome(r)) },
  ];
}
let practiceRoot = null;
function openPractice() {
  const last = S.runs.find((r) => r.spec.kind === "testdata" && guide.test(r.spec.source));
  practiceRoot = practiceRoot || (last && last.spec.source) || newRoot();
  $("practice").showModal(); renderPractice(); loadFaults();
}
function newRoot() {
  const t = new Date(), two = (n) => String(n).padStart(2, "0");
  return `${S.home}/doppel-practice/${t.getFullYear()}-${two(t.getMonth() + 1)}-${two(t.getDate())}-${two(t.getHours())}${two(t.getMinutes())}${two(t.getSeconds())}/files`;
}
function renderPractice() {
  const root = practiceRoot, store = root.replace(/files$/, "store"), plan = S.plans.find((p) => !p.client && p.source === root && p.store === store);
  const steps = practiceSteps(root, store, plan), runs = S.runs.filter((r) => r.spec.source === root || r.spec.store === store).reverse();
  let at = 0, now = steps.length;
  steps.forEach((s, i) => {
    if (i > now) return;
    let k = runs.findIndex((r, j) => j >= at && s.is(r) && (r.status === "done" || (s.mayFail && r.status === "failed" && r.result)));
    if (k >= 0) { s.run = runs[k]; at = k + 1; return; }
    now = i;
    s.live = runs.slice(at).filter(s.is).pop(); // running, or it went wrong
  });
  const box = $("practice"), scroll = box.scrollTop, key = document.activeElement && document.activeElement.dataset ? document.activeElement.dataset.key : null;
  const kept = box.querySelector("#fault-panel") || h("section", { id: "fault-panel", class: "panel" });
  box.replaceChildren(h("div", {},
    h("div", { class: "drawer-head" }, h("div", {}, h("h2", {}, "Practice"), h("p", { class: "soft" }, "Break a store and watch it recover. Everything stays in ", h("span", { class: "path" }, tidy(root.replace(/\/files$/, ""))), ".")), h("button", { "data-key": "p-test", onclick: testDialog }, "Make test data"), h("button", { onclick: () => box.close() }, "Close")),
    h("ol", { class: "join" }, steps.map((s, i) => {
      const busy = s.live && active(s.live), wrong = s.live && !busy;
      return h("li", { class: i > now ? "later" : "" },
        h("div", {}, h("h3", {}, s.name), h("p", { class: "soft" }, s.ask),
          s.run && h("p", {}, s.say(s.run)), busy && h("p", { "data-pace": s.live.id }, pace(s.live)), wrong && h("p", { class: "bad" }, outcome(s.live)),
          (s.run || wrong) && h("div", { class: "row" }, h("button", { class: "link", onclick: () => openDrawer((s.run || s.live).id) }, "See the job"),
            i === 1 && s.run && plan && plan.snapshots.length > 0 && h("button", { class: "link", onclick: () => browse(plan, plan.snapshots[0].id, "") }, "Look inside the backup"))),
        s.run ? mark("done") : h("button", { class: i === now ? "primary" : "", "data-key": "step" + i, disabled: i !== now || busy, onclick: () => attempt(s.go()) }, busy ? "Working" : wrong ? "Try again" : s.button));
    })),
    now === steps.length && h("div", { class: "actions" }, h("button", { class: "primary", onclick: () => { practiceRoot = newRoot(); renderPractice(); loadFaults(); } }, "Start over in a new folder")),
    kept,
    h("p", { class: "soft" }, "When you're done, remove the practice stores from the list and delete ", h("span", { class: "path" }, "~/doppel-practice"), " yourself.")));
  box.scrollTop = scroll;
  if (key) { const el = box.querySelector(`[data-key="${CSS.escape(key)}"]`); if (el) el.focus({ preventScroll: true }); }
}
$("practice-open").addEventListener("click", openPractice);

const faultWords = { "log.write": "Writing a chunk", "log.sync": "Saving to disk (fsync)", "log.read": "Reading a chunk", "source.read": "Reading a source file", "snapshot.save": "Saving the snapshot", "index.checkpoint": "Saving the index" };
const actionWords = { error: (p) => (p === "log.write" ? "disk full" : "I/O error"), delay: () => "slow", torn: () => "cut short halfway", flip: () => "one wrong bit", kill: () => "doppel is killed" };
const faultName = (f) => faultWords[f.point] + ": " + actionWords[f.action](f.point);
async function loadFaults() {
  const usable = S.stores.filter((s) => s.practice);
  if (!usable.some((s) => s.path === faultStore)) faultStore = usable.length ? usable[usable.length - 1].path : null;
  faultData = null;
  if (faultStore) try { faultData = await api("GET", (await storeURL(faultStore)) + "/faults"); } catch { /* shown as no store */ }
  drawFaults(usable);
}
function drawFaults(usable) {
  const box = $("fault-panel"); if (!box) return;
  const head = [h("h3", {}, "Make a job fail while it runs"), h("p", { class: "soft" }, "Arm a fault, then start a backup, restore or cleanup on the practice store and see what doppel does.")];
  if (!faultData) { box.replaceChildren(...head, h("p", { class: "soft" }, "Back up some test data first. Faults only work on a store that holds nothing else.")); return; }
  const store = h("select", { onchange: (e) => { faultStore = e.target.value; loadFaults(); } }, usable.map((s) => h("option", { value: s.path }, tidy(s.path)))); store.value = faultStore;
  const what = h("select", { name: "what" }, faultData.points.map((p) => h("optgroup", { label: faultWords[p.name] }, p.actions.map((a) => h("option", { value: p.name + " " + a }, faultName({ point: p.name, action: a }))))));
  const after = h("input", { type: "number", name: "after", min: 0, max: 1000000, value: 100, required: true }), times = h("input", { type: "number", name: "times", min: 0, max: 1000000, value: 1, required: true });
  const hint = h("p", { class: "soft" });
  const explain = () => { const [p, a] = what.value.split(" "); hint.textContent = a === "kill" ? "This ends doppel serve at once, like kill -9. Start it again in the terminal and look at the job and the store." : a === "delay" ? "Each one takes 200 ms longer." : p === "source.read" ? "The path doesn't matter: any test file can be hit." : "A \"How often\" of 0 means until you remove it."; };
  what.addEventListener("change", () => { const p = what.value.split(" ")[0]; after.value = p === "snapshot.save" || p === "index.checkpoint" ? 0 : p === "log.sync" ? 10 : 100; times.value = what.value.endsWith("delay") ? 0 : 1; explain(); }); explain();
  const f = h("form", { class: "fault-form" }, h("label", { class: "field" }, h("span", {}, "Fault"), what), h("label", { class: "field" }, h("span", {}, "Let pass first"), after), h("label", { class: "field" }, h("span", {}, "How often"), times), h("button", { type: "submit" }, "Arm"));
  f.addEventListener("submit", async (e) => {
    e.preventDefault(); const [point, action] = what.value.split(" ");
    await attempt((async () => api("POST", (await storeURL(faultStore)) + "/faults", { point, action, after: Number(after.value), times: Number(times.value), ...(action === "delay" ? { delay_ms: 200 } : {}) }))());
    refreshFaults();
  });
  box.replaceChildren(...head, h("label", { class: "field" }, h("span", {}, "Practice store"), store), f, hint, h("ul", { class: "faults", id: "faults" })); listFaults();
}
async function refreshFaults() { // keeps what is typed in the form
  if (!faultStore || !faultData) return;
  try { faultData = await api("GET", (await storeURL(faultStore)) + "/faults"); listFaults(); } catch { /* the next refresh will tell */ }
}
function listFaults() {
  const ul = $("faults"); if (!ul) return;
  ul.replaceChildren(...(faultData.faults.length ? faultData.faults.map((f) => {
    const over = f.times > 0 && f.fired >= f.times;
    return h("li", {}, h("span", {}, faultName(f)), h("span", { class: "soft" }, over ? `Fired ${plural(f.fired, "time")}, used up` : f.hits <= f.after && f.after ? `Armed, ${num(f.hits)} of ${num(f.after)} passed` : `Armed, fired ${plural(f.fired, "time")}`),
      h("button", { onclick: () => attempt((async () => { await api("DELETE", (await storeURL(faultStore)) + "/faults/" + f.id); refreshFaults(); })()) }, "Remove"));
  }) : [h("li", {}, h("span", { class: "soft" }, "No fault is armed."))]));
}

/* ---------- job details ---------- */

async function openDrawer(id) {
  try { drawerRun = await api("GET", "/api/runs/" + id); } catch (e) { toast(e.message); return; }
  drawerRun.watched = active(drawerRun); // it was live when opened: keep the live block to the end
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
  const s = r.spec, rows = [["Started", r.started ? when(r.started) : "Not yet"], ["Took", r.started ? dur(runTime(r)) : "\u2013"], s.client && ["Machine", s.client], s.source && ["Source", h("span", { class: "path" }, s.client ? s.source : tidy(s.source))], s.store && ["Store", h("span", { class: "path" }, tidy(s.store))], s.to && ["Target", h("span", { class: "path" }, tidy(s.to))]];
  $("drawer").replaceChildren(h("div", {},
    h("div", { class: "drawer-head" }, h("div", {}, h("h2", {}, heading(r)), h("p", { class: r.status === "failed" ? "bad" : "soft" }, outcome(r))), h("button", { onclick: () => $("drawer").close() }, "Close")),
    r.watched && h("div", { id: "live" }, streamFor("drawer", r), h("div", { class: "track" }, h("i")), h("p", { class: "live-nums" })),
    facts(rows), numbers(r, x), chart(r),
    h("section", {}, h("h3", {}, "Output"), pre),
    s.kind === "ingest" && x.open_store != null && breakdown("Where the time went", [["Opening the store", ns(x.open_store)], ["Loading the last snapshot", ns(x.load_previous)], ["Scanning folders", ns(x.walk)], ["Reading files", ns(x.read_files)], ["Writing the snapshot", ns(x.write_snapshot)], ["Saving the index", ns(x.checkpoint)]]),
    x.stages && x.read > 0 && breakdown("What the workers did while reading files", [["Opening files", ns(x.stages.open)], ["Reading and chunking", ns(x.stages.read_chunk)], ["Hashing", ns(x.stages.hash)], ["Index lookups", ns(x.stages.index)], ["Appending to the log", ns(x.stages.append)], ["Waiting for fsync", ns(x.stages.fsync)], ["Checking for changes", ns(x.stages.check)], ["Idle", ns(x.stages.idle)]]),
    !s.client && h("section", {}, h("h3", {}, "Same thing in the terminal"), h("div", { class: "cmd" }, h("code", {}, cmd), h("button", { onclick: (e) => navigator.clipboard.writeText(cmd).then(() => { e.target.textContent = "Copied"; }, () => toast("Couldn't copy. Select the command instead.")) }, "Copy")))));
  if (r.watched) liveBlock(r);
  dropStreams();
  $("drawer").scrollTop = scroll;
  pre.scrollTop = pinned && active(r) ? pre.scrollHeight : at;
}
// liveBlock is the animation, bar and numbers at the top of a job opened while
// it was active. It stays when the job ends, so nothing below it moves.
function liveBlock(r) {
  const box = $("live"); if (!box) return;
  const p = r.progress, track = box.querySelector(".track"), fill = track.firstChild;
  track.classList.toggle("unknown", r.status === "running" && share(r) == null);
  fill.style.width = r.status === "done" ? "100%" : share(r) != null ? 100 * share(r) + "%" : "";
  const nums = box.querySelector(".live-nums");
  if (!active(r)) nums.replaceChildren(outcome(r));
  else if (!moving(r)) nums.replaceChildren(pace(r));
  else nums.replaceChildren(...[h("span", {}, `${num(p.files_done)} of ${plural(p.files_total, "file")}`), h("span", {}, pace(r)),
    r.spec.kind === "ingest" && h("span", { class: "key", style: "--c:var(--new)" }, bytes(p.bytes_new), " new"), r.spec.kind === "ingest" && h("span", { class: "key", style: "--c:var(--dup)" }, bytes(p.bytes_done - p.bytes_new), " already stored")].filter(Boolean));
}
// Before the result is in, the same boxes show a dash.
function numbers(r, x) {
  const v = (y) => (r.result ? y : "\u2013");
  switch (r.spec.kind) {
    case "ingest": return facts([["Files", v(num(x.files))], ["Skipped, unchanged", v(num(x.skipped))], ["Read", v(num(x.read))], ["Size read", v(bytes(x.bytes_read))], ["New data", v(bytes(x.new_bytes))], ["New chunks", v(num(x.new_chunks))], ...(r.spec.client ? [["Sent", v(bytes((x.sent_bytes || 0) + (x.list_bytes || 0)))], ["Requests", v(num(x.requests))], ["Errors", v(num(x.errors))]] : [["Double writes avoided", v(num(x.shared_in_flight))], ["fsyncs", v(num(x.fsyncs))], ["Errors", v(num(x.errors))]])]);
    case "restore": return facts([["Files", v(num(x.files))], ["Size", v(bytes(x.bytes))], ["Errors", v(num(x.errors))]]);
    case "gc": return facts([["Live", v(bytes(x.live_bytes))], ["Garbage", v(bytes(x.garbage_bytes))], ["Segments", v(num(x.segments))], ["Rewritten", v(num(x.compacted))], ["Copied", v(bytes(x.copied_bytes || 0))], [r.spec.dry_run ? "Would free" : "Freed", v(bytes((x.freed_bytes || 0) - (x.copied_bytes || 0)))]]);
    case "verify": return facts([["Chunks checked", v(num(x.records))], ["Damaged", v(num(x.bad))], ["Missing", v(num(x.missing))], ["Garbage records", v(num(x.garbage))]]);
  }
  if (r.spec.kind === "testdata") return facts(r.spec.change ? [["Appended to", v(num(x.appended))], ["Edited inside", v(num(x.inserted))], ["Renamed", v(num(x.renamed))], ["Deleted", v(num(x.deleted))], ["New files", v(num(x.added))], ["New data", v(bytes(x.unique_bytes))]] : [["Files", v(num(x.files || x.added))], ["Size", v(bytes(x.bytes))], x.whole_bytes && ["Each file once", v(bytes(x.whole_bytes))], ["Perfect chunking", v(bytes(x.unique_bytes))]]);
  if (r.spec.kind === "damage") return facts([["Segment", v(num(x.segment))], ["Byte", v(num(x.offset))], ["Chunk size", v(bytes(x.chunk_bytes))]]);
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
  if (r.spec.kind !== "ingest" && r.spec.kind !== "restore") return null;
  if (s.length < 3) return h("section", {}, h("h3", {}, "Speed"), h("p", { class: "chart no-chart soft" }, active(r) ? "Appears once files are being read." : "Too little was read to chart."), h("p", {}, "\u00a0"));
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
const spans = new Set(["took", "open_store", "load_previous", "walk", "read_files", "write_snapshot", "checkpoint", "snapshot_check", "waited", "barrier_wait", "gc_pause_total", "open", "read", "hash", "fsync"]);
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
function chunkStream(canvas, run, wire) {
  const ctx = canvas.getContext("2d"), kind = run.spec.kind, back = kind === "restore", scan = kind === "gc" || kind === "verify" || ["forget", "testdata", "damage"].includes(kind);
  const css = (v) => getComputedStyle(document.documentElement).getPropertyValue(v).trim();
  let ink = {}, W = 0, H = 0, raf = 0, prev = 0, due = 0, rate = 0, mix = null, on = false, head = 0;
  const cell = wire ? 7 : 9, gap = 3, step = cell + gap, flying = [], grid = [];
  function size() {
    const d = devicePixelRatio || 1, b = canvas.getBoundingClientRect();
    if (!b.width || !canvas.isConnected) return;
    W = b.width; H = b.height; canvas.width = W * d; canvas.height = H * d; ctx.setTransform(d, 0, 0, d, 0, 0);
    ink = { new: css("--new"), dup: css("--dup"), both: css("--both"), line: css("--line") };
    const rows = Math.floor(H / step), cols = scan ? Math.floor(W / step) : Math.max(6, Math.floor((W * 0.3) / step)), n = rows * cols;
    while (grid.length < n) grid.push({ f: 0, c: "both", on: scan || back || Math.random() < 0.35 });
    grid.length = n; grid.rows = rows; grid.cols = cols;
    if (wire) grid.length = 0;
    draw(0);
  }
  // On a backup's line there is no room for the store's cells: new chunks run
  // through to the store, known ones fade out on the way.
  const place = (i) => [(scan ? 0 : W - grid.cols * step) + Math.floor(i / grid.rows) * step, (H - grid.rows * step) / 2 + (i % grid.rows) * step];
  function spawn() {
    if (wire) { flying.push({ isNew: !back && Math.random() < mix, y: H / 2 - cell / 2 + (Math.floor(Math.random() * 3) - 1) * step, t: 0, v: 0.45 + Math.random() * 0.25 }); return; }
    const isNew = !back && Math.random() < mix;
    let i = -1;
    if (isNew) { const free = grid.map((g, k) => (g.on || g.taken ? -1 : k)).filter((k) => k >= 0); if (!free.length) { for (const g of grid) if (Math.random() < 0.5) g.on = false; return; } i = free[Math.floor(Math.random() * Math.min(free.length, grid.rows * 2))]; grid[i].taken = true; }
    else { const have = grid.map((g, k) => (g.on ? k : -1)).filter((k) => k >= 0); if (!have.length) return; i = have[Math.floor(Math.random() * have.length)]; }
    flying.push({ i, isNew, y: H * (0.15 + 0.7 * Math.random()), t: 0, v: 0.55 + Math.random() * 0.3 });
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
    for (const m of flying) {
      if (wire) { const u = back ? 1 - m.t : m.t; box(u * (W + cell) - cell, m.y, cell, m.isNew ? ink.new : ink.dup, m.isNew ? 1 : Math.min(1, (1 - m.t) * 2.2)); continue; }
      const [gx, gy] = place(m.i), e = m.t * m.t * (3 - 2 * m.t), t = back ? 1 - e : e;
      const x = -cell + (gx + cell) * t, y = m.y + (gy - m.y) * Math.pow(t, 3);
      box(x, y, cell, m.isNew ? ink.new : ink.dup, 1);
    }
    ctx.globalAlpha = 1;
  }
  function frame(now) {
    const dt = Math.min(0.05, (now - prev) / 1000 || 0); prev = now;
    if (on && !scan) { due += dt * (rate && mix != null ? Math.min(wire ? 30 : 70, (wire ? 3 : 6) + (wire ? 3 : 7) * Math.log2(1 + rate / 1e6)) : 0); while (due > 1) { due--; if (flying.length < 160) spawn(); } }
    if (scan && on) { head += dt * W * 0.45; if (head > W + 90) head = 0; }
    for (let k = flying.length - 1; k >= 0; k--) {
      const m = flying[k]; m.t += dt * m.v;
      if (m.t >= 1) { flying.splice(k, 1); const g = wire ? null : grid[m.i]; if (g) { g.on = true; g.taken = false; g.f = 1; g.c = m.isNew ? "new" : "dup"; } }
    }
    draw(dt);
    raf = on || flying.length || grid.some((g) => g.f > 0) ? requestAnimationFrame(frame) : 0;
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
  if (!active(r)) speeds.delete(r.id);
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
      $("conn").hidden = true;
      render();
    } while (again);
  })();
  if ($("practice").open && !faultData) loading.then(loadFaults, () => {});
  try { await loading; } catch { $("conn").hidden = false; } finally { loading = null; }
}
// The stream may be held back by a proxy, or die without a word. The server
// sends a ping every few seconds, so silence means trouble: then we ask for
// the news ourselves, and open the stream again now and then.
const QUIET = 12000, RETRY = 30000;
let stream = null, heard = 0, opened = 0; // heard is 0 until the stream has proved itself
function connect() {
  if (stream) stream.close();
  const es = stream = new EventSource("/api/events");
  opened = Date.now();
  for (const t of ["hello", "ping", "state", "run", "line", "sample"]) es.addEventListener(t, () => { heard = Date.now(); });
  es.addEventListener("hello", () => { $("conn").hidden = true; load(); if (drawerRun) openDrawer(drawerRun.id); }); // also after a reconnect: catch up on what was missed
  es.addEventListener("state", load);
  es.addEventListener("run", (e) => {
    const r = JSON.parse(e.data), changed = upsert(r);
    if (changed) render(); else tick(r);
    if (drawerRun && drawerRun.id === r.id) {
      const was = drawerRun.status;
      drawerRun = { ...drawerRun, ...r, watched: drawerRun.watched, lines: drawerRun.lines, samples: drawerRun.samples };
      if (was !== r.status) renderDrawer(); else liveBlock(r);
    }
    if ($("practice").open && !active(r)) refreshFaults();
    if ($("health").open && !active(r)) setTimeout(loadTrend, 300);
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
  es.onerror = () => { heard = 0; if (es.readyState === EventSource.CLOSED) setTimeout(() => es === stream && connect(), 2000); };
}
setInterval(async () => {
  if (document.hidden) return;
  const quiet = Date.now() - heard > QUIET, waiting = $("joined") && !$("joined").classList.contains("yes");
  if (!quiet && !waiting) return;
  if (quiet && Date.now() - opened > RETRY) connect();
  await load(); // says so if the server can't be reached
  if (quiet && drawerRun && active(drawerRun)) {
    try {
      const r = await api("GET", "/api/runs/" + drawerRun.id);
      if (drawerRun && drawerRun.id === r.id) { drawerRun = { ...r, watched: drawerRun.watched }; renderDrawer(); }
    } catch { /* the next round tries again */ }
  }
}, 2000);
setInterval(() => { if (!document.hidden && !document.querySelector("dialog[open]")) render(); }, 60000); // "5 minutes ago" moves on
setInterval(() => { if (!document.hidden) load(); }, 600000); // backups get old while nothing happens
load();
connect();
