import { expect, test } from 'bun:test'
import { scopesFor } from './apiKeys'

const scopes = [{ value: 'read' }, { value: 'write' }, { value: 'inference' }, { value: 'lease' }]

test('a key with pools is offered only the scopes it may hold', () => {
  expect(scopesFor(scopes, false, ['inference', 'lease'])).toEqual(scopes)
  expect(scopesFor(scopes, true, ['inference', 'lease']).map((scope) => scope.value)).toEqual(['inference', 'lease'])
})
