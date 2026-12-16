export const DEPLOYMENT_PROFILES = ['minimal', 'standard', 'heavy', 'complete'] as const

const deploymentLabels: Record<(typeof DEPLOYMENT_PROFILES)[number], string> = {
  minimal: '极简 (minimal)',
  standard: '标准 (standard)',
  heavy: '重型 (heavy)',
  complete: '完整 (complete)',
}

export function deploymentProfileLabel(value: unknown): string {
  const profile = String(value || '') as (typeof DEPLOYMENT_PROFILES)[number]
  return deploymentLabels[profile] || '未知'
}

export function qualityCapabilityLabel(value: unknown): string {
	if (value === 'full') return '全部组件就绪'
	if (value === 'enhanced') return '可选组件部分就绪'
	if (value === 'core') return '核心组件就绪'
	return '未知'
}

export function runtimeServiceEnabled(status: any, service: string): boolean {
  return Boolean(status?.sidecar?.capabilities?.services?.[service]?.enabled)
}
