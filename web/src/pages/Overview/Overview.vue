<script setup lang="ts">
// Overview: the accounts the user may use with their windows, the rundown charts over a range, and
// the runs on them; all live, pushed as polls land and requests pass the proxy.
import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { calls, live, type RundownParameters } from '@/api/api'
import type { AccountItem, RunItem } from '@/api/types'
import { useLive, useLiveConnection } from '@/api/vue'
import GaugeCell from '@/ui/GaugeCell/GaugeCell.vue'
import PoolChart from '@/ui/PoolChart/PoolChart.vue'
import RundownChart from '@/ui/RundownChart/RundownChart.vue'
import { count, dateTime, dollars } from '@/dates'
import { reasonOf } from '@/errors'
import Badge from '@/ui/Badge/Badge.vue'
import Banner from '@/ui/Banner/Banner.vue'
import Button from '@/ui/Button/Button.vue'
import Card from '@/ui/Card/Card.vue'
import EmptyState from '@/ui/EmptyState/EmptyState.vue'
import Icon from '@/ui/Icon/Icon.vue'
import Page from '@/ui/Page/Page.vue'
import PageHeader from '@/ui/PageHeader/PageHeader.vue'
import Table, { type TableColumn } from '@/ui/Table/Table.vue'
import Tabs from '@/ui/Tabs/Tabs.vue'
import { toast } from '@/ui/Toast/toast'

const { t } = useI18n()
const connection = useLiveConnection()
const overview = useLive(live.overview)
const range = ref<NonNullable<RundownParameters['range']>>('24h')
const rundown = useLive(live.rundown, () => ({ range: range.value }))
const me = useLive(live.me)
const canWrite = computed(() => me.data.value?.scopes?.includes('write') === true)

const accounts = computed(() => overview.data.value?.accounts ?? [])
const runs = computed(() => overview.data.value?.runs ?? [])
const emailOf = computed(() => new Map(accounts.value.map((account) => [account.id, account.email])))
const pools = computed(() => rundown.data.value?.pools ?? [])
// The pool's window: the week, the per-model window (named after its model) and the 5h window,
// as far as the accounts have them.
const poolWindow = ref<string>('weekly')
const poolWindows = computed(() => {
  const seen = new Map<string, string>()
  for (const pool of pools.value) if (!seen.has(pool.window)) seen.set(pool.window, pool.title)
  return ['weekly', 'model', 'session'].filter((value) => seen.has(value)).map((value) => ({ value, label: seen.get(value)! }))
})
const shownPools = computed(() => pools.value.filter((pool) => pool.window === poolWindow.value))
const ranges = computed(() => (rundown.data.value?.ranges ?? ['1h', '6h', '12h', '24h', '3d', '7d', '14d']).map((value) => ({ value, label: value })))

const accountColumns = computed<TableColumn[]>(() => [
  { key: 'email', label: t('app.columns.account') },
  { key: 'status', label: t('app.columns.status') },
  { key: 'session', label: t('app.columns.session') },
  { key: 'weekly', label: t('app.columns.weekly') },
  { key: 'model', label: t('app.columns.model'), hideOnPhone: true },
  { key: 'liveRuns', label: t('app.columns.runs'), align: 'end', hideOnPhone: true },
])
const runColumns = computed<TableColumn[]>(() => [
  { key: 'id', label: t('app.columns.run') },
  { key: 'account', label: t('app.columns.account') },
  { key: 'lastAt', label: t('app.columns.lastAt') },
  { key: 'tokens', label: t('app.columns.usage'), align: 'end', hideOnPhone: true },
  { key: 'cost', label: t('app.columns.cost'), align: 'end', hideOnPhone: true },
])

type Status = { label: string; variant: 'success' | 'warning' | 'danger' | 'neutral' }
function status(account: AccountItem): Status {
  if (account.needsReauth) return { label: t('app.status.reauth'), variant: 'danger' }
  if (account.benchedUntil !== undefined && Date.parse(account.benchedUntil) > Date.now()) return { label: `${t('app.status.benched')} ${dateTime(account.benchedUntil)}`, variant: 'warning' }
  if (account.error !== undefined && account.error !== '') return { label: t('app.status.error'), variant: 'warning' }
  return { label: t('app.status.ok'), variant: 'success' }
}

function tokens(run: RunItem): number {
  return (run.usage ?? []).reduce((sum, usage) => sum + Object.values(usage.tokens ?? {}).reduce((a, b) => a + b, 0), 0)
}

function cost(run: RunItem): number {
  return (run.usage ?? []).reduce((sum, usage) => sum + Object.values(usage.costMicroUsd ?? {}).reduce((a, b) => a + b, 0), 0)
}

const refreshing = ref(false)
async function refresh(): Promise<void> {
  refreshing.value = true
  try {
    await connection.value.call(calls.refreshUsage, {}, undefined)
    toast({ message: t('app.refreshed'), variant: 'success' })
  } catch (error) {
    toast({ message: t('app.failed', { message: reasonOf(error) }), variant: 'danger' })
  } finally {
    refreshing.value = false
  }
}
</script>

