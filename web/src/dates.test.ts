import { describe, expect, test } from 'bun:test'
import { clock, count, date, dateTime, dollars, percent, until, weekdayTime } from './dates'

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
  test('a moment by weekday', () => {
    const at = new Date(2026, 11, 5, 3, 0).getTime()
    expect(weekdayTime(at)).toBe('Sa 05.12. 03:00')
    expect(weekdayTime(new Date(at).toISOString())).toBe('Sa 05.12. 03:00')
    expect(clock(at)).toBe('03:00')
    expect(weekdayTime(null)).toBe('-')
  })
  test('numbers in German', () => {
    expect(percent(41.6)).toBe('42 %')
    expect(dollars(78_000)).toBe('0,08 $')
    expect(count(12300)).toBe('12.300')
  })
})
