// What the site adds for a browser that runs JavaScript: search, copying, light and dark, the heading being read, and the
// reader's own system. Every page can be read without it.
const $ = (selector, from = document) => from.querySelector(selector);
const $$ = (selector, from = document) => [...from.querySelectorAll(selector)];
const make = (tag, props = {}, ...children) => {
  const e = Object.assign(document.createElement(tag), props);
  e.append(...children);
  return e;
};
const root = document.body.dataset.root;
const kept = {
  get(key) { try { return localStorage.getItem(key); } catch { return null; } },
  set(key, value) { try { value === null ? localStorage.removeItem(key) : localStorage.setItem(key, value); } catch {} },
};

// Light and dark: the system's, until the reader asks for the other one.
{
  const button = $("#theme"), html = document.documentElement, system = matchMedia("(prefers-color-scheme: dark)");
  const now = () => html.dataset.theme ?? (system.matches ? "dark" : "light");
  const say = () => { button.ariaLabel = button.title = now() === "dark" ? "Use light colours" : "Use dark colours"; };
  button.hidden = false;
  button.onclick = () => {
    const next = now() === "dark" ? "light" : "dark";
    if (next === (system.matches ? "dark" : "light")) delete html.dataset.theme;
    else html.dataset.theme = next;
    kept.set("theme", html.dataset.theme ?? null);
    say();
  };
  system.addEventListener("change", say);
  say();
}

// Copying.
async function copy(button, text) {
  const label = button.textContent;
  try {
    await navigator.clipboard.writeText(await text());
    button.textContent = "Copied";
  } catch {
    button.textContent = "Not copied";
  }
  setTimeout(() => { button.textContent = label; }, 1500);
}
for (const block of $$(".code")) {
  const button = make("button", { type: "button", textContent: "Copy" });
  button.onclick = () => copy(button, () => $("code", block).textContent.trimEnd());
  $(".code-bar", block).append(button);
}
const page = $("#copy-page");
if (page) {
  page.hidden = false;
  page.onclick = () => copy(page, async () => {
    const answer = await fetch($('link[type="text/markdown"]').href);
    if (!answer.ok) throw new Error(answer.statusText);
    return answer.text();
  });
}

// A sample for each system: show the reader's own, and remember which they chose.
{
  const pairs = $$(".systems");
  const names = { unix: "Linux and macOS", windows: "Windows" };
  const show = (system) => {
    for (const pair of pairs) {
      for (const part of $$("[data-system]", pair)) part.hidden = part.dataset.system !== system;
      for (const b of $$(".pick button", pair)) b.ariaPressed = String(b.value === system);
    }
  };
  for (const pair of pairs) {
    const pick = make("div", { className: "pick", role: "group", ariaLabel: "Your system" });
    for (const [value, textContent] of Object.entries(names)) {
      const button = make("button", { type: "button", value, textContent });
      button.onclick = () => { const y = pair.getBoundingClientRect().top; kept.set("system", value); show(value); scrollBy(0, pair.getBoundingClientRect().top - y); };
      pick.append(button);
    }
    pair.prepend(pick);
    for (const line of $$("[data-system] > p", pair)) line.hidden = /^(Linux and macOS|Windows, PowerShell):$/.test(line.textContent.trim());
  }
  if (pairs.length) show(kept.get("system") ?? (/Win/.test(navigator.platform) ? "windows" : "unix"));
}

// "On this page": the heading being read.
{
  const links = new Map($$(".contents a").map((a) => [decodeURIComponent(a.hash.slice(1)), a]));
  const headings = [...links.keys()].map((id) => document.getElementById(id));
  let current;
  const mark = () => {
    const line = 120;
    let at = headings.findLast((h) => h.getBoundingClientRect().top <= line) ?? headings[0];
    if (innerHeight + scrollY >= document.documentElement.scrollHeight - 2 && scrollY > 0) at = headings.at(-1);
    if (at === current) return;
    links.get(current?.id)?.removeAttribute("aria-current");
    current = at;
    const link = links.get(at.id), list = $(".contents");
    link.setAttribute("aria-current", "true");
    if (link.offsetTop < list.scrollTop + 40 || link.offsetTop > list.scrollTop + list.clientHeight - 60) list.scrollTop = link.offsetTop - list.clientHeight / 2;
  };
  if (headings.length) {
    let waiting = false;
    addEventListener("scroll", () => {
      if (waiting) return;
      waiting = true;
      requestAnimationFrame(() => { waiting = false; mark(); });
    }, { passive: true });
    mark();
  }
}

