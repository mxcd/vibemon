// The app's one session (govengers/ui `session`, D56): the OIDC login of vibemon serve, logout, the
// identity and the livewire pair. The pair is built here, nowhere else.
import { createLivePair } from './api/runtime'
import { createSession, type RedirectProvider } from './ui/session'

/** vibemon serve's one IdP: govengers/auth's OIDC provider "sso" at /auth/oidc/sso. */
export const providers: RedirectProvider[] = [{ name: 'sso', label: 'Single sign-on', prefix: '/auth/oidc/sso' }]

export const session = createSession({
  providers,
  createPair: (identity, onUnauthorized) => createLivePair({
    identity: () => identity,
    client: { baseURL: '/api/v1', onUnauthorized },
    connection: { url: () => `${location.protocol === 'https:' ? 'wss' : 'ws'}://${location.host}/api/v1/socket`, onUnauthorized },
  }),
  // A 401 or 4401 left nobody: a full load of the login page drops every state of the old identity.
  onSignedOut: () => window.location.assign(`/login?redirect=${encodeURIComponent(location.pathname + location.search)}`),
})
