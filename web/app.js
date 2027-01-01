import {play} from "/player.js";

const $ = s => document.querySelector(s);
const el = (tag, props = {}, ...children) => {
  const e = Object.assign(document.createElement(tag), props);
  e.append(...children.filter(c => c != null));
  return e;
};

async function api(method, path, body) {
  const res = await fetch("/api" + path, {
    method,
    headers: method === "GET" ? {} : {"Content-Type": "application/json"},
    body: method === "GET" ? undefined : JSON.stringify(body ?? {}),
    signal: method === "GET" ? AbortSignal.timeout?.(30000) : undefined, // the page asks again
  });
  const data = await res.json().catch(() => null);
  if (res.status === 401 && path !== "/login") showGate(false);
  if (!res.ok) throw new Error(data?.error ?? "The server did not answer correctly.");
  return data;
}

const sentence = s => s ? s[0].toUpperCase() + s.slice(1) : s;

// Runs a form action, shows its error in the form and blocks double clicks.
async function run(form, button, busyText, action) {
  const error = form.querySelector(".error"), text = button.textContent;
  error.textContent = "";
  button.disabled = true;
  if (busyText) button.textContent = busyText;
  try { await action(); } catch (e) { error.textContent = sentence(e.message); }
  button.disabled = false;
  if (busyText) button.textContent = text;
}

// ---- sign in ----
let timer, state;

async function showGate(setup) {
  clearTimeout(timer);
  document.querySelectorAll("dialog[open]").forEach(d => d.close());
  $("#app").hidden = $("#edge-app").hidden = true;
  $("#gate").hidden = false;
  $("#gate-title").textContent = setup ? "Welcome" : "Sign in";
  $("#gate-text").hidden = $("#gate-role").hidden = !setup;
  $("#gate-button").textContent = setup ? "Set password" : "Sign in";
  $("#gate-password").autocomplete = setup ? "new-password" : "current-password";
  $("#gate-form").onsubmit = e => {
    e.preventDefault();
    run(e.target, $("#gate-button"), "", async () => {
      const role = $("#gate-form").elements.role.value;
      await api("POST", setup ? "/setup" : "/login", {password: $("#gate-password").value, role});
      $("#gate-password").value = "";
      showApp();
    });
  };
  $("#gate-password").focus();
}

function showApp() {
  $("#gate").hidden = true;
  refresh();
}

// ---- channel tiles ----
const formats = [["hls", "HLS"], ["webrtc", "WebRTC"], ["rtmp", "RTMP"], ["srt", "SRT"], ["rtsp", "RTSP"]];
const rawFormats = [["ndi", "NDI"], ["omt", "OMT"]];
const codecNames = {mpeg2video: "MPEG-2", h264: "H.264", hevc: "H.265", rawvideo: "NDI"};
const tiles = new Map();

async function refresh() {
  clearTimeout(timer);
  try {
    state = await api("GET", "/state");
    $("#offline").hidden = $("#edge-offline").hidden = true;
    const edge = state.role === "edge";
    $("#app").hidden = edge;
    $("#edge-app").hidden = !edge;
    if (edge) renderEdge(); else render();
  } catch {
    if (!$("#gate").hidden) return;
    $("#offline").hidden = $("#edge-offline").hidden = false;
  }
  clearTimeout(timer);
  timer = setTimeout(refresh, 2000);
}

function describe(p) {
  if (!p) return "";
  const size = p.height ? ` ${p.width}×${p.height}${p.interlaced ? "i" : "p"}` : "";
  return (codecNames[p.video] ?? p.video.toUpperCase()) + size;
}

function render() {
  const {channels, status} = state;
  $("#empty").hidden = channels.length > 0;
  const live = channels.filter(c => status[c.id]?.state === "live").length;
  const watching = Object.values(status).flatMap(s => Object.values(s.viewers ?? {})).reduce((a, b) => a + b, 0);
  $("#summary").textContent = channels.length ? `${live} of ${channels.length} live, ${watching} watching` : "";
  renderEdges();

  for (const [id, t] of tiles) if (!channels.some(c => c.id === id)) { t.root.remove(); tiles.delete(id); }
  for (const c of channels) {
    if (!tiles.has(c.id)) {
      const t = makeTile(c.id);
      tiles.set(c.id, t);
      $("#grid").append(t.root);
    }
    updateTile(tiles.get(c.id), c, status[c.id]);
  }
}

function makeTile(id) {
  const img = el("img", {alt: "", hidden: true});
  img.onload = () => { img.hidden = false; };
  img.onerror = () => { img.hidden = true; };
  const badge = el("span", {className: "badge"});
  const screen = el("button", {className: "preview", onclick: () => openPlayer(id)}, img, badge);
  const name = el("h2"), info = el("p", {className: "info"}), source = el("p", {className: "source"});
  const switches = {};
  const row = el("div", {className: "switches"});
  for (const [key, label] of formats) {
    const count = el("span", {className: "count"});
    const box = el("input", {type: "checkbox"});
    box.onchange = () => setOutput(id, key, box);
    switches[key] = {box, count};
    row.append(el("label", {className: "switch"}, box, label, count));
  }
  // NDI and OMT work when their helpers are installed.
  const raw = {};
  for (const [key, name] of rawFormats) {
    const box = el("input", {type: "checkbox"}), count = el("span", {className: "count"});
    box.onchange = () => setOutput(id, key, box);
    raw[key] = {box, count, label: el("label", {className: "switch"}, box, name, count)};
    row.append(raw[key].label);
  }
  // TR-10 appears once it is switched on in Settings.
  const tr10 = el("input", {type: "checkbox"});
  tr10.onchange = () => setTR10(id, tr10);
  const tr10Label = el("label", {className: "switch"}, tr10, "TR-10");
  row.append(tr10Label);
  // Multicast on the local network, for VLC, decoders and (optionally) AES67 audio devices.
  const mcast = {};
  for (const [key, label, title] of [["video", "Multicast", "MPEG-TS on the local network, announced with SAP"],
                                      ["audio", "AES67", "Sound as AES67 on the local network, announced with SAP"]]) {
    const box = el("input", {type: "checkbox"});
    box.onchange = () => setMulticast(id, key, box);
    const label_ = el("label", {className: "switch", title}, box, label);
    mcast[key] = {box, label: label_};
    row.append(label_);
  }
  const links = el("button", {textContent: "Addresses", onclick: () => openLinks(id)});
  const edit = el("button", {textContent: "Edit", onclick: () => openChannel(id)});
  const error = el("p", {className: "error", role: "alert"});
  const root = el("article", {className: "card tile"}, screen, name, source, info, row, error,
    el("div", {className: "actions"}, links, edit));
  return {root, img, badge, screen, name, source, info, switches, mcast, raw, tr10, tr10Label, error, busy: 0, loaded: 0};
}

const stateNames = {live: "Live", starting: "Starting", nosignal: "No signal", off: "Off"};

// An SRT stream that arrives here, srtin://PORT or srtin://PORT/STREAM-ID.
function srtLabel(url) {
  const [, port, stream] = url.match(/^srtin:\/\/(\d+)\/?(.*)$/s) ?? [];
  return `port ${port}` + (stream ? `, stream ID ${stream.length > 24 ? stream.slice(0, 20) + "…" : stream}` : "");
}

// What a sender must be set to for a channel that waits on an SRT port.
const srtSender = url => {
  const [, port, stream] = url.match(/^srtin:\/\/(\d+)\/?(.*)$/s);
  return `Set the sender (vMix and others) to type Caller, hostname ${serverName()}, port ${port}, no passphrase, `
    + (stream ? `stream ID ${stream}.` : port === "8890" ? "no stream ID." : "any stream ID or none.") + " The channel waits and goes live when it sends.";
};
// The ports a channel can wait on before anything arrives there; on 8890 the stream ID decides.
const freeSRTPorts = (id, taken = []) => Array.from({length: 9}, (_, i) => `srtin://${8891 + i}`)
  .filter(url => !taken.includes(url) && !state.channels.some(c => c.id !== id && c.url === url));

function inputLabel(c) {
  if (c.url.startsWith("srtin://")) return `From SRT, ${srtLabel(c.url)}`;
  if (c.url.startsWith("push://")) return "An encoder sends to this channel";
  if (/^(ndi|omt):/.test(c.url)) return `From ${c.url.slice(0, 3).toUpperCase()} source ${c.url.slice(6)}`;
  if (c.url === "tr10://") return "From a TR-10 sender";
  return "From " + c.url + (c.program ? `, program ${c.program}` : "");
}

// Where encoders send a pushed channel. The stream key in them is its password.
function serverName() {
  // Opened on the server itself, the page's own address would mean nothing to an encoder.
  const local = /^(localhost|127\.|\[::1\])/.test(location.hostname);
  return (local && state.settings.publicHost) || location.hostname;
}

function encoderLinks(c) {
  const host = serverName(), o = state.outputs;
  const key = c.url.slice(7), web = `${location.protocol}//${host}${location.port ? ":" + location.port : ""}`;
  return [
    ["RTMP server (OBS: Server)", `rtmp://${host}:${o.rtmp}/in`],
    ["RTMP stream key (OBS: Stream Key)", key],
    ["RTMP as one address (devices without a key field)", `rtmp://${host}:${o.rtmp}/in/${key}`],
    ["SRT", `srt://${host}:${o.srt}?streamid=publish:in/${key}`],
    [`SRT Stream ID (vMix: type Caller, hostname ${host}, port ${o.srt} for every channel)`, `publish:in/${key}`],
    ["RTSP", `rtsp://${host}:${o.rtsp}/in/${key}`],
    ["WebRTC (WHIP, OBS: WHIP)", `${web}/in/${key}/whip`],
  ];
}

const linkRow = (label, url) => copyRow(label, url, el("input", {value: url, readOnly: true, onfocus: e => e.target.select()}));
const textRow = (label, text) => copyRow(label, text, el("textarea", {value: text, readOnly: true, rows: 3, className: "mono", spellcheck: false, onfocus: e => e.target.select()}));

