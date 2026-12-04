// Dates and times as the dashboard shows them: German, whatever the browser's language (MaPa's
// rule for every vibemon view), through govengers/ui's format.
import { formatDateTime, formatNumber } from './ui/format'

export const dateLocale = 'de-DE'

/** 02.12.2026 */
export function date(value: string | null | undefined): string {
  if (value === null || value === undefined || value === '') return '-'
  return formatDateTime(value, dateLocale, { day: '2-digit', month: '2-digit', year: 'numeric' })
}

/** 02.12.2026, 14:05 */
export function dateTime(value: string | null | undefined): string {
  if (value === null || value === undefined || value === '') return '-'
  return formatDateTime(value, dateLocale, { day: '2-digit', month: '2-digit', year: 'numeric', hour: '2-digit', minute: '2-digit' })
}

/** Sa 05.12. 03:00: a moment within a few weeks of now, by weekday, day and time. */
export function weekdayTime(value: string | number | null | undefined): string {
  if (value === null || value === undefined || value === '') return '-'
  const weekday = formatDateTime(value, dateLocale, { weekday: 'short' }).replace(/\.$/, '')
  const day = formatDateTime(value, dateLocale, { day: '2-digit', month: '2-digit' })
  return `${weekday} ${day} ${clock(value)}`
}

/** 03:00 */
export function clock(value: string | number): string {
  return formatDateTime(value, dateLocale, { hour: '2-digit', minute: '2-digit' })
}

/** How long until value: "in 2 h 5 min", "in 40 min", "now". */
export function until(value: string | number | null | undefined, now: number = Date.now()): string {
  if (value === null || value === undefined) return ''
  const minutes = Math.round(((typeof value === 'number' ? value : Date.parse(value)) - now) / 60_000)
  if (minutes <= 0) return 'now'
  if (minutes < 60) return `in ${minutes} min`
  const hours = Math.floor(minutes / 60)
  if (hours < 48) return `in ${hours} h ${minutes % 60} min`
  return `in ${Math.floor(hours / 24)} d ${hours % 24} h`
}

/** 42 % */
export function percent(value: number): string {
  return `${formatNumber(Math.round(value), dateLocale)} %`
}

/** A cost in micro US dollars as dollars: 0,08 $ */
export function dollars(microUSD: number): string {
  return `${formatNumber(microUSD / 1_000_000, dateLocale, { minimumFractionDigits: 2, maximumFractionDigits: 2 })} $`
}

/** A count of tokens: 12.300 */
export function count(value: number): string {
  return formatNumber(value, dateLocale)
}
