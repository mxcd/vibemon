<script setup lang="ts">
// PROTOTYPE variant A, "Pool timeline": the headroom of every account stacked, from the past range
// through now into one window length ahead (assuming nothing more is spent), so each reset shows
// as a step up. Reset markers on top: hollow = seen in the history, filled = ahead.
import { computed, ref } from 'vue'
import {
  asOf, availableAt, availableNow, capacity, clock, colorOf, dayLabel, HOUR, inSpan, length, ofKind, resets, units, when,
  type Kind, type Win,
} from './model'

const props = defineProps<{ kind: Kind; win: Win; past: number }>()
const W = 960
const H = 280
const X0 = 44
const X1 = 944
const Y0 = 22
const Y1 = 248
const ahead = computed(() => length[props.win])
const from = computed(() => asOf - props.past)
const to = computed(() => asOf + ahead.value)
const list = computed(() => ofKind(props.kind, props.win))
const cap = computed(() => capacity(props.kind, props.win))
const x = (t: number): number => X0 + ((t - from.value) / (to.value - from.value)) * (X1 - X0)
const y = (v: number): number => Y1 - (v / Math.max(cap.value.total, 1)) * (Y1 - Y0)

const steps = computed(() => {
  const n = 320
  const out: number[] = []
  for (let i = 0; i <= n; i++) out.push(from.value + ((to.value - from.value) * i) / n)
  // the exact reset instants, so a step is vertical and not a slope
  for (const r of marks.value) out.push(r.at - 1, r.at)
  out.push(asOf)
  return out.filter((t) => t >= from.value && t <= to.value).sort((a, b) => a - b)
})

const marks = computed(() => resets(props.kind, props.win, from.value, to.value))

const bands = computed(() => {
  const base = steps.value.map(() => 0)
  return list.value.map((a) => {
    const top = steps.value.map((t, i) => base[i]! + (availableAt(a, props.win, t) ?? 0))
    const pts = [
      ...steps.value.map((t, i) => `${x(t).toFixed(1)},${y(top[i]!).toFixed(1)}`),
      ...steps.value.map((t, i) => `${x(t).toFixed(1)},${y(base[i]!).toFixed(1)}`).reverse(),
    ]
    top.forEach((v, i) => (base[i] = v))
    return { account: a, points: pts.join(' ') }
  })
})

const ticks = computed(() => {
  const span = to.value - from.value
  const step = span <= 30 * HOUR ? 4 * HOUR : span <= 5 * 24 * HOUR ? 12 * HOUR : 24 * HOUR
  const out: { t: number; label: string }[] = []
  const start = new Date(from.value)
  start.setMinutes(0, 0, 0)
  start.setHours(0)
  for (let t = start.getTime(); t <= to.value; t += step) {
    if (t < from.value) continue
    const d = new Date(t)
    out.push({ t, label: d.getHours() === 0 ? dayLabel(t) : clock(t) })
  }
  return out
})

const next = computed(() => marks.value.find((m) => m.future && !m.recurring))
const hover = ref<number | null>(null)
function move(event: PointerEvent): void {
  const svg = event.currentTarget as SVGSVGElement
  const box = svg.getBoundingClientRect()
  const px = ((event.clientX - box.left) / box.width) * W
  if (px < X0 || px > X1) return void (hover.value = null)
  hover.value = from.value + ((px - X0) / (X1 - X0)) * (to.value - from.value)
}
const readout = computed(() => {
  const t = hover.value
  if (t === null) return null
  const rows = list.value.map((a) => ({ a, v: availableAt(a, props.win, t) }))
  return { t, rows, sum: rows.reduce((s, r) => s + (r.v ?? 0), 0) }
})
</script>