function copyRow(label, url, input) {
  const copy = el("button", {type: "button", textContent: "Copy", onclick: async () => {
    input.select();
    // The clipboard API only exists on https pages.
    if (navigator.clipboard) await navigator.clipboard.writeText(url); else document.execCommand("copy");
    copy.textContent = "Copied";
    setTimeout(() => copy.textContent = "Copy", 1500);
  }});
  return el("label", {}, label, el("div", {className: "row"}, input, copy));
}

function updateTile(t, c, s) {
  const st = s?.state ?? "off";
  t.name.textContent = c.name;
  t.source.textContent = inputLabel(c);
  t.screen.ariaLabel = `Watch ${c.name}`;
  t.screen.disabled = st !== "live";
  t.badge.textContent = stateNames[st];
  t.badge.className = "badge " + st;
  if (st === "live") {
    if (Date.now() - t.loaded > 1900) { t.loaded = Date.now(); t.img.src = `/api/channels/${encodeURIComponent(c.id)}/preview.jpg?t=${t.loaded}`; }
  } else t.img.hidden = true;
  let info = describe(s?.input);
  if (c.url === "tr10://") info = info.replace(/^NDI/, "TR-10");
  if (c.url.startsWith("omt://")) info = info.replace(/^NDI/, "OMT");
  if (info && s.converted) info += ", converted for browsers";
  if (st === "nosignal" || (st !== "live" && s?.problem)) info = sentence(s.problem);
  t.info.textContent = info || (st === "off" ? "Switched off" : "Reading the stream");
  const failing = c.pushes.filter(p => p.enabled && s?.pushes?.[p.id] && !["running", "waiting"].includes(s.pushes[p.id]));
  const mcastNames = {video: "multicast", audio: "AES67"};
  const mcastProblems = Object.entries(s?.multicast ?? {}).filter(([, m]) => !["running", "waiting"].includes(m)).map(([k, m]) => `${mcastNames[k]}: ${sentence(m)}`);
  if (!t.busy) t.error.textContent = failing.length ? `Cannot send to ${failing.map(p => p.name || "a destination").join(", ")}. Open Edit for details.`
    : mcastProblems.length ? `Cannot send ${mcastProblems.join(" ")}` : "";
  t.mcast.audio.label.hidden = !state.settings.aes67;
  for (const [key, name] of rawFormats) {
    const {box, count, label} = t.raw[key], version = state.machine[key], problem = s?.[key];
    box.disabled = !version && !c.outputs[key];
    label.classList.toggle("off", !version);
    label.title = version ? `${name} ${version.replace(name + " ", "")}` : state.machine[key + "Problem"] || `${name} is not installed`;
    if (!t.busy) box.checked = c.outputs[key];
    count.textContent = s?.viewers?.[key] || "";
    if (!t.busy && !t.error.textContent && problem && !["running", "waiting"].includes(problem)) t.error.textContent = `Cannot send ${name}: ${sentence(problem)}`;
  }
  const chosen = !!(c.tr10.video || c.tr10.audio), sends = !!(c.tr10.video && !c.tr10.videoOff || c.tr10.audio && !c.tr10.audioOff || chosen && c.tr10.data && !c.tr10.dataOff);
  t.tr10Label.hidden = !state.settings.tr10.enabled;
  t.tr10.disabled = !state.machine.tr10 && !sends;
  t.tr10Label.classList.toggle("off", !state.machine.tr10);
  if (!t.busy) t.tr10.checked = sends;
  t.tr10Label.title = !state.machine.tr10 ? state.machine.tr10Problem : !sends && chosen ? "Switched off by an NMOS controller"
    : `${{...tr10Kinds, raw: "Uncompressed"}[c.tr10.video] ?? "Sound only"}${s?.tr10Kbit && c.tr10.video ? `, ${Math.round(s.tr10Kbit / 1000)} Mbit/s` : ""}`;
  if (!t.busy && !t.error.textContent && s?.tr10 && !["running", "waiting"].includes(s.tr10)) t.error.textContent = `Cannot send TR-10: ${sentence(s.tr10)}`;
  if (!t.busy && !t.error.textContent && s?.sound) t.error.textContent = `No sound: ${sentence(s.sound)}`;
  if (!t.busy && !t.error.textContent && s?.noData) t.error.textContent = `Ancillary data is not passed on: ${sentence(s.noData)}`;
  for (const [paths, what] of [[s?.sentPaths, "output"], [s?.receivedPaths, "input"]])
    if (!t.busy && !t.error.textContent && paths && !paths.protected && paths.note) t.error.textContent = `The TR-10 ${what} has no protection now: ${sentence(paths.note)}`;
  if (!t.busy) for (const k of ["video", "audio"]) t.mcast[k].box.checked = c.multicast[k];
  for (const [key] of formats) {
    if (!t.busy) t.switches[key].box.checked = c.outputs[key];
    const n = s?.viewers?.[key];
    t.switches[key].count.textContent = n || "";
    t.switches[key].count.title = n ? `${n} watching` : "";
  }
}

async function setOutput(id, key, box) {
  const t = tiles.get(id), c = state.channels.find(c => c.id === id);
  t.busy++;
  c.outputs[key] = box.checked; // so that quick clicks on two switches add up
  try {
    await api("PUT", `/channels/${encodeURIComponent(id)}`, {outputs: c.outputs});
    t.error.textContent = "";
  } catch (e) {
    c.outputs[key] = !box.checked;
    box.checked = !box.checked;
    t.error.textContent = sentence(e.message);
  }
  t.busy--;
}

// The switch on the tile sends picture and sound; which kind of picture is chosen in Edit.
async function setTR10(id, box) {
  const t = tiles.get(id), c = state.channels.find(c => c.id === id), on = box.checked;
  const stream = !on ? {video: "", audio: false} : c.tr10.video || c.tr10.audio ? {} // a controller had switched it off
    : {video: !state.machine.tr10JXS ? "raw" : state.machine.tr10JXSReceiver ? "h264" : "jxs", audio: true};
  t.busy++;
  try {
    await api("PUT", `/channels/${encodeURIComponent(id)}`, {tr10: {...stream, videoOff: false, audioOff: false, dataOff: false, videoPathOff: [false, false], audioPathOff: [false, false], dataPathOff: [false, false]}});
    Object.assign(c.tr10, stream, {videoOff: false, audioOff: false, dataOff: false});
    t.error.textContent = "";
  } catch (e) {
    box.checked = !on;
    t.error.textContent = sentence(e.message);
  }
  t.busy--;
}

async function setMulticast(id, key, box) {
  const t = tiles.get(id), c = state.channels.find(c => c.id === id);
  t.busy++;
  c.multicast[key] = box.checked;
  try {
    await api("PUT", `/channels/${encodeURIComponent(id)}`, {multicast: {[key]: box.checked}});
    t.error.textContent = "";
  } catch (e) {
    c.multicast[key] = !box.checked;
    box.checked = !box.checked;
    t.error.textContent = sentence(e.message);
  }
  t.busy--;
}

// ---- dialogs ----
document.querySelectorAll("[data-close]").forEach(b => b.onclick = () => b.closest("dialog").close());
const open = d => { d.querySelectorAll(".error").forEach(e => e.textContent = ""); d.showModal(); };
const option = (value, text) => el("option", {value, textContent: text});

let stopPlayer = () => {};
function openPlayer(id) {
  const c = state.channels.find(c => c.id === id), d = $("#player");
  d.querySelector("h2").textContent = c.name;
  open(d);
  stopPlayer = play(d.querySelector(".screen"), id, {...c.outputs, buffers: c.buffers, qualities: state.status[id]?.qualities, key: c.login && state.key});
}
$("#player").addEventListener("close", () => stopPlayer());

function openLinks(id) {
  const c = state.channels.find(c => c.id === id), host = location.hostname, o = state.outputs;
  // A channel with login has other addresses for each viewer.
  const viewer = $("#links-viewer select"), names = [...viewer.options].map(v => v.value);
  if (c.login && names.join("\n") !== state.viewers.map(v => v.name).join("\n")) {
    const chosen = viewer.value;
    viewer.replaceChildren(...state.viewers.map(v => option(v.name, v.name)));
    if (state.viewers.some(v => v.name === chosen)) viewer.value = chosen;
  }
  viewer.onchange = () => openLinks(id);
  const key = c.login ? state.viewers.find(v => v.name === viewer.value)?.key : "";
  $("#links-viewer").hidden = !key;
  $("#links-login").hidden = !c.login;
  $("#links-login").textContent = key ? "These addresses contain the key of this viewer: whoever has them can watch. The player page also works without the key, it then asks for name and password."
    : "This channel can only be watched with a login. Add somebody under Viewers to get the addresses.";
  const q = key ? "?key=" + key : "", can = f => !(c.login && !key) && c.outputs[f];
  const rows = [
    [can("hls") || can("webrtc"), "Player page", `${location.origin}/watch/${id}${q}`],
    [can("hls"), "HLS", `${location.origin}/live/${id}/index.m3u8${q}`],
    [can("webrtc"), "WebRTC (WHEP)", `${location.origin}/rtc/${id}/whep${q}`],
    [can("rtmp"), "RTMP", `rtmp://${host}:${o.rtmp}/live/${id}${q}`],
    [can("srt"), "SRT", `srt://${host}:${o.srt}?streamid=read:live/${id}${key ? ":::key=" + key : ""}`],
    [can("rtsp"), "RTSP", `rtsp://${host}:${o.rtsp}/live/${id}${q}`],
    [c.multicast.video && c.multicast.group, "Multicast (VLC, decoders)", `${c.multicast.plain ? "udp" : "rtp"}://@${c.multicast.group}`],
    [state.settings.aes67 && c.multicast.audio && c.multicast.audioGroup, "AES67 (L24, 48 kHz, stereo)", c.multicast.audioGroup],
  ].filter(r => r[0]);
  const tr10 = state.settings.tr10.enabled && (c.tr10.video || c.tr10.audio);
  if (tr10) {
    const ways = (first, second) => state.settings.tr10.secondIP && second ? `${first} and ${second}` : first;
    if (c.tr10.video) rows.push([true, `TR-10 picture (${tr10Kinds[c.tr10.video]})`, ways(c.tr10.videoGroup, c.tr10.videoGroup2)]);
    if (c.tr10.audio) rows.push([true, `TR-10 sound (${c.tr10.aes3 ? "AES3" : "L24"}, 48 kHz, stereo)`, ways(c.tr10.audioGroup, c.tr10.audioGroup2)]);
    if (c.tr10.data) rows.push([true, "TR-10 ancillary data", ways(c.tr10.dataGroup, c.tr10.dataGroup2)]);
    api("GET", `/channels/${encodeURIComponent(id)}/tr10`).then(sdp => {
      for (const [k, label] of [["video", "TR-10 picture, SDP"], ["audio", "TR-10 sound, SDP"], ["data", "TR-10 ancillary data, SDP"]]) if (sdp[k]) $("#link-list").append(textRow(label, sdp[k]));
    }).catch(() => {});
  }
  $("#links-tr10").hidden = !tr10;
  if (c.url.startsWith("push://")) rows.push(...encoderLinks(c).map(([label, url]) => [true, "Encoder sends to: " + label, url]));
  $("#links-sap").hidden = !c.multicast.video && !(state.settings.aes67 && c.multicast.audio);
  $("#links-edges").hidden = !state.edges?.length;
  $("#link-list").replaceChildren(...(rows.length ? rows.map(([, label, url]) => linkRow(label, url))
    : [el("p", {textContent: "Switch on an output to get its address.", hidden: c.login && !key})]));
  if (!$("#links").open) open($("#links"));
}

