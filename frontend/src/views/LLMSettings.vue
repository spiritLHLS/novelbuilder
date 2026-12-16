<template>
  <div class="llm-settings">
    <div class="page-header">
      <h1>AI 模型配置</h1>
      <el-button type="primary" @click="showCreateDialog = true">
        <el-icon><Plus /></el-icon>
        添加模型配置
      </el-button>
    </div>

    <el-alert
      type="info"
      :closable="false"
      class="info-alert"
    >
      <template #title>
        在此配置您的 AI 模型。设置为默认的模型将用于所有 AI 生成任务（支持只使用一个 API Key 完成全部功能）。
        API Key 加密存储，列表中仅展示脱敏信息。
      </template>
    </el-alert>

    <LLMFailoverSettings
      v-model:policy="failoverPolicy"
      :profiles="profiles"
      :rankings="creativeRankings"
      :loading="failoverLoading"
      :saving="failoverSaving"
      @save="saveFailoverPolicy"
    />

    <PagedTable
      :data="profiles"
      v-loading="loading"
      class="profiles-table"
    >
      <el-table-column label="名称" prop="name" width="160" />
      <el-table-column label="提供商" prop="provider" width="130">
        <template #default="{ row }">
          <el-tag size="small" :type="providerTagType(row.provider)">{{ row.provider }}</el-tag>
        </template>
      </el-table-column>
      <el-table-column label="API Base URL" prop="base_url" show-overflow-tooltip />
      <el-table-column label="模型名" prop="model_name" width="200" show-overflow-tooltip />
      <el-table-column label="API Key" width="160">
        <template #default="{ row }">
          <span v-if="row.has_api_key" class="masked-key">{{ row.masked_api_key }}</span>
          <el-tag v-else size="small" type="danger">未配置</el-tag>
        </template>
      </el-table-column>
      <el-table-column label="Max Tokens" width="110" align="right">
        <template #default="{ row }">{{ formatMaxTokens(row) }}</template>
      </el-table-column>
      <el-table-column label="上下文" width="100" align="right">
        <template #default="{ row }">{{ formatTokens(row.context_window) }}</template>
      </el-table-column>
      <el-table-column label="章节用量" width="150" align="right">
        <template #default="{ row }">
          <div class="usage-cell">{{ formatTokens(profileUsage(row).total_tokens) }}</div>
          <div class="usage-sub">{{ profileUsage(row).chapter_count }} 章</div>
        </template>
      </el-table-column>
      <el-table-column label="限速 (RPM)" prop="rpm_limit" width="100" align="right">
        <template #default="{ row }">
          {{ row.rpm_limit > 0 ? row.rpm_limit : '不限制' }}
        </template>
      </el-table-column>
      <el-table-column label="限速 (TPM)" prop="tpm_limit" width="110" align="right">
        <template #default="{ row }">
          {{ row.tpm_limit > 0 ? formatTokens(row.tpm_limit) : '不限制' }}
        </template>
      </el-table-column>
      <el-table-column label="故障切换" width="110" align="center">
        <template #default="{ row }">
          <el-tag v-if="row.failover_enabled" size="small" type="success">
            {{ row.failover_priority > 0 ? `优先 ${row.failover_priority}` : '榜单排序' }}
          </el-tag>
          <el-tag v-else size="small" type="info">关闭</el-tag>
        </template>
      </el-table-column>
      <el-table-column label="默认" width="80" align="center">
        <template #default="{ row }">
          <el-icon v-if="row.is_default" class="default-icon"><StarFilled /></el-icon>
        </template>
      </el-table-column>
      <el-table-column label="操作" width="200" fixed="right">
        <template #default="{ row }">
          <el-button size="small" @click="editProfile(row)">编辑</el-button>
          <el-button
            size="small"
            type="warning"
            v-if="!row.is_default"
            @click="setDefault(row)"
          >设为默认</el-button>
          <el-button
            size="small"
            type="danger"
            @click="deleteProfile(row)"
          >删除</el-button>
        </template>
      </el-table-column>
    </PagedTable>

    <!-- Create / Edit Dialog -->
    <el-dialog
      v-model="showCreateDialog"
      :title="editingProfile ? '编辑模型配置' : '添加模型配置'"
      width="min(640px, 94vw)"
      class="profile-dialog"
      :show-close="!submitting"
      :close-on-click-modal="!submitting"
      :close-on-press-escape="!submitting"
      destroy-on-close
      @closed="onDialogClosed"
    >
      <el-form
        ref="formRef"
        :disabled="submitting"
        :model="form"
        :rules="rules"
        label-width="120px"
        label-position="left"
      >
        <el-form-item label="配置名称" prop="name">
          <el-input v-model="form.name" placeholder="例如：我的 DeepSeek" />
        </el-form-item>
        <el-form-item label="提供商" prop="provider">
          <el-select v-model="form.provider" placeholder="选择提供商" style="width:100%" @change="onProviderChange">
            <el-option label="OpenAI" value="openai" />
            <el-option label="OpenAI 兼容（DeepSeek / 本地等）" value="openai_compatible" />
            <el-option label="Anthropic Claude" value="anthropic" />
            <el-option label="Google Gemini" value="gemini" />
          </el-select>
        </el-form-item>
        <el-form-item label="API Base URL" prop="base_url">
          <el-input
            v-model="form.base_url"
            placeholder="例如：https://api.deepseek.com/v1"
            @blur="autoDetect"
          />
        </el-form-item>
        <el-form-item label="API Key" :prop="editingProfile ? '' : 'api_key'">
          <el-input
            v-model="form.api_key"
            type="password"
            show-password
            :placeholder="editingProfile ? '留空保持不变' : '请输入 API Key'"
          />
        </el-form-item>
        <el-form-item label="模型名称" prop="model_name">
          <div class="model-picker">
            <el-select
              v-model="form.model_name"
              filterable
              allow-create
              default-first-option
              placeholder="选择或输入模型"
              @change="autoDetect"
            >
              <el-option
                v-for="model in availableModels"
                :key="model.id"
                :label="model.name || model.id"
                :value="model.id"
              >
                <span>{{ model.name || model.id }}</span>
                <span class="model-provider">{{ model.provider }}</span>
                <span v-if="model.novel_story_score" class="model-score">小说 {{ model.novel_story_score.toFixed(2) }}</span>
              </el-option>
            </el-select>
            <el-button :loading="loadingModels" @click="fetchAvailableModels">
              <el-icon><Refresh /></el-icon>
              获取模型
            </el-button>
          </div>
          <div v-if="modelNotListed" class="manual-model-hint">
            已保留手动填写的模型名。上游列表没有列出该模型，可点击“测试连接”核对实际返回的名称。
          </div>
          <div class="hint" style="margin-top:4px">
            长篇生成前会核验服务实际返回的模型；严格模式会阻止不匹配请求，警告模式会记录实际模型并继续执行。
          </div>
        </el-form-item>
        <el-divider content-position="left">故障切换</el-divider>
        <el-form-item label="参与切换">
          <el-switch v-model="form.failover_enabled" />
        </el-form-item>
        <el-form-item label="平台优先级">
          <el-input-number v-model="form.failover_priority" :min="0" :max="10000" controls-position="right" style="width:100%" />
        </el-form-item>
        <el-form-item label="自动发现模型">
          <el-switch v-model="form.auto_discover_models" />
        </el-form-item>
        <el-form-item label="备用模型">
          <el-select
            v-model="form.fallback_models"
            multiple
            filterable
            allow-create
            default-first-option
            clearable
            style="width:100%"
          >
            <el-option
              v-for="model in availableModels.filter(item => item.id !== form.model_name)"
              :key="model.id"
              :label="model.novel_story_score ? `${model.name || model.id} · 小说 ${model.novel_story_score.toFixed(2)}` : (model.name || model.id)"
              :value="model.id"
            />
          </el-select>
        </el-form-item>
        <el-form-item label="Max Tokens">
          <el-input-number
            v-model="form.max_tokens"
            :min="0"
            :max="1000000"
            :step="1024"
            style="width:100%"
            @change="onMaxTokensChange"
          />
        </el-form-item>
        <el-form-item label="上下文窗口">
          <el-input-number v-model="form.context_window" :min="1024" :max="4000000" :step="16384" style="width:100%" />
        </el-form-item>
        <el-form-item label="Temperature">
          <el-slider v-model="form.temperature" :min="0" :max="2" :step="0.05" show-input />
        </el-form-item>
        <el-form-item label="采样控制">
          <div class="sampling-grid">
            <div class="sampling-control">
              <el-switch
                :model-value="form.top_p_enabled"
                @update:model-value="setSamplingEnabled('top_p', $event)"
              />
              <span>Top P</span>
              <el-input-number
                v-if="form.top_p_enabled"
                v-model="form.top_p"
                :min="0"
                :max="1"
                :step="0.05"
                controls-position="right"
              />
            </div>
            <div class="sampling-control">
              <el-switch
                :model-value="form.frequency_penalty_enabled"
                @update:model-value="setSamplingEnabled('frequency_penalty', $event)"
              />
              <span>频率惩罚</span>
              <el-input-number
                v-if="form.frequency_penalty_enabled"
                v-model="form.frequency_penalty"
                :min="-2"
                :max="2"
                :step="0.05"
                controls-position="right"
              />
            </div>
            <div class="sampling-control">
              <el-switch
                :model-value="form.presence_penalty_enabled"
                @update:model-value="setSamplingEnabled('presence_penalty', $event)"
              />
              <span>存在惩罚</span>
              <el-input-number
                v-if="form.presence_penalty_enabled"
                v-model="form.presence_penalty"
                :min="-2"
                :max="2"
                :step="0.05"
                controls-position="right"
              />
            </div>
            <div class="sampling-control">
              <el-switch
                :model-value="form.seed_enabled"
                @update:model-value="setSamplingEnabled('seed', $event)"
              />
              <span>Seed</span>
              <el-input-number
                v-if="form.seed_enabled"
                v-model="form.seed"
                :min="0"
                :max="2147483647"
                :step="1"
                controls-position="right"
              />
            </div>
          </div>
        </el-form-item>
        <template v-if="form.provider === 'anthropic'">
          <el-form-item label="思考模式">
            <el-segmented
              v-model="form.thinking_mode"
              :options="[
                { label: '关闭', value: 'disabled' },
                { label: '自适应', value: 'adaptive' },
                { label: '固定预算', value: 'enabled' },
              ]"
              @change="onThinkingModeChange"
            />
          </el-form-item>
          <el-form-item v-if="form.thinking_mode === 'enabled'" label="思考预算">
            <el-input-number
              v-model="form.thinking_budget"
              :min="1024"
              :max="Math.max(1024, form.max_tokens - 1024)"
              :step="1024"
              style="width:100%"
            />
          </el-form-item>
          <el-form-item label="Anthropic Beta">
            <el-input v-model="form.anthropic_beta" placeholder="例如：context-1m-2025-08-07" />
          </el-form-item>
        </template>
        <el-form-item label="推理强度">
          <el-select v-model="form.reasoning_effort" clearable style="width:100%">
            <el-option label="由模型决定" value="" />
            <el-option label="Low" value="low" />
            <el-option label="Medium" value="medium" />
            <el-option label="High" value="high" />
            <el-option label="XHigh" value="xhigh" />
            <el-option label="Max" value="max" />
          </el-select>
        </el-form-item>
        <el-form-item label="限速 (RPM)">
          <el-input-number v-model="form.rpm_limit" :min="0" :max="1000" :step="5" style="width:100%" />
          <div class="hint" style="margin-top:4px">每分钟最大请求数，0 表示不限制（适用于受并发上限的中转站）</div>
        </el-form-item>
        <el-form-item label="限速 (TPM)">
          <el-input-number v-model="form.tpm_limit" :min="0" :max="2000000" :step="1000" style="width:100%" />
          <div class="hint" style="margin-top:4px">每分钟最大预估 token，0 表示不限制；系统会按输入长度 + max_tokens 预留额度</div>
        </el-form-item>
        <el-form-item label="API 调用路径">
          <el-select v-model="form.api_style" style="width:100%">
            <el-option label="/chat/completions" value="/chat/completions" />
            <el-option label="/v1/chat/completions" value="/v1/chat/completions" />
            <el-option label="/messages" value="/messages" />
            <el-option label="/responses" value="/responses" />
            <el-option label="/v1/responses" value="/v1/responses" />
            <el-option label="gemini（Google Gemini REST）" value="gemini" />
          </el-select>
          <div class="hint" style="margin-top:4px">路径直接拼接到 Base URL 后面；填写 Base URL 或选择提供商可自动识别</div>
        </el-form-item>
        <el-form-item label="省略参数">
          <el-checkbox v-model="form.omit_max_tokens" @change="onOmitMaxTokensChange">自动 max_tokens</el-checkbox>
          <el-checkbox v-model="form.omit_temperature" style="margin-left:16px">不传入 temperature</el-checkbox>
          <div class="hint" style="margin-top:4px">部分提供商不接受这些参数，勾选后跳过</div>
        </el-form-item>
        <el-form-item label="设为默认">
          <el-switch v-model="form.is_default" />
          <span class="hint">默认模型用于所有 AI 任务</span>
        </el-form-item>
      </el-form>

      <!-- In-dialog test result -->
      <div v-if="dialogTestResult" style="margin-top:12px">
        <el-alert
          :type="dialogTestResult.ok ? (dialogTestResult.model_match === false ? 'warning' : 'success') : 'error'"
          :title="dialogTestResult.ok
            ? formatTestResultSuccess(dialogTestResult)
            : formatTestResultError(dialogTestResult)"
          :closable="false"
          show-icon
        />
        <el-collapse v-if="dialogTestResult.raw_body" style="margin-top:8px">
          <el-collapse-item title="查看原始响应">
            <pre class="raw-body-pre">{{ dialogTestResult.raw_body }}</pre>
          </el-collapse-item>
        </el-collapse>
      </div>

      <template #footer>
        <el-button :disabled="submitting" @click="cancelDialog">取消</el-button>
        <el-button
          type="info"
          :loading="dialogTesting"
          :disabled="submitting"
          @click="testDialogForm"
        >测试连接</el-button>
        <el-button type="primary" @click="submitForm" :loading="submitting">
          {{ editingProfile ? '保存' : '创建' }}
        </el-button>
      </template>
    </el-dialog>
  </div>
