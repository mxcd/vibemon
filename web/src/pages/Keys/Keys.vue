<script setup lang="ts">
// API keys: govengers/ui's ApiKeyManager over the caller's keys; a key acts as its user, capped by
// its scopes, and never manages keys. The client setup says how Claude Code uses one.
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { calls, live } from '@/api/api'
import Card from '@/ui/Card/Card.vue'
import Page from '@/ui/Page/Page.vue'
import PageHeader from '@/ui/PageHeader/PageHeader.vue'
import ApiKeyManager from '@/ui/blocks/ApiKeyManager/ApiKeyManager.vue'
import type { ApiKeyRow } from '@/ui/blocks/ApiKeyManager/apiKeys'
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
const create = calls.createApiKey as unknown as MutationTarget<NoParameters, { name: string; scopes: string[]; expiresAt: string | null }, { secret: string }>
const origin = location.origin
</script>

<template>
  <Page data-page="keys">
    <PageHeader :title="t('app.nav.keys')" :subtitle="t('app.keys.intro')" />
    <ApiKeyManager :target="target" :create="create" :revoke="calls.revokeApiKey" :scopes="scopes" />
    <Card :title="t('app.clientSetup')" class="keys__setup">
      <p>{{ t('app.clientSetupText') }}</p>
      <pre><code>export ANTHROPIC_BASE_URL={{ origin }}
export VIBEMON_SERVER_KEY=vmk_...   # a key with the scope inference
export ANTHROPIC_API_KEY="$VIBEMON_SERVER_KEY"
claude</code></pre>
      <pre><code>codex -c model_provider=vibemon \
  -c 'model_providers.vibemon={name="vibemon",base_url="{{ origin }}/backend-api/codex",env_key="VIBEMON_SERVER_KEY",wire_api="responses"}'</code></pre>
    </Card>
  </Page>
</template>

<style scoped>
.keys__setup { margin-block-start: var(--ui-space-6); }
pre { overflow-x: auto; padding: var(--ui-space-3); border-radius: var(--ui-radius-control); background: var(--ui-sunk); }
</style>