function pushRow(p, problem) {
  const enabled = el("input", {type: "checkbox", checked: p.enabled, ariaLabel: "Send to this destination"});
  const name = el("input", {value: p.name, placeholder: "Name", ariaLabel: "Name of the destination", className: "short"});
  const url = el("input", {value: p.url, placeholder: "rtmp://server/app/key", ariaLabel: "Address of the destination", spellcheck: false, autocomplete: "off", required: true});
  const row = el("div", {className: "push"},
    el("div", {className: "row"}, enabled, name, url, el("button", {type: "button", textContent: "Remove", onclick: () => row.remove()})),
    problem ? el("p", {className: "error", textContent: problem}) : null);
  row.value = () => ({id: p.id, name: name.value.trim(), url: url.value.trim(), enabled: enabled.checked});
  return row;
}
$("#add-push").onclick = () => $("#pushes").append(pushRow({id: "", name: "", url: "", enabled: true}));

// An address and port typed separately; no address means automatic.
const group = (host, port) => host.value.trim() ? `${host.value.trim()}:${port.value.trim() || 5004}` : "";

const bufferFields = [["bufInput", "input"], ["bufWebRTC", "webrtc"], ["bufHLS", "hls"], ["bufSRT", "srt"]];

let opened = 0;
function openChannel(id) {
  const turn = ++opened;
  const c = state.channels.find(c => c.id === id), d = $("#channel"), form = d.querySelector("form"), f = form.elements;
  f.name.value = c.name;
  f.enabled.checked = c.enabled;
  f.login.checked = c.login;
  f.qualities.checked = c.qualities;
  const showLogin = () => {
    const open = ["ndi", "omt"].filter(k => c.outputs[k]).map(k => k.toUpperCase());
    if (f.mcVideo.checked || f.mcAudio.checked) open.push("multicast");
    if (state.settings.tr10.enabled && (c.tr10.video || c.tr10.audio)) open.push("TR-10");
    $("#login-hint").hidden = !f.login.checked;
    $("#login-hint").textContent = "Only people you add under Viewers can watch: on the website, the player page and over HLS, WebRTC, RTMP, SRT and RTSP."
      + (open.length ? ` This channel also goes out as ${open.join(", ")}, without a login: everybody on the local network can receive that.` : "");
  };
  // The input as type, address and port; NDI and OMT as a source name; anything else as a whole address.
  const m = /^(udp|rtp):\/\/([^:/]+):(\d+)$/.exec(c.url);
  const pushed = c.url.startsWith("push://");
  f.inType.value = m ? m[1] : /^(ndi|omt):/.test(c.url) ? c.url.slice(0, 3) : c.url === "tr10://" ? "tr10" : c.url.startsWith("srtin://") ? "srtin" : pushed ? "push" : "other";
  f.inHost.value = m ? m[2] : "";
  f.inPort.value = m ? m[3] : "";
  f.inSource.value = /^(ndi|omt):/.test(c.url) ? c.url.slice(6) : "";
  f.inURL.value = f.inType.value === "other" ? c.url : "";
  f.inFound.replaceChildren();
  let newKey = false;
  const showPush = () => {
    $("#in-push-links").replaceChildren(...(pushed && !newKey ? encoderLinks(c).map(([label, url]) => linkRow(label, url))
      : [el("p", {className: "hint", textContent: newKey ? "A new stream key is made when you save. Encoders with the old key are disconnected."
        : "Save, then the addresses and the stream key for the encoder appear here."})]));
    $("#in-push-key").hidden = !pushed || newKey;
  };
  $("#in-push-key").onclick = () => { newKey = true; showPush(); };
  const hints = {
    udp: "The multicast address and port the Polytron sends this stream to. UDP is plain MPEG-TS over UDP, as most modulators send it.",
    rtp: "The multicast address and port of an MPEG-TS stream over RTP.",
    ndi: "An NDI source on the local network, written as MACHINE (Name). Find lists the sources this server sees.",
    omt: "An OMT (Open Media Transport) source on the local network, written as MACHINE (Name), or its address such as 10.1.1.5:6400. Find lists the sources this server sees.",
    tr10: "JPEG XS, uncompressed, H.264 or H.265 pictures and PCM sound from a device that follows VSF TR-10 or SMPTE ST 2110. NMOS controllers can connect this channel too, once it is saved.",
    push: "Encoders such as OBS, vMix or a hardware encoder send to this server with RTMP, SRT, RTSP or WebRTC (WHIP). The stream key is the password: whoever has it can send to this channel.",
    srtin: `An SRT stream that is sent to this server. Choose one that arrives now, or a port the channel shall wait on. In vMix and other senders: type Caller, hostname ${serverName()}, a port from 8890 to 8899 and no passphrase. Give each stream a port of its own, then the stream ID does not matter. On port 8890 the stream ID tells several streams apart.`,
    other: "A stream this server fetches: srt://, rtmp://, rtsp:// or http(s):// (HLS).",
  };
  const showType = () => {
    const type = f.inType.value;
    d.querySelectorAll(".in-ip").forEach(e => e.hidden = type !== "udp" && type !== "rtp");
    d.querySelectorAll(".in-source").forEach(e => e.hidden = type !== "ndi" && type !== "omt" && (type !== "srtin" || e.id !== "in-source-find"));
    $("#in-source-name").textContent = `${type.toUpperCase()} source`;
    $("#in-sources").hidden = type !== "srtin";
    $("#in-sources-name").textContent = type === "srtin" ? "Stream or port" : "Found on the network";
    d.querySelector(".in-tr10").hidden = type !== "tr10";
    d.querySelector(".in-push").hidden = type !== "push";
    d.querySelector(".in-other").hidden = type !== "other";
    for (const e of d.querySelectorAll(".tr10-data")) e.hidden = type !== "tr10" || !f.trData.checked || e.matches(".tr10-second") && !state.settings.tr10.secondIP;
    $("#in-hint").textContent = hints[type];
    if (type === "srtin") showSRT([], false);
    if (type === "push") showPush();
  };
  // What other channels receive already is shown: machines often offer several sources with similar names.
  const usedBy = url => {
    const names = state.channels.filter(o => o.id !== id && o.url.toLowerCase() === url.toLowerCase()).map(o => o.name);
    return names.length ? `, used by ${names.join(", ")}` : "";
  };
  // The stream this channel has stays in the list, also while it does not arrive.
  const showSRT = (found, searched = true) => {
    const own = c.url.startsWith("srtin://") ? c.url : "", chosen = f.inFound.value;
    const free = found.filter(s => !s.problem), list = free.map(s => option(s.url, `${s.from}, ${srtLabel(s.url)}${usedBy(s.url)}`));
    if (own && !free.some(s => s.url === own)) list.unshift(option(own, `${srtLabel(own)}${searched ? ", does not arrive now" : ""}`));
    for (const s of found.filter(s => s.problem)) list.push(Object.assign(option("", `${s.from}, ${srtLabel(s.url)}: ${s.problem}`), {disabled: true}));
    const ports = freeSRTPorts(id, [own, ...found.map(s => s.url)]).map(url => option(url, srtLabel(url) + (searched ? ", nothing arrives yet" : "")));
    f.inFound.replaceChildren(option("", free.length || !searched ? "Choose a stream or a port" : "Nothing arrives now, choose a port to wait on"),
      ...(list.length ? [el("optgroup", {label: "Streams"}, ...list)] : []), ...(ports.length ? [el("optgroup", {label: "Wait for a sender on"}, ...ports)] : []));
    f.inFound.value = [chosen, own, free.find(s => s.local && !usedBy(s.url))?.url].find(v => v && [...list, ...ports].some(o => o.value === v)) ?? "";
    showSender();
  };
  const showSender = () => { $("#in-hint").textContent = f.inFound.value ? srtSender(f.inFound.value) : hints.srtin; };
  f.inType.onchange = () => {
    showType();
    if (f.inType.value === "srtin") $("#in-source-find").click();
  };
  f.trData.onchange = showType;
  $("#in-source-find").onclick = () => run(form, $("#in-source-find"), "Searching…", async () => {
    const type = f.inType.value, {sources} = await api("GET", `/${type === "srtin" ? "srt" : type}/sources`);
    if (f.inType.value !== type || turn !== opened) return; // the dialog shows something else by now
    if (type === "srtin") {
      return showSRT(sources);
    }
    $("#in-sources").hidden = !sources.length;
    if (!sources.length) throw new Error(`No ${type.toUpperCase()} sources were found on the network.`);
    const users = s => usedBy(`${type}://${s}`);
    f.inFound.replaceChildren(option("", `Choose one of ${sources.length}`), ...sources.map(s => option(s, s + users(s))));
    if (!f.inSource.value) f.inSource.value = sources.find(s => !users(s)) ?? sources[0];
    f.inFound.value = sources.find(s => s.toLowerCase() === f.inSource.value.trim().toLowerCase()) ?? "";
    f.inFound.focus();
  });
  f.inFound.onchange = () => {
    form.querySelector(".error").textContent = "";
    if (f.inType.value === "srtin") showSender();
    else if (f.inFound.value) f.inSource.value = f.inFound.value;
  };
  tr10Form(form, f, c);
  showType();
  [f.mcHost.value, f.mcPort.value] = splitGroup(c.multicast.group);
  [f.acHost.value, f.acPort.value] = splitGroup(c.multicast.audioGroup);
  f.mcVideo.checked = c.multicast.video;
  f.mcFormat.value = c.multicast.plain ? "udp" : "rtp";
  f.mcAudio.checked = c.multicast.audio;
  $("#channel-aes67").hidden = !state.settings.aes67;
  for (const box of [f.login, f.mcVideo, f.mcAudio]) box.onchange = showLogin;
  showLogin();
  for (const [name, kind] of bufferFields) {
    const ms = c.buffers?.[kind] ?? 0, list = f[name];
    list.querySelector(".own")?.remove();
    if (![...list.options].some(o => +o.value === ms)) list.append(Object.assign(option(ms, `${ms / 1000} s`), {className: "own"}));
    list.value = ms;
  }
  f.convert.value = c.convert;
  f.height.value = c.height;
  d.querySelector("details").open = false;
  $("#pushes").replaceChildren(...c.pushes.map(p => {
    const s = state.status[id]?.pushes?.[p.id];
    return pushRow(p, s && s !== "running" && s !== "waiting" ? s : "");
  }));
  form.onsubmit = e => {
    e.preventDefault();
    run(form, form.querySelector(".primary"), "", async () => {
      if (f.inType.value === "srtin" && !f.inFound.value) throw new Error("Choose an SRT stream, or a port to wait on.");
      await api("PUT", `/channels/${encodeURIComponent(id)}`, {
        name: f.name.value, enabled: f.enabled.checked, login: f.login.checked, qualities: f.qualities.checked, convert: f.convert.value,
        url: {other: () => f.inURL.value, ndi: () => "ndi://" + f.inSource.value.trim(), omt: () => "omt://" + f.inSource.value.trim(), srtin: () => f.inFound.value, tr10: () => "tr10://", push: () => newKey ? "push://new" : pushed ? c.url : "push"}[f.inType.value]?.()
          ?? `${f.inType.value}://${f.inHost.value.trim()}:${f.inPort.value.trim()}`,
        buffers: Object.fromEntries(bufferFields.map(([name, kind]) => [kind, Number(f[name].value)])),
        height: Number(f.height.value), pushes: [...$("#pushes").children].map(r => r.value()),
        multicast: Object.assign({video: f.mcVideo.checked, plain: f.mcFormat.value === "udp", group: group(f.mcHost, f.mcPort)},
          state.settings.aes67 ? {audio: f.mcAudio.checked, audioGroup: group(f.acHost, f.acPort)} : {}),
        ...tr10Values(f, c),
      });
      d.close();
      refresh();
    });
  };
  $("#delete").onclick = () => {
    if (confirm(`Delete "${c.name}"? Its viewers are disconnected.`))
      run(form, $("#delete"), "", async () => { await api("DELETE", `/channels/${encodeURIComponent(id)}`); d.close(); refresh(); });
  };
  open(d);
}

