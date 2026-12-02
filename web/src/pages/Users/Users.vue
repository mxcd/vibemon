<script setup lang="ts">
// Users (admins): who signed in, their role and whether they may still sign in.
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { calls, live } from '@/api/api'
import type { UserItem } from '@/api/types'
import { useLive, useLiveConnection, useLiveList } from '@/api/vue'
import { dateTime } from '@/dates'
import { reasonOf } from '@/errors'
import Badge from '@/ui/Badge/Badge.vue'
import Button from '@/ui/Button/Button.vue'
import Card from '@/ui/Card/Card.vue'
import Page from '@/ui/Page/Page.vue'
import PageHeader from '@/ui/PageHeader/PageHeader.vue'
import Switch from '@/ui/Switch/Switch.vue'
import Table, { type TableColumn } from '@/ui/Table/Table.vue'
import { toast } from '@/ui/Toast/toast'

const { t } = useI18n()
const connection = useLiveConnection()
const users = useLiveList(live.users)
const me = useLive(live.me)
const admin = computed(() => me.data.value?.admin === true)
const columns = computed<TableColumn[]>(() => [
  { key: 'name', label: t('app.columns.name') },
  { key: 'email', label: t('app.columns.email'), hideOnPhone: true },
  { key: 'role', label: t('app.columns.role') },
  { key: 'active', label: t('app.columns.active') },
  { key: 'lastLoginAt', label: t('app.columns.lastLogin'), hideOnPhone: true },
])

async function attempt(action: () => Promise<unknown>): Promise<void> {
  try {
    await action()
  } catch (error) {
    toast({ message: t('app.failed', { message: reasonOf(error) }), variant: 'danger' })
  }
}
const toggleRole = (user: UserItem) => attempt(() => connection.value.call(calls.setUserRole, { id: user.id }, { role: user.role === 'admin' ? 'user' : 'admin' }))
const setActive = (user: UserItem, active: boolean) => attempt(() => connection.value.call(calls.setUserActive, { id: user.id }, { active }))
</script>

<template>
  <Page data-page="users">
    <PageHeader :title="t('app.nav.users')" />
    <Card flush>
      <Table :columns="columns" :rows="users.items.value" row-key="id" :loading="users.loading.value" frameless :caption="t('app.nav.users')">
        <template #cell-role="{ row }">
          <span class="users__role">
            <Badge :variant="row.role === 'admin' ? 'accent' : 'neutral'" size="sm">{{ t(`app.users.${row.role}`) }}</Badge>
            <Button v-if="admin && row.id !== me.data.value?.id" size="sm" variant="ghost" data-action="setUserRole" @click="toggleRole(row)">
              {{ row.role === 'admin' ? t('app.users.makeUser') : t('app.users.makeAdmin') }}
            </Button>
          </span>
        </template>
        <template #cell-active="{ row }">
          <Switch :model-value="row.active" :disabled="!admin || row.id === me.data.value?.id" :label="t('app.columns.active')" name="active"
            @update:model-value="(value: boolean) => setActive(row, value)" />
        </template>
        <template #cell-lastLoginAt="{ row }">{{ dateTime(row.lastLoginAt) }}</template>
      </Table>
    </Card>
  </Page>
</template>

<style scoped>
.users__role { display: inline-flex; gap: var(--ui-space-2); align-items: center; }
</style>
