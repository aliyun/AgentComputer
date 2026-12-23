import { createI18n } from 'vue-i18n'
import en from './en'
import zh from './zh'

export type Lang = 'en' | 'zh'

// Same key the old console used, so a returning operator keeps their language.
const STORAGE_KEY = 'agentcomputer_lang'

function initialLang(): Lang {
  const saved = localStorage.getItem(STORAGE_KEY)
  if (saved === 'en' || saved === 'zh') return saved
  return navigator.language.toLowerCase().startsWith('zh') ? 'zh' : 'en'
}

export const i18n = createI18n({
  legacy: false,
  locale: initialLang(),
  fallbackLocale: 'en',
  messages: { en, zh },
})

export function setLang(lang: Lang): void {
  localStorage.setItem(STORAGE_KEY, lang)
  i18n.global.locale.value = lang
  document.documentElement.lang = lang === 'zh' ? 'zh-CN' : 'en'
}

export function currentLang(): Lang {
  return i18n.global.locale.value as Lang
}

/** The docs site is a separate VitePress build with its own locales, so its
 * links are retargeted rather than translated. */
export function docsHref(lang: Lang): string {
  return lang === 'zh' ? '/docs/zh/' : '/docs/'
}
