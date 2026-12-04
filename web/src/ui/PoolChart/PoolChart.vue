<script setup lang="ts">
// One account kind's pool in one window, drawn from the server's geometry (webpool.go, viewBox
// 0 0 960 280): every account's headroom stacked as a share of the pool, from the range behind the
// last poll through one window length ahead of it, where nothing more is spent and each reset is a
// step up. Resets are marked on top: hollow when seen in the history, filled when ahead.
import { computed, ref } from 'vue'
import type { PoolChartItem } from '@/api/types'
import { clock, percent, until, weekdayTime } from '@/dates'

const props = defineProps<{ pool: PoolChartItem }>()
const X0 = 44
const X1 = 944
const Y0 = 22
const Y1 = 248
const y = (value: number): number => Y1 - (Math.min(Math.max(value, 0), 100) / 100) * (Y1 - Y0)

const bands = computed(() => props.pool.bands ?? [])
const colorOf = (accountId: string): string => {
  const index = bands.value.findIndex((band) => band.accountId === accountId)
  return `var(--ui-series-${(Math.max(index, 0) % 6) + 1})`
}
// The budget's line is drawn where it is under the top somewhere; its label sits above its left end.
const budgetYs = computed(() => props.pool.budgetLine.split(' ').map((point) => Number(point.split(',')[1])))
const showBudget = computed(() => budgetYs.value.some((value) => value > Y0 + 0.05))
const budgetLabelY = computed(() => (budgetYs.value[0] ?? Y0) - 5)
const next = computed(() => (props.pool.resets ?? []).find((reset) => reset.ahead))

const pointer = ref<number | null>(null)
function move(event: PointerEvent): void {
  const svg = event.currentTarget as SVGSVGElement
  const box = svg.getBoundingClientRect()
  const x = ((event.clientX - box.left) / box.width) * 960
  pointer.value = x < X0 || x > X1 ? null : x
}
const readout = computed(() => {
  const x = pointer.value
  const columns = props.pool.columns ?? []
  if (x === null || columns.length === 0) return null
  const column = columns.reduce((best, c) => (Math.abs(c.x - x) < Math.abs(best.x - x) ? c : best))
  const values = column.values ?? []
  return { x: column.x, at: column.at, sum: values.reduce((a, b) => a + b, 0), values }
})
</script>

