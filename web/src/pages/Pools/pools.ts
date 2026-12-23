// The named pools' rules without the view. Settings name a pool's accounts by filing id and its keys
// by id; an id that the lists do not hold counts nowhere.
import type { NamedPoolKindItem } from '@/api/types'

/** The listed things that are in the pool, in the order of the list. */
export function membersOf<Item extends { id: string }>(all: readonly Item[], ids: readonly string[] | null): Item[] {
  return all.filter((item) => ids?.includes(item.id) === true)
}

/** The listed things that can still be put into the pool. */
export function candidatesOf<Item extends { id: string }>(all: readonly Item[], ids: readonly string[] | null): Item[] {
  return all.filter((item) => ids?.includes(item.id) !== true)
}

const kindNames = { claude: 'Claude', codex: 'Codex' } as const

/** "Claude 2 of 3 ready · Codex 0 of 0 ready" */
export function readiness(kinds: readonly NamedPoolKindItem[] | null): string {
  return (kinds ?? []).map((kind) => `${kindNames[kind.kind]} ${kind.ready} of ${kind.accounts} ready`).join(' · ')
}
