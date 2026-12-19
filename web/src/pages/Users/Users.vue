<script setup lang="ts">
// Users (admins): who signed in, their role and whether they may still sign in; the local users,
// who sign in with a username and a password: created here, their password shown once and reset here.
import { computed, reactive, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { calls, live } from '@/api/api'
import type { UserItem } from '@/api/types'
import { useLive, useLiveConnection, useLiveList } from '@/api/vue'
import { dateTime } from '@/dates'
import { reasonOf } from '@/errors'
import Badge from '@/ui/Badge/Badge.vue'
import Banner from '@/ui/Banner/Banner.vue'
import Button from '@/ui/Button/Button.vue'
import Card from '@/ui/Card/Card.vue'
import Dialog from '@/ui/Dialog/Dialog.vue'
import Field from '@/ui/Field/Field.vue'
import Input from '@/ui/Input/Input.vue'
import Page from '@/ui/Page/Page.vue'
import PageHeader from '@/ui/PageHeader/PageHeader.vue'
import Select from '@/ui/Select/Select.vue'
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

// A new local user; the password the server generated is shown once, in the same dialog.
const creating = ref(false)
const saving = ref(false)
const createError = ref('')
const form = reactive({ username: '', name: '', email: '', role: 'user' })
const roles = computed(() => [{ value: 'user', label: t('app.users.user') }, { value: 'admin', label: t('app.users.admin') }])
function startCreate(): void {
  Object.assign(form, { username: '', name: '', email: '', role: 'user' })
  createError.value = ''
  creating.value = true
}
async function createLocal(): Promise<void> {
  saving.value = true
  createError.value = ''
  try {
    const created = await connection.value.call(calls.createLocalUser, {}, { username: form.username.trim(), name: form.name.trim(), email: form.email.trim(), role: form.role })
    creating.value = false
    show(created.username ?? form.username, created.password)
  } catch (error) {
    createError.value = reasonOf(error)
  }
  saving.value = false
}

// Resetting a local user's password: confirmed first, the new one shown once.
const resetting = ref<UserItem>()
async function resetPassword(): Promise<void> {
  const user = resetting.value
  if (user === undefined) return
  resetting.value = undefined
  await attempt(async () => {
    const reset = await connection.value.call(calls.resetPassword, { id: user.id }, undefined)
    show(user.username ?? user.name, reset.password)
  })
}

// The password just generated; closing forgets it at once, the title keeps the name while the dialog fades out.
const shownOpen = ref(false)
const shown = reactive({ username: '', password: '' })
function show(username: string, password: string): void {
  Object.assign(shown, { username, password })
  shownOpen.value = true
}
function forgetShown(): void {
  shownOpen.value = false
  shown.password = ''
}
</script>

<template>
  <Page data-page="users">
    <PageHeader :title="t('app.nav.users')">
      <template #actions>
        <Button v-if="admin" variant="primary" data-action="createLocalUser" @click="startCreate">{{ t('app.users.createLocal') }}</Button>
      </template>
    </PageHeader>
    <Card flush>
      <Table :columns="columns" :rows="users.items.value" row-key="id" :loading="users.loading.value" frameless :caption="t('app.nav.users')">
        <template #cell-name="{ row }">
          <span class="users__name">
            {{ row.name }}
            <Badge v-if="row.local" size="sm" variant="neutral" :title="t('app.users.localHint')">{{ t('app.users.local', { username: row.username }) }}</Badge>
          </span>
        </template>
        <template #cell-role="{ row }">
          <span class="users__role">
            <Badge :variant="row.role === 'admin' ? 'accent' : 'neutral'" size="sm">{{ t(`app.users.${row.role}`) }}</Badge>
            <Button v-if="admin && row.id !== me.data.value?.id" size="sm" variant="ghost" data-action="setUserRole" @click="toggleRole(row)">
              {{ row.role === 'admin' ? t('app.users.makeUser') : t('app.users.makeAdmin') }}
            </Button>
            <Button v-if="admin && row.local" size="sm" variant="ghost" data-action="resetPassword" @click="resetting = row">{{ t('app.users.resetPassword') }}</Button>
          </span>
        </template>
        <template #cell-active="{ row }">
          <Switch :model-value="row.active" :disabled="!admin || row.id === me.data.value?.id" :label="t('app.columns.active')" name="active"
            @update:model-value="(value: boolean) => setActive(row, value)" />
        </template>
        <template #cell-lastLoginAt="{ row }">{{ dateTime(row.lastLoginAt) }}</template>
      </Table>
    </Card>

    <Dialog v-model="creating" :title="t('app.users.createLocal')" :description="t('app.users.createLocalHint')" size="md">
      <form id="create-local-user" class="users__form" @submit.prevent="createLocal">
        <Field :label="t('app.users.username')" :hint="t('app.users.usernameHint')" :error="createError || undefined" required>
          <Input v-model="form.username" name="username" autocomplete="off" />
        </Field>
        <Field :label="t('app.columns.name')"><Input v-model="form.name" name="name" autocomplete="off" /></Field>
        <Field :label="t('app.columns.email')"><Input v-model="form.email" type="email" name="email" autocomplete="off" /></Field>
        <Field :label="t('app.columns.role')"><Select v-model="form.role" :options="roles" name="role" /></Field>
      </form>
      <template #actions>
        <Button @click="creating = false">{{ t('ui.cancel') }}</Button>
        <Button variant="primary" type="submit" form="create-local-user" :loading="saving" data-action="submitLocalUser">{{ t('app.users.create') }}</Button>
      </template>
    </Dialog>

    <Dialog :model-value="resetting !== undefined" :title="t('app.users.resetTitle', { name: resetting?.name ?? '' })" :description="t('app.users.resetText')" variant="danger" size="sm"
      @update:model-value="(open: boolean) => { if (!open) resetting = undefined }">
      <template #actions>
        <Button @click="resetting = undefined">{{ t('ui.cancel') }}</Button>
        <Button variant="danger" data-action="confirmResetPassword" @click="resetPassword">{{ t('app.users.resetPassword') }}</Button>
      </template>
    </Dialog>

    <Dialog :model-value="shownOpen" :title="t('app.users.passwordTitle', { username: shown.username })" size="md" persistent>
      <div class="users__form">
        <Banner variant="warning">{{ t('app.users.passwordOnce') }}</Banner>
        <Field :label="t('app.users.password')">
          <Input :model-value="shown.password" name="password" readonly autocomplete="off" spellcheck="false" />
        </Field>
      </div>
      <template #actions>
        <Button variant="primary" data-action="passwordDone" @click="forgetShown">{{ t('ui.done') }}</Button>
      </template>
    </Dialog>
  </Page>
</template>

<style scoped>
.users__name, .users__role { display: inline-flex; flex-wrap: wrap; gap: var(--ui-space-2); align-items: center; }
.users__form { display: grid; gap: var(--ui-space-3); }
</style>