<template>
  <Page width="full" data-page="overview">
    <PageHeader :title="t('app.nav.overview')">
      <template #actions>
        <Button v-if="canWrite" :loading="refreshing" data-action="refreshUsage" @click="refresh">
          <template #icon><Icon name="refresh" /></template>
          {{ t('app.refresh') }}
        </Button>
      </template>
    </PageHeader>

    <Banner v-if="overview.error.value" variant="danger">{{ overview.error.value.message }}</Banner>

    <section class="overview__section" aria-labelledby="overview-accounts">
      <h2 id="overview-accounts" class="overview__heading">{{ t('app.overview.accounts') }}</h2>
      <Card flush>
        <Table :columns="accountColumns" :rows="accounts" row-key="id" :loading="overview.loading.value" frameless :caption="t('app.overview.accounts')">
          <template #cell-email="{ row }">
            <span class="overview__account">
              <span>{{ row.email }}</span>
              <span class="overview__meta"><Badge size="sm">{{ row.kind }}</Badge> {{ row.plan }}<template v-if="row.apiKey"> · API key</template></span>
            </span>
          </template>
          <template #cell-status="{ row }"><Badge :variant="status(row).variant" size="sm" :title="row.error">{{ status(row).label }}</Badge></template>
          <template #cell-session="{ row }"><GaugeCell :gauge="row.usage?.session" :reserve="row.reserve" /></template>
          <template #cell-weekly="{ row }"><GaugeCell :gauge="row.usage?.weekly" :reserve="row.reserve" /></template>
          <template #cell-model="{ row }"><GaugeCell :gauge="row.usage?.scoped" :reserve="row.reserve" /></template>
          <template #empty>
            <EmptyState :title="t('app.overview.noAccounts')" :description="t('app.overview.noAccountsHint')" icon="users" />
          </template>
        </Table>
      </Card>
    </section>

    <section class="overview__section" aria-labelledby="overview-rundown">
      <div class="overview__bar">
        <h2 id="overview-rundown" class="overview__heading">{{ t('app.overview.rundown') }}</h2>
        <Tabs v-model="range" :items="ranges" size="sm" :label="t('app.overview.rundown')" />
      </div>
      <Card v-if="pools.length > 0" :title="t('app.overview.pool')" data-section="pool">
        <div class="overview__pools">
          <p class="overview__hint">{{ t('app.overview.poolHint') }}</p>
          <Tabs v-model="poolWindow" :items="poolWindows" size="sm" :label="t('app.overview.poolWindow')" />
          <div v-for="pool in shownPools" :key="pool.id" class="overview__pool">
            <h3 class="overview__chart-title">{{ t(`app.overview.poolOf.${pool.kind}`) }} <Badge size="sm">{{ pool.title }}</Badge></h3>
            <PoolChart :pool="pool" />
          </div>
        </div>
      </Card>
      <EmptyState v-if="!rundown.loading.value && (rundown.data.value?.rows ?? []).length === 0" :title="t('app.overview.noCharts')"
        :description="t('app.overview.noChartsHint')" icon="clock" />
      <div v-for="row in rundown.data.value?.rows ?? []" :key="row.accountId" class="overview__charts" :data-account="row.accountId">
        <h3 class="overview__chart-title">{{ row.email }} <Badge size="sm">{{ row.kind }}</Badge></h3>
        <div class="overview__chart-grid">
          <RundownChart v-for="chart in row.charts ?? []" :key="chart.id" :chart="chart" />
        </div>
      </div>
    </section>

    <section class="overview__section" aria-labelledby="overview-runs">
      <h2 id="overview-runs" class="overview__heading">{{ t('app.overview.runs') }}</h2>
      <Card flush>
        <Table :columns="runColumns" :rows="runs" row-key="id" :loading="overview.loading.value" frameless :caption="t('app.overview.runs')">
          <template #cell-id="{ row }">
            <span class="overview__run">
              <code>{{ row.id.slice(0, 8) }}</code>
              <Badge v-if="row.pool" size="sm" data-named-pool>{{ t('app.pools.badge', { name: row.pool }) }}</Badge>
              <Badge v-if="row.inFlight > 0" variant="accent" size="sm" dot>working</Badge>
              <Badge v-else-if="row.live" size="sm">idle</Badge>
            </span>
          </template>
          <template #cell-account="{ row }">{{ emailOf.get(row.account) ?? row.account }}</template>
          <template #cell-lastAt="{ row }">{{ dateTime(row.lastAt) }}</template>
          <template #cell-tokens="{ row }">{{ count(tokens(row)) }}</template>
          <template #cell-cost="{ row }">{{ dollars(cost(row)) }}</template>
          <template #empty><EmptyState :title="t('app.overview.noRuns')" icon="list" /></template>
        </Table>
      </Card>
    </section>
  </Page>
</template>

<style scoped>
.overview__section { display: grid; gap: var(--ui-space-3); margin-block-end: var(--ui-space-8); }
.overview__heading { margin: 0; font-size: var(--ui-text-lg); }
.overview__bar { display: flex; flex-wrap: wrap; gap: var(--ui-space-3); align-items: center; justify-content: space-between; }
.overview__account { display: grid; gap: var(--ui-space-1); }
.overview__meta { color: var(--ui-muted); font-size: var(--ui-text-xs); }
.overview__run { display: inline-flex; gap: var(--ui-space-2); align-items: center; }
.overview__charts { display: grid; gap: var(--ui-space-2); }
.overview__chart-title { margin: 0; font-size: var(--ui-text-md); font-weight: var(--ui-weight-medium); }
.overview__pools { display: grid; gap: var(--ui-space-4); }
.overview__pool { display: grid; gap: var(--ui-space-2); }
.overview__hint { margin: 0; color: var(--ui-muted); font-size: var(--ui-text-sm); }
.overview__chart-grid { display: grid; gap: var(--ui-space-3); grid-template-columns: repeat(auto-fill, minmax(18rem, 1fr)); }
</style>
