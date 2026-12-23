// The dashboard's routes and the sign-in guard (govengers/ui templates/project/router.ts, OIDC only).
import { createRouter, createWebHistory, type RouteRecordRaw, type Router } from 'vue-router'
import { session } from './session'

declare module 'vue-router' {
  interface RouteMeta {
    page?: string
    title?: string
    intent?: string
    public?: boolean
    admin?: boolean
  }
}

export const routes: RouteRecordRaw[] = [
  { path: '/login', name: 'auth.login', component: () => import('./LoginRoute.vue'), meta: { page: 'auth.login', title: 'Sign in', intent: 'Sign in', public: true } },
  { path: '/', name: 'overview', component: () => import('./pages/Overview/Overview.vue'), meta: { page: 'overview', title: 'Overview', intent: 'See usage, limits and runs of the pool' } },
  { path: '/accounts', name: 'accounts', component: () => import('./pages/Accounts/Accounts.vue'), meta: { page: 'accounts', title: 'Accounts', intent: 'Add, remove, share and order accounts' } },
  { path: '/keys', name: 'keys', component: () => import('./pages/Keys/Keys.vue'), meta: { page: 'keys', title: 'API keys', intent: 'Issue and revoke API keys' } },
  { path: '/pools', name: 'pools', component: () => import('./pages/Pools/Pools.vue'), meta: { page: 'pools', title: 'Pools', intent: 'Group accounts into named pools and authorize keys on them', admin: true } },
  { path: '/users', name: 'users', component: () => import('./pages/Users/Users.vue'), meta: { page: 'users', title: 'Users', intent: 'Manage roles and access', admin: true } },
  { path: '/audit', name: 'audit', component: () => import('./pages/Audit/Audit.vue'), meta: { page: 'audit', title: 'Audit log', intent: 'See who changed what' } },
  { path: '/:rest(.*)', redirect: { name: 'overview' } },
]

/** The router with the guard: a route that is not public needs an identity, else the login page with the way back. */
export function createAppRouter(): Router {
  const router = createRouter({ history: createWebHistory(), routes })
  router.beforeEach((to) => {
    if (to.meta.public === true) return true
    if (session.identity.value === null) return { name: 'auth.login', query: { redirect: to.fullPath } }
    // An admin page is offered to admins only; the server refuses the rest anyway.
    if (to.meta.admin === true && !session.identity.value.roles.includes('admin')) return { name: 'overview' }
    return true
  })
  router.afterEach((to) => {
    document.title = to.meta.title !== undefined ? `${to.meta.title} · vibemon` : 'vibemon'
  })
  return router
}
