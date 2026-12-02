<script setup lang="ts">
// The shell: the sign-in page bare, every other route in the app shell with the connection banner
// and the sign-out; the Users page only for admins.
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { RouterView, useRoute } from 'vue-router'
import { session } from './session'
import AppShell, { type NavItem } from './ui/AppShell/AppShell.vue'
import Button from './ui/Button/Button.vue'
import Icon from './ui/Icon/Icon.vue'
import Toast from './ui/Toast/Toast.vue'
import ConnectionBanner from './ui/blocks/ConnectionBanner/ConnectionBanner.vue'

const { t } = useI18n()
const route = useRoute()
const admin = computed(() => session.identity.value?.roles?.includes('admin') === true)
const nav = computed<NavItem[]>(() => [
  { label: t('app.nav.overview'), icon: 'grid', to: { name: 'overview' } },
  { label: t('app.nav.accounts'), icon: 'users', to: { name: 'accounts' } },
  { label: t('app.nav.keys'), icon: 'key', to: { name: 'keys' } },
  ...(admin.value ? [{ label: t('app.nav.users'), icon: 'user' as const, to: { name: 'users' } }] : []),
  { label: t('app.nav.audit'), icon: 'history', to: { name: 'audit' } },
])
const signOut = (): void => { void session.logout() }
</script>

<template>
  <RouterView v-if="route.meta.public" />
  <AppShell v-else :title="t('app.title')" :nav="nav">
    <template #banners>
      <ConnectionBanner />
    </template>
    <template #actions>
      <span class="app-user">{{ session.identity.value?.name ?? session.identity.value?.email }}</span>
      <Button variant="ghost" :label="t('ui.signOut')" data-action="logout" @click="signOut">
        <template #icon><Icon name="log-out" /></template>
      </Button>
    </template>
    <RouterView />
  </AppShell>
  <Toast />
</template>

<style scoped>
.app-user { color: var(--ui-muted); font-size: var(--ui-text-sm); }
@media (max-width: 48rem) {
  .app-user { display: none; }
}
</style>
