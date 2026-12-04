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
  if (shots) mkdirSync(shots, { recursive: true });

  // 0. The crew on a's row: one mascot per live session, in the pose of its state, resting ones only
  // counted, and a text alternative that says all of it.
  const crewA = "#accounts tr:has(td.email:has-text('a@x.io')) a.crew";
  const states = await page.$$eval(`${crewA} .mascot`, (ms: Element[]) => ms.map((m) => m.className.replace("mascot ", "")).join(" "));
  check(states.split(" ").sort().join(" ") === "awake idle working", `a's crew draws one working, one awake, one idle (${states})`);
  const label = await page.getAttribute(crewA, "aria-label");
  check(label === "3 sessions, 1 working, 1 awake, 1 idle, 2 resting, still pinned here", `a's crew says what it shows (${label})`);
  check(/^\d\d:\d\d$/.test((await page.getAttribute(`${crewA} .mascot.idle`, "title"))!.split("last seen ")[1]), "a mascot's title has the last seen time as HH:mm");
  check((await page.$$("#accounts tr:has(td.email:has-text('b@x.io')) .mascot.idle")).length === 1, "b's idle session sits on b's row");
  check((await page.$$("#accounts tr:has(td.email:has-text('c@x.io')) .mascot.working")).length === 1, "the Codex proxy's sticky account shows one working mascot");
  const hop = await page.$eval(`${crewA} .mascot.working svg`, (s: Element) => getComputedStyle(s).animationName);
  check(hop === "hop", `a working mascot hops (${hop})`);
  await page.emulateMedia({ reducedMotion: "reduce" });
  const still = await page.$eval(`${crewA} .mascot.working svg`, (s: Element) => getComputedStyle(s).animationName);
  check(still === "none", `reduced motion stops the hop, the pose stays (${still})`);
  const ring = await page.$eval(`${crewA} .mascot.working`, (m: Element) => getComputedStyle(m).boxShadow);
  const plain = await page.$eval(`${crewA} .mascot.awake`, (m: Element) => getComputedStyle(m).boxShadow);
  check(ring !== "none" && plain === "none", "a working mascot sits in a ring, an awake one does not");
  const size = await page.$eval(`${crewA} .mascot svg`, (s: Element) => s.getBoundingClientRect().width);
  check(size === 30, `mascots are drawn 30 px wide, 3 px per sprite pixel (${size})`);
  await page.emulateMedia({ reducedMotion: "no-preference" });

  // 0b. Rows of one height: a crew in one row, one mascot, an empty spot, a Codex row; and the
  // rundown names every account in full, grouped by kind like the table.
  const heights = await page.evaluate(() => {
    const h: Record<string, number> = {};
    for (const tr of document.querySelectorAll("#accounts tbody tr:not(.group)")) {
      const email = tr.querySelector("td.email .acct")?.textContent?.replace(/^\d+/, "").replace("active", "").trim() ?? "";
      const kind = tr.closest("tbody")!.querySelectorAll("tr.group").length && [...tr.parentElement!.children].slice(0, [...tr.parentElement!.children].indexOf(tr)).reverse().find((r) => r.classList.contains("group"))?.textContent?.trim();
      h[`${kind}/${email}`] = Math.round(tr.getBoundingClientRect().height);
    }
    return h;
  });
  const oneRow = ["Claude/a@x.io", "Claude/b@x.io", "Claude/pat.longname-example@first.example", "Claude/c@x.io", "Codex · ChatGPT/c@x.io"].map((k) => heights[k]);
  check(oneRow.every((v) => v !== undefined && Math.abs(v - oneRow[0]) <= 1), `rows with one crew row, one mascot, an empty spot or a Codex mascot share one height (${JSON.stringify(heights)})`);
  const labels = await page.$$eval("#charts .who", (ws: Element[]) => ws.map((w) => ({ text: w.textContent!.trim(), cut: w.scrollWidth > w.clientWidth + 1 })));
  check(labels.some((l) => l.text === "pat.longname-example@first.example") && labels.some((l) => l.text === "pat.longname-example@second.example") && labels.every((l) => !l.cut),
    `the rundown names each account in full (${labels.map((l) => l.text + (l.cut ? " CUT" : "")).join(", ")})`);
  const groups = await page.$$eval("#charts .kind", (hs: Element[]) => hs.map((h) => h.textContent!.trim()).join(" | "));
  check(groups === "Claude | Codex · ChatGPT", `the rundown is grouped by kind like the table (${groups})`);

  // 1. The range switch: charts change in place, the pressed button follows, focus stays.
  const pointsOf = () => page.$$eval("#charts polyline:not(.budget)", (ls: Element[]) => ls.map((l) => l.getAttribute("points")).join("|"));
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
  const dimmed = () => page.$eval("#charts", (c: Element) => c.classList.contains("pending"));
  await page.click("#range-24h");
  await page.waitForTimeout(400);
  check(!(await dimmed()), "a click on the pressed range dims nothing");
  await page.route("**/range", (r: any) => r.fulfill({ status: 500, body: "refused" }));
  await page.click("#range-3d");
  await page.waitForFunction(
    () => document.getElementById("range-24h")?.getAttribute("aria-pressed") === "true" && !document.getElementById("charts")!.classList.contains("pending"),
    null,
    { timeout: 5000 },
  );
  check(true, "a refused range switch puts the pressed range back and undims the charts");
  await page.unroute("**/range");

  // 1b. Two tabs: a box ticked in one reaches the other's menu, and the other's next tick keeps it.
  const tab2 = await browser.newPage({ viewport: { width: 1440, height: 900 } });
  await tab2.goto(base);
  await tab2.waitForSelector("#conn[data-state=live]", { timeout: 5000 });
  await page.click("#menu-columns-summary");
  await page.click("#pick-col-plan");
  await tab2.waitForFunction(() => !(document.getElementById("pick-col-plan") as HTMLInputElement).checked, null, { timeout: 5000 });
  check(true, "a column hidden in one tab is unticked in the other");
  await tab2.click("#menu-columns-summary");
  await tab2.click("#pick-col-org");
  await page.waitForFunction(() => Array.from(document.querySelectorAll("#accounts th"), (th) => th.textContent).includes("Org"), null, { timeout: 5000 });
  const heads = await page.$$eval("#accounts th", (ths: Element[]) => ths.map((th) => th.textContent).join(","));
  check(heads.includes("Org") && !heads.includes("Plan"), `the second tab's tick keeps the first tab's choice (${heads})`);
  await tab2.click("#pick-col-org");
  await tab2.click("#pick-col-plan");
  await page.waitForFunction(() => Array.from(document.querySelectorAll("#accounts th"), (th) => th.textContent).join(",").startsWith("Account,Plan,"), null, { timeout: 5000 });
  await tab2.close();
  await page.keyboard.press("Escape");

  // 2. A pushed update with a menu open: one row changes, the table and the menu stay.
  await page.click("summary:text('Columns')");
  await page.evaluate(() => ((document.querySelector("#accounts table") as HTMLElement).dataset.e2e = "kept"));
  const rowB = await page.$eval("#accounts tr:has(td.email:has-text('b@x.io'))", (r: Element) => r.id);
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

  // 3. A request on a session: its mascot works while the request runs and is awake after it; the
  // crew opens the detail, which stays open through the pushes.
  check(!(await page.$eval("#sessions-detail", (d: Element) => (d as HTMLDetailsElement).open)), "the session detail starts collapsed");
  await page.focus(crewA);
  const crewId = await page.$eval(crewA, (a: Element) => a.id);
  await post("/e2e/begin");
  await page.waitForSelector(`${crewA} .mascot.working[title^='3f2a9c1d']`, { timeout: 5000 });
  check((await page.evaluate(() => document.activeElement?.id)) === crewId, "focus on a crew survives its row being replaced");
  check((await page.getAttribute(crewA, "aria-label"))!.startsWith("3 sessions, 2 working"), "a request in flight puts its mascot to work");
  await page.click(crewA);
  await page.waitForSelector("#sessions-detail[open] tr:has(.mono:text('3f2a9c1d')) .flying", { timeout: 5000 });
  check(true, "the crew opens the detail with the session in flight");
  check(!(await page.content()).includes("3f2a9c1d-6e0b"), "no more than 8 characters of a session id reach the page");
  if (shots) await (await page.$("#sessions"))!.screenshot({ path: join(shots, "sessions-mid-request.png") });
  await page.focus("#sessions-summary");
  await post("/e2e/end");
  await page.waitForSelector(`${crewA} .mascot.awake[title^='3f2a9c1d']`, { timeout: 5000 });
  check((await page.evaluate(() => document.activeElement?.id)) === "sessions-summary", "focus on the detail's toggle survives the pushed section");
  check(true, "the finished request leaves its mascot awake, not working");
  await page.waitForSelector("#sessions-detail[open] tr:has(.mono:text('3f2a9c1d')) .status.ok", { timeout: 5000 });
  check(true, "the detail stays open through the push and shows the status");
  const lowContrast = await page.evaluate(() => {
    const lum = (c: string) => {
      const [r, g, b] = c.match(/[\d.]+/g)!.slice(0, 3).map((v) => {
        const x = Number(v) / 255;
        return x <= 0.03928 ? x / 12.92 : ((x + 0.055) / 1.055) ** 2.4;
      });
      return 0.2126 * r + 0.7152 * g + 0.0722 * b;
    };
    const bgOf = (el: Element | null): string => {
      for (; el; el = el.parentElement) {
        const b = getComputedStyle(el).backgroundColor;
        if (b !== "transparent" && !/rgba\(.*,\s*0\)$/.test(b)) return b;
      }
      return "rgb(255, 255, 255)";
    };
    const out: string[] = [];
    for (const el of document.querySelectorAll(".sessions .flight, .sessions .status, td.email .tag, .badge, .crew .count")) {
      const [a, b] = [lum(getComputedStyle(el).color), lum(bgOf(el))];
      const ratio = (Math.max(a, b) + 0.05) / (Math.min(a, b) + 0.05);
      if (ratio < 4.5) out.push(`${el.className} ${ratio.toFixed(2)}`);
    }
    return out;
  });
  check(lowContrast.length === 0, `small status text is at least 4.5:1 on its background${lowContrast.length ? ": " + lowContrast.join(", ") : ""}`);

  // 4. The value under the pointer.
  const svg = (await page.$("#charts .chart svg"))!;
  await svg.scrollIntoViewIfNeeded();
  const box = (await svg.boundingBox())!;
  await page.mouse.move(box.x + box.width * 0.6, box.y + box.height * 0.5);
  const tip = await page.$eval(".chart .tip", (t: Element) => ((t as HTMLElement).hidden ? "" : t.textContent ?? ""));
  check(/^\d+% · (\d\d:\d\d|\d\d\.\d\d\.\d{4} \d\d:\d\d)$/.test(tip), `the pointer shows value and time (${tip})`);
  await page.mouse.move(0, 0);
  await page.evaluate(() => window.scrollTo(0, 0));

  // 5. Countdowns tick between pushes: with the page's clock two minutes on, the same element (no
  // push replaced it) reads two minutes less.
  const clocked = await browser.newPage({ viewport: { width: 1440, height: 900 } });
  await clocked.clock.install({ time: Date.now() });
  await clocked.goto(base);
  await clocked.waitForSelector("#conn[data-state=live]", { timeout: 5000 });
  const cdEl = (await clocked.$("#accounts time[data-until]"))!;
  await cdEl.evaluate((t: any) => (t.__e2e = "kept"));
  const cdBefore = await cdEl.textContent();
  await clocked.clock.fastForward("02:00");
  const cdAfter = await cdEl.textContent();
  const sameNode = await cdEl.evaluate((t: any) => t.__e2e === "kept" && t.isConnected);
  check(sameNode && cdBefore !== cdAfter && /^(\d+m|\d+h\d\dm|\d+d\d\dh|now)$/.test(cdAfter ?? ""), `a countdown ticks in the page without a push (${cdBefore} to ${cdAfter})`);
  await clocked.close();

  // 5b. The stream down: the live region says "offline" once, the countdown to the next try ticks
  // beside it, outside the region.
  const cut = await browser.newPage({ viewport: { width: 1440, height: 900 } });
  await cut.clock.install({ time: Date.now() });
  await cut.route("**/events", (r: any) => r.abort());
  await cut.goto(base);
  for (const ms of [0, 1000, 2000, 4000]) {
    await cut.clock.fastForward(ms);
    await cut.waitForTimeout(150);
  }
  await cut.waitForSelector("#conn[data-state=offline]", { timeout: 5000 });
  const said = await cut.$eval("#conn", (c: Element) => c.textContent);
  const wait1 = await cut.$eval("#conn-retry", (c: Element) => c.textContent);
  await cut.clock.fastForward(1000);
  const wait2 = await cut.$eval("#conn-retry", (c: Element) => c.textContent);
  const saidLater = await cut.$eval("#conn", (c: Element) => c.textContent);
  const inRegion = await cut.$eval("#conn-retry", (c: Element) => c.closest("[aria-live]") !== null);
  check(said === "offline" && saidLater === said && wait1 !== wait2 && /^retry in \d+ s$/.test(wait2 ?? "") && !inRegion,
    `offline is said once, the retry countdown (${wait1}, ${wait2}) ticks outside the live region`);
  await cut.close();
  check(errors.length === 0, `no script errors${errors.length ? ": " + errors.join("; ") : ""}`);

  // 6. A phone: nothing wider than the screen but the tables, which scroll inside their cards.
  const phone = await browser.newPage({ viewport: { width: 390, height: 844 }, deviceScaleFactor: 2 });
  await phone.goto(base);
  await phone.waitForSelector("#conn[data-state=live]", { timeout: 5000 });
  const width = await phone.evaluate(() => document.documentElement.scrollWidth);
  check(width <= 390, `the page fits 390 px (${width})`);
  const wrapped = await phone.$$eval("#accounts td.email .acct", (as: Element[]) =>
    as.map((a) => {
      const lines = Array.from(a.getClientRects()).length;
      const range = document.createRange();
      range.selectNodeContents(a);
      return { text: a.textContent!.replace(/^\d+/, "").replace("active", "").trim(), lines: new Set(Array.from(range.getClientRects(), (r) => Math.round(r.top))).size };
    }));
  const phoneHeights = await phone.$$eval("#accounts tbody tr:not(.group)", (trs: Element[]) =>
    trs.filter((tr) => /^(\d*a@x\.io|\d*b@x\.io|c@x\.io)/.test(tr.querySelector(".acct")?.textContent ?? "")).map((tr) => Math.round(tr.getBoundingClientRect().height)));
  check(phoneHeights.length === 4 && phoneHeights.every((h) => Math.abs(h - phoneHeights[0]) <= 1), `on a phone one-row crews, one mascot and empty spots share one height too (${phoneHeights})`);
  const long = wrapped.filter((w) => w.text.startsWith("pat."));
  check(long.length === 2 && long.every((w) => w.lines === 2), `on a phone a long address breaks once, before its "@" (${JSON.stringify(long)})`);
  const rows = await phone.evaluate(() => {
    const top = (sel: string) => Math.round(document.querySelector(sel)!.getBoundingClientRect().top);
    return { conn: top("#conn"), refresh: top("header .tools button") };
  });
  const tops = await phone.$$eval("header .tools button, header summary", (bs: Element[]) => bs.map((b) => Math.round(b.getBoundingClientRect().top)));
  check(rows.refresh > rows.conn && new Set(tops).size === 1, `on a phone the connection state has its line and the buttons one row under it (${rows.conn}, ${tops})`);
  for (const menu of ["columns", "charts"]) {
    await phone.click(`#menu-${menu}-summary`);
    const box = await phone.$eval(`#menu-${menu} .menu`, (m: Element) => m.getBoundingClientRect().toJSON());
    const wide = await phone.evaluate(() => document.documentElement.scrollWidth);
    check(box.left >= 0 && box.right <= 390 && wide <= 390, `the open ${menu} menu stays on a 390 px screen (${Math.round(box.left)} to ${Math.round(box.right)}, page ${wide})`);
    await phone.keyboard.press("Escape");
  }
  const small = await phone.evaluate(() => {
    const out: string[] = [];
    for (const el of document.querySelectorAll("body *")) {
      const own = Array.from(el.childNodes).some((n) => n.nodeType === 3 && n.textContent!.trim());
      const box = el.getBoundingClientRect();
      if (own && box.width > 0 && parseFloat(getComputedStyle(el).fontSize) < 12) out.push(`${el.tagName}.${el.className}`);
    }
    // Chart text scales with its viewBox (320 wide): what counts is its size as drawn.
    for (const t of document.querySelectorAll(".chart svg text")) {
      const svg = t.closest("svg")!;
      const px = (parseFloat(getComputedStyle(t).fontSize) * svg.getBoundingClientRect().width) / 320;
      if (px > 0 && px < 12) out.push(`svg text ${px.toFixed(1)}px`);
    }
    return out;
  });
  check(small.length === 0, `no text under 12 px at 390 px${small.length ? ": " + [...new Set(small)].join(", ") : ""}`);

  // The pictures a person judges the page by: fresh pages at both widths in both schemes, the session
  // detail collapsed as it loads, and a's row with a mascot in each state.
  if (shots) {
    await (await page.$("#charts .row"))!.screenshot({ path: join(shots, "reserve-1440.png") });
    for (const colorScheme of ["light", "dark"]) {
      for (const [width, height] of [[1440, 900], [390, 844]]) {
        const p = await browser.newPage({ viewport: { width, height }, deviceScaleFactor: 2, colorScheme });
        await p.goto(base);
        await p.waitForSelector("#conn[data-state=live]", { timeout: 5000 });
        await p.screenshot({ path: join(shots, `page-${width}-${colorScheme}.png`), fullPage: true });
        const row = width > 700 ? "#accounts tr:has(td.email:has-text('a@x.io'))" : "#accounts";
        await (await p.$(row))!.screenshot({ path: join(shots, `mascots-${width}-${colorScheme}.png`) });
        await p.close();
      }
    }
    await phone.close();
  }

  // 7. A crowd: 22 sessions on b wrap into two rows of seven with the +N, the row stays whole and the
  // phone page still fits.
  await post("/e2e/crowd");
  const crewB = `#${rowB} a.crew`;
  await page.waitForFunction((sel: string) => document.querySelector(sel)?.querySelector(".more") != null, crewB, { timeout: 5000 });
  const grid = await page.$eval(`${crewB} .mascots`, (g: Element) => ({
    cols: getComputedStyle(g).gridTemplateColumns.split(" ").length,
    rows: getComputedStyle(g).gridTemplateRows.split(" ").length,
    more: g.querySelector(".more")?.textContent,
    mascots: g.querySelectorAll(".mascot").length,
  }));
  check(grid.mascots === 12 && grid.more === "+10" && grid.cols === 7 && grid.rows === 2, `a full crew: 12 mascots, "+10", 7 by 2 (${JSON.stringify(grid)})`);
  const crowdPhone = await browser.newPage({ viewport: { width: 390, height: 844 }, deviceScaleFactor: 2 });
  await crowdPhone.goto(base);
  await crowdPhone.waitForSelector("#conn[data-state=live]", { timeout: 5000 });
  const crowdWidth = await crowdPhone.evaluate(() => document.documentElement.scrollWidth);
  check(crowdWidth <= 390, `with a full crew the page still fits 390 px (${crowdWidth})`);
  const sticky = await crowdPhone.$eval(`#${rowB} td.email`, (td: Element) => td.getBoundingClientRect().width);
  check(sticky <= 240, `on a phone the account column stays narrow enough to scroll the row past it (${Math.round(sticky)} px)`);
  if (shots) {
    await (await page.$("#accounts tr:has(td.email:has-text('b@x.io'))"))!.screenshot({ path: join(shots, "mascots-crowd-1440.png") });
    await (await crowdPhone.$("#accounts"))!.screenshot({ path: join(shots, "mascots-crowd-390.png") });
    console.log(`screenshots in ${shots}`);
  }
  await crowdPhone.close();

  // 8. A push moves nothing: with the same accounts and the same number of mascot rows, a session
  // going to work and back, a count crossing a digit (9 to 10 sessions), a percent crossing one (9 %
  // to 10 %) and the live count changing leave every header, row and cell, the header's parts, the
  // session detail's line and the chart titles exactly where they were, at 1440 and at 390 px. A
  // working mascot that the push did not change keeps hopping in its phase.
  // The detail is closed: an open one lists a session added below as a line of its own, rightly.
  await page.evaluate(() => {
    window.scrollTo(0, 0);
    (document.getElementById("sessions-detail") as HTMLDetailsElement).open = false;
  });
  const narrow = await browser.newPage({ viewport: { width: 390, height: 844 } });
  await narrow.goto(base);
  await narrow.waitForSelector("#conn[data-state=live]", { timeout: 5000 });
  const both = [page, narrow];
  const textOf = (p: any, sel: string): Promise<string> => p.$eval(sel, (e: Element) => e.textContent?.trim() ?? "").catch(() => "");
  // settle waits until every selector reads as wanted on both pages: the push has landed.
  const settle = async (want: [string, (t: string) => boolean][]) => {
    for (const p of both) {
      for (const [sel, ok] of want) {
        const until = Date.now() + 5000;
        for (let t = await textOf(p, sel); !ok(t); t = await textOf(p, sel)) {
          if (Date.now() > until) throw new Error(`${sel} never read as wanted (last: ${t})`);
          await p.waitForTimeout(50);
        }
      }
    }
  };
  // The ids of the rows the pushes touch: c@x.io's Claude row, the Codex row, a's row.
  const ids = await page.evaluate(() => {
    const rows = Array.from(document.querySelectorAll("#accounts tbody tr[id]"));
    const byText = (s: string) => rows.filter((r) => r.querySelector(".acct")?.textContent?.replace(/^\d+/, "").replace("active", "").trim() === s).map((r) => r.id);
    return { a: byText("a@x.io")[0], c: byText("c@x.io")[0], codex: byText("c@x.io")[1] };
  });
  const count = (row: string) => `#${row} .crew .count`;
  const weekly = (row: string) => `#${row} td:nth-child(5) .pct`;
  await post("/e2e/add?account=c&n=9&from=0");
  await post("/e2e/percent?account=codex:c@x.io&weekly=9");
  await settle([[count(ids.c), (t) => t.startsWith("9 sessions")], [weekly(ids.codex), (t) => t === "9%"]]);
  const boxes = (p: any) =>
    p.evaluate(() => {
      const out: Record<string, string> = {};
      const sels = ["#accounts th", "#accounts tbody tr", "#accounts td", "#stamp", "#conn", "header .tools button", "#sessions-summary", "#sessions-summary .note", "#charts .chart", "#charts .chart .top > *"];
      for (const sel of sels) {
        document.querySelectorAll(sel).forEach((el, i) => {
          const r = el.getBoundingClientRect();
          out[`${sel} #${i}`] = [r.left, r.top, r.width, r.height].map((v) => v.toFixed(1)).join(",");
        });
      }
      return out;
    });
  const tiles = (p: any) =>
    p.evaluate(() => Array.from(document.querySelectorAll("#accounts .mascot"), (m) => {
      const r = m.getBoundingClientRect();
      return `${m.closest("tr")!.id}/${Array.from(m.parentElement!.children).indexOf(m)}:${r.width.toFixed(1)}x${r.height.toFixed(1)}`;
    }));
  const same = (a: Record<string, string>, b: Record<string, string>) => {
    const keys = new Set([...Object.keys(a), ...Object.keys(b)]);
    return [...keys].filter((k) => a[k] !== b[k]).slice(0, 4).map((k) => `${k}: ${a[k]} -> ${b[k]}`);
  };
  const keepHop = () =>
    page.evaluate(() => {
      const m = document.querySelector("#accounts .mascot.working[title^='5d1e8a3b']") as any;
      (window as any).__hop = { el: m, start: m?.querySelector("svg")?.getAnimations()[0]?.startTime };
    });
  const hopKept = () =>
    page.evaluate(() => {
      const was = (window as any).__hop;
      const m = document.querySelector("#accounts .mascot.working[title^='5d1e8a3b']");
      return m === was.el && m?.querySelector("svg")?.getAnimations()[0]?.startTime === was.start;
    });
  const boxesBefore = await Promise.all(both.map(boxes));
  const tilesBefore = await Promise.all(both.map(tiles));
  await keepHop();
  // To work, across a digit and a percent: one of c's sessions and one of a's start a request.
  await post("/e2e/begin?s=c-0000-added");
  await post("/e2e/begin");
  await post("/e2e/add?account=c&n=1&from=9");
  await post("/e2e/percent?account=codex:c@x.io&weekly=10");
  await settle([
    [count(ids.c), (t) => t.startsWith("10 sessions") && t.includes("1 working")],
    [count(ids.a), (t) => t.includes("2 working")],
    [weekly(ids.codex), (t) => t === "10%"],
  ]);
  const during = await Promise.all(both.map(boxes));
  check(same(boxesBefore[0], during[0]).length === 0, `a push moves nothing at 1440 px${same(boxesBefore[0], during[0]).map((d) => "; " + d).join("")}`);
  check(same(boxesBefore[1], during[1]).length === 0, `a push moves nothing at 390 px${same(boxesBefore[1], during[1]).map((d) => "; " + d).join("")}`);
  check(await hopKept(), "a working mascot the push did not change keeps its element and its hop");
  const tilesDuring = await Promise.all(both.map(tiles));
  const tileSize = (ts: string[]) => new Set(ts.map((t) => t.split(":")[1])).size === 1;
  check(tileSize([...tilesBefore[0], ...tilesDuring[0]]) && tileSize([...tilesBefore[1], ...tilesDuring[1]]), "every mascot's tile is one size, working, awake or idle");
  // And back: both requests end.
  await post("/e2e/end?s=c-0000-added");
  await post("/e2e/end");
  await settle([[count(ids.c), (t) => t === "10 sessions"], [count(ids.a), (t) => t.includes("1 working")]]);
  const after = await Promise.all(both.map(boxes));
  check(same(during[0], after[0]).length === 0 && same(during[1], after[1]).length === 0,
    `the requests ending move nothing either${[...same(during[0], after[0]), ...same(during[1], after[1])].map((d) => "; " + d).join("")}`);
  await narrow.close();
} finally {
  await browser.close();
  await post("/e2e/stop").catch(() => {});
}
if (failures) {
  console.log(`${failures} check(s) failed`);
  process.exit(1);
}
console.log("web-e2e: all checks passed");
