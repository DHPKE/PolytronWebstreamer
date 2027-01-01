// Plays a channel with WebRTC (least delay) and falls back to HLS.
// servers lists where the channel can be played, best first; "" is this
// server. When one fails the player moves on to the next.
// locked is called, after the player stopped, when the channel needs a login now.
// Returns a function that stops playback.
//
// formats.qualities lists the heights a channel is offered in, the best first.
// The viewer picks one or leaves it to the player. HLS measures its downloads
// (hls.js). WebRTC has nothing to measure, so the player goes down when
// pictures or packets go missing, and tries the next better quality after a
// while without trouble.
import {askChannel} from "/login.js";

const firstWait = 20, longestWait = 600; // seconds without trouble before a better quality is tried
const rates = {720: 3300, 480: 1275}; // kbit/s at up to 60 pictures a second, as in qualities.go
const remembered = () => { try { return +localStorage.getItem("quality") || 0; } catch { return 0; } };
const remember = h => { try { localStorage.setItem("quality", h); } catch {} }; // not allowed inside some websites

export function play(box, id, formats, servers = [""], locked = () => {}) {
  const video = document.createElement("video");
  Object.assign(video, {autoplay: true, muted: true, playsInline: true, controls: true});
  const note = document.createElement("p");
  const menu = document.createElement("select");
  menu.className = "quality";
  menu.ariaLabel = menu.title = "Picture quality";
  box.replaceChildren(video, note, menu);
  let stopped = false, cleanup = () => {}, retry, server = 0, unreachable = false, off = false, rounds = 0, failed = false;
  const setServers = list => {
    // A page on HTTPS may not load streams over plain HTTP.
    servers = location.protocol === "https:" ? list.filter(s => !s.startsWith("http:")) : list;
    if (!servers.length) servers = [""];
    server = 0;
  };
  setServers(servers);

  // ---- quality ----
  let choice = remembered(), shown = 0; // heights, choice 0 is automatic
  let auto = {level: 0, wait: firstWait, rose: -Infinity}; // where Automatic stands with WebRTC
  let move = null;                      // brings what plays now to the choice
  const heights = () => formats.qualities?.length > 1 ? formats.qualities : [];
  const label = () => {
    const list = heights();
    menu.hidden = !list.length;
    if (!list.includes(choice)) choice = 0; // this channel does not have it
    const items = [[0, choice || !shown ? "Auto" : `Auto (${shown}p)`], ...list.map(h => [h, h + "p"])];
    if (items.length !== menu.length || items.some(([h], i) => +menu.options[i].value !== h)) {
      menu.replaceChildren(...items.map(([value]) => Object.assign(document.createElement("option"), {value})));
    }
    items.forEach(([, text], i) => { if (menu.options[i].textContent !== text) menu.options[i].textContent = text; });
    menu.value = choice;
  };
  menu.onchange = () => {
    remember(choice = +menu.value);
    auto = {level: 0, wait: firstWait, rose: -Infinity};
    label();
    move?.();
  };
  video.addEventListener("resize", () => {
    if (video.videoHeight < 100) return; // browsers report 2 before the first picture
    const near = h => Math.abs(h - video.videoHeight);
    shown = heights().reduce((a, b) => near(b) < near(a) ? b : a, heights()[0] ?? 0);
    label();
  });
  // Automatic does not load more than the box can show.
  const enough = () => {
    const list = heights(), high = Math.min(box.clientHeight, box.clientWidth * 9 / 16); // a phone held upright shows a strip
    const need = high * (window.devicePixelRatio || 1) * .9;
    let i = 0;
    while (need && list[i + 1] >= need) i++;
    return i;
  };
  const wanted = () => choice ? heights().indexOf(choice) : Math.min(Math.max(auto.level, enough()), Math.max(0, heights().length - 1));
  label();

  const base = () => servers[server];
  const key = mark => formats.key ? mark + "key=" + formats.key : ""; // of the viewer, for a channel with login
  const say = text => { note.textContent = text; note.hidden = !text; };
  let playing = false, seen = 0, still = 0;
  video.addEventListener("playing", () => { playing = true; still = rounds = 0; say(""); });
  say("Connecting…");
  // A picture can stop, or never come, without any error, for example when the
  // server was restarted. Screens that show a channel for months must recover
  // by themselves: after 10 s without a new picture, 30 s without the first.
  // Pictures are counted, because the time of a WebRTC stream runs on without
  // them. Firefox counts those of WebRTC only in the connection's statistics.
  let line = null; // the WebRTC connection
  // Without this the server goes on sending to a page that was closed for some 20 s.
  const leave = () => line?.close();
  addEventListener("pagehide", leave);
  const pictures = async () => await line?.pictures().catch(() => null)
    ?? (video.getVideoPlaybackQuality?.().totalVideoFrames || video.currentTime);
  const watch = setInterval(async () => {
    const connection = line, now = await pictures();
    if (connection !== line) return;
    const fine = playing ? video.paused || now !== seen : video.readyState > 2;
    seen = now;
    if (fine || off || document.hidden) still = 0;
    else if (++still >= (playing ? 5 : 15)) again();
  }, 2000);

  // Somebody may have switched the channel to another format, or the servers
  // may have changed, since this page was opened.
  async function refresh() {
    try {
      const res = await askChannel(id);
      if (stopped) return;
      if (res.status === 401) {
        halt();
        return locked();
      }
      if (!res.ok) return;
      formats = await res.json();
      setServers(formats.servers);
      label();
    } catch {}
  }

  // After a start the server needs a moment until it has the other qualities.
  const ask = setInterval(async () => {
    if (!playing || !formats.qualities || heights().length || document.hidden) return;
    await refresh();
    if (!stopped && heights().length) move?.();
  }, 15000);

  async function start() {
    playing = false;
    still = 0;
    cleanup();
    cleanup = () => {};
    if (stopped) return;
    if (off || rounds >= 2 || heights().length && failed) {
      rounds = 0;
      await refresh();
      if (stopped) return;
    }
    off = failed = false;
    unreachable = false;
    if (formats.webrtc && window.RTCPeerConnection) {
      try { return await webrtc(); } catch { cleanup(); }
    }
    if (stopped) return;
    if (unreachable) return again();
    if (formats.hls) return hls();
    if (!formats.webrtc) {
      off = true;
      retry = setTimeout(start, 15000);
      return say("Switch on HLS or WebRTC to watch this channel in a browser.");
    }
    again();
  }

  function again() {
    if (stopped) return;
    playing = false;
    still = 0;
    failed = true;
    say("Waiting for the stream…");
    clearTimeout(retry);
    // Try the next server at once, and wait a little after trying them all.
    server = (server + 1) % servers.length;
    if (server === 0) rounds++;
    retry = setTimeout(start, server === 0 ? 3000 : 200);
  }

  // Milliseconds of picture and sound a browser keeps in reserve with WebRTC.
  // By itself it takes about 50, and the server's pictures come up to 90 ms
  // apart at times: the picture stood still for a moment again and again.
  const reserve = () => Math.min(formats.buffers?.webrtc || 200, 1000);

  // connect opens a WebRTC connection; level counts the qualities from the best.
  async function connect(level) {
    const pc = new RTCPeerConnection(), media = new MediaStream();
    let session;
    const c = {level, pc, media, async close() {
      const url = session;
      session = null;
      pc.onconnectionstatechange = null;
      pc.close();
      // On a bad line the server does not hear of it and goes on sending for a while, so this has to arrive.
      for (let i = 0; url && i < 8; i++) {
        try { return void await fetch(url, {method: "DELETE", keepalive: true, signal: AbortSignal.timeout?.(2000)}); } catch {}
        await new Promise(done => setTimeout(done, 200));
      }
    }, async report() {
      for (const s of (await pc.getStats()).values()) if (s.type === "inbound-rtp" && s.kind === "video") return s;
    }, async pictures() {
      return (await c.report())?.framesDecoded;
    }};
    try {
      pc.addTransceiver("video", {direction: "recvonly"});
      pc.addTransceiver("audio", {direction: "recvonly"});
      for (const r of pc.getReceivers()) r.jitterBufferTarget = reserve(); // browsers that do not know it ignore it
      pc.ontrack = e => media.addTrack(e.track);
      await pc.setLocalDescription(await pc.createOffer());
      await new Promise(done => {
        if (pc.iceGatheringState === "complete") return done();
        pc.onicegatheringstatechange = () => pc.iceGatheringState === "complete" && done();
        setTimeout(done, 2000);
      });
      let res;
      try {
        res = await fetch(`${base()}/rtc${level ? heights()[level] : ""}/${id}/whep${key("?")}`, {method: "POST", headers: {"Content-Type": "application/sdp"},
          body: pc.localDescription.sdp, signal: AbortSignal.timeout?.(6000)});
      } catch (e) {
        unreachable = true; // the server is down, HLS from there would fail too
        throw e;
      }
      if (!res.ok) throw new Error("no stream");
      const location = res.headers.get("Location");
      session = location && new URL(location, res.url).href;
      await pc.setRemoteDescription({type: "answer", sdp: await res.text()});
      await new Promise((ok, no) => {
        const timer = setTimeout(() => no(new Error("timeout")), 8000);
        pc.onconnectionstatechange = () => {
          if (pc.connectionState === "connected") { clearTimeout(timer); ok(); }
          if (pc.connectionState === "failed") { clearTimeout(timer); no(new Error("failed")); }
        };
      });
    } catch (e) {
      c.close();
      throw e;
    }
    return c;
  }

  async function webrtc() {
    let gone = false, moving = false, timer;
    cleanup = () => {
      gone = true;
      clearInterval(timer);
      line?.close();
      line = move = null;
    };
    const use = c => {
      const old = line;
      line = c;
      video.srcObject = c.media;
      c.pc.onconnectionstatechange = () => {
        if (["failed", "disconnected", "closed"].includes(c.pc.connectionState)) again();
      };
      old?.close();
    };
    const level = wanted();
    const first = await connect(level).catch(e => {
      if (!level || unreachable || stopped) throw e;
      return connect(0); // the smaller pictures are not there at the moment
    });
    if (stopped || gone) return first.close();
    use(first);

    // The picture goes on until the other quality has its first one. That one
    // covers the player until it shows the new stream itself: it is black for
    // a moment when it gets another one.
    // On a line with trouble the old stream ends first (bad): the server sends
    // lost packets again and again, up to twenty times the stream (measured),
    // and would leave no room for the new one.
    const to = async (level, bad) => {
      if (moving || gone || level === line.level) return;
      moving = true;
      const from = line, cover = document.createElement("video");
      let next;
      try {
        if (bad) await from.close();
        next = await connect(level);
        Object.assign(cover, {className: "cover", muted: true, playsInline: true, srcObject: next.media});
        cover.play().catch(() => {});
        for (let i = 0; !gone && line === from && !(cover.readyState > 1 && await next.pictures()); i++) {
          // Two streams at a time may be too much: a try must not take long.
          if (i > (level < from.level && !choice ? 30 : 80) + reserve() / 100) throw new Error("no picture");
          await new Promise(done => setTimeout(done, 100));
        }
        if (gone || line !== from) throw new Error("too late");
        video.after(cover);
        const shows = new Promise(done => { video.addEventListener("loadeddata", done, {once: true}); setTimeout(done, 1500); });
        use(next);
        await shows;
      } catch {
        unreachable = false;
        next?.close();
        if (bad && !gone && line === from) return again();
      }
      cover.srcObject = null;
      cover.remove();
      moving = false;
      if (!gone && choice && line.level !== wanted()) to(wanted()); // chosen meanwhile
    };

    let last = null, best = 0, trouble = 0, calm = 0;
    move = () => {
      trouble = calm = 0;
      to(wanted());
    };
    if (choice) move(); // perhaps chosen while this was connecting
    // Every 2 seconds: is this quality too much, or could it be better?
    timer = setInterval(async () => {
      const c = line, now = await c?.report().catch(() => null);
      if (gone || c !== line || !now) return;
      const was = last;
      last = {id: now.id, at: now.timestamp, pc: c.pc, pictures: now.framesDecoded, got: now.packetsReceived, lost: now.packetsLost, bytes: now.bytesReceived};
      if (was?.pc !== c.pc || moving || document.hidden || playing && video.paused) return void (trouble = 0);
      const seconds = (last.at - was.at) / 1000, rate = (last.pictures - was.pictures) / seconds;
      const got = last.got - was.got, lost = Math.max(0, last.lost - was.lost);
      best = Math.max(best, rate);
      // Packets that came again on request are not lost: a busy Wi-Fi alone changes nothing.
      // No picture at all is trouble too: on a slow line the first one may never come.
      if (!rate || rate < best * .75 || lost > (got + lost) * .04) trouble += rate < best * .3 ? 2 : 1, calm = 0;
      else trouble = 0, calm += seconds;
      if (choice || !heights().length) return;
      const lowest = heights().length - 1, top = enough();
      if (trouble >= 2 && c.level < lowest) {
        // When this quality was tried only just now, the next try waits longer.
        auto.wait = performance.now() - auto.rose < 30000 ? Math.min(auto.wait * 2, longestWait) : firstWait;
        trouble = calm = 0;
        // What came through although it was too much shows how much there is room for.
        const room = (last.bytes - was.bytes) * 8 / 1000 / seconds * .9;
        let level = c.level + 1;
        while (level < lowest && rates[heights()[level]] > room) level++;
        to(auto.level = level, true);
      } else if (c.level > top && calm >= auto.wait) {
        calm = 0;
        auto.rose = performance.now();
        await to(auto.level = c.level - 1);
        if (gone || line !== c) return;
        auto.level = c.level; // it did not work
        auto.wait = Math.min(auto.wait * 2, longestWait);
      } else if (c.level < top && calm >= 6) {
        to(top); // the box has become smaller
      }
    }, 2000);
  }

  function hls() {
    // "direct" keeps the master from sending this request on to an edge: the player chose already.
    const plain = `${base()}/live/${id}/index.m3u8?direct${key("&")}`, several = `${base()}/multi/${id}/index.m3u8?${key("")}`;
    const joint = heights().length > 0, hold = formats.buffers?.hls;
    video.srcObject = null;
    still = 0;
    if (window.Hls && Hls.isSupported()) {
      const h = new Hls({...(hold ? {liveSyncDuration: hold / 1000} : {liveSyncDurationCount: 2}), backBufferLength: 20, capLevelToPlayerSize: true, abrEwmaDefaultEstimate: 8e6, abrBandWidthUpFactor: .85});
      cleanup = () => { move = null; h.destroy(); video.playbackRate = 1; };
      const wish = () => h.levels.findIndex(l => l.height === choice); // -1: automatic
      h.on(Hls.Events.MANIFEST_PARSED, () => { if (wish() >= 0) h.currentLevel = wish(); });
      move = () => { if (joint) h.nextLevel = wish(); else start(); };
      // The first viewer after a while finds only a few seconds on the server.
      // A little slower, the larger buffer fills without a pause.
      if (hold) h.on(Hls.Events.LEVEL_UPDATED, () => { video.playbackRate = h.latency && h.latency < hold / 1000 - .5 ? .95 : 1; });
      h.on(Hls.Events.ERROR, (_, e) => { if (e.fatal) again(); });
      h.loadSource(joint ? several : plain);
      h.attachMedia(video);
    } else {
      // Safari on iPhones chooses among the qualities of a playlist by itself.
      const load = () => { video.src = joint ? several + (choice ? "&only=" + choice : "") : plain; };
      cleanup = () => { move = null; video.onerror = null; video.removeAttribute("src"); video.load(); };
      video.onerror = again;
      move = () => { load(); video.play().catch(() => {}); };
      load();
    }
    video.play().catch(() => {});
  }

  function halt() {
    stopped = true;
    clearTimeout(retry);
    clearInterval(watch);
    clearInterval(ask);
    removeEventListener("pagehide", leave);
    cleanup();
    box.replaceChildren();
  }

  start();
  return halt;
}
