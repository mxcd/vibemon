<script setup lang="ts">
// API keys: govengers/ui's ApiKeyManager over the caller's keys; a key acts as its user, capped by
// its scopes, and never manages keys. The client setup says how Claude Code uses one.
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { calls, live } from '@/api/api'
import { useLive } from '@/api/vue'
import { session } from '@/session'
import Badge from '@/ui/Badge/Badge.vue'
import Card from '@/ui/Card/Card.vue'
import Page from '@/ui/Page/Page.vue'
import PageHeader from '@/ui/PageHeader/PageHeader.vue'
import ApiKeyManager from '@/ui/blocks/ApiKeyManager/ApiKeyManager.vue'
import type { ApiKeyPools, ApiKeyRequest, ApiKeyRow } from '@/ui/blocks/ApiKeyManager/apiKeys'
import type { ListResponse, LiveTarget, MutationTarget, NoParameters } from '@/api/runtime'

const { t } = useI18n()
const scopes = computed(() => [
  { value: 'read', label: t('app.keys.read'), description: t('app.keys.readHint') },
  { value: 'write', label: t('app.keys.write'), description: t('app.keys.writeHint') },
  { value: 'inference', label: t('app.keys.inference'), description: t('app.keys.inferenceHint') },
  { value: 'lease', label: t('app.keys.lease'), description: t('app.keys.leaseHint') },
])
// The generated types carry slices as `T[] | null`; the block reads them as lists, which they always are.
const target = live.apiKeys as unknown as LiveTarget<never, ListResponse<ApiKeyRow>>
const create = calls.createApiKey as unknown as MutationTarget<NoParameters, ApiKeyRequest, { secret: string }>
// Only an admin makes a key with pools, and only an admin may read what pools there are. The identity
// does not change while the page is open.
const admin = session.identity.value?.roles.includes('admin') === true
const settings = admin ? useLive(live.namedPoolSettings) : undefined
const pools = computed<ApiKeyPools | undefined>(() => settings && {
  label: t('app.keys.pools'),
  hint: t('app.keys.poolsHint'),
  gone: (names) => t('app.keys.poolsGone', { names: names.join(', ') }),
  options: (settings.data.value?.pools ?? []).map((pool) => ({ value: pool.name, label: `${pool.title} (${pool.name})` })),
  scopes: ['inference', 'lease'],
})
const revokeHint = (key: ApiKeyRow) => (key.pooled ? t('app.keys.revokePooled') : undefined)
const origin = location.origin
</script>

<template>
  <Page data-page="keys">
    <PageHeader :title="t('app.nav.keys')" :subtitle="t('app.keys.intro')" />
    <ApiKeyManager :target="target" :create="create" :revoke="calls.revokeApiKey" :scopes="scopes" :pools="pools" :revoke-hint="revokeHint">
      <template #about="{ row }">
        <template v-if="row.pooled">
          <Badge v-for="pool in row.pools ?? []" :key="pool" variant="accent" size="sm">{{ pool }}</Badge>
          <Badge v-if="(row.pools ?? []).length === 0" variant="warning" size="sm">{{ t('app.keys.noPool') }}</Badge>
        </template>
      </template>
    </ApiKeyManager>
    <Card :title="t('app.clientSetup')" class="keys__setup">
      <p>{{ t('app.clientSetupText') }}</p>
      <pre><code>export ANTHROPIC_BASE_URL={{ origin }}
export VIBEMON_SERVER_KEY=vmk_...   # a key with the scope inference
export ANTHROPIC_API_KEY="$VIBEMON_SERVER_KEY"
claude</code></pre>
      <pre><code>codex -c model_provider=vibemon \
  -c 'model_providers.vibemon={name="vibemon",base_url="{{ origin }}/backend-api/codex",env_key="VIBEMON_SERVER_KEY",wire_api="responses"}'</code></pre>
      <p>{{ t('app.clientSetupPools') }}</p>
      <pre><code>export ANTHROPIC_CUSTOM_HEADERS="X-Vibemon-Pool: &lt;pool&gt;"   # Claude Code</code></pre>
      <pre><code>codex -c model_provider=vibemon \
  -c 'model_providers.vibemon={name="vibemon",base_url="{{ origin }}/backend-api/codex",env_key="VIBEMON_SERVER_KEY",wire_api="responses",http_headers={"X-Vibemon-Pool"="&lt;pool&gt;"}}'</code></pre>
    </Card>
  </Page>
</template>

<style scoped>
.keys__setup { margin-block-start: var(--ui-space-6); }
pre { overflow-x: auto; padding: var(--ui-space-3); border-radius: var(--ui-radius-control); background: var(--ui-sunk); }
</style>