</template>

<script setup lang="ts">
import { ref, reactive, onMounted } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import { Plus, Refresh, StarFilled } from '@element-plus/icons-vue'
import { getApiErrorMessage, llmProfileApi } from '@/api'
import type {
  CreativeWritingRanking,
  LLMFailoverPolicy,
  LLMProfileModelRequest,
  LLMProfileTestRequest,
  LLMProfileTestResult,
} from '@/api'
import type { FormInstance, FormRules } from 'element-plus'
import type { LLMProfile, ProfileUsage } from './llmSettingsTypes'
import type { LLMProfileForm } from './llmProfileDefaults'
import LLMFailoverSettings from './LLMFailoverSettings.vue'
import { normalizeLLMFailoverPolicy } from './llmFailoverPolicy'
import { useLLMProfileChecks } from './useLLMProfileChecks'
import {
  applyDeepSeekV4ProDefaults,
  createDefaultLLMProfileForm,
  defaultContextWindowForProfile,
  inferLLMProvider,
  isDeepSeekV4ProModel,
  normalizeLLMEndpoint,
	sameLLMCredentialEndpoint,
} from './llmProfileDefaults'

type TestResult = LLMProfileTestResult

const profiles = ref<LLMProfile[]>([])
const usageMap = ref<Record<string, ProfileUsage>>({})
const loading = ref(false)
const showCreateDialog = ref(false)
const submitting = ref(false)
const editingProfile = ref<LLMProfile | null>(null)
const formRef = ref<FormInstance>()

