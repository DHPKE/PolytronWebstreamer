// Plays a channel with WebRTC (least delay) and falls back to HLS.
// Returns a function that stops playback.
export function play(box, id, formats) {
  const video = document.createElement("video");
  Object.assign(video, {autoplay: true, muted: true, playsInline: true, controls: true});
  const note = document.createElement("p");
  box.replaceChildren(video, note);
  let stopped = false, cleanup = () => {}, retry;
  const say = text => { note.textContent = text; note.hidden = !text; };
  video.addEventListener("playing", () => say(""));
  say("Connecting…");

  async function start() {
    cleanup();
    cleanup = () => {};
    if (stopped) return;
    if (formats.webrtc && window.RTCPeerConnection) {
      try { return await webrtc(); } catch { cleanup(); }
    }
    if (stopped) return;
    if (formats.hls) return hls();
    if (!formats.webrtc) return say("Switch on HLS or WebRTC to watch this channel in a browser.");
    again();
  }

  function again() {
    if (stopped) return;
    say("Waiting for the stream…");
    clearTimeout(retry);
    retry = setTimeout(start, 3000);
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
    const res = await fetch(`/rtc/${id}/whep`, {method: "POST", headers: {"Content-Type": "application/sdp"}, body: pc.localDescription.sdp});
    if (!res.ok) throw new Error("no stream");
    session = res.headers.get("Location");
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
    const src = `/live/${id}/index.m3u8`;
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
