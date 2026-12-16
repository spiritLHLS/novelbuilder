<template>
  <section class="failover-settings" v-loading="loading">
    <div class="section-heading">
      <div>
        <h2>模型故障切换</h2>
        <a
          class="ranking-source"
          :href="policy.creative_ranking_source_url"
          target="_blank"
          rel="noreferrer"
        >SuperCLUE-Writing · {{ policy.creative_ranking_snapshot }}</a>
      </div>
      <el-button type="primary" :loading="saving" @click="$emit('save')">
        <el-icon><Check /></el-icon>
        保存切换策略
      </el-button>
    </div>

    <div class="failover-grid">
      <label class="setting-control setting-toggle">
        <span>自动切换</span>
        <el-switch v-model="policy.enabled" />
      </label>
      <label class="setting-control">
        <span>传输失败重试</span>
        <el-input-number v-model="policy.retry_count" :min="0" :max="2" controls-position="right" />
      </label>
      <label class="setting-control">
        <span>初始退避</span>
        <el-input-number v-model="policy.base_delay_ms" :min="100" :max="60000" :step="100" controls-position="right" />
      </label>
      <label class="setting-control">
        <span>最大退避</span>
        <el-input-number v-model="policy.max_delay_ms" :min="policy.base_delay_ms" :max="120000" :step="1000" controls-position="right" />
      </label>
      <label class="setting-control setting-toggle">
        <span>自动发现模型</span>
        <el-switch v-model="policy.auto_discover_models" />
      </label>
      <label class="setting-control">
        <span>每平台候选数</span>
        <el-input-number v-model="policy.max_models_per_profile" :min="1" :max="10" controls-position="right" />
      </label>
      <label class="setting-control">
        <span>模型冷却（秒）</span>
        <el-input-number
          v-model="policy.candidate_cooldown_seconds"
          :min="5"
          :max="86400"
          :step="60"
          controls-position="right"
        />
      </label>
      <label class="setting-control">
        <span>平台冷却（秒）</span>
        <el-input-number
          v-model="policy.profile_cooldown_seconds"
          :min="5"
          :max="86400"
          :step="60"
          controls-position="right"
        />
      </label>
      <label class="setting-control setting-wide">
        <span>排序口径</span>
        <el-segmented
          v-model="policy.ranking_metric"
          :options="[
            { label: '小说故事', value: 'novel_story' },
            { label: '综合写作', value: 'overall' },
          ]"
        />
      </label>
      <label class="setting-control">
        <span>连续质量失败阈值</span>
        <el-input-number
          v-model="policy.quality_escalation_after_failures"
          :min="1"
          :max="9"
          controls-position="right"
        />
      </label>
      <label class="setting-control">
        <span>先进序列最多尝试</span>
        <el-input-number
          v-model="policy.advanced_quality_attempt_limit"
          :min="1"
          :max="maxAdvancedQualityAttempts"
          controls-position="right"
        />
      </label>
      <label class="setting-control">
        <span>单章质量周期上限（秒）</span>
        <el-input-number
          v-model="policy.quality_cycle_timeout_seconds"
          :min="300"
          :max="5400"
          :step="300"
          controls-position="right"
        />
      </label>
      <label class="setting-control setting-wide">
        <span>中文创作优先序列</span>
        <el-select
          v-model="policy.creative_profile_order"
          multiple
          clearable
          collapse-tags
          :multiple-limit="maxQualitySequenceProfiles"
        >
          <el-option
            v-for="profile in creativeProfileOptions"
            :key="profile.id"
            :label="profileLabel(profile)"
            :value="profile.id"
          />
        </el-select>
      </label>
      <label class="setting-control setting-wide">
        <span>先进模型升级序列</span>
        <el-select
          v-model="policy.advanced_profile_order"
          multiple
          clearable
          collapse-tags
          :multiple-limit="maxQualitySequenceProfiles"
        >
          <el-option
            v-for="profile in advancedProfileOptions"
            :key="profile.id"
            :label="profileLabel(profile)"
            :value="profile.id"
          />
        </el-select>
      </label>
      <label class="setting-control setting-wide">
        <span>通用传输顺序</span>
        <el-select v-model="policy.profile_order" multiple clearable collapse-tags>
          <el-option
            v-for="profile in generalProfileOptions"
            :key="profile.id"
            :label="profileLabel(profile)"
            :value="profile.id"
          />
        </el-select>
      </label>
      <label class="setting-control setting-wide">
        <span>排除平台</span>
        <el-select v-model="policy.excluded_profile_ids" multiple clearable collapse-tags>
          <el-option v-for="profile in profiles" :key="profile.id" :label="profile.name" :value="profile.id" />
        </el-select>
      </label>
    </div>

    <div v-if="rankingPreview.length" class="ranking-preview">
      <span v-for="item in rankingPreview" :key="item.model">
        {{ item.model }} {{ rankingScore(item).toFixed(2) }}
      </span>
    </div>
  </section>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { Check } from '@element-plus/icons-vue'
