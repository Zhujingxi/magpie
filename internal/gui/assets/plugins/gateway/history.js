// This page lives only for the current visit. Search terms and transcripts
// never go through the URL, the shared settings, or the page's read cache.
export function openHistory(main, ui) {
  const root = el("div", "hist");
  const rail = el("section", "hist-rail");
  const form = el("form", "hist-find");
  const search = el("input", "hist-query");
  search.type = "search";
  search.placeholder = t("Search conversations");
  search.setAttribute("aria-label", search.placeholder);
  search.maxLength = 128;
  search.autocomplete = "off";
  search.spellcheck = false;
  search.setAttribute("autocapitalize", "none");
  const refresh = ui.button(t("Refresh"), () => restart());
  const filters = el("div", "hist-filters");
  const list = el("div", "hist-results");
  const feedback = el("div", "hist-note");
  feedback.setAttribute("role", "status");
  const reader = el("section", "hist-reader");
  const narrow = () => root.clientWidth < 720;
  let timer, listing, reading, selected, needle = "", scope = "";
  const number = new Intl.NumberFormat(intlLang()).format;
  const date = dateFmt({ month: "short", day: "numeric", hour: "numeric", minute: "2-digit" }).format;
  const clock = dateFmt({ hour: "numeric", minute: "2-digit", second: "2-digit" }).format;

  function label(part) {
    if (part.kind === "tool_use") return t("Tool call");
    if (part.kind === "tool_result") return t("Tool result");
    if (part.role === "user") return t("You");
    if (part.role === "assistant") return t("Assistant");
    return t("Context");
  }

  // Treat every part as untrusted plain text, including tool results.
  function highlight(box, text) {
    if (!needle) return box.append(text);
    const pattern = new RegExp(needle.replace(/[.*+?^${}()|[\]\\]/g, "\\$&"), "giu");
    let pos = 0, marks = 0;
    for (const hit of text.matchAll(pattern)) {
      box.append(text.slice(pos, hit.index), el("mark", "", hit[0]));
      pos = hit.index + hit[0].length;
      if (++marks === 80) break;
    }
    box.append(text.slice(pos));
  }

  function stop() {
    clearTimeout(timer);
    listing?.abort();
    reading?.abort();
    main.replaceChildren();
  }

  async function request(body, signal) {
    const response = await fetch("api/traffic/history", {
      method: "POST", headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body), cache: "no-store", redirect: "manual", signal,
    });
    if ([0, 401, 403, 404].includes(response.status)) {
      stop();
      main.append(el("div", "hist-note", t("Sign in again to view conversations.")),
        ui.button(t("Refresh"), () => location.reload()));
      throw new Error("access");
    }
    if (!response.ok) throw new Error("history");
    const data = await response.json();
    signal.throwIfAborted();
    return data;
  }

  function failed(box, retry) {
    const note = el("div", "hist-note", t("Couldn’t load conversations."));
    note.setAttribute("role", "alert");
    note.append(ui.button(t("Try again"), retry));
    box.replaceChildren(note);
  }

  // Follow-up reads have their own retry button, so a transient failure
  // doesn't throw away the conversation the reader has already opened.
  function moreButton(text, signal, run) {
    const button = ui.button(text, async () => {
      button.disabled = true;
      button.textContent = t("Loading…");
      try {
        await run(button);
      } catch {
        if (!signal.aborted) button.textContent = t("Try again");
      } finally {
        button.disabled = false;
      }
    });
    return button;
  }

  function partNode(part, id, item, signal) {
    const match = item.role && item.id === id && item.position === part.position;
    const tool = part.kind === "tool_use" || part.kind === "tool_result";
    const fold = tool || part.role === "system";
    const node = el(fold ? "details" : "section", "hist-part");
    if (match) node.classList.add("hist-hit");
    if (fold) node.open = !!match;
    const head = el(fold ? "summary" : "div", "hist-role", label(part));
    if (part.role === "user") node.classList.add("hist-user");
    if (part.tool) {
      const name = el("code");
      highlight(name, part.tool);
      head.append(name);
    }
    if (part.toolId) head.append(el("small", "", part.toolId));
    const text = el("div", "hist-text");
    text.dir = "auto";
    if (match && item.hit + needle.length > 2048 && part.more) {
      const excerpt = el("div", "hist-excerpt");
      highlight(excerpt, item.preview);
      node.append(head, excerpt);
    } else node.append(head);
    highlight(text, part.text);
    node.append(text);
    if (part.more) {
      let offset = Array.from(part.text).length;
      const more = moreButton(t("Load more"), signal, async (button) => {
        const chunk = await request({ action: "text", request: id, position: part.position, offset }, signal);
        highlight(text, chunk.text);
        offset += Array.from(chunk.text).length;
        if (chunk.more) button.textContent = t("Load more");
        else button.remove();
      });
      node.append(more);
    }
    return node;
  }

  function turnNode(turn, item, signal) {
    const article = el("article", "hist-turn");
    const meta = el("div", "hist-meta");
    const at = new Date(turn.started);
    const stamp = el("time", "", date(at));
    stamp.title = at.toLocaleString(intlLang());
    meta.append(el("strong", "", "#" + turn.id), stamp,
      el("span", "hist-model", [turn.agent, turn.provider, turn.model].filter(Boolean).join(" · ")));
    if (turn.partial || turn.status >= 400) {
      meta.append(el("span", "hist-partial", [turn.partial && t("Partial recording"), turn.status].filter(Boolean).join(" · ")));
    }
    const usage = el("details", "hist-usage");
    usage.append(el("summary", "", t("Input") + " " + number(turn.input) + " · " + t("Output") + " " + number(turn.output)));
    usage.append(el("div", "", [t("Cache read") + " " + number(turn.cacheRead), t("Cache write") + " " + number(turn.cacheWrite),
      t("Reasoning tokens") + " " + number(turn.reasoning), "HTTP " + turn.status].join(" · ")));
    const body = el("div", "hist-body");
    function draw(parts, full, continuing = false) {
      const group = document.createDocumentFragment();
      if (parts.earlier && !continuing) {
        group.append(moreButton(t("Earlier messages"), signal, async (button) => {
          const data = await request({ action: "parts", request: turn.id, position: parts.earlier, full }, signal);
          button.replaceWith(draw(data, full));
        }));
      }
      for (const part of parts.parts || []) group.append(partNode(part, turn.id, item, signal));
      if (parts.later) {
        group.append(moreButton(t("Load more"), signal, async (button) => {
          const data = await request({ action: "parts", request: turn.id, position: parts.later, full: true, forward: true }, signal);
          button.replaceWith(draw(data, true, true));
        }));
      }
      return group;
    }
    if (turn.folded) {
      let full = false;
      const context = moreButton(t("Show full context"), signal, async (button) => {
        const parts = full ? turn : await request({ action: "parts", request: turn.id, full: true }, signal);
        full = !full;
        body.replaceChildren(draw(parts, full));
        button.textContent = full ? t("Hide repeated context") : t("Show full context");
      });
      meta.append(context);
    }
    body.append(draw(turn, !turn.folded));
    if (!turn.parts?.length) body.append(el("p", "hist-empty", t("No new messages recorded.")));
    article.append(meta, body, usage);
    return article;
  }

  function back() {
    root.classList.remove("hist-open");
    selected?.focus({ preventScroll: true });
  }

  async function open(item, button) {
    reading?.abort();
    reading = new AbortController();
    const { signal } = reading;
    selected?.removeAttribute("aria-current");
    selected = button;
    button.setAttribute("aria-current", "true");
    root.classList.add("hist-open");
    reader.replaceChildren(el("div", "hist-note", t("Loading…")));
    const feed = el("div", "hist-feed");
    function append(page, direction) {
      const group = document.createDocumentFragment();
      if (direction !== "newer" && page.older) group.append(navigate("older", page.older));
      for (const turn of page.turns || []) {
        group.append(turnNode(turn, item, signal));
      }
      if (direction !== "older" && page.newer) group.append(navigate("newer", page.newer));
      if (direction === "older") feed.prepend(group);
      else feed.append(group);
    }
    function navigate(direction, id) {
      const older = direction === "older";
      const more = moreButton(older ? t("Older requests") : t("Newer requests"), signal, async (b) => {
        const page = await request({ action: "read", request: id, forward: !older }, signal);
        const height = feed.scrollHeight;
        b.remove();
        append(page, direction);
        if (older) feed.scrollTop = Math.max(0, feed.scrollHeight - height - feed.clientHeight * 0.75);
      });
      more.classList.add("hist-pager");
      return more;
    }
    try {
      const page = await request({ action: "read", request: item.id, focus: item.role ? item.position : undefined }, signal);
      const header = el("header", "hist-summary");
      const leave = ui.button(t("Back"), back, "text hist-back");
      const who = el("div", "hist-who");
      who.append(el("strong", "", page.caller), el("span", "", page.session || "#" + item.id));
      const stats = el("div", "hist-stats");
      stats.append(el("strong", "", number(page.input + page.output) + " " + t("tokens")),
        el("span", "", t("Requests") + " " + number(page.count) + " · " + t("Input") + " " + number(page.input) + " · " + t("Output") + " " + number(page.output)));
      header.append(leave, who, stats);
      append(page);
      reader.replaceChildren(header, feed);
      if (narrow()) leave.focus({ preventScroll: true });
      const focus = feed.querySelector(".hist-hit") || feed.querySelector(".hist-turn:last-of-type");
      if (focus) feed.scrollTop = focus.getBoundingClientRect().top - feed.getBoundingClientRect().top - 14;
    } catch {
      if (signal.aborted) return;
      failed(reader, () => open(item, button));
      reader.prepend(ui.button(t("Back"), back, "text hist-back"));
    }
  }

  function result(item) {
    const button = ui.button("", () => open(item, button), "hist-result");
    const line = el("div", "hist-line");
    const stamp = new Date(item.started);
    line.append(el("strong", "", item.role ? label(item) : (item.agent || item.caller)), el("time", "", date(stamp)));
    line.title = clock(stamp);
    const preview = el("div", "hist-preview");
    if (item.tool) highlight(preview, item.tool + " · ");
    highlight(preview, item.preview || "#" + item.id);
    button.append(line, preview, el("div", "hist-source", [item.caller, item.model].filter(Boolean).join(" · ")));
    list.append(button);
    if (!selected && !narrow()) open(item, button);
  }

  async function loadPage(cursor, signal) {
    feedback.textContent = needle ? t("Searching…") : t("Loading…");
    try {
      let count = 0, pages = 0;
      do {
        const page = await request({ action: "list", query: needle, scope, ...cursor }, signal);
        for (const item of page.items || []) result(item);
        count += page.items?.length || 0;
        pages++;
        cursor = { before: page.before, after: page.after };
      } while (cursor.before && count < 20 && pages < 12 && (needle || scope));
      feedback.replaceChildren();
      if (cursor.before) {
        feedback.append(ui.button(count ? t("Load more") : t("Search older messages"), () => loadPage(cursor, signal)));
      } else if (!list.children.length) {
        feedback.textContent = needle || scope ? t("No matching messages.") : t("No conversations recorded yet.");
      }
    } catch {
      if (!signal.aborted) failed(feedback, () => loadPage(cursor, signal));
    }
  }

  function restart(delay = 0) {
    listing?.abort();
    reading?.abort();
    clearTimeout(timer);
    needle = search.value.trim();
    listing = new AbortController();
    selected = null;
    list.replaceChildren();
    root.classList.remove("hist-open");
    reader.replaceChildren();
    feedback.textContent = t("Loading…");
    timer = setTimeout(() => loadPage({}, listing.signal), delay);
  }

  for (const [value, name] of [["", t("All")], ["user", t("Prompts")], ["assistant", t("Replies")], ["tool", t("Tools")]]) {
    const button = ui.button(name, () => {
      scope = value;
      for (const b of filters.children) b.setAttribute("aria-pressed", String(b === button));
      restart();
    }, "hist-filter");
    button.setAttribute("aria-pressed", String(scope === value));
    filters.append(button);
  }
  search.oninput = (event) => { if (!event.isComposing) restart(350); };
  search.oncompositionend = () => restart(350);
  form.onsubmit = (event) => { event.preventDefault(); restart(); };
  form.append(search, refresh);
  const scroller = el("div", "hist-scroll");
  scroller.append(list, feedback);
  rail.append(form, filters, scroller);
  root.append(rail, reader);
  main.replaceChildren(root);
  restart();
  const hide = () => { stop(); };
  const restore = (event) => { if (event.persisted) location.reload(); };
  window.addEventListener("pagehide", hide);
  window.addEventListener("pageshow", restore);
  return {
    close() {
      window.removeEventListener("pagehide", hide);
      window.removeEventListener("pageshow", restore);
      stop();
    },
  };
}
