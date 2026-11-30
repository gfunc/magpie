// Run with Node's test runner and Playwright on the module path; see README.md.
// The effort pin: every model's own effort is written at its highest
// level, in every agent magpie has taken over. Its switch is on the Agents
// page, in Kimi Code's opened row and no other's: it shows the setting as
// it is, says which rule is in force, and saves through the Settings
// page's own save, so nothing else changes. The Settings page was never
// opened. In English and Chinese, wide and narrow.
const assert = require("node:assert/strict");
const fs = require("node:fs/promises");
const path = require("node:path");
const { test } = require("node:test");
const { chromium, webkit } = require("playwright");

const assets = path.resolve(__dirname, "../assets");

function fixture(lang) {
  const settings = { lang, theme: "light" };
  const posts = [];
  const state = () => ({
    agents: [{
      id: "kimi", name: "Kimi Code", path: "/test/.kimi-code/config.toml", icon: "kimi", wired: true,
      fields: [{ key: "provider", label: "provider", value: "magpie", options: [{ value: "magpie", label: "magpie", icon: "magpie" }] }],
      models: { shown: 1, listed: 1, by: [{ name: "K3.1 Pro", icon: "kimi", n: 1 }], names: ["K3.1 Pro"] },
    }],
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
    const file = path.join(assets, url.pathname === "/" ? "index.html" : url.pathname);
    const contentType = { ".html": "text/html", ".js": "text/javascript", ".css": "text/css", ".svg": "image/svg+xml", ".png": "image/png" }[path.extname(file)];
    await route.fulfill({ body: await fs.readFile(file), contentType });
  }
  return { serve, posts, settings };
}

const W = {
  en: {
    say: "Every model's own effort is",
    off: "Each model keeps the effort it comes with, and the level you pick for an agent stands.",
    on: "magpie writes each model's own effort at that level's nearest it has, in every agent it has taken over.",
    highest: "its highest",
    xhigh: "xhigh",
  },
  zh: {
    say: "每个模型自身的思考力度固定为",
    off: "每个模型保留它自带的思考力度，你为代理选的档位照常生效。",
    on: "magpie 把它接管的每个代理里的每个模型，自身思考力度都写成离这个档位最近的那一档。",
    highest: "自己的最高档",
    xhigh: "很高",
  },
};
const row = '.row.agent[data-id="kimi"]';
const panel = `${row} .ag-exp`;
const line = `${panel} .ag-pin`;

for (const engine of (process.env.BROWSER ? [process.env.BROWSER] : ["chromium", "webkit"])) {
  for (const lang of ["en", "zh"]) {
    for (const width of [1100, 640]) {
      test(`${engine} ${lang} ${width}px: the Agents page's switch pins every model's effort`, async (t) => {
        const w = W[lang];
        const browser = await (engine === "webkit" ? webkit.launch() : chromium.launch({ channel: "chromium" }));
        const page = await browser.newPage({ viewport: { width, height: 700 } });
        page.setDefaultTimeout(5000);
        page.setDefaultNavigationTimeout(60000);
        const errors = [];
        page.on("pageerror", (e) => errors.push(e.message));
        const fx = fixture(lang);
        await page.route("**/*", fx.serve);
        t.after(() => browser.close());
        await page.goto("http://magpie.test/");
        // closed, the row has no pin: it is drawn in the opened row alone
        assert.equal(await page.locator(".ag-pin").count(), 0);
        await page.locator(row).waitFor();
        await page.locator(`${row} .ag-link`).click();
        await page.locator(panel).waitFor();
        const sw = page.locator(`${line} .lib-switch`);
        await sw.waitFor();
        // the line is in Kimi Code's opened row, nowhere else, and says
        // what the switch is for
        assert.equal(await page.locator(`${line} .ag-pin-say`).textContent(), w.say);
        assert.equal(await page.locator(".ag-pin").count(), 1);
        assert.equal(await page.locator(`${panel} .ag-pin`).count(), 1);
        const box = await page.locator(line).boundingBox();
        assert.ok(box.width <= width && box.height > 0, JSON.stringify(box));
        // the setting is off, and the hint says which rule is in force
        assert.equal(await sw.getAttribute("aria-checked"), "false", "on before it was switched");
        assert.equal(await page.locator(`${line} .ag-hint`).textContent(), w.off);
        const was = { ...fx.settings };

        const y = await page.evaluate(() => scrollY);
        await sw.click();
        await page.waitForFunction((sel) => document.querySelector(sel)?.getAttribute("aria-checked") === "true", `${line} .lib-switch`);
        // the save carries the pin, and nothing else changed
        assert.equal(fx.posts.length, 1);
        assert.equal(fx.posts[0].effortPin, "highest");
        for (const [k, v] of Object.entries(was)) assert.equal(fx.posts[0][k], v, `${k} changed`);
        // and the hint says the other rule now; the level beside the switch
        // is the model's own strongest until another is picked
        assert.equal(await page.locator(`${line} .ag-hint`).textContent(), w.on);
        assert.equal(await page.locator(`${line} .ag-pin-level .v`).textContent(), w.highest);

        // off again, by its words
        await page.locator(`${line} .ag-pin-say`).click();
        await page.waitForFunction((sel) => document.querySelector(sel)?.getAttribute("aria-checked") === "false", `${line} .lib-switch`);
        assert.equal(fx.posts.length, 2);
        assert.equal(fx.posts[1].effortPin, "");
        assert.equal(await page.locator(`${line} .ag-hint`).textContent(), w.off);

        assert.equal(await page.evaluate(() => scrollY), y, "a click scrolled the page");
        assert.equal(await page.locator("select").count(), 0, "a native select");
        // the Settings page was never opened
        assert.equal(await page.locator("#view-settings").isVisible(), false, "Settings was opened");
        assert.deepEqual(errors, []);
      });
    }
  }
}

// The level beside the pin's switch: a pick there is saved as the pin's own
// level, in every agent magpie has taken over, and turns the pin on when it
// was off. The picker is a list whose words are the page's language. The save
// changes nothing else.
for (const engine of (process.env.BROWSER ? [process.env.BROWSER] : ["chromium", "webkit"])) {
  for (const lang of ["en", "zh"]) {
    test(`${engine} ${lang}: the pin's level is picked beside its switch`, async (t) => {
      const w = W[lang];
      const browser = await (engine === "webkit" ? webkit.launch() : chromium.launch({ channel: "chromium" }));
      const page = await browser.newPage({ viewport: { width: 1100, height: 700 } });
      page.setDefaultTimeout(5000);
      page.setDefaultNavigationTimeout(60000);
      const errors = [];
      page.on("pageerror", (e) => errors.push(e.message));
      const fx = fixture(lang);
      await page.route("**/*", fx.serve);
      t.after(() => browser.close());
      await page.goto("http://magpie.test/");
      await page.locator(row).waitFor();
      await page.locator(`${row} .ag-link`).click();
      await page.locator(panel).waitFor();
      const sw = page.locator(`${line} .lib-switch`);
      const btn = page.locator(`${line} .ag-pin-level`);
      await btn.waitFor();
      const was = { ...fx.settings };

      // the pin off: a level picked turns it on, and the save carries the
      // pin alone. The button sits in the switch's own label, so opening it
      // must not toggle the switch: no save before a level is chosen
      assert.equal(await sw.getAttribute("aria-checked"), "false");
      await btn.click();
      await page.locator("#pop:not([hidden])").waitFor();
      assert.equal(await sw.getAttribute("aria-checked"), "false", "opening the level picker toggled the switch");
      assert.equal(fx.posts.length, 0, "opening the level picker saved something");
      await page.locator("#pop:not([hidden]) #list li", { hasText: w.xhigh }).first().click();
      await page.locator(`${line} .lib-switch[aria-checked="true"]`).waitFor();
      assert.equal(fx.posts.length, 1);
      assert.equal(fx.posts[0].effortPin, "xhigh", "the pick was not saved as the pin's level");
      for (const [k, v] of Object.entries(was)) assert.equal(fx.posts[0][k], v, `${k} changed`);
      await page.locator(`${line} .ag-pin-level .v`, { hasText: w.xhigh }).waitFor();
      assert.equal(await page.locator(`${line} .ag-hint`).textContent(), w.on);

      // another level, with the pin on: saved as it is, and the pin stays on
      await page.keyboard.press("Escape");
      await page.locator("#pop").waitFor({ state: "hidden" });
      await btn.click();
      await page.locator("#pop:not([hidden]) #list li", { hasText: w.highest }).first().click();
      await page.locator(`${line} .ag-pin-level .v`, { hasText: w.highest }).waitFor();
      assert.equal(fx.posts.length, 2);
      assert.equal(fx.posts[1].effortPin, "highest");
      assert.equal(await sw.getAttribute("aria-checked"), "true");

      assert.deepEqual(errors, []);
    });
  }
}
