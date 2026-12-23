// Browser test of the dashboard against TestDashboardE2EServer (cmd/vibemon/e2e_test.go): the fake
// pool, the in-test IdP and a SQLite database. Run it through `just dashboard-e2e`, which starts
// that server.
//
//   bun e2e/dashboard.ts <server url> [screenshot dir]

import { existsSync, mkdirSync, readdirSync } from 'node:fs'
import { join } from 'node:path'
import { chromium, type Page } from 'playwright-core'

const [base, shots] = process.argv.slice(2)
if (!base) throw new Error('usage: bun e2e/dashboard.ts <server url> [screenshot dir]')

// The headless shell Playwright installed last: the cache holds whichever revisions were pulled.
function headlessShell(): string | undefined {
  if (process.env['PLAYWRIGHT_CHROMIUM']) return process.env['PLAYWRIGHT_CHROMIUM']
  const home = process.env['HOME'] ?? ''
  const cache = process.env['PLAYWRIGHT_BROWSERS_PATH'] ?? (process.platform === 'darwin' ? join(home, 'Library/Caches/ms-playwright') : join(home, '.cache/ms-playwright'))
  if (!existsSync(cache)) return undefined
  const revisions = readdirSync(cache).filter((name) => name.startsWith('chromium_headless_shell-'))
    .sort((a, b) => Number(b.split('-')[1]) - Number(a.split('-')[1]))
  for (const revision of revisions) {
    for (const sub of readdirSync(join(cache, revision))) {
      const executable = join(cache, revision, sub, 'chrome-headless-shell')
      if (existsSync(executable)) return executable
    }
  }
  return undefined
}

let failures = 0
function check(ok: boolean, what: string): void {
  console.log(`${ok ? 'ok  ' : 'FAIL'} ${what}`)
  if (!ok) failures++
}
const post = (path: string) => fetch(base + path, { method: 'POST' })
async function shot(page: Page, name: string): Promise<void> {
  if (!shots) return
  mkdirSync(shots, { recursive: true })
  await page.screenshot({ path: join(shots, `${name}.png`), fullPage: true })
}

