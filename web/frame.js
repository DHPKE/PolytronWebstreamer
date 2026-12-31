// Adds the corner bug to a player started with play(), and a fullscreen
// button for the whole box: the browser's own button would show only the
// video, without the corner bug. Call it again after each play().
const fullIcon = `<svg viewBox="0 0 24 24" aria-hidden="true" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><path d="M4 9V4h5M20 9V4h-5M4 15v5h5M20 15v5h-5"/></svg>`;

export function decorate(box, bug) {
  box.querySelectorAll(":scope > .bug, :scope > .full").forEach(e => e.remove());
  const video = box.querySelector("video");
  if (video) {
    video.setAttribute("controlslist", "nofullscreen nodownload");
    video.disablePictureInPicture = !!bug;
  }
  if (bug?.url) {
    const img = document.createElement("img");
    img.className = `bug ${bug.corner}`;
    img.src = bug.url;
    img.alt = "";
    img.style.width = `${bug.size}%`;
    img.style.opacity = bug.opacity / 100;
    box.append(img);
  }
  const quality = box.querySelector(":scope > .quality");
  if (quality) box.append(quality); // behind the bug, whose place decides about theirs
  if (box.requestFullscreen) {
    const full = document.createElement("button");
    full.type = "button";
    full.className = "full";
    full.ariaLabel = "Full screen";
    full.title = "Full screen";
    full.innerHTML = fullIcon;
    full.onclick = () => document.fullscreenElement ? document.exitFullscreen() : box.requestFullscreen().catch(() => {});
    box.append(full);
    if (video) video.ondblclick = e => { e.preventDefault(); full.click(); };
  }
}