// ---- TR-10 in the channel dialog ----
const tr10Sizes = [["3840x2160", "2160p"], ["1920x1080", "1080p"], ["1280x720", "720p"]];
const tr10Rates = [["60", "60"], ["60000/1001", "59.94"], ["50", "50"], ["30", "30"], ["30000/1001", "29.97"], ["25", "25"], ["24", "24"], ["24000/1001", "23.98"]];
const tr10Kinds = {jxs: "JPEG XS", raw: "uncompressed", h264: "H.264", h265: "H.265"};
const decimal = s => Number(s.trim().replace(",", "."));
const splitGroup = g => { const i = g.lastIndexOf(":"); return i < 0 ? ["", ""] : [g.slice(0, i), g.slice(i + 1)]; };

function tr10Form(form, f, c) {
  const {settings, machine} = state, o = c.tr10, search = $("#tr10-search"), found = $("#tr10-found");
  f.inType.querySelector("[value=tr10]").hidden = !settings.tr10.enabled && c.url !== "tr10://";
  $("#channel-tr10").hidden = !settings.tr10.enabled;
  f.trFormat.replaceChildren(option("", "Like the channel"), ...tr10Sizes.flatMap(([s, name]) => tr10Rates.map(([r, rate]) => option(`${s}@${r}`, `${name} ${rate}`))));
  if (o.format && !f.trFormat.querySelector(`[value="${o.format}"]`)) f.trFormat.append(option(o.format, o.format));
  const jxs = f.trVideo.querySelector("[value=jxs]"), receiver = machine.tr10JXSReceiver;
  jxs.disabled = !machine.tr10JXS || !!receiver && o.video !== "jxs";
  jxs.textContent = receiver ? `JPEG XS (${receiver} receives it)` : "JPEG XS";
  f.trVideo.value = o.video;
  f.trFormat.value = o.format;
  if (![...f.trBPP.options].some(x => Number(x.value) === o.bpp)) f.trBPP.append(option(o.bpp, `${o.bpp} bit per pixel`));
  f.trBPP.value = o.bpp === 4 ? 0 : o.bpp;
  f.trMbit.value = o.mbit || "";
  f.trAudio.checked = o.audio;
  f.trFEC.checked = !!o.fec;
  f.trAES3.checked = !!o.aes3;
  [f.trvHost.value, f.trvPort.value] = splitGroup(o.videoGroup);
  [f.traHost.value, f.traPort.value] = splitGroup(o.audioGroup);
  const second = !!settings.tr10.secondIP;
  [f.trvHost2.value, f.trvPort2.value] = splitGroup(o.videoGroup2 ?? "");
  [f.traHost2.value, f.traPort2.value] = splitGroup(o.audioGroup2 ?? "");
  f.trData.checked = !!o.data;
  [f.trdHost.value, f.trdPort.value] = splitGroup(o.dataGroup ?? "");
  [f.trdHost2.value, f.trdPort2.value] = splitGroup(o.dataGroup2 ?? "");
  for (const row of form.querySelectorAll(".tr10-second:not(.tr10-data)")) row.hidden = !second;
  const need = () => {
    const kind = f.trVideo.value, coded = kind === "h264" || kind === "h265";
    f.trMbit.closest("label").hidden = !coded;
    f.trBPP.closest("label").hidden = coded;
    f.trBPP.disabled = kind !== "jxs";
    const input = state.status[c.id]?.input;
    const m = /^(\d+)x(\d+)@(\d+)(?:\/(\d+))?$/.exec(f.trFormat.value);
    const pixels = m ? m[1] * m[2] * m[3] / (m[4] ?? 1) : input ? (input.height <= 720 ? 1280 * 720 : input.height > 1440 ? 3840 * 2160 : 1920 * 1080) * input.fps : 0;
    const bits = {jxs: Number(f.trBPP.value) || 4, h264: 0.1, h265: 0.065}[kind] ?? 20;
    let mbit = Math.ceil((coded && decimal(f.trMbit.value) || pixels * bits / 1e6) * 1.03);
    if (f.trFEC.checked) mbit = Math.ceil(mbit * (coded || mbit < 374 ? 2 : 17 / 16)); // see tr10PortKbit
    $("#tr10-need").textContent = !f.trVideo.value ? "Send the channel to TR-10 receivers. Controllers find it over NMOS; for others the SDP is under Addresses."
      : mbit ? `This picture needs about ${mbit} Mbit/s on ${second ? "each of the two networks" : "the network"}.` : "The bit rate is known once the channel has a signal.";
  };
  f.trVideo.onchange = f.trFormat.onchange = f.trBPP.onchange = f.trFEC.onchange = f.trMbit.oninput = need;
  need();
  // Input
  const keys = settings.tr10.keys ?? [];
  f.trKey.replaceChildren(option("", "None"), ...keys.map(k => option(k.id, `With key ${k.id}`)));
  f.trKey.value = o.keyID ?? "";
  $("#tr10-key").hidden = !keys.length;
  f.trEncrypted.checked = !!c.tr10In.encrypted;
  $("#tr10-in-encrypted").hidden = $("#tr10-in-encrypted-hint").hidden = !keys.length;
  f.trVideoSDP.value = c.tr10In.video.sdp;
  f.trAudioSDP.value = c.tr10In.audio.sdp;
  f.trDataSDP.value = c.tr10In.data?.sdp ?? "";
  const map = c.soundMap ?? {}, sound = () => {
    const received = Number(/^a=rtpmap:\d+ (?:L|AM)\d+\/\d+(?:\/(\d+))?/m.exec(f.trAudioSDP.value)?.[1] ?? (f.trAudioSDP.value.trim() ? 1 : 2));
    soundChoice([f.trInLeft, f.trInRight], map.in, Array.from({length: received}, (_, i) => `Channel ${i + 1}`));
    $("#tr10-in-sound").hidden = received <= 2 && !map.in && f.trInLeft.value === "0" && f.trInRight.value === "0";
  };
  f.trInLeft.value = f.trInRight.value = f.trOutLeft.value = f.trOutRight.value = "";
  sound();
  f.trAudioSDP.onchange = sound;
  soundChoice([f.trOutLeft, f.trOutRight], map.out, ["Left", "Right"]);
  const aes3 = () => {
    $("#tr10-aes3").hidden = !f.trAudio.checked;
    $("#tr10-out-sound").hidden = !map.out || f.trAES3.checked; // only a controller swaps what is sent
  };
  f.trAudio.onchange = f.trAES3.onchange = aes3;
  aes3();
  for (const box of [f.trInLeft, f.trInRight, f.trOutLeft, f.trOutRight]) box.dataset.was = box.value;
  found.replaceChildren(option("", "Search first, or paste the SDP below"));
  let senders = [];
  search.onclick = () => run(form, search, "Searching…", async () => {
    senders = await api("GET", "/tr10/senders");
    if (!senders.length) throw new Error("No TR-10 or ST 2110 senders with NMOS were found on the network.");
    found.replaceChildren(option("", "Choose a sender"), ...senders.map(s => option(s.id, `${s.device ? s.device + ": " : ""}${s.label} (${s.kind === "data" ? "ancillary data" : s.format || s.kind})${s.active ? "" : ", off"}`)));
  });
  found.onchange = () => {
    const s = senders.find(s => s.id === found.value);
    if (s) run(form, search, "Fetching…", async () => {
      const {sdp} = await api("GET", `/tr10/senders/${encodeURIComponent(s.id)}`);
      ({audio: f.trAudioSDP, data: f.trDataSDP}[s.kind] ?? f.trVideoSDP).value = sdp;
      if (s.kind === "data" && !f.trData.checked) f.trData.click();
      sound();
    });
  };
}

