<script setup lang="ts">
// Named pools (admins): one card per pool with how many of its accounts are ready, its accounts and
// the pooled keys authorized on it, each put in and taken out on its own.
import { computed, reactive, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { calls, live } from '@/api/api'
import { ApiError } from '@/api/runtime'
import type { NamedPoolKeyItem, NamedPoolSettingItem } from '@/api/types'
import { useLive, useLiveConnection } from '@/api/vue'
import { reasonOf } from '@/errors'
import Badge from '@/ui/Badge/Badge.vue'
import Banner from '@/ui/Banner/Banner.vue'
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
import { toast } from '@/ui/Toast/toast'
import { candidatesOf, membersOf, readiness } from './pools'

const { t } = useI18n()
const connection = useLiveConnection()
const settings = useLive(live.namedPoolSettings)
const pools = computed(() => settings.data.value?.pools ?? [])
const accounts = computed(() => settings.data.value?.accounts ?? [])
const keys = computed(() => settings.data.value?.keys ?? [])

async function attempt(action: () => Promise<unknown>): Promise<boolean> {
  try {
    await action()
    return true
  } catch (error) {
    toast({ message: t('app.failed', { message: reasonOf(error) }), variant: 'danger' })
    return false
  }
}

const accountOptions = (pool: NamedPoolSettingItem) => candidatesOf(accounts.value, pool.accounts)
  .map((account) => ({ value: account.id, label: `${account.name} (${account.kind})` }))
const keyOptions = (pool: NamedPoolSettingItem) => candidatesOf(keys.value, pool.keys)
  .map((key) => ({ value: key.id, label: `${key.name} ${key.prefix} (${key.user})` }))

// What each card's two selects hold, by pool id.
const accountToAdd = reactive<Record<string, string | null>>({})
const keyToAdd = reactive<Record<string, string | null>>({})
async function addAccount(pool: NamedPoolSettingItem): Promise<void> {
  const id = accountToAdd[pool.id]
  if (!id) return
  if (await attempt(() => connection.value.call(calls.addNamedPoolAccount, { id: pool.id, accountId: id }, undefined))) accountToAdd[pool.id] = null
}
async function addKey(pool: NamedPoolSettingItem): Promise<void> {
  const id = keyToAdd[pool.id]
  if (!id) return
  if (await attempt(() => connection.value.call(calls.addNamedPoolKey, { id: pool.id, keyId: id }, undefined))) keyToAdd[pool.id] = null
}
const removeAccount = (pool: NamedPoolSettingItem, id: string) => attempt(() => connection.value.call(calls.removeNamedPoolAccount, { id: pool.id, accountId: id }, undefined))

// Taking a key off a pool and deleting a pool end runs, so both are confirmed first.
const withdrawing = ref<{ pool: NamedPoolSettingItem, key: NamedPoolKeyItem }>()
async function withdraw(): Promise<void> {
  const asked = withdrawing.value
  if (asked === undefined) return
  if (await attempt(() => connection.value.call(calls.removeNamedPoolKey, { id: asked.pool.id, keyId: asked.key.id }, undefined))) withdrawing.value = undefined
}
const deleting = ref<NamedPoolSettingItem>()
// The list may lose the pool before the call of our own delete has answered: that is no news to say.
let removing = false
async function remove(): Promise<void> {
  const pool = deleting.value
  if (pool === undefined) return
  removing = true
  const done = await attempt(() => connection.value.call(calls.deleteNamedPool, { id: pool.id }, undefined))
  removing = false
  if (done) deleting.value = undefined
  else closeGone()
}

// One dialog makes a pool and renames one: a name is chosen once, the title can change.
const editing = ref(false)
const renamed = ref<NamedPoolSettingItem>()
const form = reactive({ name: '', title: '' })
const saving = ref(false)
const errors = ref<Record<string, string>>({})
const failure = ref('')
function edit(pool?: NamedPoolSettingItem): void {
  renamed.value = pool
  Object.assign(form, { name: pool?.name ?? '', title: pool?.title ?? '' })
  errors.value = {}
  failure.value = ''
  editing.value = true
}
// A dialog is about one pool, by id. Deleted meanwhile, also when another of its name took its place,
// the dialog closes and says so.
function closeGone(): void {
  if (settings.data.value === undefined) return
  const gone = (pool: NamedPoolSettingItem) => !pools.value.some((known) => known.id === pool.id)
  const lost: NamedPoolSettingItem[] = []
  if (editing.value && renamed.value !== undefined && gone(renamed.value)) {
    lost.push(renamed.value)
    editing.value = false
  }
  if (withdrawing.value !== undefined && gone(withdrawing.value.pool)) {
    lost.push(withdrawing.value.pool)
    withdrawing.value = undefined
  }
  if (!removing && deleting.value !== undefined && gone(deleting.value)) {
    lost.push(deleting.value)
    deleting.value = undefined
  }
  for (const pool of lost) toast({ message: t('app.pools.gone', { name: pool.name }), variant: 'danger' })
}
watch(pools, closeGone)
async function save(): Promise<void> {
  saving.value = true
  errors.value = {}
  failure.value = ''
  const pool = renamed.value
  try {
    if (pool === undefined) await connection.value.call(calls.createNamedPool, {}, { name: form.name.trim(), title: form.title.trim() })
    else await connection.value.call(calls.renameNamedPool, { id: pool.id }, { title: form.title.trim() })
    editing.value = false
  } catch (error) {
    if (error instanceof ApiError && error.status === 409) errors.value = { name: t('app.pools.nameTaken') }
    else if (error instanceof ApiError && (error.fields['name'] !== undefined || error.fields['title'] !== undefined)) errors.value = { ...error.fields }
    else failure.value = reasonOf(error)
  }
  saving.value = false
}
</script>

<template>
  <Page data-page="pools">
    <PageHeader :title="t('app.nav.pools')" :subtitle="t('app.pools.intro')">
      <template #actions>
        <Button variant="primary" data-action="createPool" @click="edit()">
          <template #icon><Icon name="plus" /></template>
          {{ t('app.pools.create') }}
        </Button>
      </template>
    </PageHeader>

    <Banner v-if="settings.error.value" variant="danger">{{ settings.error.value.message }}</Banner>
    <EmptyState v-else-if="!settings.loading.value && pools.length === 0" :title="t('app.pools.none')" :description="t('app.pools.noneHint')" icon="folder" />
    <div class="pools__list">
      <Card v-for="pool in pools" :key="pool.id" :data-pool-card="pool.name">
        <template #header>
          <div class="pools__heading-block">
            <h2 class="pools__title">{{ pool.title }}</h2>
            <span class="pools__meta"><code>{{ pool.name }}</code></span>
          </div>
        </template>
        <div class="pools__body">
          <p class="pools__meta">{{ readiness(pool.kinds) }}</p>

          <section class="pools__section" data-members="accounts">
            <h3 class="pools__label">{{ t('app.pools.accounts') }}</h3>
            <ul class="pools__members">
              <li v-for="account in membersOf(accounts, pool.accounts)" :key="account.id">
                <span class="pools__member">{{ account.name }} <Badge size="sm">{{ account.kind }}</Badge></span>
                <Button variant="ghost" size="sm" :label="t('app.pools.removeFrom', { name: account.name })" data-action="removePoolAccount" @click="removeAccount(pool, account.id)">
                  <template #icon><Icon name="x" /></template>
                </Button>
              </li>
              <li v-if="membersOf(accounts, pool.accounts).length === 0" class="pools__meta">{{ t('app.pools.noAccounts') }}</li>
            </ul>
            <form v-if="accountOptions(pool).length > 0" class="pools__row" @submit.prevent="addAccount(pool)">
              <Field :label="t('app.pools.addAccount')">
                <Select v-model="accountToAdd[pool.id]" :options="accountOptions(pool)" placeholder="-" name="poolAccount" size="sm" />
              </Field>
              <Button type="submit" size="sm" :disabled="!accountToAdd[pool.id]" data-action="addPoolAccount">{{ t('app.pools.add') }}</Button>
            </form>
          </section>

          <section class="pools__section" data-members="keys">
            <h3 class="pools__label">{{ t('app.pools.keys') }}</h3>
            <ul class="pools__members">
              <li v-for="key in membersOf(keys, pool.keys)" :key="key.id">
                <span class="pools__member">{{ key.name }} <code class="pools__meta">{{ key.prefix }}</code> <span class="pools__meta">{{ key.user }}</span></span>
                <Button variant="ghost" size="sm" :label="t('app.pools.withdrawFrom', { name: key.name })" data-action="removePoolKey" @click="withdrawing = { pool, key }">
                  <template #icon><Icon name="x" /></template>
                </Button>
              </li>
              <li v-if="membersOf(keys, pool.keys).length === 0" class="pools__meta">{{ t('app.pools.noKeys') }}</li>
            </ul>
            <form v-if="keyOptions(pool).length > 0" class="pools__row" @submit.prevent="addKey(pool)">
              <Field :label="t('app.pools.addKey')">
                <Select v-model="keyToAdd[pool.id]" :options="keyOptions(pool)" placeholder="-" name="poolKey" size="sm" />
              </Field>
              <Button type="submit" size="sm" :disabled="!keyToAdd[pool.id]" data-action="addPoolKey">{{ t('app.pools.add') }}</Button>
            </form>
          </section>
        </div>
        <template #footer>
          <Button size="sm" data-action="renamePool" @click="edit(pool)">
            <template #icon><Icon name="pencil" /></template>
            {{ t('app.pools.rename') }}
          </Button>
          <Button variant="danger" size="sm" data-action="deletePool" @click="deleting = pool">
            <template #icon><Icon name="trash" /></template>
            {{ t('app.pools.delete') }}
          </Button>
        </template>
      </Card>
    </div>

    <Dialog v-model="editing" :title="renamed ? t('app.pools.renameTitle', { name: renamed.name }) : t('app.pools.create')" size="sm">
      <form id="edit-pool" class="pools__form" @submit.prevent="save">
        <Banner v-if="failure" variant="danger">{{ failure }}</Banner>
        <Field v-if="!renamed" :label="t('app.pools.name')" :hint="t('app.pools.nameHint')" :error="errors['name']" required>
          <Input v-model="form.name" name="name" autocomplete="off" maxlength="63" />
        </Field>
        <Field :label="t('app.pools.title')" :error="errors['title']" required>
          <Input v-model="form.title" name="title" autocomplete="off" maxlength="100" />
        </Field>
      </form>
      <template #actions>
        <Button @click="editing = false">{{ t('ui.cancel') }}</Button>
        <Button variant="primary" type="submit" form="edit-pool" :loading="saving" data-action="submitPool">{{ renamed ? t('app.pools.save') : t('ui.create') }}</Button>
      </template>
    </Dialog>

    <Dialog :model-value="withdrawing !== undefined" :title="t('app.pools.withdrawTitle', { name: withdrawing?.key.name ?? '', prefix: withdrawing?.key.prefix ?? '' })" :description="t('app.pools.withdrawText')" variant="danger" size="sm"
      @update:model-value="(open: boolean) => { if (!open) withdrawing = undefined }">
      <template #actions>
        <Button @click="withdrawing = undefined">{{ t('ui.cancel') }}</Button>
        <Button variant="danger" data-action="confirmWithdraw" @click="withdraw">{{ t('app.pools.withdraw') }}</Button>
      </template>
    </Dialog>

    <Dialog :model-value="deleting !== undefined" :title="t('app.pools.deleteTitle', { name: deleting?.title ?? '' })" :description="t('app.pools.deleteText')" variant="danger" size="sm"
      @update:model-value="(open: boolean) => { if (!open) deleting = undefined }">
      <template #actions>
        <Button @click="deleting = undefined">{{ t('ui.cancel') }}</Button>
        <Button variant="danger" data-action="confirmDeletePool" @click="remove">{{ t('app.pools.delete') }}</Button>
      </template>
    </Dialog>
  </Page>
</template>

<style scoped>
.pools__list { display: grid; gap: var(--ui-space-4); grid-template-columns: repeat(auto-fill, minmax(min(22rem, 100%), 1fr)); }
.pools__heading-block { display: grid; gap: var(--ui-space-1); min-inline-size: 0; }
.pools__title { margin: 0; font-size: var(--ui-text-md); overflow-wrap: break-word; }
.pools__body, .pools__section, .pools__form { display: grid; gap: var(--ui-space-3); grid-template-columns: minmax(0, 1fr); }
.pools__body > p { margin: 0; }
.pools__meta { color: var(--ui-muted); font-size: var(--ui-text-sm); }
.pools__label { margin: 0; font-size: var(--ui-text-sm); font-weight: var(--ui-weight-medium); }
.pools__members { display: grid; gap: var(--ui-space-1); margin: 0; padding: 0; list-style: none; }
.pools__members li { display: flex; align-items: center; justify-content: space-between; gap: var(--ui-space-2); }
.pools__member { min-inline-size: 0; overflow-wrap: anywhere; }
.pools__row { display: flex; align-items: flex-end; gap: var(--ui-space-2); }
.pools__row > :first-child { flex: 1; min-inline-size: 0; }
</style>