const browser = await chromium.launch({ executablePath: headlessShell() })
const errors: string[] = []
try {
  const context = await browser.newContext({ viewport: { width: 1440, height: 900 } })
  const page = await context.newPage()
  page.on('pageerror', (error) => errors.push(error.message))
  page.on('console', (message) => { if (message.type() === 'error') errors.push(message.text()) })

  // Signed out, every page leads to the sign-in; the IdP signs ada in and brings her back.
  await page.goto(`${base}/accounts`)
  await page.waitForURL(/\/login\?redirect=/)
  check(page.url().includes('/login'), 'a signed-out visit lands on the sign-in page')
  await shot(page, 'login')
  await page.click('[data-action="loginSso"]')
  await page.click('text=Sign in as ada@example.com')
  await page.waitForURL(`${base}/accounts`)
  check(true, 'the IdP sign-in returns to the page that was asked for')

  // Overview: the pool's accounts with their windows, live.
  await page.goto(`${base}/`)
  const account = page.locator('[data-page="overview"] section').first().locator('tr', { hasText: 'team@example.com' })
  await account.waitFor()
  check(await account.locator('text=42 %').count() === 1, 'the overview shows the 5h window of an account')
  const weeklyBefore = (await account.locator('.gauge__percent').nth(1).textContent()) ?? ''
  await post('/e2e/bump')
  await page.waitForFunction((before) => {
    const row = [...document.querySelectorAll('[data-page="overview"] tr')].find((tr) => tr.textContent?.includes('team@example.com'))
    return row !== undefined && row.querySelectorAll('.gauge__percent')[1]?.textContent !== before
  }, weeklyBefore, { timeout: 10000 })
  const weeklyAfter = (await account.locator('.gauge__percent').nth(1).textContent()) ?? ''
  check(weeklyBefore === '61 %' && weeklyAfter === '68 %', `a poll reaches the open page without a reload (${weeklyBefore} to ${weeklyAfter})`)
  check(await page.locator('[data-chart] polyline').count() > 0, 'the rundown draws the charts')
  check(await page.locator('[data-chart]').first().getByText(/^resets \w{2} \d{2}\.\d{2}\. \d{2}:\d{2} · in /).count() === 1, 'a chart says when its window resets')
  check(await page.locator('[data-pool] polygon').count() >= 2, 'the pool charts stack the accounts of each kind')
  check(await page.locator('[data-pool="claude-weekly"]').getByText(/next reset/).count() === 1, 'the pool chart names the next reset')
  await page.click('[role="tab"]:has-text("7d")')
  check(await page.locator('[role="tab"][aria-selected="true"]:has-text("7d")').count() === 1, 'the range switch selects 7d')
  const lastRequest = (await page.locator('[data-page="overview"] section:last-of-type tbody tr').first().textContent()) ?? ''
  check(/\d{2}\.\d{2}\.\d{4}, \d{2}:\d{2}/.test(lastRequest), `the runs show German dates (${lastRequest.trim().slice(0, 60)})`)
  await shot(page, 'overview')

  // Accounts: a refused credential says why, beside the field; then add a setup-token, share it with bob.
  await page.goto(`${base}/accounts`)
  await page.click('[data-action="addAccount"]')
  await page.selectOption('select[name="method"]', 'token')
  await page.fill('input[name="email"]', 'broken@example.com')
  await page.fill('textarea[name="credential"]', 'bad')
  await page.click('[data-action="submitAccount"]')
  const reason = page.getByRole('dialog').locator('textarea[name="credential"]')
  const said = await page.waitForFunction(() => {
    const field = document.querySelector('textarea[name="credential"]')
    const described = field?.getAttribute('aria-describedby')
    if (field?.getAttribute('aria-invalid') !== 'true' || !described) return ''
    return document.getElementById(described)?.textContent ?? ''
  }, undefined, { timeout: 10000 }).then((handle) => handle.jsonValue(), () => '')
  check((await reason.getAttribute('aria-invalid')) === 'true' && said.includes('setup-token'), `a refused credential shows the server's reason beside the field (${said})`)
  await page.getByRole('dialog').getByRole('button', { name: 'Cancel' }).click()
  await page.click('[data-action="addAccount"]')
  await page.selectOption('select[name="method"]', 'token')
  await page.fill('input[name="email"]', 'ada.max@example.com')
  await page.fill('textarea[name="credential"]', 'sk-ant-oat01-e2e')
  await page.click('[data-action="submitAccount"]')
  const added = page.locator('[data-account]', { hasText: 'ada.max@example.com' })
  await added.waitFor()
  // The engine pushes the account first, its owner a moment later, when the mutation commits.
  check(await added.getByText('yours', { exact: true }).waitFor({ timeout: 10000 }).then(() => true, () => false), 'an added account belongs to who added it')
  const bob = await added.locator('select[name="shareWith"] option', { hasText: 'bob@example.com' }).getAttribute('value')
  await added.locator('select[name="shareWith"]').selectOption(bob ?? '')
  await added.locator('[data-action="shareAccount"]').click()
  await added.locator('.accounts__share', { hasText: 'Bob Builder' }).waitFor()
  check(true, 'sharing an account shows who it is shared with')
  await added.locator('input[name="reserve"]').fill('25')
  await added.locator('input[name="reserveMin"]').fill('5')
  await added.locator('[data-action="setReserve"]').click()
  check(await added.getByText('keeps 25 %, runs down to 5 %').waitFor({ timeout: 10000 }).then(() => true, () => false), 'a reserve runs down to its minimum, as saved')
  await shot(page, 'accounts')

  // API keys: the secret is shown once, the key is listed without it.
  await page.goto(`${base}/keys`)
  await page.getByRole('button', { name: /new api key/i }).click()
  await page.fill('input[name="name"]', 'laptop')
  await page.getByRole('checkbox', { name: /inference/i }).check()
  await page.getByRole('dialog').getByRole('button', { name: /create/i }).click()
  const secret = await page.locator('input[name="secret"]').inputValue({ timeout: 10000 })
  check(/^vmk_[0-9a-f]{32}\.[A-Za-z0-9_-]{43}$/.test(secret), 'a new key is shown once, in full')
  await page.getByRole('dialog').getByRole('button', { name: 'Done' }).click() // the dialog is persistent while it shows the secret
  await page.locator('text=laptop').first().waitFor()
  await page.getByRole('dialog').waitFor({ state: 'hidden' })
  check(!(await page.content()).includes(secret), 'the list never shows the secret')
  const created = (await page.locator('tr', { hasText: 'laptop' }).first().textContent()) ?? ''
  check(/\d{2}\.\d{2}\.\d{4}/.test(created) && !/Dec|Jan|Feb|Mar/.test(created), `the keys show German dates (${created.trim().slice(0, 80)})`)
  const usedByKey = await fetch(`${base}/api/v1/me`, { headers: { Authorization: `Bearer ${secret}` } })
  check(usedByKey.status === 403, `an inference-only key cannot read the API (${usedByKey.status})`)
  await shot(page, 'keys')

  // Named pools: make one, put an account in it, make a key for it, take both out again, rename, delete.
  await page.goto(`${base}/pools`)
  const seen = (locator: ReturnType<Page['locator']>) => locator.first().waitFor({ timeout: 10000 }).then(() => true, () => false)
  const gone = (locator: ReturnType<Page['locator']>) => locator.first().waitFor({ state: 'hidden', timeout: 10000 }).then(() => true, () => false)
  await page.click('[data-action="createPool"]')
  await page.fill('input[name="name"]', 'builders')
  await page.fill('input[name="title"]', 'Builders')
  await page.click('[data-action="submitPool"]')
  const card = page.locator('[data-pool-card="builders"]')
  check(await seen(card), 'a new pool gets a card without a reload')
  await page.click('[data-action="createPool"]')
  await page.fill('input[name="name"]', 'builders')
  await page.fill('input[name="title"]', 'Again')
  await page.click('[data-action="submitPool"]')
  check(await seen(page.getByRole('dialog').getByText('This name is taken.')), 'a taken name is said beside the field')
  await page.getByRole('dialog').getByRole('button', { name: 'Cancel' }).click()
  await page.getByRole('dialog').waitFor({ state: 'hidden' })
  await card.locator('select[name="poolAccount"]').selectOption({ label: 'team@example.com (claude)' })
  await card.locator('[data-action="addPoolAccount"]').click()
  const member = card.locator('[data-members="accounts"] li', { hasText: 'team@example.com' })
  check(await seen(member) && await seen(card.getByText('Claude 1 of 1 ready')), 'an added account is listed and counted')

  await page.goto(`${base}/keys`)
  await page.getByRole('button', { name: /new api key/i }).click()
  await page.fill('input[name="name"]', 'builder-runner')
  const wide = page.getByRole('dialog').getByRole('checkbox', { name: /^(read|write)\b/i })
  const offeredBefore = await wide.count()
  await page.getByRole('checkbox', { name: /builders/i }).check()
  check(offeredBefore === 2 && await wide.count() === 0, `a key with pools is not offered read or write (${offeredBefore} before the pool)`)
  await page.getByRole('checkbox', { name: /inference/i }).check()
  await page.getByRole('dialog').getByRole('button', { name: /create/i }).click()
  await page.getByRole('dialog').getByRole('button', { name: 'Done' }).click()
  await page.getByRole('dialog').waitFor({ state: 'hidden' })
  const pooled = page.locator('tr', { hasText: 'builder-runner' }).first()
  check(await seen(pooled.getByText('builders', { exact: true })), 'a key with pools carries their badges')

  await page.goto(`${base}/accounts`)
  check(await seen(page.locator('[data-account]', { hasText: 'team@example.com' }).getByText('pool builders')), 'an account in a pool carries its badge')

  await page.goto(`${base}/pools`)
  const holder = card.locator('[data-members="keys"] li', { hasText: 'builder-runner' })
  check(await seen(holder), 'a new key with pools is listed on the pool')
  await shot(page, 'pools')
  await page.setViewportSize({ width: 390, height: 844 })
  const poolsWidth = await page.evaluate(() => document.documentElement.scrollWidth)
  check(poolsWidth <= 390, `the pools fit 390 px (${poolsWidth})`)
  await shot(page, 'pools-390')
  await page.setViewportSize({ width: 1440, height: 900 })
  await holder.locator('[data-action="removePoolKey"]').click()
  check(await seen(page.getByRole('dialog').getByRole('heading', { name: /\(vmk_[0-9a-f]{8}\)/ })), 'a withdrawal names the key by its prefix too')
  await page.click('[data-action="confirmWithdraw"]')
  check(await gone(holder), 'a pool taken from a key leaves its list')
  await page.goto(`${base}/keys`)
  check(await seen(pooled.getByText('no pool, reaches nothing')), 'a key with pools and none left says so')
  await page.goto(`${base}/pools`)
  const choice = card.locator('select[name="poolKey"] option', { hasText: 'builder-runner' })
  check(/builder-runner vmk_[0-9a-f]{8} \(/.test((await choice.textContent()) ?? ''), 'a key to choose shows its prefix')
  const again = await choice.getAttribute('value')
  await card.locator('select[name="poolKey"]').selectOption(again ?? '')
  await card.locator('[data-action="addPoolKey"]').click()
  check(await seen(holder), 'a pool can be given to a key with pools again')
  await member.locator('[data-action="removePoolAccount"]').click()
  check(await gone(member), 'a removed account leaves the pool')
  await card.locator('[data-action="renamePool"]').click()
  await page.fill('input[name="title"]', 'Night builders')
  await page.click('[data-action="submitPool"]')
  check(await seen(card.getByRole('heading', { name: 'Night builders' })), 'a pool is renamed')
  // A pool that another admin deletes while it is chosen for a new key stays in sight and holds Create back.
  const asAdmin = (method: string, path: string, body?: object) => page.evaluate(async ([method, path, body]) => {
    const answer = await fetch(`/api/v1${path}`, { method: method as string, headers: { 'Content-Type': 'application/json', 'Idempotency-Key': crypto.randomUUID() }, ...(body ? { body: JSON.stringify(body) } : {}) })
    return { status: answer.status, id: answer.status === 201 ? ((await answer.json()) as { id: string }).id : '' }
  }, [method, path, body] as const)
  await page.goto(`${base}/keys`)
  check(await page.getByText('X-Vibemon-Pool').count() > 0, 'the client setup says how a key with several pools names one')
  const scrap = await asAdmin('POST', '/pools', { name: 'scrap', title: 'Scrap' })
  check(scrap.status === 201, 'a second pool is made')
  await page.getByRole('button', { name: /new api key/i }).click()
  const form = page.getByRole('dialog')
  await form.getByRole('checkbox', { name: /scrap/i }).check()
  check((await asAdmin('DELETE', `/pools/${scrap.id}`)).status === 204, 'it is deleted while it is chosen')
  check(await seen(form.locator('[data-pools-gone]', { hasText: 'scrap' })) && await form.getByRole('button', { name: /create/i }).isDisabled(), 'a chosen pool that is gone is named and no key is made')
  await form.getByRole('checkbox', { name: /scrap/i }).click() // it leaves the list once unchecked
  check(await gone(form.locator('[data-pools-gone]')) && await form.getByRole('button', { name: /create/i }).isEnabled(), 'taking it out lets the key be made')
  await form.getByRole('button', { name: 'Cancel' }).click()
  // A pool deleted and made again under its name, while it is chosen for a new key, does not take the chosen one's place.
  const old = await asAdmin('POST', '/pools', { name: 'swap', title: 'Swap' })
  await page.goto(`${base}/keys`)
  await page.getByRole('button', { name: /new api key/i }).click()
  await page.fill('input[name="name"]', 'swapped')
  await form.getByRole('checkbox', { name: 'Swap (swap)' }).check()
  await form.getByRole('checkbox', { name: /inference/i }).check()
  await asAdmin('DELETE', `/pools/${old.id}`)
  const fresh = await asAdmin('POST', '/pools', { name: 'swap', title: 'Swap' })
  // by label alone: the gone one and the new one read the same, the chosen one is the gone one
  const replacement = form.getByRole('checkbox', { name: 'Swap (swap)', checked: false })
  check(await seen(replacement) && await form.getByRole('button', { name: /create/i }).isDisabled(), 'a pool made again under the name is not the chosen one')
  check(await seen(form.locator('[data-pools-gone]', { hasText: 'Swap (swap)' })), 'the chosen pool that is gone is still named, not by its id')
  await form.getByRole('checkbox', { name: 'Swap (swap)', checked: true }).click() // it leaves the list once unchecked
  await form.getByRole('checkbox', { name: 'Swap (swap)' }).check()
  await form.getByRole('button', { name: /create/i }).click()
  await form.getByRole('button', { name: 'Done' }).click()
  await form.waitFor({ state: 'hidden' })
  check(await seen(page.locator('tr', { hasText: 'swapped' }).getByText('swap', { exact: true })), 'choosing the new one makes the key')
  await asAdmin('DELETE', `/pools/${fresh.id}`)

  // A dialog is about the pool it was opened for: one deleted and made again under its name is another.
  await page.goto(`${base}/pools`)
  // a toast of a failure stays, so the second one is the second
  for (const [said, action] of ['renamePool', 'deletePool'].entries()) {
    const first = await asAdmin('POST', '/pools', { name: 'twice', title: 'First' })
    const twice = page.locator('[data-pool-card="twice"]')
    await twice.locator(`[data-action="${action}"]`).click()
    await page.getByRole('dialog').waitFor()
    check((await asAdmin('DELETE', `/pools/${first.id}`)).status === 204, `${action}: the pool is deleted while the dialog is open`)
    const second = await asAdmin('POST', '/pools', { name: 'twice', title: 'Second' })
    check(await gone(page.getByRole('dialog')) && await seen(page.getByText('The pool twice was deleted meanwhile.').nth(said)), `${action}: the dialog closes and says why`)
    check(await seen(twice.getByRole('heading', { name: 'Second' })), `${action}: the pool made again under the name is untouched`)
    await asAdmin('DELETE', `/pools/${second.id}`)
    await twice.waitFor({ state: 'hidden' })
  }
  const held = await asAdmin('POST', '/pools', { name: 'held', title: 'Held' })
  check((await asAdmin('POST', '/keys', { name: 'held-runner', scopes: ['inference'], expiresAt: null, pools: [held.id] })).status === 201, 'a key is made for a pool that will go')
  await page.locator('[data-pool-card="held"] [data-action="removePoolKey"]').click()
  await page.getByRole('dialog').waitFor()
  check((await asAdmin('DELETE', `/pools/${held.id}`)).status === 204, 'removePoolKey: the pool is deleted while the dialog is open')
  check(await gone(page.getByRole('dialog')) && await seen(page.getByText('The pool held was deleted meanwhile.')), 'removePoolKey: the dialog closes and says why')
  await card.locator('[data-action="deletePool"]').click()
  await page.click('[data-action="confirmDeletePool"]')
  check(await gone(card), 'a deleted pool is gone')
  check(await page.getByText(/The pool builders was deleted meanwhile/).count() === 0, 'deleting it oneself is not told as news')

  // Users and audit.
  await page.goto(`${base}/users`)
  await page.locator('text=carol@example.com').waitFor()
  check(true, 'an admin sees every user')

  // A local user: created by the admin, the password shown once, signed in with it, then changed.
  await page.click('[data-action="createLocalUser"]')
  await page.fill('input[name="username"]', 'Dave')
  await page.fill('input[name="name"]', 'Dave Local')
  await page.click('[data-action="submitLocalUser"]')
  const shownOnce = () => page.waitForFunction(() => (document.querySelector('dialog[open] input[name="password"]') as HTMLInputElement | null)?.value ?? '', undefined, { timeout: 10000 })
    .then((handle) => handle.jsonValue(), async () => { await shot(page, 'local-user-failed'); return '' })
  const generated = await shownOnce()
  check(generated.length >= 20, 'a new local user\'s password is shown once')
  await page.click('[data-action="passwordDone"]')
  await page.locator('tr', { hasText: 'Dave Local' }).getByText('local: dave').waitFor()
  check(!(await page.content()).includes(generated), 'the user list never shows the password')
  const daveContext = await browser.newContext({ viewport: { width: 1440, height: 900 } })
  const davePage = await daveContext.newPage()
  davePage.on('pageerror', (error) => errors.push(error.message))
  await davePage.goto(`${base}/keys`)
  await davePage.waitForURL(/\/login\?redirect=/)
  await davePage.getByRole('button', { name: 'Sign in with a password' }).click()
  await davePage.fill('input[name="identifier"]', 'dave')
  await davePage.fill('input[name="password"]', 'not the password')
  await davePage.click('[data-action="login"]')
  check(await davePage.getByText('Username or password is wrong.').waitFor({ timeout: 10000 }).then(() => true, () => false), 'a wrong password is refused')
  await davePage.fill('input[name="password"]', generated)
  await davePage.click('[data-action="login"]')
  await davePage.waitForURL(`${base}/keys`)
  check(true, 'a local user signs in with the password and lands on the page that was asked for')
  await davePage.click('[data-action="changePassword"]')
  await davePage.fill('input[name="current"]', generated)
  await davePage.fill('input[name="new"]', 'dave picked this one')
  await davePage.click('[data-action="submitPassword"]')
  await davePage.waitForURL(/\/login/)
  await davePage.getByRole('button', { name: 'Sign in with a password' }).click()
  await davePage.fill('input[name="identifier"]', 'dave')
  await davePage.fill('input[name="password"]', 'dave picked this one')
  await davePage.click('[data-action="login"]')
  await davePage.waitForURL(`${base}/`)
  check(true, 'a changed password signs out, and the new one signs in')
  await daveContext.close()
  await page.locator('tr', { hasText: 'Dave Local' }).getByRole('button', { name: 'Reset password' }).click()
  await page.click('[data-action="confirmResetPassword"]')
  const reset = await shownOnce()
  check(reset.length >= 20 && reset !== generated, 'an admin resets a local user\'s password and sees the new one once')
  await page.click('[data-action="passwordDone"]')
  await shot(page, 'users')
  await page.goto(`${base}/audit`)
  await page.locator('td', { hasText: 'added the Claude account ada.max@example.com' }).first().waitFor()
  check(await page.locator('td', { hasText: 'shared ada.max@example.com with Bob Builder' }).count() > 0 &&
    await page.locator('td', { hasText: 'Ada Lovelace' }).count() > 0 && await page.locator('td', { hasText: 'sso:' }).count() === 0,
  'the audit log says who did what, by name')

  // A phone: no page wider than the screen.
  await page.setViewportSize({ width: 390, height: 844 })
  await page.goto(`${base}/`)
  await page.locator('[data-page="overview"]').waitFor()
  const width = await page.evaluate(() => document.documentElement.scrollWidth)
  check(width <= 390, `the overview fits 390 px (${width})`)
  await shot(page, 'overview-390')
  await page.goto(`${base}/accounts`)
  const heading = page.locator('.accounts__email', { hasText: 'ada.max@example.com' }).first()
  await heading.waitFor()
  const headingBox = await heading.boundingBox()
  check(headingBox !== null && headingBox.height < 30, `on a phone an account's email keeps one line beside its badges (${headingBox?.height})`)
  await shot(page, 'accounts-390')
  await page.goto(`${base}/keys`)
  const name = page.locator('.ui-api-key-manager__name', { hasText: 'laptop' }).first()
  await name.waitFor()
  const nameBox = await name.boundingBox()
  const revokeBox = await page.locator('tr', { hasText: 'laptop' }).first().getByRole('button', { name: 'Revoke' }).boundingBox()
  const cardBox = await page.locator('tr', { hasText: 'laptop' }).first().boundingBox()
  check(nameBox !== null && revokeBox !== null && cardBox !== null && nameBox.height < 30 && revokeBox.y > nameBox.y + nameBox.height &&
    revokeBox.x >= cardBox.x && revokeBox.x + revokeBox.width <= cardBox.x + cardBox.width,
    'on a phone a key\'s name keeps one line and Revoke has a row of its own')
  await shot(page, 'keys-390')
  await page.setViewportSize({ width: 1440, height: 900 })

  // A user who is no admin: no Users page by its URL, the rundown says why it is empty.
  const bobContext = await browser.newContext({ viewport: { width: 1440, height: 900 } })
  const bobPage = await bobContext.newPage()
  await bobPage.goto(`${base}/users`)
  await bobPage.click('[data-action="loginSso"]')
  await bobPage.click('text=Sign in as bob@example.com')
  await bobPage.waitForURL(`${base}/`)
  check(true, 'a user who is no admin lands on the overview instead of the users page')
  check(await bobPage.getByText('No charts yet.').waitFor({ timeout: 10000 }).then(() => true, () => false), 'an empty rundown says why')
  await bobContext.close()

  // Sign out.
  await page.click('[data-action="logout"]')
  await page.waitForURL(/\/(login|logged-out)?/)
  const me = await page.evaluate(async () => (await fetch('/api/v1/me')).status)
  check(me === 401, 'after the sign-out the session is gone')

  const relevant = errors.filter((message) => !message.includes('401') && !message.includes('Failed to load resource'))
  check(relevant.length === 0, `no console errors${relevant.length > 0 ? `: ${relevant.join(' | ')}` : ''}`)
} finally {
  await browser.close()
  await post('/e2e/stop')
}
if (failures > 0) {
  console.log(`dashboard-e2e: ${failures} check(s) failed`)
  process.exit(1)
}
console.log('dashboard-e2e: all checks passed')
