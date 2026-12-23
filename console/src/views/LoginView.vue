<script setup lang="ts">
import { computed, ref } from 'vue'
import { NInput } from 'naive-ui'
import { useRoute, useRouter } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { sessionEnded, useAuth } from '@/stores/auth'
import { ApiError } from '@/api/client'
import { docsHref, setLang, type Lang } from '@/i18n'
import brandIcon from '@/assets/agentcomputer.svg?no-inline'

const { t, locale } = useI18n()
const route = useRoute()
const router = useRouter()
const { login, loggingOut } = useAuth()

const token = ref('')
const error = ref('')
const busy = ref(false)

// The docs explain where the token comes from, so this is the one link on the
// page a visitor without one can actually use.
const docs = computed(() => docsHref(locale.value as Lang))

async function submit() {
  if (!token.value || busy.value || loggingOut.value) return
  busy.value = true
  error.value = ''
  try {
    await login(token.value)
    const next = typeof route.query.next === 'string' ? route.query.next : '/'
    await router.replace(next)
  } catch (err) {
    error.value =
      err instanceof ApiError && err.status === 401 ? t('login.failed') : t('common.error')
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <div class="gate">
    <form class="card panel" @submit.prevent="submit">
      <div class="brand">
        <img class="mark" :src="brandIcon" alt="" width="40" height="40" />
        <h1>{{ t('login.title') }}</h1>
      </div>
      <p class="subtitle">{{ t('login.subtitle') }}</p>
      <p v-if="sessionEnded" class="subtitle" role="status">{{ t('login.sessionEnded') }}</p>

      <NInput
        v-model:value="token"
        type="password"
        show-password-on="click"
        :placeholder="t('login.placeholder')"
        :input-props="{
          autocomplete: 'current-password',
          spellcheck: false,
          'aria-label': t('login.placeholder'),
          'aria-invalid': !!error,
          'aria-describedby': error ? 'login-error' : undefined,
        }"
        autofocus
      />

      <p v-if="error" id="login-error" class="error" role="alert">{{ error }}</p>

      <button type="submit" class="btn btn-primary submit" :disabled="!token || busy || loggingOut">
        {{ busy ? t('common.loading') : t('login.submit') }}
      </button>

      <div class="lang">
        <button type="button" :class="{ on: locale === 'en' }" :aria-pressed="locale === 'en'" @click="setLang('en')">EN</button>
        <span aria-hidden="true">/</span>
        <button type="button" :class="{ on: locale === 'zh' }" :aria-pressed="locale === 'zh'" @click="setLang('zh')">中文</button>
      </div>

      <div class="links">
        <a :href="docs">
          {{ t('nav.docs') }}
          <span aria-hidden="true">↗</span>
        </a>
        <span class="sep" aria-hidden="true" />
        <a href="mailto:os@alibabacloud.com">{{ t('common.contact') }}</a>
      </div>
    </form>
  </div>
</template>

<style scoped>
.gate {
  display: grid;
  place-items: center;
  min-height: 100vh;
  min-height: 100dvh;
  padding: var(--sp-5);
  background: var(--surface);
}

.card {
  width: 100%;
  max-width: 400px;
  padding: var(--sp-6);
}

.brand {
  display: flex;
  align-items: center;
  gap: var(--sp-3);
}

.mark {
  display: block;
  flex-shrink: 0;
  width: 40px;
  height: 40px;
}

h1 {
  min-width: 0;
  font-size: 24px;
  line-height: 1.3;
  letter-spacing: -0.015em;
  overflow-wrap: anywhere;
}

.subtitle {
  margin: var(--sp-3) 0 var(--sp-5);
  color: var(--ink-muted);
  font-size: 14px;
  line-height: 1.6;
}

.error {
  margin: var(--sp-3) 0 0;
  padding: var(--sp-2) var(--sp-3);
  border: 1px solid color-mix(in srgb, var(--danger) 20%, transparent);
  border-radius: var(--radius);
  background: var(--danger-soft);
  color: var(--danger);
  font-size: 13px;
  overflow-wrap: anywhere;
}

.submit {
  width: 100%;
  min-height: 40px;
  margin-top: var(--sp-4);
  padding: 8px 12px;
}

.lang {
  display: flex;
  justify-content: center;
  align-items: center;
  gap: var(--sp-2);
  margin-top: var(--sp-5);
  padding-top: var(--sp-4);
  border-top: 1px solid var(--rule);
  color: var(--rule-strong);
  font-size: 13px;
}

.lang button {
  min-height: var(--control-height-sm);
  padding: var(--sp-1) var(--sp-2);
  border: none;
  border-radius: var(--radius);
  background: transparent;
  color: var(--ink-muted);
  font-family: inherit;
  font-size: 13px;
  cursor: pointer;
}

.lang button:hover,
.lang button.on {
  background: var(--accent-soft);
  color: var(--accent);
}

.lang button.on {
  font-weight: 600;
}

.links {
  display: flex;
  flex-wrap: wrap;
  justify-content: center;
  align-items: center;
  gap: var(--sp-2) var(--sp-3);
  margin-top: var(--sp-3);
}

.links a {
  padding-block: var(--sp-1);
  color: var(--ink-muted);
  font-size: 12px;
}

.links a:hover {
  color: var(--accent);
}

.sep {
  width: 1px;
  height: 12px;
  background: var(--rule);
}

@media (max-width: 420px) {
  .gate {
    padding: var(--sp-4);
  }

  .card {
    padding: var(--sp-5);
  }
}
</style>
