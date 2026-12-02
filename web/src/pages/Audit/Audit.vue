<script setup lang="ts">
// Audit log: every change through the API, newest first; an admin sees everyone's.
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { live } from '@/api/api'
import { useLiveList } from '@/api/vue'
import { dateTime } from '@/dates'
import Badge from '@/ui/Badge/Badge.vue'
import Card from '@/ui/Card/Card.vue'
import Page from '@/ui/Page/Page.vue'
import PageHeader from '@/ui/PageHeader/PageHeader.vue'
import Table, { type TableColumn } from '@/ui/Table/Table.vue'

const { t } = useI18n()
const audit = useLiveList(live.auditLog)
const columns = computed<TableColumn[]>(() => [
  { key: 'at', label: t('app.columns.at') },
  { key: 'actor', label: t('app.columns.actor') },
  { key: 'action', label: t('app.columns.action') },
  { key: 'parameters', label: '', hideOnPhone: true },
  { key: 'status', label: t('app.columns.result'), align: 'end' },
])
</script>

<template>
  <Page width="full" data-page="audit">
    <PageHeader :title="t('app.nav.audit')" />
    <Card flush>
      <Table :columns="columns" :rows="audit.items.value" row-key="id" :loading="audit.loading.value" frameless :caption="t('app.nav.audit')">
        <template #cell-at="{ row }">{{ dateTime(row.at) }}</template>
        <template #cell-parameters="{ row }"><code class="audit__parameters">{{ row.parameters === '{}' || row.parameters === 'null' ? '' : row.parameters }}</code></template>
        <template #cell-status="{ row }"><Badge :variant="row.status < 400 ? 'success' : 'danger'" size="sm">{{ row.status }}</Badge></template>
      </Table>
    </Card>
  </Page>
</template>

<style scoped>
.audit__parameters { font-size: var(--ui-text-xs); overflow-wrap: anywhere; }
</style>
