// Channels with login: the server says how to play them only to somebody who
// signed in, or whose address has a viewer's key (?key=…).
let key = new URLSearchParams(location.search).get("key") ?? "";

// Asks how to play a channel. The answer has the status 401 when it needs a login.
export const askChannel = id => fetch(`/api/watch/${encodeURIComponent(id)}${key && "?key=" + encodeURIComponent(key)}`,
  {signal: AbortSignal.timeout?.(10000)});

// Shows the sign-in in the player's box and calls done once it worked.
export function showLogin(box, done) {
  const form = document.createElement("form");
  form.className = "login";
  form.innerHTML = `<h2>Sign in to watch</h2>
    <label>Name <input name="name" autocomplete="username" autocapitalize="none" required></label>
    <label>Password <input type="password" name="password" autocomplete="current-password" required></label>
    <p role="alert"></p><button>Sign in</button>`;
  form.onsubmit = async e => {
    e.preventDefault();
    const button = form.querySelector("button"), note = form.querySelector("p"), f = form.elements;
    button.disabled = true;
    note.textContent = "";
    try {
      const res = await fetch("/api/viewer/login", {method: "POST", headers: {"Content-Type": "application/json"},
        body: JSON.stringify({name: f.name.value, password: f.password.value})});
      const data = await res.json();
      if (res.ok) {
        key = data.key; // also works where the browser refuses the cookie, inside other websites
        return done();
      }
      note.textContent = data.error[0].toUpperCase() + data.error.slice(1) + ".";
    } catch {
      note.textContent = "The server does not answer.";
    }
    button.disabled = false;
  };
  box.replaceChildren(form);
}

export async function signOut() {
  key = "";
  await fetch("/api/viewer/logout", {method: "POST", headers: {"Content-Type": "application/json"}, body: "{}"}).catch(() => {});
}
