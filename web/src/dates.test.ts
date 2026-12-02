import { describe, expect, test } from 'bun:test'
import { count, date, dateTime, dollars, percent, until } from './dates'

describe('dates', () => {
  test('a date and time in German', () => {
    expect(dateTime('2026-12-02T13:05:00Z')).toMatch(/^02\.12\.2026, \d{2}:05$/)
    expect(dateTime(null)).toBe('-')
    expect(date('2027-03-02T13:05:00Z')).toBe('02.03.2027')
  })
  test('until', () => {
    const now = Date.parse('2026-12-02T12:00:00Z')
    expect(until('2026-12-02T12:40:00Z', now)).toBe('in 40 min')
    expect(until('2026-12-02T14:05:00Z', now)).toBe('in 2 h 5 min')
    expect(until('2026-12-05T13:00:00Z', now)).toBe('in 3 d 1 h')
    expect(until('2026-12-02T11:00:00Z', now)).toBe('now')
  })
  test('numbers in German', () => {
    expect(percent(41.6)).toBe('42 %')
    expect(dollars(78_000)).toBe('0,08 $')
    expect(count(12300)).toBe('12.300')
  })
})
