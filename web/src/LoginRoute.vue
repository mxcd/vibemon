<script setup lang="ts">
// The sign-in page: vibemon serve has one way in, its IdP. Signed in already, it goes back.
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { useRoute } from 'vue-router'
import { providers, session } from './session'
import Banner from './ui/Banner/Banner.vue'
import Button from './ui/Button/Button.vue'
import Card from './ui/Card/Card.vue'
import { safeRedirect } from './ui/session'

const { t } = useI18n()
const route = useRoute()
const redirect = computed(() => safeRedirect(route.query['redirect']))
const href = computed(() => session.loginHref(providers[0]!, redirect.value))
const failed = computed(() => route.query['code'] !== undefined)
</script>

<template>
  <main class="login" data-page="auth.login">
    <Card class="login__card">
      <h1 class="login__title">{{ t('app.title') }}</h1>
      <p class="login__intro">{{ t('app.signInIntro') }}</p>
      <Banner v-if="failed" variant="danger">{{ t('app.loginFailed') }}</Banner>
      <Button variant="primary" block :href="href" data-action="login">{{ t('app.signIn') }}</Button>
    </Card>
  </main>
</template>

<style scoped>
.login { display: grid; place-items: center; min-height: 100dvh; padding: var(--ui-space-4); }
.login__card { width: min(100%, 26rem); }
.login__title { margin: 0 0 var(--ui-space-2); font-size: var(--ui-text-2xl); }
.login__intro { margin: 0 0 var(--ui-space-4); color: var(--ui-muted); }
.login__card :deep(.ui-banner) { margin-bottom: var(--ui-space-4); }
</style>
