// Plays a channel with WebRTC (least delay) and falls back to HLS.
// servers lists where the channel can be played, best first; "" is this
// server. When one fails the player moves on to the next.
// locked is called, after the player stopped, when the channel needs a login now.
// Returns a function that stops playback.
import {askChannel} from "/login.js";

export function play(box, id, formats, servers = [""], locked = () => {}) {
  const video = document.createElement("video");
  Object.assign(video, {autoplay: true, muted: true, playsInline: true, controls: true});
  const note = document.createElement("p");
  box.replaceChildren(video, note);
  let stopped = false, cleanup = () => {}, retry, server = 0, unreachable = false, off = false, rounds = 0;
  const setServers = list => {
    // A page on HTTPS may not load streams over plain HTTP.
    servers = location.protocol === "https:" ? list.filter(s => !s.startsWith("http:")) : list;
    if (!servers.length) servers = [""];
    server = 0;
  };
  setServers(servers);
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
  let decoded = null;
  const pictures = async () => await decoded?.().catch(() => null)
    ?? (video.getVideoPlaybackQuality?.().totalVideoFrames || video.currentTime);
  const watch = setInterval(async () => {
    const connection = decoded, now = await pictures();
    if (connection !== decoded) return;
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
    } catch {}
  }

  async function start() {
    playing = false;
    still = 0;
    cleanup();
    cleanup = () => {};
    if (stopped) return;
    if (off || rounds >= 2) {
      rounds = 0;
      await refresh();
      if (stopped) return;
    }
    off = false;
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
    say("Waiting for the stream…");
    clearTimeout(retry);
    // Try the next server at once, and wait a little after trying them all.
    server = (server + 1) % servers.length;
    if (server === 0) rounds++;
    retry = setTimeout(start, server === 0 ? 3000 : 200);
  }

  async function webrtc() {
    const pc = new RTCPeerConnection();
    let session;
    decoded = async () => {
      for (const s of (await pc.getStats()).values()) if (s.type === "inbound-rtp" && s.kind === "video") return s.framesDecoded;
    };
    cleanup = () => {
      decoded = null;
      pc.close();
      if (session) fetch(session, {method: "DELETE"}).catch(() => {});
      session = null;
    };
    pc.addTransceiver("video", {direction: "recvonly"});
    pc.addTransceiver("audio", {direction: "recvonly"});
    const media = new MediaStream();
    pc.ontrack = e => { media.addTrack(e.track); video.srcObject = media; };
    await pc.setLocalDescription(await pc.createOffer());
    await new Promise(done => {
      if (pc.iceGatheringState === "complete") return done();
      pc.onicegatheringstatechange = () => pc.iceGatheringState === "complete" && done();
      setTimeout(done, 2000);
    });
    let res;
    try {
      res = await fetch(`${base()}/rtc/${id}/whep${key("?")}`, {method: "POST", headers: {"Content-Type": "application/sdp"},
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
    if (stopped) return cleanup();
    pc.onconnectionstatechange = () => {
      if (["failed", "disconnected", "closed"].includes(pc.connectionState)) again();
    };
  }

  function hls() {
    // "direct" keeps the master from sending this request on to an edge: the player chose already.
    const src = `${base()}/live/${id}/index.m3u8?direct${key("&")}`;
    video.srcObject = null;
    still = 0;
    if (window.Hls && Hls.isSupported()) {
      const h = new Hls({liveSyncDurationCount: 2, backBufferLength: 20});
      cleanup = () => h.destroy();
      h.on(Hls.Events.ERROR, (_, e) => { if (e.fatal) again(); });
      h.loadSource(src);
      h.attachMedia(video);
    } else {
      cleanup = () => { video.onerror = null; video.removeAttribute("src"); video.load(); };
      video.onerror = again;
      video.src = src;
    }
    video.play().catch(() => {});
  }

  function halt() {
    stopped = true;
    clearTimeout(retry);
    clearInterval(watch);
    cleanup();
    box.replaceChildren();
  }

  start();
  return halt;
}
