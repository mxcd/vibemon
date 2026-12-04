<script setup lang="ts">
// PROTOTYPE variant B, "Planner": forward only. The staircase is what the pool can spend from now
// until each moment (headroom now plus a whole budget per reset); the slanted lines are what the
// pool spends at its own pace (last 24 h, last 7 d). A planned job is a horizontal line: where it
// meets the staircase is when the pool can have done it.
import { computed, ref } from 'vue'
import {
  asOf, availableNow, budgetPct, burnPerDay, capacity, clock, colorOf, DAY, dayLabel, futureResets, HOUR, inSpan, ofKind, spendableBy, units, when,
  type Kind, type Win,
} from './model'

const props = defineProps<{ kind: Kind; win: Win; horizon: number }>()
const W = 960
const H = 300
const X0 = 44
const X1 = 944
const Y0 = 16
const Y1 = 268
const to = computed(() => asOf + props.horizon)
const cap = computed(() => capacity(props.kind, props.win))
const list = computed(() => ofKind(props.kind, props.win))
const marks = computed(() => list.value.flatMap((a) => futureResets(a, props.win, to.value)).sort((p, q) => p.at - q.at))
const stair = computed(() => {
  const pts: [number, number][] = [[asOf, spendableBy(props.kind, props.win, asOf)]]
  for (const m of marks.value) {
    pts.push([m.at, pts[pts.length - 1]![1]])
    pts.push([m.at, spendableBy(props.kind, props.win, m.at)])
  }
  pts.push([to.value, spendableBy(props.kind, props.win, to.value)])
  return pts
})
const paces = computed(() => [
  { id: '24h', label: 'pace of the last 24 h', perDay: burnPerDay(props.kind, props.win, DAY) },
  { id: '7d', label: 'pace of the last 7 d', perDay: burnPerDay(props.kind, props.win, 7 * DAY) },
])
const yMax = computed(() => {
  const top = Math.max(stair.value[stair.value.length - 1]![1], job.value, ...paces.value.map((p) => (p.perDay * props.horizon) / DAY))
  return Math.ceil(top + 0.5)
})
const x = (t: number): number => X0 + ((t - asOf) / (to.value - asOf)) * (X1 - X0)
const y = (v: number): number => Y1 - (Math.min(v, yMax.value) / yMax.value) * (Y1 - Y0)

/** first moment the pace's spend reaches what is spendable: the pool runs dry there */
function dryAt(perDay: number): number | null {
  if (perDay <= 0) return null
  for (let t = asOf; t <= to.value; t += 10 * 60_000) {
    if ((perDay * (t - asOf)) / DAY > spendableBy(props.kind, props.win, t)) return t
  }
  return null
}
const job = ref(1.5)
const fits = computed(() => {
  for (const [t, v] of stair.value) if (v >= job.value) return t
  return null
})
const yTicks = computed(() => {
  const step = yMax.value <= 4 ? 0.5 : yMax.value <= 10 ? 1 : 2
  const out: number[] = []
  for (let v = 0; v <= yMax.value; v += step) out.push(v)
  return out
})
const ticks = computed(() => {
  const out: { t: number; label: string }[] = []
  const step = props.horizon <= 2 * DAY ? 6 * HOUR : DAY
  const start = new Date(asOf)
  start.setHours(0, 0, 0, 0)
  for (let t = start.getTime() + step; t <= to.value; t += step) {
    if (t - asOf < (to.value - asOf) * 0.06) continue
    out.push({ t, label: new Date(t).getHours() === 0 ? dayLabel(t) : clock(t) })
  }
  return out
})
</script>