// Fills the choices for the left and the right. 0 is the usual channel, -1 silence (see tr10_sound.go).
function soundChoice(sides, set, names) {
  sides.forEach((box, side) => {
    const usual = Math.min(side, names.length - 1), value = box.value || String(set?.[side] ?? 0);
    box.replaceChildren(...names.map((name, i) => option(i === usual ? 0 : i + 1, name)), option(-1, "Silence"));
    box.value = Number(value) === usual + 1 ? "0" : value;
    if (box.selectedIndex < 0) { // chosen for a stream with more channels
      box.append(option(value, `Channel ${value} (not there now)`));
      box.value = value;
    }
  });
}

// A key in the settings. The server never gives a secret back, so it can only be read while it is new.
function keyRow(id, secret, saved) {
  const name = el("input", {value: id, placeholder: "ID, 16 digits", ariaLabel: "ID of the key", className: "mono", spellcheck: false, autocomplete: "off", readOnly: saved});
  const value = el("input", {value: secret, placeholder: saved ? "Saved, not shown again" : "Key, 32 digits (0-9, A-F)", ariaLabel: "Key", className: "mono grow", spellcheck: false, autocomplete: "off"});
  const row = el("div", {className: "key"}, name, value, el("button", {type: "button", textContent: "Remove", onclick: () => row.remove()}));
  row.value = () => ({id: name.value, secret: value.value});
  return row;
}
const hexDigits = bytes => [...crypto.getRandomValues(new Uint8Array(bytes))].map(b => b.toString(16).padStart(2, "0")).join("");
$("#tr10-key-add").onclick = () => $("#tr10-keys").append(keyRow("", "", false));
$("#tr10-key-new").onclick = () => {
  $("#tr10-keys").append(keyRow(hexDigits(8), hexDigits(16), false));
  $("#tr10-keys-hint").textContent = "Copy the new key and its ID to the other device now: after saving, the key is not shown again.";
};

function tr10Values(f, c) {
  const v = {};
  if (state.settings.tr10.enabled) v.tr10 = {video: f.trVideo.value, format: f.trFormat.value, bpp: Number(f.trBPP.value), mbit: decimal(f.trMbit.value) || 0, audio: f.trAudio.checked,
    keyID: f.trKey.value, fec: f.trFEC.checked, aes3: f.trAES3.checked, videoGroup: group(f.trvHost, f.trvPort), audioGroup: group(f.traHost, f.traPort), videoGroup2: group(f.trvHost2, f.trvPort2), audioGroup2: group(f.traHost2, f.traPort2),
    ...f.inType.value === "tr10" && f.trData.checked && {dataGroup: group(f.trdHost, f.trdPort), dataGroup2: group(f.trdHost2, f.trdPort2)},
    // What a controller switched off stays off, unless it is chosen anew here.
    videoOff: !!c.tr10.videoOff && f.trVideo.value === c.tr10.video, audioOff: !!c.tr10.audioOff && f.trAudio.checked && c.tr10.audio, dataOff: !!c.tr10.dataOff && f.trData.checked && !!c.tr10.data};
  v.tr10 = {...v.tr10, data: f.inType.value === "tr10" && f.trData.checked}; // this switch is there also while TR-10 is off in the settings
  // A new description starts afresh; an unchanged one keeps what a controller set.
  const lines = s => s.replaceAll("\r", "").trim(), take = (box, old) => lines(box.value) === lines(old.sdp) ? old : {sdp: box.value.trim(), group: "", source: "", group2: "", source2: "", sender: "", off: false};
  // Only what was changed here: a controller may have switched the sound meanwhile.
  v.soundMap = {};
  for (const [way, ...sides] of [["in", f.trInLeft, f.trInRight], ["out", f.trOutLeft, f.trOutRight]]) {
    if (sides.some(box => box.value !== box.dataset.was)) v.soundMap[way] = sides.map(box => Number(box.value));
  }
  if (f.inType.value === "tr10") v.tr10In = {video: take(f.trVideoSDP, c.tr10In.video), audio: take(f.trAudioSDP, c.tr10In.audio), encrypted: f.trEncrypted.checked,
    ...f.trData.checked && {data: take(f.trDataSDP, c.tr10In.data ?? {sdp: ""})}};
  return v;
}

