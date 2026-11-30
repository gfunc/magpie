// Run with Node's test runner and Playwright on the module path; see README.md.
// The subagent level: the thinking level Kimi Code's subagents run at,
// whatever the level picked for the lead. Kimi Code's
// [secondary_model].default_effort is one value for the whole pool and it
// refuses a value a model of the pool can't take, so a pool of mixed models
// stops at the level they share. This level is written into each pool
// model's own table instead. The line sits in Kimi Code's opened row under
// the effort pin's, in no other agent's row, and saves through the Settings
// page's own save. In English and Chinese, wide and narrow.
const assert = require("node:assert/strict");
const path = require("node:path");
const { test } = require("node:test");
const { chromium, webkit } = require("playwright");

const row = '.row.agent[data-id="kimi"]';
const panel = `${row} .ag-exp`;
const line = `${panel} .ag-sublevel`;
const pin = `${panel} .ag-pin`;
const levels = ["minimal", "low", "medium", "high", "xhigh", "max", "ultra"];

function fixture(lang, agents) {
  const settings = { lang, theme: "light" };
  const posts = [];
  const state = () => ({
    agents: agents.map((id) => ({
      id, name: id === "kimi" ? "Kimi Code" : "Codex", path: "/test/config", icon: id === "kimi" ? "kimi" : "codex-color", wired: true,
      fields: [{ key: "provider", label: "provider", value: "magpie", options: [{ value: "magpie", label: "magpie", icon: "magpie" }] }],
      models: { shown: 1, listed: 1, by: [{ name: "M", icon: "magpie", n: 1 }], names: ["M"] },
    })),
    profiles: [], settings,
  });
  async function serve(route) {
    const req = route.request(), url = new URL(req.url());
    const json = (data) => route.fulfill({ json: data });
    if (url.pathname === "/boot.js") return route.fulfill({ contentType: "text/javascript", body: `window.bootPrefs = {lang:"${lang}",theme:"light",web:true};` });
    if (url.pathname === "/wails/runtime.js") return route.fulfill({ contentType: "text/javascript", body: "export const Window = {};" });
    if (url.pathname === "/api/state") return json(state());
    if (url.pathname === "/api/settings") {
      if (req.method() === "POST") {
        const body = req.postDataJSON();
        posts.push(body);
        Object.assign(settings, body);
      }
      return json({ ...settings });
    }
    if (url.pathname === "/api/usage/quotas") return json([]);
    if (url.pathname === "/api/groups") return json({ groups: [] });
    if (url.pathname === "/api/agents/cli") return json({ agents: {}, pending: false });
    if (url.pathname === "/api/providers") return json({ providers: [], gateway: { running: true } });
    if (url.pathname === "/api/plugins") return json({ plugins: [] });
    if (url.pathname.startsWith("/api/")) return json({});
    const file = path.join(__dirname, "../assets", url.pathname === "/" ? "index.html" : url.pathname);
    const contentType = { ".html": "text/html", ".js": "text/javascript", ".css": "text/css", ".svg": "image/svg+xml", ".png": "image/png" }[path.extname(file)];
    try {
      await route.fulfill({ body: await require("node:fs/promises").readFile(file), contentType });
    } catch { route.fulfill({ status: 404, body: "" }); }
  }
  return { serve, posts, settings };
}

const W = {
  en: {
    say: "Kimi Code's subagents think at",
    off: "Its subagents think at the level picked for it, brought down to the level every model it may run on takes.",
    on: "Each model its subagents may run on is written at that level's nearest it has, at or above it, in Kimi Code's own file. The lead's pick stands.",
  },
  zh: {
    say: "Kimi Code 的子代理思考力度为",
    off: "子代理按为主会话选的档位思考，并下调到它可运行的每个模型都支持的档位。",
    on: "子代理可运行的每个模型，在 Kimi Code 自己的配置里都写成它支持的不低于这一档的最近档位。主会话选的档位不变。",
  },
};