<template>
  <figure class="pool" :data-pool="`${pool.kind}-${pool.window}`">
    <figcaption class="pool__top">
      <span><b class="pool__available">{{ percent(pool.available) }}</b> of the pool available now
        <span v-if="pool.budget < 100" class="pool__muted">· budget {{ percent(pool.budget) }} after reserves</span></span>
      <span v-if="next" class="pool__muted pool__next">next reset {{ weekdayTime(next.at) }} ({{ until(next.at) }}) · {{ next.email }} gives back {{ percent(next.frees) }}</span>
    </figcaption>
    <svg viewBox="0 0 960 280" role="img" :aria-label="`${pool.title}: ${percent(pool.available)} of the pool available now`"
      @pointermove="move" @pointerleave="pointer = null">
      <rect class="pool__ahead" :x="pool.nowX" :y="Y0" :width="X1 - pool.nowX" :height="Y1 - Y0" />
      <template v-for="value in [0, 50, 100]" :key="value">
        <line class="pool__grid" :x1="X0" :x2="X1" :y1="y(value)" :y2="y(value)" />
        <text :x="X0 - 6" :y="y(value) + 4" text-anchor="end">{{ value }}</text>
      </template>
      <polygon v-for="band in bands" :key="band.accountId" class="pool__band" :points="band.points" :style="{ fill: colorOf(band.accountId) }" />
      <template v-if="showBudget">
        <polyline class="pool__budget" :points="pool.budgetLine" />
        <text class="pool__label" :x="X0 + 4" :y="budgetLabelY">budget {{ percent(pool.budget) }}</text>
      </template>
      <line class="pool__now" :x1="pool.nowX" :x2="pool.nowX" :y1="Y0 - 14" :y2="Y1" />
      <text class="pool__label" :x="pool.nowX + 4" :y="Y0 - 6">now {{ clock(pool.asOf) }}</text>
      <text class="pool__label" :x="X1 - 4" :y="Y1 - 6" text-anchor="end">ahead: if nothing more is spent</text>
      <g v-for="reset in pool.resets ?? []" :key="`${reset.accountId}-${reset.at}`">
        <line class="pool__reset" :class="{ 'pool__reset--seen': !reset.ahead }" :x1="reset.x" :x2="reset.x" :y1="Y0" :y2="Y1" :style="{ stroke: colorOf(reset.accountId) }" />
        <path class="pool__mark" :d="`M${reset.x - 5},${Y0 - 10} L${reset.x + 5},${Y0 - 10} L${reset.x},${Y0 - 2} Z`"
          :style="{ stroke: colorOf(reset.accountId), fill: reset.ahead ? colorOf(reset.accountId) : 'none' }">
          <title>{{ reset.email }}: {{ reset.window }} {{ reset.ahead ? 'resets' : 'reset' }} {{ weekdayTime(reset.at) }}, gives back {{ percent(reset.frees) }} of the pool</title>
        </path>
      </g>
      <template v-for="tick in pool.ticks ?? []" :key="tick.x">
        <line class="pool__grid" :x1="tick.x" :x2="tick.x" :y1="Y1" :y2="Y1 + 4" />
        <text :x="tick.x" :y="Y1 + 18" text-anchor="middle">{{ tick.label }}</text>
      </template>
      <line v-if="readout" class="pool__cursor" :x1="readout.x" :x2="readout.x" :y1="Y0" :y2="Y1" />
    </svg>
    <div class="pool__legend">
      <span v-for="band in bands" :key="band.accountId"><i :style="{ background: colorOf(band.accountId) }" />{{ band.email }}
        <span class="pool__muted">{{ band.plan }} · {{ percent(band.available) }}</span></span>
      <span class="pool__muted">▽ reset seen · ▼ reset ahead</span>
    </div>
    <p class="pool__readout" aria-live="off">
      <template v-if="readout"><b>{{ weekdayTime(readout.at) }}</b> · {{ percent(readout.sum) }} available ·
        {{ bands.map((band, index) => `${band.email} ${percent(readout!.values[index] ?? 0)}`).join(' · ') }}</template>
    </p>
  </figure>
</template>

<style scoped>
.pool { display: grid; gap: var(--ui-space-2); margin: 0; }
.pool__top { display: flex; flex-wrap: wrap; gap: var(--ui-space-2) var(--ui-space-4); align-items: baseline; justify-content: space-between; font-size: var(--ui-text-sm); }
.pool__available { font-size: var(--ui-text-xl); font-variant-numeric: tabular-nums; }
.pool__muted { color: var(--ui-muted); }
svg { display: block; inline-size: 100%; block-size: auto; font-size: var(--ui-text-xs); touch-action: pan-y; }
svg text { fill: var(--ui-muted); }
.pool__grid { stroke: var(--ui-divider); }
.pool__ahead { fill: var(--ui-sunk); }
.pool__band { fill-opacity: 0.6; stroke: var(--ui-surface); stroke-width: 0.5; }
.pool__budget { fill: none; stroke: var(--ui-ink-2); stroke-dasharray: 6 4; }
.pool__now { stroke: var(--ui-ink); stroke-width: 1.5; }
.pool__reset { stroke-opacity: 0.6; }
.pool__reset--seen { stroke-dasharray: 2 3; stroke-opacity: 0.4; }
.pool__cursor { stroke: var(--ui-ink); stroke-opacity: 0.4; }
svg .pool__label { fill: var(--ui-ink-2); }
.pool__legend { display: flex; flex-wrap: wrap; gap: var(--ui-space-2) var(--ui-space-4); font-size: var(--ui-text-sm); }
.pool__legend i { display: inline-block; inline-size: var(--ui-space-2); block-size: var(--ui-space-2); margin-inline-end: var(--ui-space-1); border-radius: var(--ui-radius-pill); }
.pool__readout { margin: 0; min-block-size: 1.4em; font-size: var(--ui-text-sm); font-variant-numeric: tabular-nums; }
</style>
