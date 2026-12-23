import { ref } from 'vue'

export type SecretRecovery = { kind: 'unknown' | 'conflict' | 'missing'; name: string; checked: boolean }

// Metadata-only locks outlive route changes; credential values stay in the form.
export const secretWritePending = ref(false)
export const secretWriteRecovery = ref<SecretRecovery | null>(null)