const failoverLoading = ref(false)
const failoverSaving = ref(false)
const creativeRankings = ref<CreativeWritingRanking[]>([])
const failoverPolicy = ref<LLMFailoverPolicy>({
  enabled: true,
  retry_count: 2,
  base_delay_ms: 1000,
  max_delay_ms: 30000,
  auto_discover_models: true,
  max_models_per_profile: 3,
  candidate_cooldown_seconds: 900,
  profile_cooldown_seconds: 300,
  ranking_metric: 'novel_story',
  profile_order: [],
  creative_profile_order: [],
  advanced_profile_order: [],
  quality_escalation_after_failures: 2,
  advanced_quality_attempt_limit: 2,
  quality_cycle_timeout_seconds: 3600,
  excluded_profile_ids: [],
  creative_ranking_source_url: '',
  creative_ranking_snapshot: '',
})

function formatTestResultError(result: TestResult): string {
  if (result.code === 'LLM_MODEL_IDENTITY_MISMATCH') {
    const reported = result.reported_model || '未返回模型标识'
    return `模型身份校验失败：请求 ${result.requested_model || form.model_name}，实际返回 ${reported}`
  }
  return `连接失败: ${result.error || '未知错误'}`
}

function formatTestResultSuccess(result: TestResult): string {
  if (result.model_match === false) {
    const actual = result.reported_models?.filter(Boolean).join('、') || '未返回模型标识'
    return `连接可用，但模型身份不匹配 · 请求: ${result.requested_model || form.model_name} · 实际: ${actual} · 耗时 ${result.duration_ms} ms`
  }
  return `连接成功 · 模型: ${result.model} · 耗时 ${result.duration_ms} ms`
}