$("#open-settings").onclick = () => {
  const d = $("#settings"), form = d.querySelector("form"), f = form.elements, {settings, machine} = state;
  f.inputIP.replaceChildren(option("", "Automatic"), ...machine.ports.map(p => option(p.ip, `${p.name} (${p.ip})`)));
  if (settings.inputIP && !machine.ports.some(p => p.ip === settings.inputIP)) f.inputIP.append(option(settings.inputIP, `${settings.inputIP} (not connected)`));
  f.inputIP.value = settings.inputIP;
  const names = {nvidia: "NVIDIA graphics card", intel: "Intel graphics", vaapi: "Intel or AMD graphics (VA-API)"};
  f.encoder.replaceChildren(option("auto", "Automatic"), option("cpu", "Processor"), ...(machine.encoders ?? []).map(e => option(e, names[e])));
  f.encoder.value = settings.encoder;
  if (!f.encoder.value) f.encoder.value = "auto";
  f.publicHost.value = settings.publicHost ?? "";
  f.multicastIP.replaceChildren(option("", "Automatic"), ...machine.ports.map(p => option(p.ip, `${p.name} (${p.ip})`)));
  if (settings.multicastIP && !machine.ports.some(p => p.ip === settings.multicastIP)) f.multicastIP.append(option(settings.multicastIP, `${settings.multicastIP} (not connected)`));
  f.multicastIP.value = settings.multicastIP;
  f.multicastTTL.value = settings.multicastTTL;
  f.aes67.checked = settings.aes67;
  f.ptpClock.value = settings.ptpClock;
  f.ndiDiscovery.value = settings.ndiDiscovery ?? "";
  f.omtDiscovery.value = settings.omtDiscovery ?? "";
  $("#ndi-settings-state").textContent = machine.ndi ? "" : `NDI cannot run on this server: ${machine.ndiProblem || "not installed"}.`;
  $("#ndi-settings-state").hidden = !!machine.ndi;
  f.tr10.checked = settings.tr10.enabled;
  f.tr10.disabled = !machine.tr10 && !settings.tr10.enabled;
  f.tr10.parentElement.classList.toggle("off", !machine.tr10);
  $("#tr10-settings-state").textContent = machine.tr10 ? machine.tr10JXS ? "" : "The helper on this server was built without JPEG XS: only uncompressed, H.264 and H.265 pictures and sound are possible."
    : `TR-10 cannot run on this server: ${machine.tr10Problem || "not installed"}.`;
  $("#tr10-settings-state").hidden = machine.tr10 && machine.tr10JXS;
  const second = settings.tr10.secondIP ?? "";
  f.tr10Second.replaceChildren(option("", "None"), ...machine.ports.map(p => option(p.ip, `${p.name} (${p.ip})`)));
  if (second && !machine.ports.some(p => p.ip === second)) f.tr10Second.append(option(second, `${second} (not connected)`));
  f.tr10Second.value = second;
  f.tr10Browse.value = settings.tr10.browse;
  f.tr10Registry.value = settings.tr10.registry;
  f.tr10Port.value = settings.tr10.port || "";
  f.tr10PTP.value = settings.tr10.ptpDomain;
  $("#tr10-keys").replaceChildren(...(settings.tr10.keys ?? []).map(k => keyRow(k.id, "", true)));
  $("#tr10-key-new").disabled = $("#tr10-key-add").disabled = !machine.tr10PEP;
  $("#tr10-keys-hint").textContent = machine.tr10 && !machine.tr10PEP ? "The helper on this server was built without encryption." : "Both devices need the same key with the same ID (Privacy Encryption Protocol, VSF TR-10-13, 128 bits). A channel is encrypted once a key is chosen for it.";
  $("#ptp-state").textContent = machine.ptp ? sentence(machine.ptp) : "";
  const nmos = machine.nmos ?? {};
  $("#nmos-state").textContent = !settings.tr10.enabled ? "" : nmos.problem ? `NMOS: ${sentence(nmos.problem)}` : nmos.url ? `NMOS: ${nmos.state || "starting"}. This server for controllers: ${nmos.url}${nmos.signIn ? `. ${sentence(nmos.signIn)}` : ""}` : "";
  f.tr10Security.value = settings.tr10.security || "off";
  f.tr10Host.value = settings.tr10.host ?? "";
  f.nmosRoot.value = "";
  const showRoot = root => {
    $("#nmos-root-state").textContent = root ? `Installed: ${root.names.join(", ")}, valid until ${new Date(root.expires).toLocaleDateString()}. Only registries and devices with a certificate signed by it are trusted.`
      : "None installed yet: without it this server trusts no registry and no other device.";
    $("#nmos-root-remove").hidden = !root;
  };
  showRoot(machine.nmosRoot);
  $("#nmos-root-remove").onclick = () => {
    if (confirm("Remove the root certificate? This server then no longer registers over HTTPS."))
      run(form, $("#nmos-root-remove"), "", async () => { await api("DELETE", "/nmos/root"); showRoot(null); refresh(); });
  };
  const login = machine.nmosLogin ?? {}, typedID = login.clientID ?? "";
  f.nmosIssuer.value = settings.tr10.issuer ?? "";
  f.nmosClient.value = typedID;
  f.nmosClient.placeholder = login.own && !typedID ? `${login.own} (registered by this server)` : "";
  f.nmosSecret.value = f.nmosInitial.value = "";
  f.nmosSecret.placeholder = typedID ? "saved" : "";
  f.nmosInitial.placeholder = login.initial ? "saved" : "only when the sign-in server asks for one";
  $("#nmos-again").hidden = !!typedID;
  $("#nmos-again").onclick = () => {
    if (confirm("Forget the client this server registered at the sign-in server, and the token for registering? It then registers as a new client, which may have to be approved there."))
      run(form, $("#nmos-again"), "", async () => { await api("DELETE", "/nmos/login"); f.nmosClient.placeholder = f.nmosInitial.placeholder = ""; refresh(); });
  };
  const showSecure = () => {
    const kind = f.tr10Security.value;
    $("#nmos-secure").hidden = kind === "off";
    $("#nmos-login").hidden = kind !== "auth";
    $("#nmos-open").textContent = kind === "auth" ? "They need an access token for that." : "It has no password: everyone who reaches its port can do that.";
  };
  f.tr10Security.onchange = showSecure;
  showSecure();
  const showTR10 = () => { $("#tr10-settings").hidden = !f.tr10.checked; };
  f.tr10.onchange = showTR10;
  showTR10();
  const showPTP = () => { $("#aes67-settings").hidden = !f.aes67.checked; };
  f.aes67.onchange = showPTP;
  showPTP();
  form.onsubmit = e => {
    e.preventDefault();
    run(form, form.querySelector(".primary"), "", async () => {
      if (f.nmosRoot.files[0] && f.tr10.checked && f.tr10Security.value !== "off") await api("PUT", "/nmos/root", {certificate: await f.nmosRoot.files[0].text()});
      const newLogin = f.tr10.checked && f.tr10Security.value === "auth" && (f.nmosClient.value.trim() !== typedID || f.nmosSecret.value || f.nmosInitial.value);
      await api("PUT", "/settings", {inputIP: f.inputIP.value, encoder: f.encoder.value, publicHost: f.publicHost.value,
        multicastIP: f.multicastIP.value, multicastTTL: Number(f.multicastTTL.value), aes67: f.aes67.checked, ptpClock: f.ptpClock.value,
        ndiDiscovery: f.ndiDiscovery.value, omtDiscovery: f.omtDiscovery.value,
        nmosLogin: newLogin ? {clientID: f.nmosClient.value, secret: f.nmosSecret.value, initial: f.nmosInitial.value} : undefined,
        tr10: {enabled: f.tr10.checked, port: Number(f.tr10Port.value) || 0, registry: f.tr10Registry.value, browse: f.tr10Browse.value, ptpDomain: f.tr10PTP.value.trim(), security: f.tr10Security.value, host: f.tr10Host.value.trim(), issuer: f.nmosIssuer.value.trim(), secondIP: f.tr10Second.value, keys: [...$("#tr10-keys").children].map(r => r.value())}});
      d.close();
      refresh();
    });
  };
  open(d);
};
$("#sign-out").onclick = async () => { await api("POST", "/logout").catch(() => {}); showGate(false); };

// ---- website editor ----
// Works on a copy of the saved website; every change goes to the preview at
// once, and Save stores it. Pictures are uploaded at once but only used once saved.
let site;
const siteForm = $("#site form"), sf = siteForm.elements, frame = $("#site-frame");
const imgURL = name => name ? `/site/img/${name}` : "";

$("#open-site").onclick = () => {
  site = structuredClone(state.site);
  sf.published.checked = site.published;
  sf.title.value = site.title;
  sf.intro.value = site.intro;
  sf.footer.value = site.footer;
  sf.layout.value = site.layout;
  sf.theme.value = site.theme;
  sf.accent.value = site.accent;
  sf.bugOn.checked = site.bug.on;
  sf.corner.value = site.bug.corner;
  sf.bugSize.value = site.bug.size;
  sf.bugOpacity.value = site.bug.opacity;
  sf.device.value = "desktop";
  $("#site-open").href = `${location.origin}/`;
  siteChannels();
  showSite();
  frame.src = "/site/";
  open($("#site"));
};
$("#site").addEventListener("close", () => { frame.src = "about:blank"; });
frame.addEventListener("load", () => sendDraft());

function showSite() {
  $("#site-where").textContent = sf.published.checked
    ? `Viewers see it at ${location.origin}/ — this administration moves to ${location.origin}/admin/.`
    : "Only you see it, in the preview. The main address leads to this administration.";
  for (const [kind, name] of [["logo", site.logo], ["bug", site.bug.image]]) {
    $(`#${kind}-img`).hidden = !name;
    if (name) $(`#${kind}-img`).src = imgURL(name);
    $(`#${kind}-none`).hidden = !!name;
  }
  $("#logo-remove").disabled = !site.logo;
  $("#bug-remove").disabled = !site.bug.image;
  $("#bug-settings").hidden = !sf.bugOn.checked;
  $("#bug-size-out").textContent = `${sf.bugSize.value} %`;
  $("#bug-opacity-out").textContent = `${sf.bugOpacity.value} %`;
  $(".frame-box").classList.toggle("phone", sf.device.value === "phone");
}

// What the form says, as the server stores it.
function siteValue() {
  return {
    ...site, published: sf.published.checked, title: sf.title.value, intro: sf.intro.value, footer: sf.footer.value,
    layout: sf.layout.value, theme: sf.theme.value, accent: sf.accent.value,
    bug: {...site.bug, on: sf.bugOn.checked, corner: sf.corner.value, size: Number(sf.bugSize.value), opacity: Number(sf.bugOpacity.value)},
    channels: [...$("#site-channels").children].map(li => li.entry()),
  };
}

function sendDraft() {
  if (!frame.contentWindow || !$("#site").open) return;
  const v = siteValue(), image = v.bug.image || v.logo;
  frame.contentWindow.postMessage({type: "site-draft", site: {
    title: v.title.trim(), intro: v.intro.trim(), footer: v.footer.trim(), layout: v.layout, theme: v.theme, accent: v.accent,
    logo: imgURL(v.logo), channels: v.channels,
    bug: v.bug.on && image ? {url: imgURL(image), corner: v.bug.corner, size: v.bug.size, opacity: v.bug.opacity} : null,
  }}, location.origin);
}

siteForm.addEventListener("input", () => { showSite(); sendDraft(); });

function siteChannels() {
  const list = $("#site-channels");
  list.replaceChildren(...site.channels.map(sc => {
    const c = state.channels.find(c => c.id === sc.id);
    const show = el("input", {type: "checkbox", checked: sc.show});
    const text = el("input", {value: sc.description, placeholder: "Description (optional)", maxLength: 300, ariaLabel: `Description of ${c.name}`});
    const move = d => () => {
      const to = d < 0 ? li.previousElementSibling : li.nextElementSibling?.nextElementSibling;
      if (d < 0 && !to) return;
      list.insertBefore(li, to ?? null);
      li.querySelector(d < 0 ? ".up" : ".down").focus();
      sendDraft();
    };
    const embed = el("button", {type: "button", textContent: "Embed", title: "Copy the code that embeds this channel's player in another website"});
    embed.onclick = async () => {
      const code = `<iframe src="${location.origin}/watch/${encodeURIComponent(c.id)}" width="960" height="540" style="border:0;max-width:100%;aspect-ratio:16/9;height:auto" allow="autoplay; fullscreen; picture-in-picture" allowfullscreen title="${c.name.replace(/[&"<>]/g, "")}"></iframe>`;
      if (navigator.clipboard) await navigator.clipboard.writeText(code); else prompt("Embed code", code);
      embed.textContent = "Copied";
      setTimeout(() => embed.textContent = "Embed", 1500);
    };
    const off = !c.enabled ? "Channel is off" : !(c.outputs.hls || c.outputs.webrtc) ? "HLS and WebRTC are off" : "";
    const li = el("li", {className: "site-ch", draggable: true},
      el("span", {className: "grip", ariaHidden: "true", textContent: "⋮⋮"}),
      el("div", {className: "site-ch-main"},
        el("div", {className: "row"}, el("label", {className: "switch"}, show, c.name), off ? el("span", {className: "hint", textContent: off}) : null),
        text),
      el("div", {className: "row"},
        el("button", {type: "button", className: "up", ariaLabel: `Move ${c.name} up`, textContent: "↑", onclick: move(-1)}),
        el("button", {type: "button", className: "down", ariaLabel: `Move ${c.name} down`, textContent: "↓", onclick: move(1)}),
        embed));
    li.entry = () => ({id: sc.id, show: show.checked, description: text.value.trim()}); // not "value": <li> has a numeric one
    li.ondragstart = e => { li.classList.add("dragging"); e.dataTransfer.effectAllowed = "move"; };
    li.ondragend = () => { li.classList.remove("dragging"); sendDraft(); };
    return li;
  }));
}
$("#site-channels").addEventListener("dragover", e => {
  const dragging = $(".site-ch.dragging");
  if (!dragging) return;
  e.preventDefault();
  const after = [...e.currentTarget.children].find(li => li !== dragging && e.clientY < li.getBoundingClientRect().top + li.offsetHeight / 2);
  e.currentTarget.insertBefore(dragging, after ?? null);
});

