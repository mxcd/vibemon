// Browser check of the dashboard against the showcase fixture (TestWebE2EServer); run it through
// `just web-e2e`, which starts that server. Uses a Playwright that is already installed somewhere
// (PLAYWRIGHT_DIR, a node_modules/playwright directory), so nothing JS enters this repo.
//
//   bun hack/web-e2e.ts <server url> [screenshot dir]

import { existsSync, mkdirSync, readdirSync } from "node:fs";
import { join } from "node:path";

const [base, shots] = process.argv.slice(2);
if (!base) throw new Error("usage: bun hack/web-e2e.ts <server url> [screenshot dir]");
const pwDir = process.env.PLAYWRIGHT_DIR ?? "";
const { chromium } = await import(join(pwDir, "index.js"));

// The headless shell Playwright installed last, when the one this Playwright version wants is not
// there: the cache holds whichever revisions other projects pulled.
function headlessShell(): string | undefined {
  if (process.env.PLAYWRIGHT_CHROMIUM) return process.env.PLAYWRIGHT_CHROMIUM;
  const cache = process.env.PLAYWRIGHT_BROWSERS_PATH ?? join(process.env.HOME ?? "", "Library/Caches/ms-playwright");
  if (!existsSync(cache)) return undefined;
  const revs = readdirSync(cache).filter((d) => d.startsWith("chromium_headless_shell-")).sort(
    (a, b) => Number(b.split("-")[1]) - Number(a.split("-")[1]),
  );
  for (const rev of revs) {
    for (const sub of readdirSync(join(cache, rev))) {
      const exe = join(cache, rev, sub, "chrome-headless-shell");
      if (existsSync(exe)) return exe;
    }
  }
  return undefined;
}

let failures = 0;
function check(ok: boolean, what: string) {
  console.log(`${ok ? "ok  " : "FAIL"} ${what}`);
  if (!ok) failures++;
}
const post = (path: string) => fetch(base + path, { method: "POST" });

