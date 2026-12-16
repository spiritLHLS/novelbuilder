<template>
  <div class="setup-page">
    <section class="setup-panel">
      <div>
        <p class="eyebrow">SECURE ACCESS</p>
        <h1>安全工作区</h1>
        <p class="subtitle">{{ subtitle }}</p>
      </div>

      <el-alert v-if="error" type="error" :title="error" show-icon :closable="false" />
      <el-skeleton v-if="loading" :rows="4" animated />

      <template v-else>
        <el-steps :active="activeStep" finish-status="success" align-center>
          <el-step title="运行检查" />
          <el-step title="身份验证" />
          <el-step title="进入工作区" />
        </el-steps>

        <div class="status-grid">
          <div class="status-item">
            <span>访问状态</span>
            <strong>{{ ready ? '可用' : '等待服务' }}</strong>
          </div>
          <div class="status-item">
            <span>连接状态</span>
            <strong>{{ ready ? '已响应' : '等待响应' }}</strong>
          </div>
        </div>

        <el-alert
          type="info"
          title="请使用管理员提供的账号登录。登录后才能查看工作区内容和配置。"
          show-icon
          :closable="false"
        />

        <div class="guide-list">
          <div class="guide-item">
            <span class="step-number">1</span>
            <div>
              <strong>确认连接</strong>
              <p>系统会先确认当前访问入口能够响应。</p>
            </div>
          </div>
          <div class="guide-item">
            <span class="step-number">2</span>
            <div>
              <strong>验证身份</strong>
              <p>登录后才会加载任何受保护的内容。</p>
            </div>
          </div>
          <div class="guide-item">
            <span class="step-number">3</span>
            <div>
              <strong>进入工作区</strong>
              <p>所有详细信息都只在认证成功后显示。</p>
            </div>
          </div>
        </div>
      </template>

      <div class="actions">
        <el-button :icon="Refresh" @click="fetchStatus" :loading="loading">刷新</el-button>
        <el-button type="primary" :icon="ArrowRight" @click="router.push('/login')">继续</el-button>
      </div>
    </section>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import { ArrowRight, Refresh } from '@element-plus/icons-vue'
import { setupApi } from '@/api'

const router = useRouter()
const loading = ref(false)
const error = ref('')
const status = ref<any>(null)

const ready = computed(() => status.value?.status === 'ok')
const subtitle = computed(() => {
  if (loading.value) return '正在检查连接状态。'
  if (!status.value) return '请确认连接后继续。'
  return ready.value ? '连接已响应，可以继续身份验证。' : '连接尚未就绪，请稍后重试。'
})
const activeStep = computed(() => ready.value ? 1 : 0)

async function fetchStatus() {
  loading.value = true
  error.value = ''
  try {
    const res = await setupApi.status()
    status.value = res.data
  } catch {
    status.value = null
    error.value = '暂时无法确认连接状态，请稍后重试。'
  } finally {
    loading.value = false
  }
}

onMounted(fetchStatus)
</script>

<style scoped>
.setup-page {
  min-height: 100vh;
  display: grid;
  place-items: center;
  padding: 20px;
  background: var(--nb-workspace-bg);
}

.setup-panel {
  width: min(900px, 100%);
  display: grid;
  gap: 16px;
  padding: 22px;
  border: 1px solid var(--nb-border-strong);
  border-radius: 2px;
  background: var(--nb-card-bg);
  box-shadow: none;
}

.eyebrow {
  margin: 0 0 8px;
  color: var(--nb-text-muted);
  font-size: 13px;
  text-transform: uppercase;
  letter-spacing: 0;
}

h1 {
  margin: 0;
  color: var(--nb-text-primary);
  font-size: 21px;
  line-height: 1.2;
}

.subtitle {
  margin: 10px 0 0;
  color: var(--nb-text-secondary);
}

.status-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(140px, 1fr));
  gap: 0;
  border-top: 1px solid var(--nb-border-strong);
  border-left: 1px solid var(--nb-border-strong);
}

.status-item {
  display: grid;
  gap: 5px;
  min-height: 68px;
  padding: 10px;
  border-right: 1px solid var(--nb-border-strong);
  border-bottom: 1px solid var(--nb-border-strong);
  border-radius: 0;
  background: var(--nb-pane-bg);
}

.status-item span {
  color: var(--nb-text-muted);
  font-size: 11px;
}

.status-item strong {
  overflow-wrap: anywhere;
  color: var(--nb-text-primary);
  font-size: 15px;
}

.actions {
  display: flex;
  justify-content: flex-end;
  gap: 8px;
}

.guide-list {
  display: grid;
  gap: 0;
}

.guide-item {
  display: grid;
  grid-template-columns: 32px 1fr;
  gap: 10px;
  align-items: start;
  padding: 10px 0;
  border-top: 1px solid var(--nb-divider);
}

.guide-item:first-child {
  border-top: 0;
}

.step-number {
  display: grid;
  place-items: center;
  width: 28px;
  height: 28px;
  border-radius: 2px;
  background: var(--nb-accent);
  color: #fff;
  font-size: 13px;
  font-weight: 700;
}

.guide-item strong {
  color: var(--nb-text-primary);
  font-size: 13px;
}

.guide-item p {
  margin: 6px 0 0;
  color: var(--nb-text-secondary);
  font-size: 12px;
  line-height: 1.5;
}
</style>
