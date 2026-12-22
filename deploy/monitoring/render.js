// Opens the dashboard in a real browser and fails if a panel is missing, has
// an error or says "No data". Queries can be right while a panel is still
// wrong (bad unit, bad option), and only rendering shows that.
//   node render.js SCREENSHOT.png        needs playwright-core and Chrome
const { chromium } = require("playwright-core");
const want = require("./grafana/dashboards/doppel.json").panels.map(p => p.title);

(async () => {
  const browser = await chromium.launch({ channel: "chrome" });
  const page = await browser.newPage({ viewport: { width: 1500, height: 1700 } }); // tall: panels load when visible
  await page.goto("http://127.0.0.1:3000/d/doppel/doppel?from=now-5m&to=now&kiosk");
  let problems, panels;
  for (let i = 0; i < 30; i++) {
    await page.waitForTimeout(2000);
    panels = await page.$$eval("section[data-testid^='data-testid Panel header']", els => els.map(e => ({
      title: e.dataset.testid.replace("data-testid Panel header ", ""),
      text: e.innerText.replace(/\s+/g, " ").trim(),
      drawn: !!e.querySelector("canvas") || /\d/.test(e.innerText),
      error: !!e.querySelector("[data-testid='data-testid Panel status error']"),
    })));
    problems = want.filter(t => !panels.some(p => p.title === t)).map(t => "missing: " + t)
      .concat(panels.filter(p => p.error || !p.drawn || /No data/.test(p.text)).map(p => "broken or empty: " + p.title));
    if (!problems.length) break;
  }
  await page.screenshot({ path: process.argv[2] });
  for (const p of panels) console.log("panel:", p.text);
  await browser.close();
  if (problems.length) { console.log(problems.join("\n")); process.exit(1); }
  console.log("ok: every panel is drawn");
})();
