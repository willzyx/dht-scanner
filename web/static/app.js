"use strict";

// The list of the latest torrents. It loads the newest ones, then asks every
// few seconds for whatever was found since and puts it on top.
//
// Torrent and file names are text written by strangers. They only ever reach
// the page through textContent, never as HTML.

const POLL_MS = 3000;
const INITIAL = 100; // torrents loaded when the page opens
const PAGE = 50; // torrents added by "Show older"
const MAX_ROWS = 2000; // rows kept in the page; older ones are dropped

const list = document.getElementById("torrents");
const olderButton = document.getElementById("older");
const statusLine = document.getElementById("status");
const crawlingButton = document.getElementById("crawling");
const notice = document.getElementById("notice");
const empty = document.getElementById("empty");

let newestId = 0;
let oldestId = 0;
let crawling = true;
let loaded = false; // the first torrents have arrived
let refreshing = null; // the refresh under way, if there is one

function el(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined) node.textContent = text;
  return node;
}

function formatSize(bytes) {
  const units = ["B", "KB", "MB", "GB", "TB", "PB"];
  let value = bytes;
  let unit = 0;
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024;
    unit++;
  }
  const digits = unit === 0 || value >= 100 ? 0 : 1;
  return value.toFixed(digits) + " " + units[unit];
}

function formatCount(n, word) {
  return n + " " + word + (n === 1 ? "" : "s");
}

async function getJSON(url) {
  const response = await fetch(url, { credentials: "same-origin" });
  if (response.status === 401) {
    // The session ended, most likely because the scanner was restarted.
    window.location.assign("/login");
    throw new Error("not logged in");
  }
  if (!response.ok) throw new Error("HTTP " + response.status);
  return response.json();
}

async function postJSON(url, body) {
  const response = await fetch(url, {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  if (response.status === 401) {
    window.location.assign("/login");
    throw new Error("not logged in");
  }
  if (!response.ok) throw new Error("HTTP " + response.status);
  return response.json();
}

function fileItems(files) {
  return files.map((file) => {
    const item = el("li");
    item.append(el("span", "path", file.path), el("span", "size", formatSize(file.size)));
    return item;
  });
}

function torrentRow(torrent) {
  const row = el("li", "torrent");
  row.append(el("div", "name", torrent.name || "(no name)"));

  const found = new Date(torrent.found_at);
  const meta = [
    found.toLocaleString(),
    formatSize(torrent.total_size),
    formatCount(torrent.file_count, "file"),
    torrent.infohash,
  ];
  row.append(el("div", "meta", meta.join(" | ")));

  const files = el("ul", "files");
  files.append(...fileItems(torrent.files));
  row.append(files);

  if (torrent.file_count > torrent.files.length) {
    const more = el("button", "more", "Show more files");
    more.type = "button";
    more.addEventListener("click", async () => {
      more.disabled = true;
      try {
        // The scanner keeps the first files of a torrent, not all of them.
        const full = await getJSON("/api/torrents/" + torrent.infohash);
        files.replaceChildren(...fileItems(full.files));
        const left = full.file_count - full.files.length;
        if (left > 0) {
          more.replaceWith(el("div", "meta", "and " + formatCount(left, "more file") + " that the scanner did not keep"));
        } else {
          more.remove();
        }
      } catch (err) {
        more.disabled = false;
      }
    });
    row.append(more);
  }
  return row;
}

function showOlder(torrents) {
  for (const torrent of torrents) {
    list.append(torrentRow(torrent));
    oldestId = torrent.id;
  }
}

function showNewer(torrents) {
  // The API returns these oldest first, so the last one ends up on top.
  for (const torrent of torrents) {
    const row = torrentRow(torrent);
    row.classList.add("new");
    list.prepend(row);
    newestId = torrent.id;
    // Dropping the class on the next frame starts the fade to normal.
    requestAnimationFrame(() => requestAnimationFrame(() => row.classList.remove("new")));
  }
  while (list.children.length > MAX_ROWS) list.lastElementChild.remove();
}

function showStatus(stats) {
  // The switch follows the scanner, not the last click: another tab or a
  // restart may have changed it.
  crawling = stats.crawling;
  crawlingButton.textContent = crawling ? "Pause crawling" : "Resume crawling";
  crawlingButton.classList.toggle("paused", !crawling);
  crawlingButton.hidden = false;
  statusLine.classList.toggle("paused", !crawling);

  const parts = [
    stats.stored + " stored",
    "found " + stats.torrents_ok + " since start",
    "hash queue " + stats.hash_queue + "/" + stats.hash_queue_limit,
    "workers " + stats.workers_busy + "/" + stats.workers,
  ];
  if (!crawling) parts.unshift("paused");
  statusLine.textContent = parts.join(" | ");
}

async function toggleCrawling() {
  crawlingButton.disabled = true;
  try {
    await postJSON("/api/crawling", { enabled: !crawling });
    // A refresh that began before the switch may not show it yet.
    await refreshing;
    await refresh();
  } catch (err) {
    notice.textContent = "Could not switch crawling. Try again.";
    notice.hidden = false;
  } finally {
    crawlingButton.disabled = false;
  }
}

// loadLatest fills the empty page with the newest torrents.
async function loadLatest() {
  const data = await getJSON("/api/torrents?limit=" + INITIAL);
  showOlder(data.torrents);
  if (data.torrents.length > 0) newestId = data.torrents[0].id;
  empty.hidden = data.torrents.length > 0;
  olderButton.hidden = data.torrents.length < INITIAL;
  loaded = true;
}

// refresh brings the page up to date. Only one runs at a time: two requests
// for what is newer than the same torrent would both put their answer on the
// page. Whoever asks while one is under way gets that one.
function refresh() {
  if (!refreshing) {
    refreshing = update().finally(() => {
      refreshing = null;
    });
  }
  return refreshing;
}

async function update() {
  try {
    // Until the first load has worked there is nothing to be newer than, and
    // asking for what is newer would start the list from its oldest end.
    if (!loaded) await loadLatest();
    const [newer, stats] = await Promise.all([
      getJSON("/api/torrents?after=" + newestId + "&limit=200"),
      getJSON("/api/stats"),
    ]);
    showNewer(newer.torrents);
    showStatus(stats);
    if (list.children.length > 0) empty.hidden = true;
    notice.hidden = true;
  } catch (err) {
    notice.textContent = "The scanner is not answering. Retrying...";
    notice.hidden = false;
  }
}

async function loadOlder() {
  olderButton.disabled = true;
  try {
    const data = await getJSON("/api/torrents?before=" + oldestId + "&limit=" + PAGE);
    showOlder(data.torrents);
    olderButton.hidden = data.torrents.length < PAGE;
  } finally {
    olderButton.disabled = false;
  }
}

// poll refreshes the page for as long as it is open. The pause is counted
// from the end of a refresh, so a slow scanner is asked less often.
async function poll() {
  await refresh();
  setTimeout(poll, POLL_MS);
}

olderButton.addEventListener("click", loadOlder);
crawlingButton.addEventListener("click", toggleCrawling);
poll();
