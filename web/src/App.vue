<script setup lang="ts">
// The shell: the sign-in page bare, every other route in the app shell with the connection banner
// and the sign-out; the Pools and Users pages only for admins; a local user changes their password here.
import { computed, reactive, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { RouterView, useRoute, useRouter } from 'vue-router'
import { calls } from './api/api'
import { useLiveConnection } from './api/vue'
import { reasonOf } from './errors'
import { session } from './session'
import AppShell, { type NavItem } from './ui/AppShell/AppShell.vue'
import Button from './ui/Button/Button.vue'
import Dialog from './ui/Dialog/Dialog.vue'
import Field from './ui/Field/Field.vue'
import Icon from './ui/Icon/Icon.vue'
import Input from './ui/Input/Input.vue'
import Toast from './ui/Toast/Toast.vue'
import { toast } from './ui/Toast/toast'
import ConnectionBanner from './ui/blocks/ConnectionBanner/ConnectionBanner.vue'

const { t } = useI18n()
const route = useRoute()
const router = useRouter()
const connection = useLiveConnection()
const admin = computed(() => session.identity.value?.roles?.includes('admin') === true)
const nav = computed<NavItem[]>(() => [
  { label: t('app.nav.overview'), icon: 'grid', to: { name: 'overview' } },
  { label: t('app.nav.accounts'), icon: 'users', to: { name: 'accounts' } },
  { label: t('app.nav.keys'), icon: 'key', to: { name: 'keys' } },
  ...(admin.value ? [{ label: t('app.nav.pools'), icon: 'folder' as const, to: { name: 'pools' } },
    { label: t('app.nav.users'), icon: 'user' as const, to: { name: 'users' } }] : []),
  { label: t('app.nav.audit'), icon: 'history', to: { name: 'audit' } },
])
// govengers/auth's password provider names the identities of the local users.
const local = computed(() => session.identity.value?.provider === 'password')
// The IdP's logout leaves the page; the password one stays, so it goes to the sign-in itself.
async function signOut(): Promise<void> {
  const leavesHere = local.value
  await session.logout()
  if (leavesHere) await router.replace({ name: 'auth.login' })
}

// Changing the own password ends every session of the user, so it signs out right after.
const changing = ref(false)
const changeError = ref('')
const savingPassword = ref(false)
const passwords = reactive({ current: '', next: '' })
function startChange(): void {
  Object.assign(passwords, { current: '', next: '' })
  changeError.value = ''
  changing.value = true
}
async function changePassword(): Promise<void> {
  savingPassword.value = true
  changeError.value = ''
  try {
    await connection.value.call(calls.changePassword, {}, { current: passwords.current, new: passwords.next })
    changing.value = false
    toast({ message: t('app.password.changed') })
    await signOut()
  } catch (error) {
    changeError.value = reasonOf(error)
  }
  savingPassword.value = false
}
</script>

<template>
  <RouterView v-if="route.meta.public" />
  <AppShell v-else :title="t('app.title')" :nav="nav">
    <template #banners>
      <ConnectionBanner />
    </template>
    <template #actions>
      <span class="app-user">{{ session.identity.value?.name ?? session.identity.value?.email }}</span>
      <Button v-if="local" variant="ghost" :label="t('app.password.change')" data-action="changePassword" @click="startChange">
        <template #icon><Icon name="key" /></template>
      </Button>
      <Button variant="ghost" :label="t('ui.signOut')" data-action="logout" @click="signOut">
        <template #icon><Icon name="log-out" /></template>
      </Button>
    </template>
    <RouterView />
  </AppShell>
  <Dialog v-model="changing" :title="t('app.password.title')" size="sm">
    <form id="change-password" class="app-password" @submit.prevent="changePassword">
      <Field :label="t('app.password.current')" required>
        <Input v-model="passwords.current" type="password" name="current" autocomplete="current-password" />
      </Field>
      <Field :label="t('app.password.next')" :hint="t('app.password.nextHint')" :error="changeError || undefined" required>
        <Input v-model="passwords.next" type="password" name="new" autocomplete="new-password" />
      </Field>
    </form>
    <template #actions>
      <Button @click="changing = false">{{ t('ui.cancel') }}</Button>
      <Button variant="primary" type="submit" form="change-password" :loading="savingPassword" data-action="submitPassword">{{ t('app.password.save') }}</Button>
    </template>
  </Dialog>
  <Toast />
</template>

<style scoped>
.app-user { color: var(--ui-muted); font-size: var(--ui-text-sm); }
.app-password { display: grid; gap: var(--ui-space-3); }
@media (max-width: 48rem) {
  .app-user { display: none; }
}
</style>