import type { CreativeWritingRanking, LLMFailoverPolicy } from '@/api'
import type { LLMProfile } from './llmSettingsTypes'

const policy = defineModel<LLMFailoverPolicy>('policy', { required: true })
const maxQualitySequenceProfiles = 10
const props = defineProps<{
  profiles: LLMProfile[]
  rankings: CreativeWritingRanking[]
  loading: boolean
  saving: boolean
}>()

defineEmits<{ save: [] }>()

function rankingScore(item: CreativeWritingRanking): number {
  return policy.value.ranking_metric === 'overall' ? item.overall_score : item.novel_story_score
}

const rankingPreview = computed(() => [...props.rankings]
  .sort((left, right) => rankingScore(right) - rankingScore(left))
  .slice(0, 5))

const excludedProfileIds = computed(() => new Set(policy.value.excluded_profile_ids))
const creativeProfileIds = computed(() => new Set(policy.value.creative_profile_order))
const advancedProfileIds = computed(() => new Set(policy.value.advanced_profile_order))
const generalProfileOptions = computed(() => props.profiles
  .filter(profile => !excludedProfileIds.value.has(profile.id)))
const qualityProfileOptions = computed(() => generalProfileOptions.value
  .filter(profile => profile.failover_enabled))
const creativeProfileOptions = computed(() => qualityProfileOptions.value
  .filter(profile => !advancedProfileIds.value.has(profile.id)))
const advancedProfileOptions = computed(() => qualityProfileOptions.value
  .filter(profile => !creativeProfileIds.value.has(profile.id)))
const maxAdvancedQualityAttempts = computed(() => Math.max(
  1,
  10 - policy.value.quality_escalation_after_failures,
))

function profileLabel(profile: LLMProfile): string {
  return `${profile.name} · ${profile.model_name}`
}
</script>

<style scoped>
.failover-settings {
  margin-bottom: 20px;
  padding: 16px 0;
  border-top: 1px solid var(--el-border-color-light);
  border-bottom: 1px solid var(--el-border-color-light);
}
.section-heading {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 16px;
  margin-bottom: 14px;
}
.section-heading h2 {
  margin: 0 0 3px;
  color: var(--nb-text-primary);
  font-size: 17px;
  font-weight: 650;
}
.ranking-source {
  color: #2f6b9a;
  font-size: 12px;
  text-decoration: none;
}
.ranking-source:hover { text-decoration: underline; }
.failover-grid {
  display: grid;
  grid-template-columns: repeat(4, minmax(150px, 1fr));
  gap: 10px 14px;
}
.setting-control {
  display: grid;
  grid-template-rows: auto 32px;
  gap: 4px;
  min-width: 0;
  color: var(--nb-text-secondary);
  font-size: 12px;
}
.setting-control :deep(.el-input-number),
.setting-control :deep(.el-select),
.setting-control :deep(.el-segmented) { width: 100%; }
.setting-toggle {
  grid-template-columns: minmax(0, 1fr) auto;
  grid-template-rows: 32px;
  align-items: center;
  padding-top: 18px;
}
.setting-wide { grid-column: span 2; }
.ranking-preview {
  display: flex;
  flex-wrap: wrap;
  gap: 6px 14px;
  margin-top: 12px;
  padding-top: 10px;
  border-top: 1px solid var(--el-border-color-extra-light);
  color: var(--nb-text-muted);
  font-size: 12px;
  font-variant-numeric: tabular-nums;
}
@media (max-width: 900px) {
  .failover-grid { grid-template-columns: repeat(2, minmax(0, 1fr)); }
}
@media (max-width: 640px) {
  .section-heading { align-items: stretch; flex-direction: column; }
  .failover-grid { grid-template-columns: 1fr; }
  .setting-wide { grid-column: auto; }
}
</style>
