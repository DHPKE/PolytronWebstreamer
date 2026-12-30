import {play} from "/player.js";
import {decorate} from "/frame.js";
import {askChannel, showLogin} from "/login.js";

const id = decodeURIComponent(location.pathname.split("/")[2]);
const screen = document.querySelector(".screen");

// Asks until the channel is there: this page can be open on a screen that
// nobody looks after, and the server or the channel may come back later.
async function start() {
  let text = "Waiting for the server…";
  try {
    const res = await askChannel(id);
    if (res.status === 401) return showLogin(screen, id, start);
    if (res.ok) {
      const channel = await res.json();
      document.title = channel.name;
      play(screen, id, channel, channel.servers, start);
      return decorate(screen, channel.bug);
    }
    if (res.status === 404) text = "This channel is not available.";
  } catch {}
  const note = document.createElement("p");
  note.textContent = text;
  screen.replaceChildren(note);
  setTimeout(start, 5000);
}
start();
