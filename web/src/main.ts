// The dashboard of vibemon serve (govengers/ui templates/project/main.ts, without the product pieces
// the server does not declare).
import { createApp } from 'vue'
import { createI18n } from 'vue-i18n'
import './ui/tokens.css'
import './ui/base.css'
import './ui/presets/neutral.css'
import { messages as uiMessages } from './ui/messages'
import { appMessages } from './messages'
import { livePlugin } from './api/vue'
import App from './App.vue'
import { createAppRouter } from './router'
import { session } from './session'

const i18n = createI18n({
  legacy: false,
  locale: 'en',
  fallbackLocale: 'en',
  messages: { en: { ...uiMessages.en, ...appMessages.en } },
})

// Who the cookie names decides the first route: resume before the router is installed.
session.resume()
  .catch((error: unknown) => console.error('session: GET /auth/me failed', error))
  .then(async () => {
    const router = createAppRouter()
    const app = createApp(App).use(router).use(i18n).use(livePlugin(session.pair))
    await router.isReady().catch((error: unknown) => console.error('router: first navigation failed', error))
    app.mount('#app')
  })