<template>
  <section class="vb">
    <div class="vb__facts">
      <div><small>available now</small><b>{{ units(availableNow(kind, win)) }}</b><small>of {{ units(cap.budget) }} budget, {{ cap.total }} accounts</small></div>
      <div v-for="p in paces" :key="p.id">
        <small>{{ p.label }}</small><b>{{ units(p.perDay) }}/day</b>
        <small v-if="dryAt(p.perDay)">pool runs dry {{ when(dryAt(p.perDay)!) }}</small>
        <small v-else>lasts past {{ dayLabel(to) }}</small>
      </div>
      <div class="vb__job">
        <small>planned job (accounts' worth)</small>
        <label><input v-model.number="job" type="range" min="0" :max="Math.max(cap.total * 3, 4)" step="0.05" /> <b>{{ units(job) }}</b></label>
        <small v-if="fits === asOf">fits now</small>
        <small v-else-if="fits">fits after the reset {{ when(fits) }} ({{ inSpan(fits) }})</small>
        <small v-else>does not fit before {{ dayLabel(to) }}</small>
      </div>
    </div>
    <svg :viewBox="`0 0 ${W} ${H}`">
      <template v-for="v in yTicks" :key="v">
        <line :x1="X0" :x2="X1" :y1="y(v)" :y2="y(v)" class="vb__grid" />
        <text :x="X0 - 6" :y="y(v) + 4" text-anchor="end">{{ units(v) }}</text>
      </template>
      <polygon :points="[...stair.map(([t, v]) => `${x(t)},${y(v)}`), `${X1},${Y1}`, `${X0},${Y1}`].join(' ')" class="vb__area" />
      <polyline :points="stair.map(([t, v]) => `${x(t)},${y(v)}`).join(' ')" class="vb__stair" />
      <g v-for="(m, i) in marks" :key="i">
        <circle :cx="x(m.at)" :cy="y(spendableBy(kind, win, m.at))" r="4" :fill="colorOf(m.account)">
          <title>{{ m.account.label }} {{ when(m.at) }}: +{{ units(budgetPct(m.account) / 100) }} spendable again</title>
        </circle>
        <text :x="x(m.at) + 5" :y="y(spendableBy(kind, win, m.at)) - 6" class="vb__mark" :fill="colorOf(m.account)">{{ m.account.label.split(' ')[1] }}</text>
      </g>
      <line v-for="p in paces" :key="p.id" :x1="X0" :y1="y(0)" :x2="x(to)" :y2="y((p.perDay * horizon) / DAY)" class="vb__pace" :class="`vb__pace--${p.id}`" />
      <line :x1="X0" :x2="X1" :y1="y(job)" :y2="y(job)" class="vb__job-line" />
      <circle v-if="fits" :cx="x(fits)" :cy="y(job)" r="5" class="vb__fit" />
      <template v-for="tk in ticks" :key="tk.t">
        <line :x1="x(tk.t)" :x2="x(tk.t)" :y1="Y1" :y2="Y1 + 4" class="vb__grid" />
        <text :x="x(tk.t)" :y="Y1 + 18" text-anchor="middle">{{ tk.label }}</text>
      </template>
      <text :x="X0 + 4" :y="Y1 + 18">now {{ clock(asOf) }}</text>
    </svg>
    <div class="vb__legend">
      <span><i class="vb__sw vb__sw--stair" />spendable by then (accounts' worth)</span>
      <span><i class="vb__sw vb__sw--p24" />spend at 24 h pace</span>
      <span><i class="vb__sw vb__sw--p7" />spend at 7 d pace</span>
      <span><i class="vb__sw vb__sw--job" />planned job</span>
      <span class="vb__muted">dots = resets (letter = account); the 5h window is not in this sum</span>
    </div>
  </section>
</template>

<style scoped>
.vb { display: grid; gap: var(--ui-space-3); }
.vb__facts { display: grid; gap: var(--ui-space-3); grid-template-columns: repeat(auto-fit, minmax(13rem, 1fr)); }
.vb__facts > div { display: grid; gap: 2px; padding: var(--ui-space-3); border: var(--ui-border-width) solid var(--ui-border); border-radius: var(--ui-radius-card); }
.vb__facts b { font-size: var(--ui-text-lg); font-variant-numeric: tabular-nums; }
.vb__facts small { color: var(--ui-muted); font-size: var(--ui-text-xs); }
.vb__job input { inline-size: 70%; vertical-align: middle; }
svg { inline-size: 100%; block-size: auto; font-size: 12px; }
svg text { fill: var(--ui-muted); }
.vb__grid { stroke: var(--ui-divider); }
.vb__area { fill: var(--ui-accent); fill-opacity: 0.1; }
.vb__stair { fill: none; stroke: var(--ui-accent); stroke-width: 2; }
svg .vb__mark { font-weight: 600; }
.vb__pace { stroke-width: 1.5; }
.vb__pace--24h { stroke: var(--ui-warning); stroke-dasharray: 6 4; }
.vb__pace--7d { stroke: var(--ui-ink-2); stroke-dasharray: 2 3; }
.vb__job-line { stroke: var(--ui-danger); stroke-width: 1.5; }
.vb__fit { fill: var(--ui-danger); }
.vb__legend { display: flex; flex-wrap: wrap; gap: var(--ui-space-4); font-size: var(--ui-text-sm); }
.vb__sw { display: inline-block; inline-size: 16px; block-size: 0; margin-inline-end: 6px; vertical-align: middle; border-block-start: 2px solid; }
.vb__sw--stair { border-color: var(--ui-accent); }
.vb__sw--p24 { border-color: var(--ui-warning); border-block-start-style: dashed; }
.vb__sw--p7 { border-color: var(--ui-ink-2); border-block-start-style: dotted; }
.vb__sw--job { border-color: var(--ui-danger); }
.vb__muted { color: var(--ui-muted); }
</style>
