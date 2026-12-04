<script setup lang="ts">
// One limit window over the range, drawn from the server's geometry (webchart.go, viewBox
// 0 0 320 106): the grid, the 80 and 95 lines outside the kept band, the reserve's band and line
// (sloped while the reserve runs down),
// the pool's stop, the window's schedule, the usage line and its end; the reset under the title.
import { computed } from 'vue'
import type { ChartItem } from '@/api/types'
import { percent, until, weekdayTime } from '@/dates'

const props = defineProps<{ chart: ChartItem }>()
const plotX0 = 28
const plotX1 = 312
const y = (value: number): number => 86 - (Math.min(Math.max(value, 0), 100) / 100) * 80
const pace = computed(() => (props.chart.pace !== '' ? `${props.chart.pace} · ${props.chart.paceWord}` : props.chart.paceWord))
const severity = computed(() => (props.chart.class !== '' ? `chart--${props.chart.class}` : ''))
</script>

<template>
  <figure class="chart" :class="severity" :data-chart="chart.id">
    <figcaption class="chart__top">
      <b>{{ chart.title }}</b>
      <span v-if="pace" class="chart__pace">{{ pace }}</span>
      <span class="chart__percent">{{ percent(chart.percent) }}</span>
      <span v-if="chart.resetsAt" class="chart__resets">resets {{ weekdayTime(chart.resetsAt) }} · {{ until(chart.resetsAt) }}</span>
    </figcaption>
    <svg viewBox="0 0 320 106" role="img" :aria-label="`${chart.title} over the range, now ${percent(chart.percent)}`">
      <polygon v-if="chart.keptArea" class="chart__kept" :points="chart.keptArea" />
      <line v-for="value in [0, 50, 100]" :key="value" class="chart__grid" :x1="plotX0" :x2="plotX1" :y1="y(value)" :y2="y(value)" />
      <line v-if="chart.warnY !== undefined" class="chart__warn" :x1="plotX0" :x2="plotX1" :y1="chart.warnY" :y2="chart.warnY" />
      <line v-if="chart.criticalY !== undefined" class="chart__critical" :x1="plotX0" :x2="plotX1" :y1="chart.criticalY" :y2="chart.criticalY" />
      <text x="23" :y="y(100)" dy="4" text-anchor="end">100</text>
      <text x="23" :y="y(50)" dy="4" text-anchor="end">50</text>
      <text x="23" :y="y(0)" text-anchor="end">0</text>
      <polyline v-if="chart.keepLine" class="chart__budget" :points="chart.keepLine" />
      <line v-if="chart.stop > 0" class="chart__budget" :x1="plotX0" :x2="plotX1" :y1="chart.stopY" :y2="chart.stopY" />
      <line v-if="chart.schedule" class="chart__schedule" :x1="chart.schedule.x1" :y1="chart.schedule.y1" :x2="chart.schedule.x2" :y2="chart.schedule.y2" />
      <template v-for="tick in chart.ticks ?? []" :key="tick.x">
        <line class="chart__grid" :x1="tick.x" :x2="tick.x" y1="86" y2="90" />
        <text :x="tick.x" y="103" text-anchor="middle">{{ tick.label }}</text>
      </template>
      <polyline v-for="(points, index) in chart.lines ?? []" :key="index" class="chart__line" :points="points" />
      <circle class="chart__end" :cx="chart.endX" :cy="chart.endY" r="3" />
      <text v-if="chart.keepLine" class="chart__keep" x="32" :y="chart.keepLabelY">keep {{ percent(chart.reserve) }}<template v-if="chart.runsDown"> → {{ percent(chart.runsDownTo) }}</template></text>
      <text v-if="chart.stop > 0" class="chart__keep" x="309" :y="chart.stopLabelY" text-anchor="end">pool stops at {{ percent(chart.stop) }}</text>
    </svg>
  </figure>
</template>

<style scoped>
.chart { margin: 0; padding: var(--ui-space-3); border: var(--ui-border-width) solid var(--ui-border); border-radius: var(--ui-radius-card); background: var(--ui-surface); }
.chart__top { display: flex; flex-wrap: wrap; gap: var(--ui-space-1) var(--ui-space-2); align-items: baseline; margin-block-end: var(--ui-space-2); font-size: var(--ui-text-sm); }
.chart__resets { flex-basis: 100%; color: var(--ui-muted); font-size: var(--ui-text-xs); }
.chart__pace { color: var(--ui-muted); }
.chart__percent { margin-inline-start: auto; font-variant-numeric: tabular-nums; }
svg { display: block; inline-size: 100%; block-size: auto; font-size: var(--ui-text-xs); }
svg text { fill: var(--ui-muted); }
.chart__grid { stroke: var(--ui-divider); }
.chart__warn { stroke: var(--ui-warning); stroke-dasharray: 2 3; }
.chart__critical { stroke: var(--ui-danger); stroke-dasharray: 2 3; }
.chart__kept { fill: var(--ui-sunk); }
.chart__budget { fill: none; stroke: var(--ui-ink-2); }
.chart__schedule { stroke: var(--ui-muted); stroke-dasharray: 4 3; }
.chart__line { fill: none; stroke: var(--ui-accent); stroke-width: 1.5; }
.chart--warning .chart__line { stroke: var(--ui-warning); }
.chart--critical .chart__line { stroke: var(--ui-danger); }
.chart__end { fill: var(--ui-accent); }
svg .chart__keep { fill: var(--ui-ink-2); }
</style>
