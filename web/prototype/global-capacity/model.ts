// PROTOTYPE (throwaway, branch prototype/global-capacity): the pool's capacity per account kind,
// computed in the browser from a fixture of real history (anonymised, as of the last local poll).
// Units: one "account" = one account's whole window (100 %). Budget = what the pool may spend of it:
// min(ceiling, 100 - reserve), the Codex pool's ceiling is 90.
import fixture from './fixture.json'

export type Kind = 'claude' | 'codex'
export type Win = 'weekly' | 'scoped' | 'session'
type GaugeNow = { percent: number; resetsAt?: string | null; windowSeconds?: number | null } | null
export interface Account {
  id: string
  label: string
  kind: Kind
  reserve: number
  session: GaugeNow
  weekly: GaugeNow
  scoped: GaugeNow
  scopedLabel?: string | null
  history: [number, Record<string, number>][]
}

export const asOf = fixture.asOf * 1000
export const accounts = fixture.accounts as unknown as Account[]

const HOUR = 3600_000
const DAY = 24 * HOUR
export const length: Record<Win, number> = { weekly: 7 * DAY, scoped: 7 * DAY, session: 5 * HOUR }
export const winLabel: Record<Win, string> = { weekly: 'Weekly', scoped: 'Fable (weekly)', session: '5h window' }

export function ofKind(kind: Kind, win: Win): Account[] {
  return accounts.filter((a) => a.kind === kind && gauge(a, win) !== null)
}

function gauge(a: Account, win: Win): GaugeNow {
  return win === 'weekly' ? a.weekly : win === 'session' ? a.session : a.scoped
}

function key(a: Account, win: Win): string {
  return win === 'weekly' ? 'Weekly' : win === 'session' ? 'Session' : (a.scopedLabel ?? 'Fable')
}

/** The account's budget in percent: what the pool may spend before it stops. */
export function budgetPct(a: Account): number {
  return Math.min(a.kind === 'codex' ? 90 : 100, 100 - a.reserve)
}

export function resetAt(a: Account, win: Win): number | null {
  const r = gauge(a, win)?.resetsAt
  return r ? Date.parse(r) : null
}

/** Used percent at t: the last sample at or before t (within 3 h) in the past, and in the future
 * what it is now until its reset, 0 after (nothing more spent). */
export function usedAt(a: Account, win: Win, t: number): number | null {
  if (t > asOf) {
    const now = gauge(a, win)?.percent ?? 0
    const r = resetAt(a, win)
    return r !== null && t >= r ? 0 : now
  }
  const k = key(a, win)
  let lo = 0
  let hi = a.history.length - 1
  let found = -1
  while (lo <= hi) {
    const mid = (lo + hi) >> 1
    if (a.history[mid]![0] * 1000 <= t) {
      found = mid
      lo = mid + 1
    } else hi = mid - 1
  }
  if (found < 0) return null
  const [at, gs] = a.history[found]!
  if (t - at * 1000 > 3 * HOUR) return null
  return gs[k] ?? null
}

/** Available headroom in account units at t (budget minus used, never under 0). The 5h window and
 * the per-model limit draw on the weekly one too, so neither offers more than the weekly has left. */
export function availableAt(a: Account, win: Win, t: number): number | null {
  const used = usedAt(a, win, t)
  if (used === null) return null
  const own = Math.max(budgetPct(a) - used, 0) / 100
  if (win === 'weekly') return own
  const weekly = availableAt(a, 'weekly', t)
  return weekly === null ? own : Math.min(own, weekly)
}

export interface ResetMark {
  account: Account
  at: number
  /** headroom the reset gives back, in account units */
  freed: number
  future: boolean
  /** a later recurrence of a weekly reset: frees the whole budget only if it was spent by then */
  recurring?: boolean
}

/** Resets seen in the history (a drop of at least 10 points to at most half) within [since, asOf]. */
export function pastResets(a: Account, win: Win, since: number): ResetMark[] {
  const k = key(a, win)
  const out: ResetMark[] = []
  const B = budgetPct(a)
  let prev: number | null = null
  for (const [at, gs] of a.history) {
    const cur = gs[k]
    if (cur === undefined) continue
    if (prev !== null && at * 1000 >= since && prev - cur >= 10 && cur <= prev / 2) {
      out.push({ account: a, at: at * 1000, freed: (Math.min(prev, B) - Math.min(cur, B)) / 100, future: false })
    }
    prev = cur
  }
  return out
}