<template>
  <section class="va">
    <header class="va__head">
      <div class="va__big"><b>{{ units(availableNow(kind, win)) }}</b> of {{ units(cap.budget) }} accounts available now</div>
      <div v-if="next" class="va__next">next reset {{ when(next.at) }} ({{ inSpan(next.at) }}) · {{ next.account.label }} gives back +{{ units(next.freed) }}</div>
    </header>
    <svg :viewBox="`0 0 ${W} ${H}`" @pointermove="move" @pointerleave="hover = null">
      <rect :x="x(asOf)" :y="Y0" :width="X1 - x(asOf)" :height="Y1 - Y0" class="va__future" />
      <line v-for="v in [0, cap.total / 2, cap.total]" :key="v" :x1="X0" :x2="X1" :y1="y(v)" :y2="y(v)" class="va__grid" />
      <text v-for="v in [0, cap.total / 2, cap.total]" :key="'l' + v" :x="X0 - 6" :y="y(v) + 4" text-anchor="end">{{ units(v) }}</text>
      <polygon v-for="b in bands" :key="b.account.id" :points="b.points" :fill="colorOf(b.account)" class="va__band" />
      <line :x1="X0" :x2="X1" :y1="y(cap.budget)" :y2="y(cap.budget)" class="va__budget" />
      <text :x="X0 + 4" :y="y(cap.budget) - 5" class="va__note">pool budget {{ units(cap.budget) }} (after reserves)</text>
      <line :x1="x(asOf)" :x2="x(asOf)" :y1="Y0 - 14" :y2="Y1" class="va__now" />
      <text :x="x(asOf) + 4" :y="Y0 - 6" class="va__note">now {{ clock(asOf) }}</text>
      <text :x="X1 - 4" :y="Y1 - 6" text-anchor="end" class="va__note">ahead: if nothing more is spent</text>
      <g v-for="(m, i) in marks" :key="i">
        <line :x1="x(m.at)" :x2="x(m.at)" :y1="Y0" :y2="Y1" :stroke="colorOf(m.account)" class="va__reset" :class="{ 'va__reset--past': !m.future }" />
        <path :d="`M${x(m.at) - 5},${Y0 - 10} L${x(m.at) + 5},${Y0 - 10} L${x(m.at)},${Y0 - 2} Z`" :fill="m.future ? colorOf(m.account) : 'none'" :stroke="colorOf(m.account)">
          <title>{{ m.account.label }} reset {{ when(m.at) }}: +{{ units(m.freed) }}{{ m.recurring ? ' (if spent by then)' : '' }}</title>
        </path>
      </g>
      <template v-for="tk in ticks" :key="tk.t">
        <line :x1="x(tk.t)" :x2="x(tk.t)" :y1="Y1" :y2="Y1 + 4" class="va__grid" />
        <text :x="x(tk.t)" :y="Y1 + 18" text-anchor="middle">{{ tk.label }}</text>
      </template>
      <line v-if="readout" :x1="x(readout.t)" :x2="x(readout.t)" :y1="Y0" :y2="Y1" class="va__cursor" />
    </svg>
    <div class="va__legend">
      <span v-for="a in list" :key="a.id"><i :style="{ background: colorOf(a) }" />{{ a.label }}<small v-if="a.reserve"> keeps {{ a.reserve }} %</small></span>
      <span class="va__hint">▽ reset seen · ▼ reset ahead</span>
    </div>
    <div v-if="readout" class="va__readout">
      <b>{{ when(readout.t) }}</b> · {{ units(readout.sum) }} available ·
      <span v-for="r in readout.rows" :key="r.a.id">{{ r.a.label }} {{ r.v === null ? '-' : units(r.v) }} </span>
    </div>
  </section>
</template>

<style scoped>
.va { display: grid; gap: var(--ui-space-2); }
.va__head { display: flex; flex-wrap: wrap; gap: var(--ui-space-4); align-items: baseline; justify-content: space-between; }
.va__big b { font-size: var(--ui-text-xl); font-variant-numeric: tabular-nums; }
.va__next { color: var(--ui-muted); font-size: var(--ui-text-sm); }
svg { inline-size: 100%; block-size: auto; font-size: 12px; }
svg text { fill: var(--ui-muted); }
.va__grid { stroke: var(--ui-divider); }
.va__future { fill: var(--ui-sunk); }
.va__band { fill-opacity: 0.55; stroke: var(--ui-surface); stroke-width: 0.5; }
.va__budget { stroke: var(--ui-ink-2); stroke-dasharray: 6 4; }
.va__now { stroke: var(--ui-ink); stroke-width: 1.5; }
.va__reset { stroke-width: 1; stroke-opacity: 0.6; }
.va__reset--past { stroke-dasharray: 2 3; stroke-opacity: 0.4; }
.va__cursor { stroke: var(--ui-ink); stroke-opacity: 0.4; }
svg .va__note { fill: var(--ui-ink-2); }
.va__legend { display: flex; flex-wrap: wrap; gap: var(--ui-space-4); font-size: var(--ui-text-sm); }
.va__legend i { display: inline-block; inline-size: 10px; block-size: 10px; margin-inline-end: 6px; border-radius: 2px; }
.va__legend small, .va__hint { color: var(--ui-muted); }
.va__readout { font-size: var(--ui-text-sm); font-variant-numeric: tabular-nums; min-block-size: 1.4em; }
</style>
