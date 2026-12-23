<script setup lang="ts">
// Accounts: add an account (a pasted login, setup-token or API key), and for each account the user
// manages its reserve, who it is shared with, and its removal; for admins the order lists.
import { computed, reactive, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { calls, live } from '@/api/api'
import type { AccountItem } from '@/api/types'
import { useLive, useLiveConnection, useLiveList } from '@/api/vue'
import { percent } from '@/dates'
import { reasonOf } from '@/errors'
import Badge from '@/ui/Badge/Badge.vue'
import Button from '@/ui/Button/Button.vue'
import Card from '@/ui/Card/Card.vue'
import Dialog from '@/ui/Dialog/Dialog.vue'
import EmptyState from '@/ui/EmptyState/EmptyState.vue'
import Field from '@/ui/Field/Field.vue'
import Icon from '@/ui/Icon/Icon.vue'
import Input from '@/ui/Input/Input.vue'
import Page from '@/ui/Page/Page.vue'
import PageHeader from '@/ui/PageHeader/PageHeader.vue'
import Select from '@/ui/Select/Select.vue'
import Textarea from '@/ui/Textarea/Textarea.vue'
import { toast } from '@/ui/Toast/toast'

const { t } = useI18n()
const connection = useLiveConnection()
const overview = useLive(live.overview)
const me = useLive(live.me)
const users = useLiveList(live.users)

const admin = computed(() => me.data.value?.admin === true)
const canWrite = computed(() => me.data.value?.scopes?.includes('write') === true)
const accounts = computed(() => overview.data.value?.accounts ?? [])
const managed = computed(() => accounts.value.filter((account) => admin.value || account.ownerId === me.data.value?.id))
const nameOf = computed(() => new Map(users.items.value.map((user) => [user.id, user.name !== '' ? user.name : user.email])))

async function attempt(action: () => Promise<unknown>, done: string): Promise<boolean> {
  try {
    await action()
    toast({ message: done, variant: 'success' })
    return true
  } catch (error) {
    toast({ message: t('app.failed', { message: reasonOf(error) }), variant: 'danger' })
    return false
  }
}

// Adding an account.
const adding = ref(false)
const form = reactive({ kind: 'claude', method: 'login', credential: '', email: '', name: '', budget: 0 })
const kinds = [{ value: 'claude', label: 'Claude' }, { value: 'codex', label: 'Codex (ChatGPT)' }]
const methods = computed(() => [
  { value: 'login', label: t('app.accounts.methods.login') },
  ...(form.kind === 'claude' ? [{ value: 'token', label: t('app.accounts.methods.token') }] : []),
  { value: 'key', label: t('app.accounts.methods.key') },
])
watch(() => form.kind, () => { if (form.kind === 'codex' && form.method === 'token') form.method = 'login' })
const saving = ref(false)
const addError = ref('')
async function addAccount(): Promise<void> {
  saving.value = true
  addError.value = ''
  let ok = true
  try {
    await connection.value.call(calls.addAccount, {}, {
    kind: form.kind as 'claude' | 'codex', method: form.method as 'login' | 'token' | 'key', credential: form.credential,
    ...(form.email !== '' ? { email: form.email } : {}), ...(form.name !== '' ? { name: form.name } : {}),
    ...(form.method === 'key' ? { budgetUsd: Number(form.budget) || 0 } : {}),
    })
    toast({ message: t('app.accounts.added'), variant: 'success' })
  } catch (error) {
    ok = false
    addError.value = reasonOf(error)
  }
  saving.value = false
  if (ok) {
    adding.value = false
    Object.assign(form, { credential: '', email: '', name: '', budget: 0 })
  }
}

// Reserve, shares and removal of a managed account.
const reserves = reactive<Record<string, number>>({})
const reserveMins = reactive<Record<string, number>>({})
watch(managed, (list) => {
  for (const account of list) {
    reserves[account.id] ??= account.reserve
    reserveMins[account.id] ??= account.reserveMin
  }
}, { immediate: true })
const shareTo = reactive<Record<string, string | null>>({})
const candidates = (account: AccountItem) => users.items.value
  .filter((user) => user.id !== account.ownerId && !(account.sharedWith ?? []).includes(user.id) && user.active)
  .map((user) => ({ value: user.id, label: user.email !== '' ? `${user.name} (${user.email})` : user.name }))
const removing = ref<AccountItem | undefined>()

const saveReserve = (account: AccountItem) => attempt(() => connection.value.call(calls.setReserve, { id: account.id }, { percent: Number(reserves[account.id]) || 0, min: Number(reserveMins[account.id]) || 0 }), t('app.accounts.saved'))
const share = async (account: AccountItem) => {
  const userId = shareTo[account.id]
  if (userId === null || userId === undefined) return
  if (await attempt(() => connection.value.call(calls.shareAccount, { id: account.id }, { userId }), t('app.accounts.saved'))) shareTo[account.id] = null
}
const unshare = (account: AccountItem, userId: string) => attempt(() => connection.value.call(calls.unshareAccount, { id: account.id, userId }, undefined), t('app.accounts.saved'))
async function remove(): Promise<void> {
  const account = removing.value
  if (account === undefined) return
  if (await attempt(() => connection.value.call(calls.removeAccount, { id: account.id }, undefined), t('app.accounts.removed'))) removing.value = undefined
}

// The order lists (admins).
const orders = reactive<Record<'claude' | 'codex', string[]>>({ claude: [], codex: [] })
watch(() => overview.data.value, (data) => {
  orders.claude = [...(data?.order ?? [])]
  orders.codex = [...(data?.codexOrder ?? [])]
}, { immediate: true })
const label = (key: string): string => (key === 'auto' ? 'auto' : accounts.value.find((account) => account.id === key)?.email ?? key)
const missing = (kind: 'claude' | 'codex') => accounts.value.filter((account) => account.kind === kind && !orders[kind].includes(account.id))
function move(kind: 'claude' | 'codex', index: number, by: number): void {
  const list = orders[kind]
  const target = index + by
  if (target < 0 || target >= list.length) return
  const [entry] = list.splice(index, 1)
  list.splice(target, 0, entry!)
}
const saveOrder = (kind: 'claude' | 'codex') => attempt(() => connection.value.call(calls.setOrder, { kind }, { keys: [...orders[kind]] }), t('app.accounts.saved'))
</script>

<template>
  <Page data-page="accounts">
    <PageHeader :title="t('app.nav.accounts')">
      <template #actions>
        <Button v-if="canWrite" variant="primary" data-action="addAccount" @click="adding = true">
          <template #icon><Icon name="plus" /></template>
          {{ t('app.accounts.add') }}
        </Button>
      </template>
    </PageHeader>

    <h2 class="accounts__heading">{{ t('app.accounts.manageable') }}</h2>
    <EmptyState v-if="!overview.loading.value && managed.length === 0" :title="t('app.overview.noAccounts')" :description="t('app.overview.noAccountsHint')" icon="users" />
    <div class="accounts__list">
      <Card v-for="account in managed" :key="account.id" :data-account="account.id">
        <template #header>
          <div class="accounts__heading-block">
            <h3 class="accounts__email">{{ account.email }}</h3>
            <!-- under the heading, never beside it: a long email keeps whole words (review round 3, finding 6) -->
            <span class="accounts__badges">
              <Badge size="sm">{{ account.kind }}</Badge>
              <Badge v-if="account.ownerId === me.data.value?.id" variant="accent" size="sm">{{ t('app.accounts.owned') }}</Badge>
              <Badge v-else-if="!account.ownerId" size="sm">{{ t('app.accounts.admins') }}</Badge>
              <Badge v-else size="sm" data-owner>{{ t('app.accounts.ownedBy', { name: nameOf.get(account.ownerId) ?? '?' }) }}</Badge>
              <Badge v-for="pool in account.pools ?? []" :key="pool" size="sm" data-named-pool>{{ t('app.pools.badge', { name: pool }) }}</Badge>
            </span>
          </div>
        </template>
        <div class="accounts__body">
          <p class="accounts__meta">{{ account.plan }}<template v-if="account.apiKey"> · API key</template><template v-if="account.reserve > 0"> · keeps {{ percent(account.reserve) }}<template v-if="account.reserveMin < account.reserve">, runs down to {{ percent(account.reserveMin) }}</template></template></p>
          <form v-if="admin" class="accounts__row" @submit.prevent="saveReserve(account)">
            <Field :label="t('app.accounts.reserve')">
              <Input v-model="reserves[account.id]" type="number" min="0" max="100" step="5" name="reserve" size="sm" />
            </Field>
            <Field :label="t('app.accounts.reserveMin')" :hint="t('app.accounts.reserveMinHint')">
              <Input v-model="reserveMins[account.id]" type="number" min="0" max="100" step="5" name="reserveMin" size="sm" />
            </Field>
            <Button type="submit" size="sm" data-action="setReserve">{{ t('app.accounts.saveReserve') }}</Button>
          </form>
          <div class="accounts__shares">
            <span class="accounts__label">{{ t('app.columns.sharedWith') }}</span>
            <span v-if="(account.sharedWith ?? []).length === 0" class="accounts__none">-</span>
            <span v-for="userId in account.sharedWith ?? []" :key="userId" class="accounts__share">
              {{ nameOf.get(userId) ?? userId }}
              <Button variant="ghost" size="sm" :label="`${t('app.accounts.unshare')} ${nameOf.get(userId) ?? userId}`" data-action="unshareAccount" @click="unshare(account, userId)">
                <template #icon><Icon name="x" /></template>
              </Button>
            </span>
          </div>
          <form class="accounts__row" @submit.prevent="share(account)">
            <Field :label="t('app.accounts.shareWith')">
              <Select v-model="shareTo[account.id]" :options="candidates(account)" placeholder="-" name="shareWith" size="sm" />
            </Field>
            <Button type="submit" size="sm" :disabled="!shareTo[account.id]" data-action="shareAccount">{{ t('app.accounts.share') }}</Button>
          </form>
        </div>
        <template #footer>
          <Button variant="danger" size="sm" data-action="removeAccount" @click="removing = account">
            <template #icon><Icon name="trash" /></template>
            {{ t('app.accounts.remove') }}
          </Button>
        </template>
      </Card>
    </div>

    <template v-if="admin">
      <h2 class="accounts__heading">{{ t('app.accounts.order') }}</h2>
      <p class="accounts__meta">{{ t('app.accounts.orderHint') }}</p>
      <div class="accounts__orders">
        <Card v-for="kind in (['claude', 'codex'] as const)" :key="kind" :title="kind === 'claude' ? 'Claude' : 'Codex'" :data-order="kind">
          <ol class="accounts__order">
            <li v-for="(key, index) in orders[kind]" :key="key">
              <span>{{ label(key) }}</span>
              <Button variant="ghost" size="sm" :label="t('app.accounts.up')" @click="move(kind, index, -1)"><template #icon><Icon name="arrow-up" /></template></Button>
              <Button variant="ghost" size="sm" :label="t('app.accounts.down')" @click="move(kind, index, 1)"><template #icon><Icon name="arrow-down" /></template></Button>
              <Button variant="ghost" size="sm" :label="t('ui.delete')" @click="orders[kind].splice(index, 1)"><template #icon><Icon name="x" /></template></Button>
            </li>
          </ol>
          <div class="accounts__row">
            <Button v-for="account in missing(kind)" :key="account.id" size="sm" @click="orders[kind].push(account.id)">+ {{ account.email }}</Button>
            <Button v-if="kind === 'claude' && !orders.claude.includes('auto')" size="sm" @click="orders.claude.push('auto')">{{ t('app.accounts.addAuto') }}</Button>
          </div>
          <template #footer>
            <Button variant="primary" size="sm" data-action="setOrder" @click="saveOrder(kind)">{{ t('app.accounts.saveOrder') }}</Button>
          </template>
        </Card>
      </div>
    </template>

    <Dialog v-model="adding" :title="t('app.accounts.add')" size="md">
      <form id="add-account" class="accounts__form" @submit.prevent="addAccount">
        <Field :label="t('app.accounts.kind')"><Select v-model="form.kind" :options="kinds" name="kind" /></Field>
        <Field :label="t('app.accounts.method')"><Select v-model="form.method" :options="methods" name="method" /></Field>
        <Field v-if="form.method === 'token' || (form.kind === 'codex' && form.method === 'login')" :label="t('app.accounts.email')" :required="form.method === 'token'">
          <Input v-model="form.email" type="email" name="email" autocomplete="off" />
        </Field>
        <Field v-if="form.method === 'key'" :label="t('app.accounts.name')" required><Input v-model="form.name" name="name" autocomplete="off" /></Field>
        <Field v-if="form.method === 'key'" :label="t('app.accounts.budget')"><Input v-model="form.budget" type="number" min="0" name="budget" /></Field>
        <Field :label="t('app.accounts.credential')" :hint="t('app.accounts.credentialHint')" :error="addError || undefined" required>
          <Textarea v-model="form.credential" name="credential" :rows="5" />
        </Field>
      </form>
      <template #actions>
        <Button @click="adding = false">{{ t('ui.cancel') }}</Button>
        <Button variant="primary" type="submit" form="add-account" :loading="saving" data-action="submitAccount">{{ t('app.accounts.add') }}</Button>
      </template>
    </Dialog>

    <Dialog :model-value="removing !== undefined" :title="t('app.accounts.removeTitle')" :description="t('app.accounts.removeText')" variant="danger" size="sm"
      @update:model-value="(open: boolean) => { if (!open) removing = undefined }">
      <p>{{ removing?.email }}</p>
      <template #actions>
        <Button @click="removing = undefined">{{ t('ui.cancel') }}</Button>
        <Button variant="danger" data-action="confirmRemove" @click="remove">{{ t('app.accounts.remove') }}</Button>
      </template>
    </Dialog>
  </Page>
</template>

<style scoped>
.accounts__heading { margin: var(--ui-space-6) 0 var(--ui-space-3); font-size: var(--ui-text-lg); }
.accounts__list, .accounts__orders { display: grid; gap: var(--ui-space-4); grid-template-columns: repeat(auto-fill, minmax(20rem, 1fr)); }
.accounts__heading-block { display: grid; gap: var(--ui-space-2); min-inline-size: 0; }
.accounts__email { margin: 0; font-size: var(--ui-text-md); overflow-wrap: break-word; }
.accounts__badges { display: flex; flex-wrap: wrap; gap: var(--ui-space-1); }
.accounts__body, .accounts__form { display: grid; gap: var(--ui-space-3); }
.accounts__meta { margin: 0; color: var(--ui-muted); font-size: var(--ui-text-sm); }
.accounts__row { display: flex; flex-wrap: wrap; gap: var(--ui-space-2); align-items: end; }
.accounts__shares { display: flex; flex-wrap: wrap; gap: var(--ui-space-2); align-items: center; }
.accounts__label { color: var(--ui-muted); font-size: var(--ui-text-sm); }
.accounts__none { color: var(--ui-muted); }
.accounts__share { display: inline-flex; align-items: center; gap: var(--ui-space-1); padding-inline-start: var(--ui-space-2); border: var(--ui-border-width) solid var(--ui-border); border-radius: var(--ui-radius-pill); }
.accounts__order { display: grid; gap: var(--ui-space-1); margin: 0 0 var(--ui-space-3); padding-inline-start: var(--ui-space-5); }
.accounts__order li > span { margin-inline-end: var(--ui-space-2); }
</style>