/** Resets ahead up to until: the known next one, and for a weekly window its recurrences. */
export function futureResets(a: Account, win: Win, until: number): ResetMark[] {
  const r = resetAt(a, win)
  if (r === null || r <= asOf) return []
  const now = gauge(a, win)?.percent ?? 0
  const out: ResetMark[] = []
  if (r <= until) out.push({ account: a, at: r, freed: Math.min(now, budgetPct(a)) / 100, future: true })
  if (win !== 'session') {
    for (let t = r + length[win]; t <= until; t += length[win]) {
      out.push({ account: a, at: t, freed: budgetPct(a) / 100, future: true, recurring: true })
    }
  }
  return out
}

export function resets(kind: Kind, win: Win, since: number, until: number): ResetMark[] {
  return ofKind(kind, win)
    .flatMap((a) => [...pastResets(a, win, since), ...futureResets(a, win, until)])
    .sort((x, y) => x.at - y.at)
}

/** Capacity of the pool in account units: the sum of the budgets, and the sum of whole accounts. */
export function capacity(kind: Kind, win: Win): { budget: number; total: number } {
  const list = ofKind(kind, win)
  return { budget: list.reduce((s, a) => s + budgetPct(a) / 100, 0), total: list.length }
}

export function availableNow(kind: Kind, win: Win): number {
  return ofKind(kind, win).reduce((s, a) => s + (availableAt(a, win, asOf) ?? 0), 0)
}

/** What one account can spend from now until t if it is spent to its budget before each reset: the
 * headroom now plus a whole budget per reset in (asOf, t], never more than the weekly allows. */
export function spendableOf(a: Account, win: Win, t: number): number {
  let sum = availableAt(a, win, asOf) ?? 0
  const r = resetAt(a, win)
  if (r !== null && r > asOf) {
    for (let at = r; at <= t; at += win === 'session' ? Infinity : length[win]) sum += budgetPct(a) / 100
  }
  return win === 'weekly' ? sum : Math.min(sum, spendableOf(a, 'weekly', t))
}

export function spendableBy(kind: Kind, win: Win, t: number): number {
  return ofKind(kind, win).reduce((s, a) => s + spendableOf(a, win, t), 0)
}

/** Spend per day over the last span, in account units: every rise of a used percent, drops ignored. */
export function burnPerDay(kind: Kind, win: Win, span: number): number {
  const since = asOf - span
  let sum = 0
  for (const a of ofKind(kind, win)) {
    const k = key(a, win)
    let prev: number | null = null
    for (const [at, gs] of a.history) {
      const cur = gs[k]
      if (cur === undefined) continue
      if (prev !== null && at * 1000 > since && cur > prev) sum += (cur - prev) / 100
      prev = cur
    }
  }
  return sum / (span / DAY)
}

// ---- formatting, German (MaPa's rule) ----
const wd = ['So', 'Mo', 'Di', 'Mi', 'Do', 'Fr', 'Sa']
const two = (n: number): string => String(n).padStart(2, '0')
/** Sa 06.12. 08:00 */
export function when(t: number): string {
  const d = new Date(t)
  return `${wd[d.getDay()]} ${two(d.getDate())}.${two(d.getMonth() + 1)}. ${two(d.getHours())}:${two(d.getMinutes())}`
}
export function clock(t: number): string {
  const d = new Date(t)
  return `${two(d.getHours())}:${two(d.getMinutes())}`
}
export function dayLabel(t: number): string {
  const d = new Date(t)
  return `${wd[d.getDay()]} ${two(d.getDate())}.${two(d.getMonth() + 1)}.`
}
/** in 2 d 4 h, in 3 h 10 min */
export function inSpan(t: number): string {
  const m = Math.round((t - asOf) / 60_000)
  if (m <= 0) return 'now'
  if (m < 60) return `in ${m} min`
  const h = Math.floor(m / 60)
  if (h < 48) return `in ${h} h ${m % 60} min`
  return `in ${Math.floor(h / 24)} d ${h % 24} h`
}
export function units(v: number): string {
  return v.toLocaleString('de-DE', { minimumFractionDigits: 2, maximumFractionDigits: 2 })
}
export const palette = ['#2563eb', '#16a34a', '#d97706', '#9333ea', '#0891b2', '#db2777']
export function colorOf(a: Account): string {
  const list = accounts.filter((x) => x.kind === a.kind)
  return palette[list.indexOf(a) % palette.length]!
}
export { HOUR, DAY }
