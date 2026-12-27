// Exercise the embedded page, including the absence of a history tab on
// a shared admin login. Only synthetic text is sent to the browser.
const assert = require("node:assert/strict");
const fs = require("node:fs/promises");
const path = require("node:path");
const { test } = require("node:test");
const { chromium, webkit } = require("playwright");

const assets = path.resolve(__dirname, "../assets");
const turn = {
  id: 26, started: "2026-12-27T20:00:00Z", caller: "Desktop", agent: "Codex", model: "Example",
  provider: "Local", input: 87, output: 13, cacheRead: 5, cacheWrite: 0, reasoning: 3,
  status: 200, partial: true, folded: true, parts: [
    { position: 0, role: "user", kind: "text", text: "Check the backup from last night." },
    { position: 1, role: "assistant", kind: "tool_use", tool: "check", toolId: "call-1", text: '{"date":"yesterday"}' },
    { position: 2, role: "tool", kind: "tool_result", toolId: "call-1", text: "测试 %_ <img src=x>" },
    { position: 3, role: "assistant", kind: "text", text: "The backup passed verification." },
  ],
};

function fixture(lang, owner, calls) {
  const settings = { lang, theme: "light" };
  return async (route) => {
    const request = route.request();
    const url = new URL(request.url());
    const json = (data) => route.fulfill({ json: data });
    if (url.pathname === "/boot.js") return route.fulfill({ contentType: "text/javascript",
      body: "window.bootPrefs = " + JSON.stringify({ ...settings, web: true, gateway: true, trafficHistory: owner }) });
    if (url.pathname === "/api/state") return json({ agents: [], profiles: [], gatewayMode: true, settings });
    if (url.pathname === "/api/settings") return json(settings);
    if (url.pathname === "/api/plugins") return json({ plugins: [] });
    if (url.pathname === "/api/providers") return json({ providers: [], presets: [], excluded: [], gateway: { running: true, mine: true, calls: [] } });
    if (url.pathname === "/api/gateway/trace") return json({ routes: [] });
    if (url.pathname === "/api/traffic/history") {
      assert.equal(request.method(), "POST");
      assert.equal(url.search, "");
      const q = request.postDataJSON();
      calls.push(q);
      if (q.action === "list") {
        const { id, started, caller, agent, model } = turn;
        const item = { id, started, caller, agent, model, preview: turn.parts[0].text };
        if (q.query) Object.assign(item, turn.parts[2], { preview: turn.parts[2].text, hit: 1 });
        return json({ items: q.query === "missing" ? [] : [item] });
      }
      if (q.action === "parts") return json({ parts: [{ role: "system", text: "History context" }, ...turn.parts] });
      return json({ count: 1, input: 87, output: 13, caller: "Desktop", session: "sample-session", turns: [turn] });
    }
    if (url.pathname.startsWith("/api/")) return json({});
    const file = path.join(assets, url.pathname === "/" ? "index.html" : url.pathname);
    const contentType = { ".html": "text/html", ".js": "text/javascript", ".css": "text/css", ".svg": "image/svg+xml", ".png": "image/png" }[path.extname(file)];
    try { await route.fulfill({ body: await fs.readFile(file), contentType }); } catch { await route.fulfill({ status: 404, body: "" }); }
  };
}

for (const [name, engine] of Object.entries({ chromium, webkit })) {
  test(name + ": search and review personal conversations", async () => {
    const browser = await engine.launch();
    try {
      for (const lang of ["en", "zh", "zh-TW", "ja", "de", "ko"]) {
        const calls = [];
        const page = await browser.newPage({ viewport: { width: 1180, height: 760 } });
        await page.route("**/*", fixture(lang, true, calls));
        await page.goto("https://magpie.local/?view=conversations", { timeout: 60000 });
        await page.locator(".hist-turn").waitFor();
        assert.match(await page.locator(".hist-stats").innerText(), /100/);
        if (lang === "en") {
          await page.locator('#nav [data-view="providers"]').click();
          await page.locator(".hist").waitFor({ state: "detached" });
          await page.locator('#nav [data-view="conversations"]').click();
          await page.locator(".hist-turn").waitFor();
        }
        await page.locator(".hist-meta button").click();
        await page.locator("details.hist-part").first().locator("summary").click();
        await page.getByText("History context").waitFor();
        const query = page.locator(".hist-query");
        await query.fill("测试 %_");
        await query.press("Enter");
        await page.locator(".hist-hit[open] mark").waitFor();
        assert.ok(calls.some((q) => q.action === "read" && q.focus === 2));
        assert.equal(await page.locator(".hist-turn img").count(), 0);
        assert.equal(await page.locator(".hist-hit mark").textContent(), "测试 %_");
        assert.ok(!decodeURIComponent(page.url()).includes("测试"));
        assert.ok(!await page.evaluate(() => JSON.stringify(localStorage).includes("测试")));
        await page.setViewportSize({ width: 390, height: 740 });
        await page.locator(".hist-back").click();
        await page.locator(".hist-filter").last().click();
        await page.locator(".hist-result").first().click();
        await page.locator(".hist-hit").waitFor();
        assert.ok(calls.some((q) => q.query === "测试 %_" && q.scope === "tool"));
        for (const selector of [".hist", ".hist-reader", ".hist-feed"]) {
          assert.ok(await page.locator(selector).evaluate((n) => n.scrollWidth <= n.clientWidth + 1), lang + " " + selector);
        }
        await page.locator(".hist-back").click();
        await query.fill("missing");
        await query.press("Enter");
        await page.waitForFunction(() => !document.querySelector(".hist-result") && document.querySelector(".hist-note")?.textContent === t("No matching messages."));
        await page.close();
      }
      const page = await browser.newPage();
      const calls = [];
      await page.route("**/*", fixture("en", false, calls));
      await page.goto("https://magpie.local/?view=conversations", { timeout: 60000 });
      await page.locator("#view-providers").waitFor();
      assert.equal(await page.locator('[data-view="conversations"], #view-conversations').count(), 0);
      assert.deepEqual(calls, []);
    } finally { await browser.close(); }
  });
}
