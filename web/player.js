// Plays a channel with WebRTC (least delay) and falls back to HLS.
// servers lists where the channel can be played, best first; "" is this
// server. When one fails the player moves on to the next.
// Returns a function that stops playback.
export function play(box, id, formats, servers = [""]) {
  const video = document.createElement("video");
  Object.assign(video, {autoplay: true, muted: true, playsInline: true, controls: true});
  const note = document.createElement("p");
  box.replaceChildren(video, note);
  let stopped = false, cleanup = () => {}, retry, server = 0, unreachable = false;
  // A page on HTTPS may not load streams over plain HTTP.
  if (location.protocol === "https:") servers = servers.filter(s => !s.startsWith("http:"));
  if (!servers.length) servers = [""];
  const base = () => servers[server];
  const say = text => { note.textContent = text; note.hidden = !text; };
  video.addEventListener("playing", () => say(""));
  say("Connecting…");

  async function start() {
    cleanup();
    cleanup = () => {};
    if (stopped) return;
    unreachable = false;
    if (formats.webrtc && window.RTCPeerConnection) {
      try { return await webrtc(); } catch { cleanup(); }
    }
    if (stopped) return;
    if (unreachable) return again();
    if (formats.hls) return hls();
    if (!formats.webrtc) return say("Switch on HLS or WebRTC to watch this channel in a browser.");
    again();
  }

  function again() {
    if (stopped) return;
    say("Waiting for the stream…");
    clearTimeout(retry);
    // Try the next server at once, and wait a little after trying them all.
    server = (server + 1) % servers.length;
    retry = setTimeout(start, server === 0 ? 3000 : 200);
  }

  async function webrtc() {
    const pc = new RTCPeerConnection();
    let session;
    cleanup = () => {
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
      res = await fetch(`${base()}/rtc/${id}/whep`, {method: "POST", headers: {"Content-Type": "application/sdp"},
        body: pc.localDescription.sdp, signal: AbortSignal.timeout(6000)});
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
    const src = `${base()}/live/${id}/index.m3u8?direct`;
    video.srcObject = null;
    if (window.Hls && Hls.isSupported()) {
      const h = new Hls({liveSyncDurationCount: 2});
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

  start();
  return () => {
    stopped = true;
    clearTimeout(retry);
    cleanup();
    box.replaceChildren();
  };
}
