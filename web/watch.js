import {play} from "/player.js";

const id = decodeURIComponent(location.pathname.split("/")[2]);
const screen = document.querySelector(".screen");
const res = await fetch("/api/watch/" + encodeURIComponent(id));
if (res.ok) {
  const channel = await res.json();
  document.title = channel.name;
  play(screen, id, channel, channel.servers);
} else {
  screen.innerHTML = "<p>This channel is not available.</p>";
}
