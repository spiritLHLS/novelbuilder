import axios from 'axios'
import type { AxiosResponse } from 'axios'
import { forgetDSHSession, workspaceURL } from '@/utils/dshEmbed'

export const TOKEN_KEY = 'nb_token'

const api = axios.create({
  baseURL: '/api',
  timeout: 300000,
  headers: {
    'Content-Type': 'application/json',
  },
})

const MAX_ERROR_BODY_BYTES = 1024 * 1024

type DecodedApiErrorPayload = {
  payload: Record<string, any>
  text: string
}

function parseErrorPayloadText(text: string): DecodedApiErrorPayload {
  const normalized = text.trim()
  if (!normalized) return { payload: {}, text: '' }
  try {
    const parsed = JSON.parse(normalized)
    if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
      return { payload: parsed as Record<string, any>, text: normalized }
    }
  } catch {
    // Plain-text API errors remain useful when no structured body is available.
  }
  return { payload: {}, text: normalized }
}

async function decodeApiErrorPayload(rawPayload: unknown): Promise<DecodedApiErrorPayload> {
  if (typeof Blob !== 'undefined' && rawPayload instanceof Blob) {
    return parseErrorPayloadText(await rawPayload.slice(0, MAX_ERROR_BODY_BYTES).text())
  }
  if (rawPayload instanceof ArrayBuffer) {
    return parseErrorPayloadText(new TextDecoder().decode(rawPayload.slice(0, MAX_ERROR_BODY_BYTES)))
  }
  if (typeof rawPayload === 'string') {
    return parseErrorPayloadText(rawPayload.slice(0, MAX_ERROR_BODY_BYTES))
  }
  if (rawPayload && typeof rawPayload === 'object' && !Array.isArray(rawPayload)) {
    return { payload: rawPayload as Record<string, any>, text: '' }
  }
  return { payload: {}, text: '' }
}

api.interceptors.request.use((config) => {
  const token = localStorage.getItem(TOKEN_KEY)
  if (token && !config.headers.has('Authorization')) {
    config.headers.Authorization = `Bearer ${token}`
  }
  return config
})

api.interceptors.response.use(
  (response: AxiosResponse) => response,
  async (error) => {
    if (axios.isCancel(error)) return Promise.reject(error)
    const rawPayload = error.response?.data
    const { payload, text } = await decodeApiErrorPayload(rawPayload)
    const message = payload.message || payload.error || payload.detail ||
      text || error.message
    error.normalized = {
      status: error.response?.status ?? 0,
      code: payload.code || '',
      message,
      requestId: error.response?.headers?.['x-request-id'] || payload.request_id || '',
      details: payload.details ?? null,
    }
    const status = error.response?.status ?? 0
    if (!error.response || status >= 500) {
      console.error('API Error:', message)
    } else {
      // Expected domain rejections (for example, trying to review an empty
      // project) are already rendered by the calling view and should not look
      // like uncaught browser failures in production diagnostics.
      console.warn('API Request Rejected:', message)
    }
    const storedToken = localStorage.getItem(TOKEN_KEY)
    const requestAuthorization = error.config?.headers?.get?.('Authorization')
      ?? error.config?.headers?.Authorization
    if (error.response?.status === 401 && !error.config?.url?.includes('/auth/') &&
        storedToken && requestAuthorization === `Bearer ${storedToken}`) {
      window.dispatchEvent(new Event('dsh-before-session-end'))
      void forgetDSHSession(storedToken).catch(() => {})
      localStorage.removeItem(TOKEN_KEY)
      localStorage.removeItem('nb_user_id')
      localStorage.removeItem('nb_username')
      localStorage.removeItem('nb_role')
      window.dispatchEvent(new Event('session-invalidated'))
      window.location.href = workspaceURL('/login')
    }
    return Promise.reject(error)
  },
)

export type NormalizedApiError = {
  status: number
  code: string
  message: string
  requestId: string
  details: unknown
}

export function getApiErrorMessage(error: any, fallback = '请求失败'): string {
  return (
    error?.normalized?.message ||
    error?.response?.data?.message ||
    error?.response?.data?.error ||
    error?.response?.data?.detail ||
    error?.message ||
    fallback
  )
}

export function getApiErrorCode(error: any): string {
  return error?.normalized?.code || error?.response?.data?.code || ''
}

export function getApiErrorStatus(error: any): number {
  return error?.normalized?.status || error?.response?.status || 0
}

export default api
