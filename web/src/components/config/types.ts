export interface MatchRules {
  contains?: string[]
  prefixes?: string[]
  exact?: string[]
}

export interface ThinkingConfig {
  // 后端 ThinkingLevel 六档 IntEnum（GenerateContent wire 口径）：
  // LOW=1/MEDIUM=2/HIGH=3/MINIMAL=4/VERY_HIGH=5/EXTRA_HIGH=6
  // （ListModels 显示枚举把 Extra High 记作 5，目录入口归一化为 wire 6）。
  level?: 'MINIMAL' | 'LOW' | 'MEDIUM' | 'HIGH' | 'VERY_HIGH' | 'EXTRA_HIGH'
  mode?: number
}

export interface GenerationConfigDefaults {
  response_mime_type?: string | null
  image_output_mode?: 'image_only' | 'text_and_image' | string | null
  media_resolution?: 'LOW' | 'MEDIUM' | 'HIGH' | number | null
  thinking_config?: ThinkingConfig | null
  temperature?: number | null
  top_p?: number | null
  top_k?: number | null
  max_output_tokens?: number | null
}

export type SafetySettingsMap = Record<string, number>

export interface ModelOverrideItem {
  is_image_model?: boolean
  default_tools?: string[]
  generation_config_defaults?: GenerationConfigDefaults
  clear_generation_config_indexes?: number[]
  /** 锁定后客户端传入的同槽参数被忽略，始终按档案值下发（如 16=思考强度） */
  lock_generation_config_indexes?: number[]
  disable_safety_settings?: boolean
  drop_unsupported_params?: boolean
  safety_settings?: SafetySettingsMap
}

export interface ModelProfileItem extends ModelOverrideItem {
  name?: string | number | null
  match?: MatchRules
}

export type ModelOverrideMap = Record<string, ModelOverrideItem>

export interface ModelDefaultsConfig {
  drop_unsupported_params?: boolean
  profiles?: ModelProfileItem[]
  models?: ModelOverrideMap
}

export interface CompatProtocolConfig {
  default_model?: string
  model_mapping?: Record<string, string>
}

export interface CompatConfig {
  openai?: CompatProtocolConfig
  claude?: CompatProtocolConfig
}

export interface ApiKeyConfigItem {
  name?: string
  key: string
  created_at?: string
}

export interface ParsedConfigYaml {
  api_keys?: (ApiKeyConfigItem | string)[]
  compat?: CompatConfig
  model_defaults?: ModelDefaultsConfig
  [key: string]: unknown
}