async function uploadPicture(kind, input) {
  const file = input.files[0];
  input.value = "";
  if (!file) return;
  const error = siteForm.querySelector(".error");
  error.textContent = "";
  if (file.size > 600 * 1024) { error.textContent = "The picture is too large, use at most 600 KB."; return; }
  const data = await new Promise((done, fail) => {
    const r = new FileReader();
    r.onload = () => done(String(r.result).split(",")[1]);
    r.onerror = fail;
    r.readAsDataURL(file);
  });
  try {
    const res = await api("POST", "/site/image", {kind, data});
    if (kind === "logo") site.logo = res.name; else site.bug.image = res.name;
    showSite();
    sendDraft();
  } catch (e) { error.textContent = sentence(e.message); }
}
$("#logo-file").onchange = e => uploadPicture("logo", e.target);
$("#bug-file").onchange = e => uploadPicture("bug", e.target);
$("#logo-remove").onclick = () => { site.logo = ""; showSite(); sendDraft(); };
$("#bug-remove").onclick = () => { site.bug.image = ""; showSite(); sendDraft(); };

siteForm.onsubmit = e => {
  e.preventDefault();
  run(siteForm, siteForm.querySelector(".primary"), "Saving…", async () => {
    await api("PUT", "/site", siteValue());
    await refresh();
    site = structuredClone(state.site);
    frame.contentWindow?.postMessage({type: "site-saved"}, location.origin);
    showSite();
  });
};

// ---- add channels ----
const openAdd = () => {
  $("#scan-form").hidden = false;
  $("#found-form").hidden = true;
  open($("#add"));
  $("#scan-address").select();
};
$("#open-add").onclick = $("#empty-add").onclick = openAdd;

for (const b of document.querySelectorAll("[data-find]")) b.onclick = () => {
  if ($("#scan-button").disabled) return; // a search is running
  $("#scan-address").value = b.dataset.find;
  $("#scan-form").requestSubmit($("#scan-button"));
};

// A channel that encoders send to: its edit dialog shows where to send.
$("#add-encoder").onclick = e => run($("#scan-form"), e.currentTarget, "", async () => {
  const before = new Set(state.channels.map(c => c.id));
  await api("POST", "/channels", [{name: "Encoder", url: "push"}]);
  $("#add").close();
  await refresh();
  const c = state.channels.find(c => !before.has(c.id));
  if (c) openChannel(c.id);
});

$("#scan-form").onsubmit = e => {
  e.preventDefault();
  run(e.target, $("#scan-button"), "Searching…", async () => {
    const {searched, found} = await api("POST", "/scan", {address: $("#scan-address").value});
    const rows = found.flatMap(f => f.programs?.length
      ? f.programs.map(p => foundRow(f, p, f.programs.length > 1))
      : searched > 1 || f.url.startsWith("srtin://") ? [foundProblem(f)] : []);
    const ports = $("#scan-address").value.trim().toLowerCase() === "srt" ? freeSRTPorts("", found.map(f => f.url)) : [];
    if (ports.length) rows.push(waitingRow(ports));
    if (!rows.length) throw new Error(searched > 1
      ? `None of the ${searched} addresses is sending. Check the address and the network port in Settings.`
      : `${sentence(found[0]?.error ?? "no signal")}. Check the address and the network port in Settings.`);
    $("#found").replaceChildren(...rows);
    $("#found-title").textContent = ((n, all) => `${n || "No"} ${ports.length ? "SRT stream" : "channel"}${n === 1 ? "" : "s"} found${all > n ? `, ${all - n} without a picture` : ""}`)(found.reduce((n, f) => n + (f.programs?.length ?? 0), 0), rows.length - !!ports.length);
    $("#scan-form").hidden = true;
    $("#found-form").hidden = false;
    countFound();
  });
};

const foundAddress = f => f.url.startsWith("srtin://") ? [f.from, srtLabel(f.url)].filter(Boolean).join(", ") : f.url.split("://")[1];

function foundRow(f, p, several) {
  const srt = f.url.startsWith("srtin://"), address = foundAddress(f);
  const exists = state.channels.some(c => c.url === f.url && (c.program === p.number || (c.program === 0 && !several)));
  const readable = p.width > 0;
  // Everybody can send SRT to a server on the internet, so a stranger's stream is not chosen beforehand.
  const box = el("input", {type: "checkbox", checked: readable && !exists && (!srt || !!f.local), disabled: !readable, onchange: countFound, ariaLabel: "Add this channel"});
  const name = el("input", {value: p.name || (srt ? `SRT ${f.url.match(/\d+/)}` : `Channel ${address}`), ariaLabel: "Channel name", maxLength: 100, disabled: !readable});
  const note = !readable ? "No picture, possibly encrypted" : exists ? `${describe(p)}, already added` : describe(p);
  const row = el("div", {className: "found-row"}, box,
    p.preview ? el("img", {src: p.preview, alt: ""}) : el("div", {className: "nopic"}),
    el("div", {}, name, el("p", {className: "info", textContent: `${address} · ${note}`})));
  row.value = () => box.checked ? {name: name.value, url: f.url, program: several ? p.number : 0} : null;
  return row;
}

// A channel for an SRT sender that comes later.
function waitingRow(ports) {
  const box = el("input", {type: "checkbox", onchange: countFound, ariaLabel: "Add a channel that waits for a sender"});
  const port = el("select", {ariaLabel: "SRT port"}, ...ports.map(url => option(url, sentence(srtLabel(url)))));
  const name = el("input", {ariaLabel: "Channel name", maxLength: 100}), hint = el("p", {className: "info"});
  port.onchange = () => {
    if (!name.value || /^SRT \d+$/.test(name.value)) name.value = `SRT ${port.value.match(/\d+/)}`;
    hint.textContent = "Nothing arrives there yet. " + srtSender(port.value);
  };
  port.onchange();
  const row = el("div", {className: "found-row"}, box, port, el("div", {}, name, hint));
  row.value = () => box.checked ? {name: name.value, url: port.value, program: 0} : null;
  return row;
}

function foundProblem(f) {
  const row = el("div", {className: "found-row"}, el("span"), el("div", {className: "nopic"}),
    el("div", {}, el("p", {className: "info", textContent: `${foundAddress(f)} · ${sentence(f.error)}`})));
  row.value = () => null;
  return row;
}

const chosen = () => [...$("#found").children].map(r => r.value()).filter(Boolean);
function countFound() {
  const n = chosen().length;
  $("#found-button").disabled = !n;
  $("#found-button").textContent = n === 1 ? "Add 1 channel" : `Add ${n} channels`;
}
$("#found-form").onsubmit = e => {
  e.preventDefault();
  run(e.target, $("#found-button"), "", async () => {
    await api("POST", "/channels", chosen());
    $("#add").close();
    refresh();
  });
};

// ---- edge servers, as the master sees them ----
function renderEdges() {
  const {edges, requests} = state, online = edges.filter(e => e.online).length;
  if ($("#viewers").open) updateViewers();
  $("#open-edges").textContent = edges.length ? `Edges ${online}/${edges.length}` : "Edges";
  // Rebuild only when the list changes, so a click in progress is not lost.
  const ids = requests.map(q => q.id + q.code).join();
  if ($("#requests").dataset.ids === ids) return void ($("#edges").open && updateEdgeList());
  $("#requests").dataset.ids = ids;
  $("#requests").replaceChildren(...requests.map(q => {
    const box = el("div", {className: "notice request", role: "status"},
      el("p", {}, "The edge ", el("b", {textContent: q.name}), ` at ${q.ip} wants to connect. Accept it only if the edge shows the code `,
        el("b", {className: "code-inline", textContent: q.code}), "."));
    const error = el("p", {className: "error", role: "alert"});
    const decide = (verb, button) => run(box, button, "", async () => {
      await api("POST", `/edges/${encodeURIComponent(q.id)}/${verb}`);
      refresh();
    });
    const no = el("button", {type: "button", textContent: "Decline", onclick: () => decide("reject", no)});
    const yes = el("button", {type: "button", className: "primary", textContent: "Accept", onclick: () => decide("accept", yes)});
    box.append(error, el("div", {className: "actions"}, no, yes));
    return box;
  }));
  if ($("#edges").open) updateEdgeList();
}

const edgeRows = new Map();
function updateEdgeList() {
  const list = $("#edge-list");
  for (const [id, row] of edgeRows) if (!state.edges.some(e => e.id === id)) { row.root.remove(); edgeRows.delete(id); }
  for (const e of state.edges) {
    if (!edgeRows.has(e.id)) {
      const row = edgeRow(e);
      edgeRows.set(e.id, row);
      list.append(row.root);
    }
    const row = edgeRows.get(e.id);
    row.status.textContent = !e.online ? "Offline, viewers go to other servers"
      : `Online, ${e.viewers} watching` + (e.logins || !state.channels.some(c => c.login) ? "" : ". Channels with login are not played there: update this edge, and connect it over HTTPS");
    row.status.className = "info " + (e.online ? "" : "bad");
    row.follow(e.url);
  }
  if (!state.edges.length) list.replaceChildren(el("p", {className: "empty-note", textContent: "No edges yet. This server serves all viewers itself."}));
  else list.querySelector(".empty-note")?.remove();
}

