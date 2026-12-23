/** One reading on the overview gauge cluster. Lives outside the component
 * because `<script setup>` cannot carry named exports. */
export interface Metric {
  label: string
  value: string
  /** Renders in the monospace face. For versions, addresses, modes. */
  mono?: boolean
  /** Shows a coloured dot ahead of the value. */
  tone?: 'ok' | 'warn' | 'danger' | 'idle'
}
