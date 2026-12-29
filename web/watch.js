import {play} from "/player.js";
import {decorate} from "/frame.js";

const id = decodeURIComponent(location.pathname.split("/")[2]);
const screen = document.querySelector(".screen");

// Asks until the channel is there: this page can be open on a screen that
// nobody looks after, and the server or the channel may come back later.
async function channelInfo() {
  for (;;) {
    let text = "Waiting for the server…";
    try {
      const res = await fetch("/api/watch/" + encodeURIComponent(id), {signal: AbortSignal.timeout?.(10000)});
      if (res.ok) return await res.json();
      if (res.status === 404) text = "This channel is not available.";
    } catch {}
    const note = document.createElement("p");
    note.textContent = text;
    screen.replaceChildren(note);
    await new Promise(done => setTimeout(done, 5000));
  }
}

const channel = await channelInfo();
document.title = channel.name;
play(screen, id, channel, channel.servers);
decorate(screen, channel.bug);