for (const engine of (process.env.BROWSER ? [process.env.BROWSER] : ["chromium", "webkit"])) {
  for (const lang of ["en", "zh"]) {
    for (const width of [1100, 640]) {
      test(`${engine} ${lang} ${width}px: the subagent level, in Kimi Code's opened row under the effort pin`, async (t) => {
        const w = W[lang];
        const browser = await (engine === "webkit" ? webkit.launch() : chromium.launch({ channel: "chromium" }));
        const page = await browser.newPage({ viewport: { width, height: 700 } });
        page.setDefaultTimeout(5000);
        page.setDefaultNavigationTimeout(60000);
        const errors = [];
        page.on("pageerror", (e) => errors.push(e.message));
        const fx = fixture(lang, ["kimi", "codex"]);
        await page.route("**/*", fx.serve);
        t.after(() => browser.close());
        await page.goto("http://magpie.test/");
        // closed, no row has the line: it is drawn in Kimi Code's opened row
        assert.equal(await page.locator(".ag-sublevel").count(), 0);
        await page.locator(row).waitFor();
        await page.locator(`${row} .ag-link`).click();
        await page.locator(panel).waitFor();
        const sw = page.locator(`${line} .lib-switch`);
        await sw.waitFor();
        const pinBox = await page.locator(pin).boundingBox();
        const box = await page.locator(line).boundingBox();
        assert.ok(box.width <= width && box.height > 0, JSON.stringify(box));
        assert.ok(box.y > pinBox.y, "the subagent level sits under the pin");
        // in Kimi Code's opened row alone
        assert.equal(await page.locator(".ag-sublevel").count(), 1);
        assert.equal(await page.locator(`${panel} .ag-sublevel`).count(), 1);
        assert.equal(await page.locator(`${line} .ag-sublevel-say`).textContent(), w.say);
        assert.equal(await sw.getAttribute("aria-checked"), "false");
        assert.equal(await page.locator(`${line} .ag-hint`).textContent(), w.off);
        const was = { ...fx.settings };

        // by its words, not the switch
        await page.locator(`${line} .ag-sublevel-say`).click();
        await page.waitForFunction((sel) => document.querySelector(sel)?.getAttribute("aria-checked") === "true", `${line} .lib-switch`);
        assert.equal(fx.posts.length, 1);
        assert.equal(fx.posts[0].subagentLevel, "xhigh");
        for (const [k, v] of Object.entries(was)) assert.equal(fx.posts[0][k], v, `${k} changed`);
        assert.equal(await page.locator(`${line} .ag-hint`).textContent(), w.on);

        // a list, in the page's words
        const btn = page.locator(`${line} .ag-sublevel-level`);
        assert.equal(await btn.locator(".v").textContent(), lang === "en" ? "xhigh" : "很高");
        await btn.click();
        await page.locator("#pop:not([hidden]) #list li").first().waitFor();
        const items = await page.locator("#pop #list li").allTextContents();
        assert.equal(items.length, levels.length, JSON.stringify(items));
        await page.locator("#pop #list li", { hasText: lang === "en" ? "max" : "最高" }).first().click();
        await page.waitForFunction((sel) => document.querySelector(sel)?.textContent !== (document.documentElement.lang === "en" ? "xhigh" : "很高"), `${line} .ag-sublevel-level .v`);
        assert.equal(fx.posts.at(-1).subagentLevel, "max");
        for (const [k, v] of Object.entries(was)) assert.equal(fx.posts.at(-1)[k], v, `${k} changed`);
        assert.ok((await page.locator(`${line} .lib-switch`).getAttribute("aria-checked")) === "true", "a level picked turned it off");

        await page.locator(`${line} .ag-sublevel-say`).click();
        await page.waitForFunction((sel) => document.querySelector(sel)?.getAttribute("aria-checked") === "false", `${line} .lib-switch`);
        assert.equal(fx.posts.at(-1).subagentLevel, "");
        assert.equal(await page.locator(`${line} .ag-hint`).textContent(), w.off);

        assert.equal(await page.locator("select").count(), 0, "a native select");
        assert.equal(await page.locator("#view-settings").isVisible(), false, "Settings was opened");
        assert.deepEqual(errors, []);
      });
    }
  }
}

// Where Kimi Code is not, there is no such line: the setting is Kimi
// Code's, and Codex's or Claude Code's subagents have no pool of their own.
// Nor is the effort pin's: both lines live in Kimi Code's opened row alone,
// so another agent's row shows neither, closed or opened.
for (const engine of (process.env.BROWSER ? [process.env.BROWSER] : ["chromium"])) {
  test(`${engine}: no pin and no subagent level without Kimi Code`, async (t) => {
    const browser = await chromium.launch({ channel: "chromium" });
    const page = await browser.newPage({ viewport: { width: 1100, height: 700 } });
    page.setDefaultTimeout(5000);
    page.setDefaultNavigationTimeout(60000);
    const errors = [];
    page.on("pageerror", (e) => errors.push(e.message));
    const fx = fixture("en", ["codex"]);
    await page.route("**/*", fx.serve);
    t.after(() => browser.close());
    await page.goto("http://magpie.test/");
    const codex = '.row.agent[data-id="codex"]';
    await page.locator(codex).waitFor();
    // with every row closed, neither line is anywhere in the document
    assert.equal(await page.locator(".ag-pin").count(), 0, "an effort pin above the list");
    assert.equal(await page.locator(".ag-sublevel").count(), 0, "a subagent level for an agent that has none");
    // and Codex's opened row shows neither
    await page.locator(`${codex} .ag-link`).click();
    await page.locator(`${codex} .ag-exp`).waitFor();
    await page.locator(`${codex} .ag-exp .ag-k`).first().waitFor();
    assert.equal(await page.locator(".ag-pin").count(), 0, "an effort pin in Codex's opened row");
    assert.equal(await page.locator(".ag-sublevel").count(), 0, "a subagent level in Codex's opened row");
    assert.deepEqual(errors, []);
  });
}
