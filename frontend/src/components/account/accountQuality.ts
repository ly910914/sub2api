import type { Account, OpenAIQualityResult } from '@/types'

export function supportsAccountQuality(account: Account) {
  return account.platform === 'openai' && !account.parent_account_id &&
    account.extra?.prism_enabled !== true && ['oauth', 'setup-token', 'apikey'].includes(account.type)
}

export function canRunAccountQuality(account: Account) {
  return account.extra?.openai_quality_enabled === true && account.status === 'active' &&
    (account.schedulable || account.extra?.openai_quality_paused === true)
}

export function qualityStateColor(state?: OpenAIQualityResult['state']) {
  switch (state) {
    case 'passed': return 'text-emerald-600 dark:text-emerald-400'
    case 'failed': return 'text-red-600 dark:text-red-400'
    case 'error':
    case 'unknown': return 'text-amber-700 dark:text-amber-400'
    default: return 'text-gray-500 dark:text-dark-300'
  }
}
