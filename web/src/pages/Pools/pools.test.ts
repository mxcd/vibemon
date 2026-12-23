import { expect, test } from 'bun:test'
import { candidatesOf, membersOf, readiness } from './pools'

const accounts = [{ id: 'a' }, { id: 'b' }, { id: 'c' }]

test('members and candidates split the list, and an unknown id counts nowhere', () => {
  expect(membersOf(accounts, ['c', 'gone', 'a'])).toEqual([{ id: 'a' }, { id: 'c' }])
  expect(candidatesOf(accounts, ['c', 'gone', 'a'])).toEqual([{ id: 'b' }])
  expect(membersOf(accounts, null)).toEqual([])
  expect(candidatesOf(accounts, null)).toEqual(accounts)
})

test('readiness names each kind', () => {
  expect(readiness([{ kind: 'claude', accounts: 3, ready: 2 }, { kind: 'codex', accounts: 0, ready: 0 }])).toBe('Claude 2 of 3 ready · Codex 0 of 0 ready')
  expect(readiness(null)).toBe('')
})