const defaultForm = createDefaultLLMProfileForm

const form = reactive<LLMProfileForm>({ ...defaultForm() })
const {
  availableModels, discovered, modelNotListed, loadingModels, beginDiscovery,
  dialogTesting, dialogTestResult, runProbe, formRevision,
} = useLLMProfileChecks(form, showCreateDialog, () => editingProfile.value?.id)

const rules: FormRules = {
  name: [{ required: true, message: '请输入配置名称', trigger: 'blur' }],
  provider: [{ required: true, message: '请选择提供商', trigger: 'change' }],
  base_url: [{ required: true, message: '请输入 API Base URL', trigger: 'blur' }],
  api_key: [{
    validator: (_rule: any, value: string, callback: (error?: Error) => void) => {
	      if (value || canReuseSavedCredential() || isLocalCompatibleEndpoint()) {
        callback()
        return
      }
      callback(new Error('请输入 API Key'))
    },
    trigger: 'blur',
  }],
  model_name: [{ required: true, message: '请输入模型名称', trigger: 'blur' }],
}

onMounted(async () => {
  await Promise.all([fetchProfiles(), fetchUsage(), fetchFailoverPolicy()])
})

async function fetchFailoverPolicy() {
  failoverLoading.value = true
  try {
    const res = await llmProfileApi.getFailoverPolicy()
    Object.assign(failoverPolicy.value, res.data.data, {
      profile_order: res.data.data.profile_order || [],
      creative_profile_order: res.data.data.creative_profile_order || [],
      advanced_profile_order: res.data.data.advanced_profile_order || [],
      excluded_profile_ids: res.data.data.excluded_profile_ids || [],
    })
    creativeRankings.value = res.data.rankings || []
  } catch (error) {
    ElMessage.error(getApiErrorMessage(error, '获取模型切换策略失败'))
  } finally {
    failoverLoading.value = false
  }
}

