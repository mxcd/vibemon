<script setup lang="ts">
// PROTOTYPE: three ways to show the pool's capacity per account kind, switchable with ?variant=
// (bottom bar or the arrow keys). Data: real history of 7 accounts, anonymised, as of the last
// local poll; "now" is that poll.
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import Tabs from '@/ui/Tabs/Tabs.vue'
import VariantA from './VariantA.vue'
import VariantB from './VariantB.vue'
import VariantC from './VariantC.vue'
import { asOf, DAY, HOUR, ofKind, when, winLabel, type Kind, type Win } from './model'

const variants = [
  { key: 'A', name: 'Pool timeline' },
  { key: 'B', name: 'Planner' },
  { key: 'C', name: 'Reset ladder' },
]
const params = new URLSearchParams(location.search)
const variant = ref(variants.some((v) => v.key === params.get('variant')) ? params.get('variant')! : 'A')
const current = computed(() => variants.find((v) => v.key === variant.value)!)
watch(variant, (v) => {
  const p = new URLSearchParams(location.search)
  p.set('variant', v)
  history.replaceState(null, '', `?${p}`)
})
function cycle(step: number): void {
  const i = variants.findIndex((v) => v.key === variant.value)
  variant.value = variants[(i + step + variants.length) % variants.length]!.key
}
function key(event: KeyboardEvent): void {
  const target = event.target as HTMLElement
  if (target.closest('input, textarea, [contenteditable]')) return
  if (event.key === 'ArrowLeft') cycle(-1)
  if (event.key === 'ArrowRight') cycle(1)
}
onMounted(() => addEventListener('keydown', key))
onUnmounted(() => removeEventListener('keydown', key))

const win = ref<Win>('weekly')
const wins = [
  { value: 'weekly', label: 'Weekly' },
  { value: 'scoped', label: 'Fable' },
  { value: 'session', label: '5h window' },
]
const past = ref('24h')
const pasts = [
  { value: '24h', label: 'past 24h' },
  { value: '3d', label: 'past 3d' },
  { value: '7d', label: 'past 7d' },
]
const pastMs = computed(() => ({ '24h': DAY, '3d': 3 * DAY, '7d': 7 * DAY })[past.value]!)
const horizon = ref('7d')
const horizons = [
  { value: '2d', label: 'next 2d' },
  { value: '7d', label: 'next 7d' },
  { value: '14d', label: 'next 14d' },
]
const horizonMs = computed(() => (win.value === 'session' ? 10 * HOUR : { '2d': 2 * DAY, '7d': 7 * DAY, '14d': 14 * DAY }[horizon.value]!))
const kinds: { kind: Kind; title: string }[] = [
  { kind: 'claude', title: 'Claude pool' },
  { kind: 'codex', title: 'Codex pool' },
]
</script>

<template>
  <main class="proto">
    <header class="proto__head">
      <div>
        <h1>Pool capacity <small>prototype · data as of {{ when(asOf) }}</small></h1>
        <p>1,00 = one account's whole window. Ahead of now: nothing more spent, resets give the used share back.</p>
      </div>
      <div class="proto__controls">
        <Tabs v-model="win" :items="wins" size="sm" label="Window" />
        <Tabs v-if="variant === 'A'" v-model="past" :items="pasts" size="sm" label="Past" />
        <Tabs v-else-if="win !== 'session'" v-model="horizon" :items="horizons" size="sm" label="Horizon" />
      </div>
    </header>
    <section v-for="k in kinds" :key="k.kind" class="proto__pool">
      <h2>{{ k.title }} <small>{{ winLabel[win] }}</small></h2>
      <p v-if="ofKind(k.kind, win).length === 0" class="proto__empty">No {{ winLabel[win] }} limit on these accounts.</p>
      <template v-else>
        <VariantA v-if="variant === 'A'" :kind="k.kind" :win="win" :past="pastMs" />
        <VariantB v-else-if="variant === 'B'" :kind="k.kind" :win="win" :horizon="horizonMs" />
        <VariantC v-else :kind="k.kind" :win="win" :horizon="horizonMs" />
      </template>
    </section>
    <nav class="switcher" aria-label="Prototype variant">
      <button type="button" aria-label="Previous variant" @click="cycle(-1)">←</button>
      <span>{{ current.key }} ({{ current.name }})</span>
      <button type="button" aria-label="Next variant" @click="cycle(1)">→</button>
    </nav>
  </main>
</template>

<style scoped>
.proto { max-inline-size: 1200px; margin: 0 auto; padding: var(--ui-space-6) var(--ui-space-4) 6rem; display: grid; gap: var(--ui-space-6); }
.proto__head { display: flex; flex-wrap: wrap; gap: var(--ui-space-4); justify-content: space-between; align-items: end; }
.proto__head h1 { margin: 0; font-size: var(--ui-text-2xl, 1.5rem); }
.proto__head small, .proto__pool h2 small { color: var(--ui-muted); font-size: var(--ui-text-sm); font-weight: normal; }
.proto__head p { margin: var(--ui-space-1) 0 0; color: var(--ui-muted); font-size: var(--ui-text-sm); }
.proto__controls { display: flex; gap: var(--ui-space-3); flex-wrap: wrap; }
.proto__pool { display: grid; gap: var(--ui-space-3); padding: var(--ui-space-4); border: var(--ui-border-width) solid var(--ui-border); border-radius: var(--ui-radius-card); background: var(--ui-surface); }
.proto__pool h2 { margin: 0; font-size: var(--ui-text-lg); }
.proto__empty { color: var(--ui-muted); margin: 0; }
.switcher { position: fixed; inset-block-end: 16px; inset-inline-start: 50%; transform: translateX(-50%); display: flex; gap: 12px; align-items: center;
  padding: 8px 14px; border-radius: 999px; background: #111; color: #fff; box-shadow: 0 6px 24px rgb(0 0 0 / 0.35); font: 600 14px system-ui; z-index: 10; }
.switcher button { background: #333; color: #fff; border: 0; border-radius: 999px; inline-size: 32px; block-size: 32px; cursor: pointer; font-size: 16px; }
</style>
