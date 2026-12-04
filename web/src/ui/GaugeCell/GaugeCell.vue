<script setup lang="ts">
// One limit window in a table cell, as the loopback dashboard shows it: the percent, the reset
// countdown, a bar, and the reserve's stop marked on the bar.
import { computed } from 'vue'
import type { GaugeItem } from '@/api/types'
import { percent, until } from '@/dates'

const props = defineProps<{ gauge?: GaugeItem | undefined; reserve?: number | undefined }>()
const severity = computed(() => {
  const gauge = props.gauge
  if (gauge === undefined) return ''
  if (gauge.severity === 'critical' || gauge.severity === 'severe' || gauge.percent >= 95) return 'critical'
  if (gauge.severity === 'warning' || gauge.percent >= 80) return 'warning'
  return ''
})
const width = computed(() => `${Math.min(Math.max(props.gauge?.percent ?? 0, 0), 100)}%`)
// What the account keeps of this window now: its reserve, less while the reserve runs down.
const kept = computed(() => props.gauge?.keep ?? props.reserve ?? 0)
const stop = computed(() => `${100 - kept.value}%`)
</script>

<template>
  <span v-if="gauge === undefined" class="gauge gauge--none">-</span>
  <span v-else class="gauge" :class="severity !== '' ? `gauge--${severity}` : ''">
    <span class="gauge__numbers">
      <span class="gauge__percent">{{ percent(gauge.percent) }}</span>
      <span v-if="gauge.resetsAt" class="gauge__reset">resets {{ until(gauge.resetsAt) }}</span>
    </span>
    <span class="gauge__bar" role="presentation">
      <i class="gauge__fill" :style="{ inlineSize: width }"></i>
      <b v-if="kept > 0" class="gauge__stop" :style="{ insetInlineStart: stop }" :title="`${percent(kept)} kept in reserve`"></b>
    </span>
  </span>
</template>

<style scoped>
.gauge { display: grid; gap: var(--ui-space-1); min-inline-size: 7rem; }
.gauge--none { color: var(--ui-muted); }
.gauge__numbers { display: flex; gap: var(--ui-space-2); align-items: baseline; }
.gauge__percent { font-variant-numeric: tabular-nums; font-weight: var(--ui-weight-medium); }
.gauge__reset { color: var(--ui-muted); font-size: var(--ui-text-xs); }
.gauge__bar { position: relative; display: block; block-size: var(--ui-space-1); border-radius: var(--ui-radius-pill); background: var(--ui-sunk); overflow: hidden; }
.gauge__fill { position: absolute; inset-block: 0; inset-inline-start: 0; background: var(--ui-accent); border-radius: var(--ui-radius-pill); }
.gauge--warning .gauge__fill { background: var(--ui-warning); }
.gauge--critical .gauge__fill { background: var(--ui-danger); }
.gauge__stop { position: absolute; inset-block: 0; inline-size: var(--ui-border-width); background: var(--ui-ink); }
</style>