async function saveFailoverPolicy() {
  failoverSaving.value = true
  try {
    const normalized = normalizeLLMFailoverPolicy(failoverPolicy.value)
    Object.assign(failoverPolicy.value, normalized)
    const res = await llmProfileApi.updateFailoverPolicy(normalized)
    Object.assign(failoverPolicy.value, res.data.data)
    creativeRankings.value = res.data.rankings || []
    ElMessage.success('模型切换策略已保存')
  } catch (error) {
    ElMessage.error(getApiErrorMessage(error, '保存模型切换策略失败'))
  } finally {
    failoverSaving.value = false
  }
}

async function fetchProfiles() {
  loading.value = true
  try {
    const res = await llmProfileApi.list()
    profiles.value = res.data.data || []
  } catch (error) {
    ElMessage.error(getApiErrorMessage(error, '获取模型配置失败'))
  } finally {
    loading.value = false
  }
}

async function fetchUsage() {
  try {
    const res = await llmProfileApi.usage()
    const items: ProfileUsage[] = res.data.data || []
    usageMap.value = Object.fromEntries(items.map(item => [item.profile_id, item]))
  } catch {
    usageMap.value = {}
  }
}

function profileUsage(profile: LLMProfile): ProfileUsage {
  return usageMap.value[profile.id] || {
    profile_id: profile.id,
    chapter_count: 0,
    input_tokens: 0,
    output_tokens: 0,
    total_tokens: 0,
    estimated_source: '',
  }
}

function formatTokens(tokens: number) {
  if (!tokens) return '0'
  if (tokens >= 1_000_000) return `${(tokens / 1_000_000).toFixed(2)}M`
  if (tokens >= 1_000) return `${(tokens / 1_000).toFixed(1)}K`
  return String(tokens)
}

function formatMaxTokens(profile: LLMProfile) {
  return profile.omit_max_tokens || profile.max_tokens <= 0 ? '自动' : formatTokens(profile.max_tokens)
}

