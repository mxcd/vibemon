import { expect, test } from 'bun:test'
import { goneFrom, scopesFor, unshown } from './apiKeys'

const scopes = [{ value: 'read' }, { value: 'write' }, { value: 'inference' }, { value: 'lease' }]

test('a key with pools is offered only the scopes it may hold', () => {
  expect(scopesFor(scopes, false, ['inference', 'lease'])).toEqual(scopes)
  expect(scopesFor(scopes, true, ['inference', 'lease']).map((scope) => scope.value)).toEqual(['inference', 'lease'])
})

test('a chosen pool that is no longer on offer is named, never dropped', () => {
  expect(goneFrom(['fast', 'slow'], [{ value: 'slow' }])).toEqual(['fast'])
  expect(goneFrom(['fast'], [])).toEqual(['fast'])
  expect(goneFrom([], [])).toEqual([])
})

test('a refusal of no visible field is said', () => {
  expect(unshown({ request: 'there is no such pool', name: 'too long' }, ['name', 'scopes'])).toBe('there is no such pool')
  expect(unshown({ name: 'too long' }, ['name'])).toBe('')
})
