<template>
  <div class="space-y-3 border-t border-gray-200 pt-4 dark:border-dark-600">
    <div class="flex items-center justify-between gap-4">
      <div>
        <span class="input-label mb-0">{{ t('admin.accounts.openai.qualityCheck') }}</span>
        <p class="input-hint">{{ t('admin.accounts.openai.qualityCheckHint') }}</p>
      </div>
      <Toggle v-model="enabled" :aria-label="t('admin.accounts.openai.qualityCheck')" />
    </div>
    <label v-if="enabled" class="input-label">
      {{ t('admin.accounts.openai.qualityInterval') }}
      <input v-model.number="interval" type="number" min="1" max="1440" step="1" required class="input mt-1 w-24" />
    </label>
    <div v-if="account" class="flex items-center gap-3 text-sm">
      <button v-if="enabled && canRunAccountQuality(account)"
        type="button" class="btn btn-secondary" :disabled="running" @click="check">
        {{ t(running ? 'admin.accounts.openai.qualityRunning' : 'admin.accounts.openai.qualityRun') }}
      </button>
      <span v-if="result" role="status">{{ t(`admin.accounts.openai.qualityState.${result.state}`, { answer: result.answer }) }}</span>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { adminAPI } from '@/api/admin'
import { useAppStore } from '@/stores/app'
import type { Account } from '@/types'
import Toggle from '@/components/common/Toggle.vue'
import { canRunAccountQuality } from './accountQuality'

const enabled = defineModel<boolean>({ required: true })
const interval = defineModel<number>('interval', { required: true })
const { t } = useI18n()
const props = defineProps<{ account?: Account }>()
const appStore = useAppStore()
const running = ref(false)
const latest = ref<Awaited<ReturnType<typeof adminAPI.accounts.runQualityCheck>>>()
const result = computed(() => latest.value ?? props.account?.extra?.openai_quality_result)
async function check() {
  if (!props.account || running.value) return
  running.value = true
  try {
    latest.value = await adminAPI.accounts.runQualityCheck(props.account.id)
  } catch (error) {
    appStore.showError(error instanceof Error ? error.message : t('admin.accounts.openai.qualityState.error'))
  } finally {
    running.value = false
  }
}
</script>