function isLocalCompatibleEndpoint() {
  if (form.provider !== 'openai_compatible') return false
  const url = form.base_url.toLowerCase()
  return url.includes('localhost') ||
    url.includes('127.0.0.1') ||
    url.includes('[::1]') ||
    url.includes('0.0.0.0') ||
    url.includes('ollama') ||
    /^https?:\/\/(10\.|192\.168\.|172\.(1[6-9]|2\d|3[0-1])\.)/.test(url)
}

function canReuseSavedCredential(): boolean {
	const saved = editingProfile.value
	return Boolean(saved?.has_api_key && sameLLMCredentialEndpoint(form, saved))
}

// ── Auto-detection ────────────────────────────────────────────────────────────
// Infer provider, api_style, and omit flags from well-known URL/model patterns.
function autoDetect() {
  const url = form.base_url.toLowerCase()
  if (form.model_name.toLowerCase().includes('claude-sonet')) {
    form.model_name = form.model_name.replace(/claude-sonet/ig, 'claude-sonnet')
  }
  const model = form.model_name.toLowerCase()

  const inferredProvider = inferLLMProvider(url)
  if (inferredProvider) {
    form.provider = inferredProvider
  }
  // Derive api_style from resolved provider + model name
  applyProviderDefaults(form.provider, model)
  if (isDeepSeekV4ProModel(model)) {
    applyDeepSeekV4ProDefaults(form)
  }
  normalizeEndpointForm()
}

// Apply canonical defaults for a given provider (also called when provider dropdown changes).
function applyProviderDefaults(provider: string, modelHint = '') {
  switch (provider) {
    case 'anthropic':
      form.api_style = '/messages'
      form.omit_max_tokens = false
      if (form.max_tokens <= 0) form.max_tokens = 8192
      form.omit_temperature = form.thinking_mode !== 'disabled'
      if (!form.base_url || form.base_url === 'https://api.openai.com/v1') {
        form.base_url = 'https://api.anthropic.com/v1'
      }
      if (!form.model_name) {
        form.model_name = 'claude-sonnet-4-5'
      }
      break
    case 'gemini':
      form.api_style = 'gemini'
      form.omit_max_tokens = true  // Gemini uses generationConfig.maxOutputTokens, not max_tokens
      form.max_tokens = 0
      form.omit_temperature = false
      if (!form.base_url || form.base_url === 'https://api.openai.com/v1') {
        form.base_url = 'https://generativelanguage.googleapis.com/v1beta'
      }
      break
    case 'openai': {
      // OpenAI o-series / codex → Responses API; others → Chat Completions
      const responsesPatterns = [/^o\d/, /^codex/, /gpt-4o-realtime/, /gpt-4o-audio/]
      if (responsesPatterns.some(p => p.test(modelHint))) {
        form.api_style = '/responses'
        form.omit_temperature = true
      } else {
        form.api_style = '/chat/completions'
        form.omit_temperature = false
      }
      break
    }
    default: // openai_compatible and fallback
      form.api_style = '/chat/completions'
  }
}

function onProviderChange(provider: string) {
  applyProviderDefaults(provider, form.model_name.toLowerCase())
  normalizeEndpointForm()
}

function normalizeEndpointForm() {
	const normalized = normalizeLLMEndpoint(form.provider, form.base_url, form.api_style)
	form.base_url = normalized.baseURL
	form.api_style = normalized.apiStyle
}

function onThinkingModeChange(mode: string | number | boolean) {
  form.omit_temperature = String(mode) !== 'disabled'
  if (String(mode) !== 'enabled') form.thinking_budget = 0
  if (String(mode) === 'enabled' && form.thinking_budget < 1024) {
    form.thinking_budget = Math.min(16384, Math.max(1024, form.max_tokens - 1024))
  }
}

function onMaxTokensChange(value: number | undefined) {
  form.omit_max_tokens = Number(value || 0) <= 0
}

function onOmitMaxTokensChange(value: string | number | boolean) {
  if (Boolean(value)) {
    form.max_tokens = 0
  } else if (form.max_tokens <= 0) {
    form.max_tokens = 8192
  }
}

type SamplingField = 'top_p' | 'frequency_penalty' | 'presence_penalty' | 'seed'

const samplingDefaults: Record<SamplingField, number> = {
  top_p: 1,
  frequency_penalty: 0,
  presence_penalty: 0,
  seed: 0,
}

