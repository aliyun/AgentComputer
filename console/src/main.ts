import { createApp, watch } from 'vue'
import '@fontsource/ibm-plex-sans/400.css'
import '@fontsource/ibm-plex-sans/500.css'
import '@fontsource/ibm-plex-sans/600.css'
import '@fontsource/ibm-plex-mono/400.css'
import '@fontsource/ibm-plex-mono/500.css'
import './styles/theme.css'

import App from './App.vue'
import { router } from './router'
import { i18n, currentLang } from './i18n'
import { authed, installAuthInterceptor } from './stores/auth'

installAuthInterceptor()

document.documentElement.lang = currentLang() === 'zh' ? 'zh-CN' : 'en'

// The 401 interceptor only flips the flag; leaving the view is a routing
// concern, and doing it here means every screen gets the behaviour without
// each one handling its own expired session.
watch(authed, (ok) => {
  if (!ok && router.currentRoute.value.name !== 'login') {
    router.replace({ name: 'login', query: { next: router.currentRoute.value.fullPath } })
  }
})

createApp(App).use(router).use(i18n).mount('#app')
