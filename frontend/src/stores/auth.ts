import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import { authApi } from '@/api'
import { forgetDSHSession, restoreDSHSession } from '@/utils/dshEmbed'

const TOKEN_KEY = 'nb_token'
const USER_ID_KEY = 'nb_user_id'
const USERNAME_KEY = 'nb_username'
const ROLE_KEY = 'nb_role'

type SessionPayload = {
  user_id?: string
  username?: string
  role?: string
}

export const useAuthStore = defineStore('auth', () => {
  const token = ref<string>(localStorage.getItem(TOKEN_KEY) ?? '')
  const userId = ref<string>(localStorage.getItem(USER_ID_KEY) ?? '')
  const username = ref<string>(localStorage.getItem(USERNAME_KEY) ?? '')
  const role = ref<string>(localStorage.getItem(ROLE_KEY) ?? '')
  const checked = ref(false)
  const verificationUnavailable = ref(false)
  let sessionRevision = 0
  let logoutRevision: number | undefined
  // Persisted tokens and user labels are hints until the server verifies them.
  const isAuthenticated = computed(() => checked.value && Boolean(token.value))

  function setToken(t: string) {
    sessionRevision++
    checked.value = false
    verificationUnavailable.value = false
    token.value = t
    if (t) {
      localStorage.setItem(TOKEN_KEY, t)
    } else {
      localStorage.removeItem(TOKEN_KEY)
    }
  }

  function setSession(payload: SessionPayload) {
    userId.value = payload.user_id ?? ''
    username.value = payload.username ?? ''
    role.value = payload.role ?? ''
    if (userId.value) localStorage.setItem(USER_ID_KEY, userId.value)
    else localStorage.removeItem(USER_ID_KEY)
    if (username.value) localStorage.setItem(USERNAME_KEY, username.value)
    else localStorage.removeItem(USERNAME_KEY)
    if (role.value) localStorage.setItem(ROLE_KEY, role.value)
    else localStorage.removeItem(ROLE_KEY)
  }

  function synchronizeStoredToken(): boolean {
    const storedToken = localStorage.getItem(TOKEN_KEY) ?? ''
    if (storedToken === token.value) return false
    setToken(storedToken)
    setSession({})
    return true
  }

  async function login(user: string, password: string) {
    const revision = ++sessionRevision
    checked.value = false
    const res = await authApi.login(user, password)
    if (revision !== sessionRevision) throw new Error('Authentication request superseded')
    setToken(res.data.token)
    setSession(res.data)
    checked.value = true
  }

  async function logout() {
    // Forget the session before waiting for the network, so refreshing during
    // a slow logout cannot authenticate again. Revoke the captured old token.
    const previousToken = token.value
    window.dispatchEvent(new Event('dsh-before-session-end'))
    setToken('')
    setSession({})
    const revision = sessionRevision
    logoutRevision = revision
    await Promise.allSettled([authApi.logout(previousToken), forgetDSHSession(previousToken)])
    if (revision !== sessionRevision) return
    logoutRevision = undefined
    checked.value = false
  }

  async function check(): Promise<boolean> {
    // Responses for an earlier token must never revive a session being logged
    // out, overwrite a new identity, or clear a newly issued token on late 401.
    if (logoutRevision === sessionRevision) return false
    checked.value = false
    verificationUnavailable.value = false
    if (!token.value) {
      const revision = sessionRevision
      try {
        const restored = await restoreDSHSession()
        if (revision !== sessionRevision || synchronizeStoredToken()) return false
        if (restored) setToken(restored)
      } catch {
        if (revision === sessionRevision) verificationUnavailable.value = true
        return false
      }
    }
    if (!token.value) {
      setSession({})
      checked.value = true
      return false
    }
    const revision = sessionRevision
    const checkingToken = token.value
    try {
      const res = await authApi.check()
      // During initial navigation App has not mounted its storage listener
      // yet. Another tab may already have logged out or changed accounts.
      if (revision !== sessionRevision || synchronizeStoredToken()) return false
      setSession(res.data)
      checked.value = true
      return true
    } catch (error: any) {
      if (revision !== sessionRevision || synchronizeStoredToken()) return false
      if ((error?.normalized?.status ?? error?.response?.status) === 401) {
        setToken('')
        setSession({})
        checked.value = true
        void forgetDSHSession(checkingToken).catch(() => {})
      } else {
        // Preserve the token during an outage, but require verification again.
        checked.value = false
        verificationUnavailable.value = true
      }
      return false
    }
  }

  return { token, userId, username, role, checked, verificationUnavailable, isAuthenticated, login, logout, check, setToken, setSession }
})