function setSamplingEnabled(field: SamplingField, value: string | number | boolean) {
  const enabled = Boolean(value)
  const formRecord = form as unknown as Record<string, number | boolean | null>
  formRecord[`${field}_enabled`] = enabled
  if (enabled) {
    if (formRecord[field] == null) formRecord[field] = samplingDefaults[field]
    return
  }
  formRecord[field] = null
}

// ── Test helpers ──────────────────────────────────────────────────────────────
async function fetchAvailableModels() {
  if (!form.base_url || !form.base_url.trim()) {
    ElMessage.warning('请先填写 API Base URL')
    return
  }
  const hasInlineKey = !!form.api_key
  const reuseSavedCredential = !hasInlineKey && canReuseSavedCredential()
  if (!hasInlineKey && !reuseSavedCredential && !isLocalCompatibleEndpoint()) {
    ElMessage.warning('请先填写 API Key')
    return
  }

  normalizeEndpointForm()
  const current = beginDiscovery()
  try {
    const payload: LLMProfileModelRequest = {
      base_url: form.base_url.trim(),
      provider: form.provider,
      api_style: form.api_style,
    }
    if (hasInlineKey) {
      payload.api_key = form.api_key
    } else if (reuseSavedCredential && editingProfile.value) {
      payload.profile_id = editingProfile.value.id
    }
    const res = await llmProfileApi.models(payload)
    if (!current()) return
    if (!res.data.ok) {
      ElMessage.error(res.data.error || '获取模型失败')
      return
    }
    const models = res.data.models || []
    discovered.value = models
    ElMessage.success(`已获取 ${models.length} 个模型`)
    if (!form.model_name && models.length > 0) {
      form.model_name = models[0].id
      autoDetect()
    }
  } catch (error: any) {
    if (current()) ElMessage.error(getApiErrorMessage(error, '获取模型失败'))
  } finally {
    if (current()) loadingModels.value = false
  }
}

async function testDialogForm() {
  // Base URL and model name are always required
  if (!form.base_url || !form.base_url.trim()) {
    ElMessage.warning('请先填写 API Base URL')
    return
  }
  if (!form.model_name || !form.model_name.trim()) {
    ElMessage.warning('请先填写模型名称')
    return
  }

  // When creating a new profile, api_key is mandatory.
  // When editing an existing profile, the saved key can be reused via profile_id.
  const hasInlineKey = !!form.api_key
  const reuseSavedCredential = !hasInlineKey && canReuseSavedCredential()
  if (!hasInlineKey && !reuseSavedCredential && !isLocalCompatibleEndpoint()) {
    ElMessage.warning('请先填写 API Key')
    return
  }

  normalizeEndpointForm()
  await runProbe(async () => {
    const payload: LLMProfileTestRequest = {
      base_url: form.base_url.trim(),
      model_name: form.model_name.trim(),
      api_style: form.api_style,
      provider: form.provider,
      max_tokens: form.max_tokens,
      temperature: form.temperature,
      top_p: form.top_p_enabled ? form.top_p : null,
      frequency_penalty: form.frequency_penalty_enabled ? form.frequency_penalty : null,
      presence_penalty: form.presence_penalty_enabled ? form.presence_penalty : null,
      seed: form.seed_enabled ? form.seed : null,
      thinking_mode: form.thinking_mode,
      thinking_budget: form.thinking_budget,
      reasoning_effort: form.reasoning_effort,
      anthropic_beta: form.anthropic_beta.trim(),
      omit_max_tokens: form.omit_max_tokens,
      omit_temperature: form.omit_temperature,
    }
    if (hasInlineKey) {
      payload.api_key = form.api_key
    } else if (reuseSavedCredential && editingProfile.value) {
      // Re-test the saved profile's key (backend loads it from DB).
      // Also send current form values so any edits are tested, not stale DB data.
      payload.profile_id = editingProfile.value.id
    }
    try {
      return (await llmProfileApi.test(payload)).data
    } catch (error: any) {
      return { ok: false, error: getApiErrorMessage(error, '请求失败') }
    }
  })
}

