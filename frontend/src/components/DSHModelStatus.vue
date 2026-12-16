<template>
  <span v-if="status?.enabled" class="dsh-model-status" role="status" :title="status.online ? status.model.name : '请在本机 DSH 重新连接；当前不会切换到服务器模型'">
    本机 DSH · {{ status.online ? status.model.name : '未连接' }}
    <button type="button" :disabled="restoring" @click="restore">恢复服务器模型</button>
  </span>
</template>

<script setup lang="ts">
import { onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import api from '@/api/client'
import { ElMessage, ElMessageBox } from 'element-plus'
const route = useRoute()
const restoring = ref(false)
const status = ref<{ enabled: boolean; online: boolean; model: { name: string } } | null>(null)
const controller = new AbortController()
let loading = false
async function refresh() {
  if (loading || controller.signal.aborted) return
  loading = true
  try {
    const response = await api.get('/dsh/status', { signal: controller.signal })
    if (!controller.signal.aborted) status.value = response.data
  } catch { /* The normal API auth boundary handles session expiration. */ }
  finally { loading = false }
}
let timer: ReturnType<typeof setInterval> | undefined
async function restore() {
  try { await ElMessageBox.confirm('恢复服务器模型将停止当前本机模型调用，并使用平台原有的模型配置。是否继续？', '切换模型来源', { type: 'warning' }) }
  catch { return }
  restoring.value = true
  try { await api.post('/dsh/disable', undefined, { signal: controller.signal }); await refresh() }
  catch { if (!controller.signal.aborted) ElMessage.error('切换模型来源失败，请刷新后确认当前状态') }
  finally { restoring.value = false }
}
watch(() => route.fullPath, refresh)
onMounted(() => { void refresh(); timer = setInterval(refresh, 10000); window.addEventListener('dsh-model-source-changed', refresh) })
onBeforeUnmount(() => { controller.abort(); clearInterval(timer); window.removeEventListener('dsh-model-source-changed', refresh) })
</script>

<style scoped>
.dsh-model-status { color: var(--nb-text-muted); font-size: 12px; max-width: 320px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.dsh-model-status button { color: var(--el-color-primary); background: none; border: 0; cursor: pointer; font: inherit; }
</style>
