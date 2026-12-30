// The public website: channels with a player, in the layout and design chosen
// in the editor. Inside the editor (/site/ in a frame) it also shows unsaved
// changes the editor sends.
import {play} from "/player.js";
import {decorate} from "/frame.js";
import {askChannel, showLogin, signOut} from "/login.js";

const $ = s => document.querySelector(s);
const el = (tag, props = {}, ...kids) => {
  const e = Object.assign(document.createElement(tag), props);
  e.append(...kids.filter(k => k != null && k !== ""));
  return e;
};

let site = null, draft = null, current = null, built = "", playing = null, bugKey = "", stop = () => {};
let stamp = Date.now();
const screen = el("div", {className: "screen"});
const viewer = $("#viewer");

// What to show: the saved website, with the editor's changes on top.
function view() {
  const v = {...site, ...(draft ?? {})};
  const info = new Map(site.channels.map(c => [c.id, c]));
  v.channels = (draft?.channels ?? site.channels)
    .map(d => ({...info.get(d.id), ...d}))
    .filter(c => c.name && c.show && c.playable);
  return v;
}

let next;

async function load() {
  try {
    const res = await fetch("/api/site", {cache: "no-store", signal: AbortSignal.timeout?.(30000)});
    if (res.ok) {
      site = await res.json();
      render();
    } else if (!site) {
      closed();
    }
  } catch {}
  clearTimeout(next); // the editor calls this as well when it saves
  next = setTimeout(load, 15000);
}

function closed() {
  $("#title").textContent = "This website is not published yet.";
  document.documentElement.dataset.theme = "dark";
}

function render() {
  const v = view(), root = document.documentElement;
  root.dataset.theme = v.theme;
  root.dataset.layout = v.layout;
  root.style.setProperty("--accent", v.accent);
  document.title = v.title || "Live";
  $("#logo").hidden = !v.logo;
  if (v.logo && $("#logo").getAttribute("src") !== v.logo) $("#logo").src = v.logo;
  $("#logo").alt = v.title ? "" : "Logo";
  $("#title").textContent = v.title;
  $("#intro").textContent = v.intro;
  $("#intro").hidden = !v.intro;
  $("#footer").textContent = v.footer;
  $("#footer").hidden = !v.footer;
  $("#sign-out").hidden = !v.signedIn;

  const ids = v.channels.map(c => c.id);
  if (!ids.includes(current)) {
    const wanted = decodeURIComponent(location.hash.slice(1));
    current = ids.includes(wanted) ? wanted : (v.channels.find(c => c.live) ?? v.channels[0])?.id ?? null;
  }
  if (built !== v.layout) build(v.layout);
  fill(v);
}

// The page parts of each layout. The player box moves along, so it keeps playing.
function build(layout) {
  built = layout;
  const main = $("#main");
  const stage = el("section", {className: "stage"}, el("div", {className: "now"}, el("h2"), el("p")));
  const list = el("nav", {className: "channels", ariaLabel: "Channels"});
  if (viewer.open) viewer.close();
  if (layout === "wall") {
    main.replaceChildren(list);
    $(".viewer-stage").replaceChildren(screen);
  } else {
    stage.prepend(screen);
    main.replaceChildren(...(layout === "guide" ? [el("div", {className: "guide"}, stage, list)] : [stage, list]));
  }
}

function fill(v) {
  const main = $("#main"), list = main.querySelector(".channels");
  if (!v.channels.length) {
    list.replaceChildren(el("p", {className: "empty", textContent: "No channels at the moment."}));
  } else {
    list.replaceChildren(...v.channels.map(card));
  }
  const c = v.channels.find(c => c.id === current);
  const name = c?.name ?? "", text = c?.description ?? "";
  if (v.layout === "wall") {
    $("#viewer-name").textContent = name;
    $(".viewer-text").textContent = text;
    if (!viewer.open) { halt(); return; }
  } else {
    const now = main.querySelector(".now");
    now.querySelector("h2").replaceChildren(name, c?.live ? el("span", {className: "live", textContent: "Live"}) : null);
    now.querySelector("p").textContent = text;
    now.hidden = !c;
    main.querySelector(".stage").hidden = !c;
  }
  start(c ? current : null, v.bug);
}

function card(c) {
  const img = el("img", {alt: "", loading: "lazy", src: `/api/site/preview/${encodeURIComponent(c.id)}?t=${stamp}`});
  img.onerror = () => { img.hidden = true; };
  const b = el("button", {type: "button", className: "card", onclick: () => select(c.id)},
    el("span", {className: "thumb"}, img, el("span", {className: c.live ? "tag live" : "tag", textContent: !c.live ? "Off air" : c.login ? "Live, with login" : "Live"})),
    el("span", {className: "meta"}, el("b", {textContent: c.name}), c.description ? el("small", {textContent: c.description}) : null));
  if (c.id === current) b.setAttribute("aria-current", "true");
  return b;
}

function select(id) {
  current = id;
  history.replaceState(null, "", "#" + encodeURIComponent(id));
  if (built === "wall" && !viewer.open) viewer.showModal();
  render();
}

let turn = 0; // only the answer to the last choice may start a player

async function start(id, bug) {
  if (!id) return halt();
  if (playing !== id) {
    halt();
    playing = id;
    const mine = turn;
    let info, login;
    try {
      const res = await askChannel(id);
      login = res.status === 401;
      if (res.ok) info = await res.json();
    } catch {}
    if (mine !== turn) return;
    if (login) return showLogin(screen, id, reload);
    if (!info) {
      screen.replaceChildren(el("p", {textContent: "Waiting for the stream…"}));
      playing = null;
      setTimeout(() => { if (mine === turn) render(); }, 5000);
      return;
    }
    stop = play(screen, id, info, info.servers, reload);
    bugKey = "";
  }
  if (!screen.querySelector("video")) return; // the sign-in is shown
  const key = JSON.stringify(bug ?? null);
  if (key !== bugKey) {
    decorate(screen, bug);
    bugKey = key;
  }
}

function halt() {
  turn++;
  stop();
  stop = () => {};
  playing = null;
  bugKey = "";
  screen.replaceChildren();
}

// After signing in or out: other pictures, and the player starts again.
function reload() {
  halt();
  stamp = Date.now();
  load();
}
$("#sign-out").onclick = async () => { await signOut(); reload(); };

viewer.querySelector(".close").onclick = () => viewer.close();
viewer.addEventListener("close", () => { halt(); history.replaceState(null, "", location.pathname); });
viewer.addEventListener("click", e => { if (e.target === viewer) viewer.close(); });

// The editor sends its unsaved changes to the preview.
window.addEventListener("message", e => {
  if (e.origin !== location.origin || e.source !== window.parent) return;
  if (e.data?.type === "site-draft") { draft = e.data.site; if (site) render(); }
  if (e.data?.type === "site-saved") { draft = null; load(); }
});

setInterval(() => { stamp = Date.now(); if (site) render(); }, 30000);
load();