const browser = await chromium.launch({ executablePath: headlessShell() });
try {
  const page = await browser.newPage({ viewport: { width: 1440, height: 900 }, deviceScaleFactor: 2 });
  const errors: string[] = [];
  page.on("pageerror", (e: Error) => errors.push(e.message));
  let navigations = 0;
  page.on("framenavigated", (f: unknown) => {
    if (f === page.mainFrame()) navigations++;
  });
  await page.goto(base);
  await page.waitForSelector("#conn[data-state=live]", { timeout: 5000 });
  check(true, "the stream connects and the page says live");
  await page.evaluate(() => ((window as any).__e2e = "same document"));

  // 1. The range switch: charts change in place, the pressed button follows, focus stays.
  const pointsOf = () => page.$$eval("#charts polyline", (ls: Element[]) => ls.map((l) => l.getAttribute("points")).join("|"));
  const ticksOf = () => page.$$eval("#charts .chart:first-of-type svg text", (ts: Element[]) => ts.map((t) => t.textContent).join(" "));
  const before = await pointsOf();
  await page.click("#range-7d");
  await page.waitForFunction(() => (document.querySelector("#charts") as HTMLElement)?.dataset.range === "7d", null, { timeout: 5000 });
  check((await pointsOf()) !== before, "switching to 7d redraws the charts");
  check(/\d\d\.\d\d\./.test(await ticksOf()), "7d ticks are German day labels (dd.MM.)");
  check((await page.getAttribute("#range-7d", "aria-pressed")) === "true", "7d is marked pressed");
  check((await page.$$eval("#charts [aria-pressed=true]", (b: Element[]) => b.length)) === 1, "one range is pressed");
  await page.focus("#range-1h");
  await page.keyboard.press("Enter");
  await page.waitForFunction(() => (document.querySelector("#charts") as HTMLElement)?.dataset.range === "1h", null, { timeout: 5000 });
  check((await page.evaluate(() => document.activeElement?.id)) === "range-1h", "the keyboard switches the range and keeps focus on the button");
  await page.click("#range-24h");
  await page.waitForFunction(() => (document.querySelector("#charts") as HTMLElement)?.dataset.range === "24h", null, { timeout: 5000 });
  check(navigations === 1 && (await page.evaluate(() => (window as any).__e2e)) === "same document", "no navigation, no reload");

  // 2. A pushed update with a menu open: one row changes, the table and the menu stay.
  await page.click("summary:text('Columns')");
  await page.evaluate(() => ((document.querySelector("#accounts table") as HTMLElement).dataset.e2e = "kept"));
  const rowB = await page.$eval("#accounts tr:has(td.email:text-matches('b@x.io'))", (r: Element) => r.id);
  const weeklyB = await page.$eval(`#${rowB}`, (r: Element) => r.textContent);
  await post("/e2e/bump");
  await page.waitForFunction(
    ([id, old]: string[]) => document.getElementById(id)?.textContent !== old,
    [rowB, weeklyB],
    { timeout: 5000 },
  );
  check(true, "a pushed poll changes b's row");
  check(await page.$eval("details:has(summary:text('Columns'))", (d: Element) => (d as HTMLDetailsElement).open), "the open Columns menu stays open");
  check((await page.$eval("#accounts table", (t: Element) => (t as HTMLElement).dataset.e2e)) === "kept", "only the row was swapped, not the table");
  await page.keyboard.press("Escape");
  check(!(await page.$eval("details:has(summary:text('Columns'))", (d: Element) => (d as HTMLDetailsElement).open)), "Escape closes the menu");

  // 3. A request on a session: in flight while it runs, idle with its status after.
  await post("/e2e/begin");
  await page.waitForSelector("#sessions tr:has(.mono:text('3f2a9c1d')) .flying", { timeout: 5000 });
  check(true, "a session shows in flight while its request runs");
  check(!(await page.content()).includes("3f2a9c1d-6e0b"), "no more than 8 characters of a session id reach the page");
  if (shots) {
    mkdirSync(shots, { recursive: true });
    await (await page.$("#sessions"))!.screenshot({ path: join(shots, "sessions-mid-request.png") });
  }
  await post("/e2e/end");
  await page.waitForSelector("#sessions tr:has(.mono:text('3f2a9c1d')) .status.ok", { timeout: 5000 });
  check(true, "the session goes idle with its status");

  // 4. The value under the pointer.
  const svg = (await page.$("#charts .chart svg"))!;
  await svg.scrollIntoViewIfNeeded();
  const box = (await svg.boundingBox())!;
  await page.mouse.move(box.x + box.width * 0.6, box.y + box.height * 0.5);
  const tip = await page.$eval(".chart .tip", (t: Element) => ((t as HTMLElement).hidden ? "" : t.textContent ?? ""));
  check(/^\d+% · (\d\d:\d\d|\d\d\.\d\d\.\d{4} \d\d:\d\d)$/.test(tip), `the pointer shows value and time (${tip})`);
  await page.mouse.move(0, 0);
  await page.evaluate(() => window.scrollTo(0, 0));

  // 5. Countdowns tick between pushes.
  const cd = await page.$eval("time[data-until]", (t: Element) => t.textContent);
  check(/^(\d+m|\d+h\d\dm|\d+d\d\dh|now)$/.test(cd ?? ""), `countdowns read like the server's (${cd})`);
  check(errors.length === 0, `no script errors${errors.length ? ": " + errors.join("; ") : ""}`);

  // 6. A phone: nothing wider than the screen but the tables, which scroll inside their cards.
  const phone = await browser.newPage({ viewport: { width: 390, height: 844 }, deviceScaleFactor: 2 });
  await phone.goto(base);
  await phone.waitForSelector("#conn[data-state=live]", { timeout: 5000 });
  const width = await phone.evaluate(() => document.documentElement.scrollWidth);
  check(width <= 390, `the page fits 390 px (${width})`);

  if (shots) {
    await page.screenshot({ path: join(shots, "after-1440x900.png"), fullPage: true });
    await (await page.$("#charts .row"))!.screenshot({ path: join(shots, "reserve-1440.png") });
    await phone.screenshot({ path: join(shots, "after-390x844.png"), fullPage: true });
    await phone.close();
    console.log(`screenshots in ${shots}`);
  }
} finally {
  await browser.close();
  await post("/e2e/stop").catch(() => {});
}
if (failures) {
  console.log(`${failures} check(s) failed`);
  process.exit(1);
}
console.log("web-e2e: all checks passed");
