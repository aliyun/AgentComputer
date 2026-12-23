import { ref } from 'vue'
import { advanceAuthGeneration, api, setUnauthorizedHandler } from '@/api/client'

// The session cookie is HttpOnly, so the console cannot read it to find out
// whether it is logged in. Instead it assumes it is, and treats the first 401
// from any endpoint as the answer. That is also the only reliable signal: a
// cookie can be present but expired.
export const authed = ref(true)
export const loggingOut = ref(false)
export const sessionEnded = ref(false)
let logoutRequest: Promise<void> | null = null
let loginRequest: Promise<void> | null = null
let logoutEpoch = 0
let sessionConfirmed = false

export function confirmAuthSession(): void {
  if (authed.value) sessionConfirmed = true
}

export function useAuth() {
  return {
    authed,
    loggingOut,
    async login(token: string): Promise<void> {
      if (logoutRequest) await logoutRequest
      if (loginRequest) throw new Error('login already in progress')
      const epoch = logoutEpoch
      const pending = api.login(token)
      loginRequest = pending
      try {
        await pending
        if (epoch !== logoutEpoch) throw new Error('login superseded by logout')
        advanceAuthGeneration()
        sessionEnded.value = false
        sessionConfirmed = true
        authed.value = true
      } finally {
        loginRequest = null
      }
    },
    async logout(): Promise<void> {
      advanceAuthGeneration()
      logoutEpoch++
      sessionEnded.value = false
      sessionConfirmed = false
      authed.value = false
      if (!logoutRequest) {
        loggingOut.value = true
        // Clear the cookie after any in-flight login has finished setting it.
        const pending = loginRequest
          ? loginRequest.catch(() => {}).then(() => api.logout())
          : api.logout()
        logoutRequest = pending.catch(() => {}).finally(() => {
          loggingOut.value = false
          logoutRequest = null
        })
      }
      await logoutRequest
    },
  }
}

/** Wires the client's 401 hook into the store. Called once at startup. */
export function installAuthInterceptor(): void {
  setUnauthorizedHandler(() => {
    if (authed.value) sessionEnded.value = sessionConfirmed
    sessionConfirmed = false
    authed.value = false
  })
}