// ── CRUD ──────────────────────────────────────────────────────────────────────
function editProfile(profile: LLMProfile) {
  editingProfile.value = profile
  Object.assign(form, {
    name: profile.name,
    provider: profile.provider,
    base_url: profile.base_url,
    api_key: '',
    model_name: profile.model_name,
    max_tokens: profile.max_tokens,
    context_window: profile.context_window || defaultContextWindowForProfile(profile.base_url, profile.model_name),
    temperature: profile.temperature,
    top_p: profile.top_p,
    top_p_enabled: profile.top_p !== null,
    frequency_penalty: profile.frequency_penalty,
    frequency_penalty_enabled: profile.frequency_penalty !== null,
    presence_penalty: profile.presence_penalty,
    presence_penalty_enabled: profile.presence_penalty !== null,
    seed: profile.seed,
    seed_enabled: profile.seed !== null,
    rpm_limit: profile.rpm_limit,
    tpm_limit: profile.tpm_limit,
    thinking_mode: profile.thinking_mode || 'disabled',
    thinking_budget: profile.thinking_budget || 0,
    reasoning_effort: profile.reasoning_effort || '',
    anthropic_beta: profile.anthropic_beta || '',
    omit_max_tokens: profile.omit_max_tokens,
    omit_temperature: profile.omit_temperature,
    api_style: normalizeAPIStyle(profile.api_style),
    failover_enabled: profile.failover_enabled,
    failover_priority: profile.failover_priority || 0,
    auto_discover_models: profile.auto_discover_models,
    fallback_models: [...(profile.fallback_models || [])],
    is_default: profile.is_default,
  })
  showCreateDialog.value = true
}

// Reset all dialog state — called by @closed event (fires after animation on any close path:
// X button, Escape, backdrop click, or explicit cancelDialog). This ensures editingProfile
// is always null before the next open, preventing a create form from submitting as an update.
function onDialogClosed() {
  if (showCreateDialog.value) return
  editingProfile.value = null
  Object.assign(form, defaultForm())
}

function cancelDialog() {
  showCreateDialog.value = false
  // State reset is handled by @closed handler above
}

// Map legacy api_style codes (stored pre-refactor) to path-based values used by the dropdown.
function normalizeAPIStyle(s: string): string {
  const legacy: Record<string, string> = {
    chat_completions: '/chat/completions',
    messages: '/messages',
    responses: '/responses',
  }
  return legacy[s] ?? s ?? '/chat/completions'
}

async function submitForm() {
  if (!formRef.value || submitting.value || !showCreateDialog.value) return
  const revision = formRevision()
  const valid = await formRef.value.validate().catch(() => false)
  if (!valid || submitting.value || revision !== formRevision() || !showCreateDialog.value) return

	normalizeEndpointForm()
	if (editingProfile.value?.has_api_key && !form.api_key && !canReuseSavedCredential()) {
		ElMessage.warning('更换供应商、API Base URL 或接口类型时必须填写新的 API Key')
		return
	}
	submitting.value = true
  try {
    if (editingProfile.value) {
      const payload: any = { ...form }
      if (!payload.api_key) delete payload.api_key
      await llmProfileApi.update(editingProfile.value.id, payload)
      ElMessage.success('配置已更新')
    } else {
      await llmProfileApi.create({ ...form, fallback_models: [...form.fallback_models] })
      ElMessage.success('配置已创建')
    }
    cancelDialog()
    await Promise.all([fetchProfiles(), fetchUsage()])
  } catch (error: any) {
    ElMessage.error(getApiErrorMessage(error, '操作失败'))
  } finally {
    submitting.value = false
  }
}

async function setDefault(profile: LLMProfile) {
  try {
    await llmProfileApi.setDefault(profile.id)
    ElMessage.success(`已将"${profile.name}"设为默认模型`)
    await fetchProfiles()
  } catch (error) {
    ElMessage.error(getApiErrorMessage(error, '设置默认失败'))
  }
}

async function deleteProfile(profile: LLMProfile) {
  try {
    await ElMessageBox.confirm(
      `确认删除配置"${profile.name}"？`,
      '删除确认',
      { type: 'warning' }
    )
  } catch {
    return
  }
  try {
    await llmProfileApi.delete(profile.id)
    ElMessage.success('已删除')
    await Promise.all([fetchProfiles(), fetchUsage()])
  } catch (error) {
    ElMessage.error(getApiErrorMessage(error, '删除失败'))
  }
}

function providerTagType(provider: string) {
  const map: Record<string, string> = {
    openai: 'success',
    openai_compatible: '',
    anthropic: 'warning',
    gemini: 'primary',
  }
  return (map[provider] || 'info') as any
}
</script>

<style scoped src="./LLMSettings.css"></style>
