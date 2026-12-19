<script setup lang="ts">
// The sign-in page: the IdP first; the local users an admin created sign in with their username and
// password behind "Sign in with a password". Signed in already, it goes back.
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { useRoute, useRouter } from 'vue-router'
import { providers, session } from './session'
import Banner from './ui/Banner/Banner.vue'
import LoginForm, { type LoginCredentials, type LoginProvider } from './ui/blocks/LoginForm/LoginForm.vue'
import { safeRedirect } from './ui/session'

const { t } = useI18n()
const route = useRoute()
const router = useRouter()
const redirect = computed(() => safeRedirect(route.query['redirect']))
const loginProviders = computed<LoginProvider[]>(() => providers.map((provider) => ({ name: provider.name, label: provider.label, href: session.loginHref(provider, redirect.value) })))
const failed = computed(() => route.query['code'] !== undefined)

async function login(credentials: LoginCredentials) {
  const answer = await session.login(credentials)
  if (answer.challenge === undefined) await router.replace(redirect.value)
  return answer
}
</script>

<template>
  <main class="login" data-page="auth.login">
    <div class="login__column">
      <p class="login__intro">{{ t('app.signInIntro') }}</p>
      <Banner v-if="failed" variant="danger">{{ t('app.loginFailed') }}</Banner>
      <LoginForm :title="t('app.title')" :providers="loginProviders" layout="sso" :login="login" />
    </div>
  </main>
</template>

<style scoped>
.login { display: grid; place-items: center; min-height: 100dvh; padding: var(--ui-space-4); }
.login__column { display: grid; gap: var(--ui-space-4); width: min(100%, 26rem); }
.login__intro { margin: 0; color: var(--ui-muted); }
</style>