// The page in the navigation, where the reader can see it.
{
  const nav = $("#nav"), link = $("#nav [aria-current]");
  if (link && link.offsetTop > nav.clientHeight - 80) nav.scrollTop = link.offsetTop - nav.clientHeight / 2;
}

// Search. Its index is fetched the first time somebody opens it.
{
  const button = $("#find"), dialog = $("#search"), input = $("#search-text"), list = $("#search-found"), says = $("#search-says");
  let ready, engine, index, active = -1;
  const load = () => ready ??= Promise.all([
    import("./search.js"),
    fetch(new URL("../search.json", import.meta.url)).then((r) => (r.ok ? r.json() : Promise.reject(new Error(r.statusText)))),
  ]).then(([module, data]) => { engine = module; index = module.open(data); });

  const mark = (text, query) => {
    const asked = engine.words(query).map((w) => w.replace(/[.*+?^${}()|[\]\\]/g, "\\$&"));
    if (!asked.length) return [text];
    return text.split(new RegExp(`(${asked.join("|")})`, "giu")).map((part, i) => (i % 2 ? make("mark", {}, part) : part));
  };
  const choose = (n) => {
    const options = $$("a", list);
    options[active]?.setAttribute("aria-selected", "false");
    active = options.length ? (n + options.length) % options.length : -1;
    const option = options[active];
    if (!option) { input.removeAttribute("aria-activedescendant"); return; }
    option.setAttribute("aria-selected", "true");
    input.setAttribute("aria-activedescendant", option.id);
    option.scrollIntoView({ block: "nearest" });
  };
  const show = () => {
    const query = input.value;
    const found = index ? engine.search(index, query) : [];
    list.replaceChildren(...found.map((f, i) => {
      const a = make("a", { id: `found-${i}`, role: "option", tabIndex: -1, href: `${root}${f.slug === "index" ? (root ? "" : "./") : f.slug + ".html"}${f.anchor ? "#" + f.anchor : ""}` },
        make("span", { className: "found-where" }, f.anchor ? `${f.group} › ${f.title}` : f.group),
        make("strong", {}, ...mark(f.heading, query)),
        make("span", { className: "found-text" }, ...mark(engine.excerpt(f.text, query), query)));
      a.setAttribute("aria-selected", "false");
      return a;
    }));
    input.ariaExpanded = String(found.length > 0);
    says.textContent = !query.trim() ? "Try a word, a call or an error code." : found.length ? "" : `Nothing here has “${query.trim()}”.`;
    active = -1;
    list.scrollTop = 0;
    if (found.length) choose(0);
  };
  const open = async () => {
    if (dialog.open) return;
    dialog.showModal();
    input.select();
    try {
      await load();
      show();
    } catch {
      ready = undefined;
      says.textContent = "The search could not be loaded. Try again.";
    }
  };
  button.hidden = false;
  button.onclick = open;
  button.onpointerenter = () => void load().catch(() => { ready = undefined; });
  input.oninput = show;
  input.onkeydown = (e) => {
    if (e.key === "ArrowDown" || e.key === "ArrowUp") { e.preventDefault(); choose(active + (e.key === "ArrowDown" ? 1 : -1)); }
    if (e.key === "Escape") { e.preventDefault(); dialog.close(); } // the browser's own would only empty the field
    if (e.key === "Enter") { e.preventDefault(); $$("a", list)[active]?.click(); }
  };
  dialog.onclick = (e) => { if (e.target === dialog || e.target.closest("a")) dialog.close(); };
  addEventListener("keydown", (e) => {
    const typing = e.target.closest?.("input, textarea, select, [contenteditable]");
    if ((e.key === "/" && !typing && !e.ctrlKey && !e.metaKey && !e.altKey) || (e.key.toLowerCase() === "k" && (e.ctrlKey || e.metaKey) && !e.altKey && !e.shiftKey)) {
      e.preventDefault();
      void open();
    }
  });
}

// On a phone the list of pages closes when its link leads to this very page.
for (const a of $$("#nav a")) a.addEventListener("click", () => { if ($("#nav").matches(":popover-open")) $("#nav").hidePopover(); });