function edgeRow(e) {
  const form = el("form", {className: "edge card"});
  let saved = e.url;
  const name = el("input", {value: e.name, required: true, maxLength: 100, autocomplete: "off"});
  const url = el("input", {value: e.url, required: true, spellcheck: false, autocomplete: "off"});
  const status = el("p", {className: "info"});
  const save = el("button", {className: "primary", textContent: "Save"});
  const remove = el("button", {type: "button", className: "danger left", textContent: "Remove"});
  form.append(el("div", {className: "row"}, el("h3", {textContent: e.name}), status),
    el("label", {}, "Name", name),
    el("label", {}, "Address for viewers", url),
    el("p", {className: "hint", textContent: "Viewers' browsers open this address. Change it if viewers reach the edge under another name or address."}),
    el("p", {className: "error", role: "alert"}),
    el("div", {className: "actions"}, remove, save));
  form.onsubmit = ev => {
    ev.preventDefault();
    run(form, save, "", async () => {
      // Empty keeps the address: the server may have found a newer one meanwhile.
      const typed = url.value;
      await api("PUT", `/edges/${encodeURIComponent(e.id)}`, {name: name.value, url: typed === saved ? "" : typed});
      saved = typed;
      form.querySelector("h3").textContent = name.value.trim();
      refresh();
    });
  };
  remove.onclick = () => {
    if (confirm(`Remove the edge "${name.value}"? Its viewers move to other servers.` + (state.viewers.length ? " If somebody else gets that machine, also make new addresses for all viewers: it knows the present ones." : "")))
      run(form, remove, "", async () => { await api("DELETE", `/edges/${encodeURIComponent(e.id)}`); refresh(); });
  };
  // Shows an address the server found, unless a person is changing it.
  const follow = now => {
    if (now !== saved && url.value === saved && document.activeElement !== url && !save.disabled) url.value = saved = now;
  };
  return {root: form, status, follow};
}

$("#open-edges").onclick = () => {
  edgeRows.clear();
  $("#edge-list").replaceChildren();
  updateEdgeList();
  open($("#edges"));
};

// ---- viewers of the channels with login ----
const viewerRows = new Map();
function updateViewers() {
  for (const [name, row] of viewerRows) if (!state.viewers.some(v => v.name === name)) { row.remove(); viewerRows.delete(name); }
  for (const {name} of state.viewers) if (!viewerRows.has(name)) {
    const row = viewerRow(name);
    viewerRows.set(name, row);
    $("#viewer-list").append(row);
  }
}

function viewerRow(name) {
  const path = `/viewers/${encodeURIComponent(name)}`, row = el("div", {className: "viewer card"}, el("b", {textContent: name}));
  const button = (text, action) => {
    const b = el("button", {type: "button", textContent: text, onclick: () => run(row, b, "", async () => { await action(); refresh(); })});
    row.append(b);
  };
  button("New password", async () => {
    const password = prompt(`New password for "${name}", at least 8 characters. It also ends the addresses and sign-ins of before.`);
    if (password !== null) await api("PUT", path, {password: password || " "});
  });
  button("New addresses", async () => {
    if (confirm(`Make new addresses for "${name}"? Those of before stop working, and this viewer must sign in again.`)) await api("PUT", path);
  });
  button("Remove", async () => {
    if (confirm(`Remove "${name}"? This viewer is disconnected.`)) await api("DELETE", path);
  });
  row.append(el("p", {className: "error", role: "alert"}));
  return row;
}

$("#add-viewer").onsubmit = e => {
  e.preventDefault();
  const form = e.target, f = form.elements;
  run(form, form.querySelector("button"), "", async () => {
    await api("POST", "/viewers", {name: f.name.value, password: f.password.value});
    form.reset();
    refresh();
  });
};
$("#open-viewers").onclick = () => { updateViewers(); open($("#viewers")); };

// ---- this server as an edge ----
const linkText = {
  connected: m => `Connected to ${m.name}. Viewers can watch here and on the master's player page.`,
  offline: m => `Cannot reach ${m.name} at ${m.url}. Trying again; viewers are sent to other servers meanwhile.`,
};

function renderEdge() {
  const m = state.master, link = m?.link ?? {}, st = m ? link.state || "pending" : "none";
  const waiting = st === "pending";
  const linked = st === "connected" || st === "offline";
  $("#connect").hidden = waiting || linked;
  $("#waiting").hidden = !waiting;
  $("#linked").hidden = !linked;

  if (!$("#connect").hidden) {
    $("#connect-problem").textContent = st === "rejected" ? "The master declined this edge."
      : st === "removed" ? "The master no longer knows this edge. Connect again." : "";
    const found = state.found;
    $("#searching").textContent = found.length ? "Masters found on the network:" : "Looking for masters on the network…";
    const known = [...$("#found-masters").children].map(r => r.dataset.url).join();
    if (known !== found.map(f => f.url).join()) {
      $("#found-masters").replaceChildren(...found.map(f => {
        const button = el("button", {type: "button", className: "primary", textContent: "Connect to master"});
        const row = el("div", {className: "master-row"},
          el("div", {}, el("b", {textContent: f.name}), el("p", {className: "info", textContent: f.ip})), button);
        row.dataset.url = f.url;
        button.onclick = () => connect(f.url, $("#connect-form"), button);
        return row;
      }));
    }
  }
  if (waiting) {
    $("#wait-name").textContent = m.name;
    $("#wait-code").textContent = link.code;
    $("#wait-problem").textContent = link.problem ? sentence(link.problem) + ". Trying again." : "";
  }
  if (linked) {
    $("#link-text").textContent = linkText[st](m);
    $("#link-text").className = st === "offline" ? "error" : "";
  }

  const {channels, status} = state;
  const live = channels.filter(c => status[c.id]?.state === "live").length;
  const watching = Object.values(status).flatMap(s => Object.values(s.viewers ?? {})).reduce((a, b) => a + b, 0);
  $("#edge-summary").textContent = linked && channels.length ? `${live} of ${channels.length} channels here, ${watching} watching` : "";
  $("#relays").replaceChildren(...(linked ? channels : []).map(c => {
    const s = status[c.id], on = c.enabled && Object.values(c.outputs).some(Boolean);
    const st = on ? s?.state ?? "starting" : "off";
    const n = Object.values(s?.viewers ?? {}).reduce((a, b) => a + b, 0);
    return el("div", {className: "card relay"},
      el("span", {className: "badge " + st, textContent: on ? stateNames[st] : "Off"}),
      el("b", {textContent: c.name}),
      el("span", {className: "info", textContent: st === "live" ? `${n} watching` : on ? "Waiting for the master" : "Switched off on the master"}));
  }));
}

async function connect(address, form, button) {
  await run(form, button, "Connecting…", async () => {
    await api("POST", "/edge/connect", {address});
    refresh();
  });
}
$("#connect-form").onsubmit = e => {
  e.preventDefault();
  connect($("#master-address").value, e.target, e.target.querySelector("button"));
};
const disconnect = async (question, button) => {
  if (question && !confirm(question)) return;
  button.disabled = true;
  await api("POST", "/edge/disconnect").catch(() => {});
  button.disabled = false;
  refresh();
};
$("#cancel-connect").onclick = e => disconnect("", e.target);
$("#disconnect").onclick = e => disconnect("Disconnect from the master? Viewers watching here move to other servers.", e.target);
$("#become-master").onclick = async () => {
  if (!confirm("Use this server as the master? It then receives the channels from the Polytron itself.")) return;
  await api("POST", "/become-master").catch(e => alert(sentence(e.message)));
  refresh();
};
// ---- HTTPS certificate, on master and edge ----
document.querySelectorAll(".open-https").forEach(b => b.onclick = () => {
  const d = $("#https"), form = d.querySelector("form"), f = form.elements, {port, certificate: cert} = state.https;
  const here = port ? `https://${location.hostname}:${port}` : "";
  $("#https-state").textContent = !port ? "HTTPS is switched off on this server (start option -listen-tls)."
    : cert ? `This server answers at ${here} with the certificate for ${cert.names.join(", ")}, valid until ${new Date(cert.expires).toLocaleDateString()}.`
    : `This server answers at ${here} with its own certificate, which browsers warn about. Upload a certificate for the server's name to remove the warning.`;
  $("#https-remove").hidden = !cert;
  form.reset();
  const text = file => file.text();
  form.onsubmit = e => {
    e.preventDefault();
    run(form, form.querySelector(".primary"), "Checking…", async () => {
      await api("PUT", "/certificate", {certificate: await text(f.cert.files[0]), key: await text(f.key.files[0])});
      d.close();
      refresh();
    });
  };
  $("#https-remove").onclick = () => {
    if (confirm("Remove the certificate? Browsers then warn again on HTTPS."))
      run(form, $("#https-remove"), "", async () => { await api("DELETE", "/certificate"); d.close(); refresh(); });
  };
  open(d);
});

// ---- password, on master and edge ----
document.querySelectorAll(".open-password").forEach(b => b.onclick = () => {
  const d = $("#password"), form = d.querySelector("form"), f = form.elements;
  form.reset();
  form.querySelector(".error").textContent = "";
  form.onsubmit = e => {
    e.preventDefault();
    run(form, form.querySelector(".primary"), "Changing…", async () => {
      if (f.new.value !== f.again.value) throw new Error("the two new passwords are not the same");
      await api("PUT", "/password", {current: f.current.value, new: f.new.value});
      form.reset();
      d.close();
      alert("The password is changed. Other browsers have to sign in again.");
    });
  };
  open(d);
});

$("#edge-sign-out").onclick =async () => { await api("POST", "/logout").catch(() => {}); showGate(false); };

// The server may just be starting again, so ask until it answers.
async function firstSession() {
  for (;;) {
    try {
      const res = await fetch("/api/session", {signal: AbortSignal.timeout?.(10000)});
      if (res.ok) return await res.json();
    } catch {}
    await new Promise(done => setTimeout(done, 3000));
  }
}
const session = await firstSession();
if (session.signedIn) showApp(); else showGate(session.needsSetup);
