<script setup lang="ts">
// PROTOTYPE variant C, "Reset ladder": numbers first. Tiles for what the pool can spend now and by
// +1 d, +3 d, +7 d (resets counted in), then one lane per account on a shared time axis: its used
// share now, its reset as a marker, what that reset gives back. Sorted by the next reset.
import { computed } from 'vue'
import {
  asOf, availableAt, budgetPct, capacity, colorOf, DAY, dayLabel, futureResets, inSpan, ofKind, resetAt, spendableBy, units, usedAt, when,
  type Kind, type Win,
} from './model'

const props = defineProps<{ kind: Kind; win: Win; horizon: number }>()
const to = computed(() => asOf + props.horizon)
const cap = computed(() => capacity(props.kind, props.win))
const tiles = computed(() => [
  { label: 'available now', v: spendableBy(props.kind, props.win, asOf) },
  { label: `by ${dayLabel(asOf + DAY)}`, v: spendableBy(props.kind, props.win, asOf + DAY) },
  { label: `by ${dayLabel(asOf + 3 * DAY)}`, v: spendableBy(props.kind, props.win, asOf + 3 * DAY) },
  { label: `by ${dayLabel(asOf + 7 * DAY)}`, v: spendableBy(props.kind, props.win, asOf + 7 * DAY) },
])
const lanes = computed(() =>
  ofKind(props.kind, props.win)
    .map((a) => ({
      a,
      used: usedAt(a, props.win, asOf) ?? 0,
      free: availableAt(a, props.win, asOf) ?? 0,
      reset: resetAt(a, props.win),
      marks: futureResets(a, props.win, to.value),
    }))
    .sort((p, q) => (p.reset ?? Infinity) - (q.reset ?? Infinity)),
)
const pos = (t: number): string => `${((t - asOf) / (to.value - asOf)) * 100}%`
const days = computed(() => {
  const out: number[] = []
  const d = new Date(asOf)
  d.setHours(0, 0, 0, 0)
  for (let t = d.getTime() + DAY; t < to.value; t += DAY) out.push(t)
  return out
})
</script>

<template>
  <section class="vc">
    <div class="vc__tiles">
      <div v-for="t in tiles" :key="t.label" class="vc__tile">
        <small>{{ t.label }}</small>
        <b>{{ units(t.v) }}</b>
        <span class="vc__meter"><span :style="{ inlineSize: `${Math.min(t.v / (cap.budget * 2), 1) * 100}%` }" /></span>
      </div>
    </div>
    <p class="vc__note">accounts' worth the pool can spend, every reset until then counted in (budget {{ units(cap.budget) }} per window after reserves)</p>
    <div class="vc__axis">
      <span class="vc__lab" />
      <span class="vc__track vc__track--axis">
        <span v-for="d in days" :key="d" class="vc__day" :style="{ insetInlineStart: pos(d) }">{{ dayLabel(d) }}</span>
      </span>
    </div>
    <div v-for="l in lanes" :key="l.a.id" class="vc__lane">
      <span class="vc__lab">
        <b><i :style="{ background: colorOf(l.a) }" />{{ l.a.label }}</b>
        <span class="vc__bar" :title="`used ${l.used} %, budget ${budgetPct(l.a)} %`">
          <span class="vc__used" :style="{ inlineSize: `${Math.min(l.used, 100)}%`, background: colorOf(l.a) }" />
          <span class="vc__cut" :style="{ insetInlineStart: `${budgetPct(l.a)}%` }" />
        </span>
        <small>{{ l.used }} % used · {{ units(l.free) }} left</small>
      </span>
      <span class="vc__track">
        <span v-for="d in days" :key="d" class="vc__dayline" :style="{ insetInlineStart: pos(d) }" />
        <span v-for="(m, i) in l.marks" :key="i" class="vc__mark" :class="{ 'vc__mark--rec': m.recurring, 'vc__mark--end': (m.at - asOf) / (to - asOf) > 0.7 }"
          :style="{ insetInlineStart: pos(m.at), borderColor: colorOf(l.a) }">
          <span>{{ i === 0 ? when(m.at) : dayLabel(m.at) }} <b>+{{ units(m.recurring ? budgetPct(l.a) / 100 : m.freed) }}</b></span>
          <small v-if="i === 0">{{ inSpan(m.at) }}</small>
        </span>
        <small v-if="l.marks.length === 0" class="vc__none">{{ l.reset ? `reset ${when(l.reset)}` : 'no window running' }}</small>
      </span>
    </div>
  </section>
</template>

<style scoped>
.vc { display: grid; gap: var(--ui-space-2); }
.vc__tiles { display: grid; gap: var(--ui-space-3); grid-template-columns: repeat(auto-fit, minmax(10rem, 1fr)); }
.vc__tile { display: grid; gap: var(--ui-space-1); padding: var(--ui-space-3); border: var(--ui-border-width) solid var(--ui-border); border-radius: var(--ui-radius-card); }
.vc__tile small, .vc__note, .vc__lane small { color: var(--ui-muted); font-size: var(--ui-text-xs); }
.vc__tile b { font-size: var(--ui-text-xl); font-variant-numeric: tabular-nums; }
.vc__meter { block-size: 4px; background: var(--ui-sunk); border-radius: 2px; overflow: hidden; }
.vc__meter span { display: block; block-size: 100%; background: var(--ui-accent); }
.vc__note { margin: 0; }
.vc__axis, .vc__lane { display: grid; grid-template-columns: 15rem 1fr; gap: var(--ui-space-3); align-items: center; }
.vc__lane { padding-block: var(--ui-space-2); border-block-start: var(--ui-border-width) solid var(--ui-divider); }
.vc__lab { display: grid; gap: 4px; font-size: var(--ui-text-sm); }
.vc__lab i { display: inline-block; inline-size: 10px; block-size: 10px; margin-inline-end: 6px; border-radius: 2px; }
.vc__bar { position: relative; block-size: 8px; background: var(--ui-sunk); border-radius: 2px; }
.vc__used { position: absolute; inset-block: 0; inset-inline-start: 0; border-radius: 2px; opacity: 0.8; }
.vc__cut { position: absolute; inset-block: -3px; inline-size: 2px; background: var(--ui-ink); }
.vc__track { position: relative; block-size: 44px; }
.vc__track--axis { block-size: 18px; }
.vc__day { position: absolute; transform: translateX(-50%); font-size: var(--ui-text-xs); color: var(--ui-muted); white-space: nowrap; }
.vc__dayline { position: absolute; inset-block: 0; border-inline-start: 1px dashed var(--ui-divider); }
.vc__mark { position: absolute; inset-block: 4px; display: grid; align-content: start; border-inline-start: 3px solid; padding-inline-start: 4px; font-size: var(--ui-text-xs); white-space: nowrap; }
.vc__mark--end { transform: translateX(-100%); border-inline-start: 0; border-inline-end: 3px solid; padding-inline: 0 4px; text-align: end; }
.vc__mark--rec { opacity: 0.55; border-inline-start-style: dashed; }
.vc__none { position: absolute; inset-block-end: 0; inset-inline-end: 0; }
</style>
