package config

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
)

// RotatorDriftItem describes one missing or outdated scheduling/quota setting
// compared against the embedded defaults.yaml template.
type RotatorDriftItem struct {
	Path        string `json:"path"`
	Kind        string `json:"kind"`
	Current     any    `json:"current,omitempty"`
	Recommended any    `json:"recommended,omitempty"`
	Message     string `json:"message"`
}

// Internal readers share an immutable parse of the embedded template.
var defaultDocument = sync.OnceValues(func() (map[string]any, error) {
	return ParseYAML(defaultYAML)
})

// DefaultDocument returns a fresh copy for callers that edit the defaults.
func DefaultDocument() (map[string]any, error) {
	doc, err := defaultDocument()
	if err != nil {
		return nil, err
	}
	return deepCloneMap(doc), nil
}

func deepCloneValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = deepCloneValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = deepCloneValue(val)
		}
		return out
	case []string:
		out := make([]string, len(x))
		copy(out, x)
		return out
	default:
		return v
	}
}

func deepCloneMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	out, _ := deepCloneValue(m).(map[string]any)
	return out
}

func lookupCaseInsensitive(m map[string]any, key string) (string, any, bool) {
	if m == nil {
		return "", nil, false
	}
	if v, ok := m[key]; ok {
		return key, v, true
	}
	for k, v := range m {
		if strings.EqualFold(k, key) {
			return k, v, true
		}
	}
	return "", nil, false
}

func asFloatOK(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

func stringSliceContainsFold(v any, target string) bool {
	switch list := v.(type) {
	case []string:
		for _, item := range list {
			if strings.EqualFold(strings.TrimSpace(item), target) {
				return true
			}
		}
	case []any:
		for _, raw := range list {
			if s, ok := raw.(string); ok && strings.EqualFold(strings.TrimSpace(s), target) {
				return true
			}
		}
	}
	return false
}

func appendUniqueStringFold(v any, target string) []any {
	var out []any
	found := false
	switch list := v.(type) {
	case []string:
		for _, item := range list {
			out = append(out, item)
			if strings.EqualFold(strings.TrimSpace(item), target) {
				found = true
			}
		}
	case []any:
		for _, raw := range list {
			out = append(out, raw)
			if s, ok := raw.(string); ok && strings.EqualFold(strings.TrimSpace(s), target) {
				found = true
			}
		}
	}
	if !found {
		out = append(out, target)
	}
	return out
}

// EffectiveRotatorMap returns a deep-cloned rotator config merged over defaults.
func EffectiveRotatorMap(doc map[string]any) map[string]any {
	defaults, err := defaultDocument()
	var base map[string]any
	if err == nil {
		if rawDef, ok := defaults["rotator"].(map[string]any); ok {
			base = deepCloneMap(rawDef)
		}
	}
	if base == nil {
		base = map[string]any{
			"max_retries":          5,
			"strategy":             "sticky",
			"stickiness_bonus":     2000.0,
			"stickiness_threshold": 0.8,
			"drip_penalty":         500.0,
			"tier_weights": map[string]any{
				"Free":      0.0,
				"Plus":      0.5,
				"Pro_Trial": 0.75,
				"Pro":       1.0,
				"Ultra":     2.0,
				"Ultra_20X": 3.0,
			},
			"cooldowns": map[string]any{
				"rate_limited_short":         60,
				"rate_limited_drip":          300,
				"rate_limited_drip_extended": 600,
			},
		}
	}
	raw, ok := doc["rotator"].(map[string]any)
	if !ok {
		return base
	}
	for _, k := range []string{"max_retries", "strategy", "stickiness_bonus", "stickiness_threshold", "drip_penalty"} {
		if v, exists := raw[k]; exists && v != nil {
			base[k] = v
		}
	}
	if strategy, ok := base["strategy"].(string); ok {
		base["strategy"] = strings.TrimSpace(strategy)
	}
	if m, ok := raw["tier_weights"].(map[string]any); ok {
		tw, _ := base["tier_weights"].(map[string]any)
		if tw == nil {
			tw = map[string]any{}
		}
		for k, v := range m {
			if existingKey, _, found := lookupCaseInsensitive(tw, k); found {
				tw[existingKey] = v
			} else {
				tw[k] = v
			}
		}
		base["tier_weights"] = tw
	}
	if m, ok := raw["cooldowns"].(map[string]any); ok {
		cd, _ := base["cooldowns"].(map[string]any)
		if cd == nil {
			cd = map[string]any{}
		}
		for k, v := range m {
			cd[k] = v
		}
		base["cooldowns"] = cd
	}
	return base
}

// EffectiveTierQuotasMap returns a deep-cloned tier_quotas map from doc, or empty map when unset.
func EffectiveTierQuotasMap(doc map[string]any) map[string]any {
	if raw, ok := doc["tier_quotas"].(map[string]any); ok {
		return deepCloneMap(raw)
	}
	return map[string]any{}
}

// DefaultRotatorAndQuotas returns deep-cloned default rotator and tier_quotas maps.
func DefaultRotatorAndQuotas() (map[string]any, map[string]any, error) {
	def, err := defaultDocument()
	if err != nil {
		return nil, nil, err
	}
	rot, _ := def["rotator"].(map[string]any)
	tq, _ := def["tier_quotas"].(map[string]any)
	return deepCloneMap(rot), deepCloneMap(tq), nil
}

// DetectRotatorDrift inspects doc against the embedded defaults.yaml template and
// returns missing or outdated rotator / tier_quotas / paid rule items without
// flagging intentional custom numeric quota tuning.
func DetectRotatorDrift(doc map[string]any) []RotatorDriftItem {
	defaults, err := defaultDocument()
	if err != nil {
		return nil
	}
	var drift []RotatorDriftItem
	defRot, _ := defaults["rotator"].(map[string]any)
	curRot, hasRot := doc["rotator"].(map[string]any)
	if !hasRot || curRot == nil {
		drift = append(drift, RotatorDriftItem{
			Path:        "rotator",
			Kind:        "missing",
			Recommended: deepCloneMap(defRot),
			Message:     "config.yaml 缺少 rotator 调度配置段，当前回退至内置默认值",
		})
	} else {
		strategy, _ := curRot["strategy"].(string)
		strategy = strings.TrimSpace(strategy)
		if strategy == "" {
			drift = append(drift, RotatorDriftItem{
				Path:        "rotator.strategy",
				Kind:        "missing",
				Recommended: defRot["strategy"],
				Message:     "缺少 rotator.strategy（推荐 sticky）",
			})
			strategy = "sticky"
		}
		if bonusVal, ok := curRot["stickiness_bonus"]; !ok || bonusVal == nil {
			drift = append(drift, RotatorDriftItem{
				Path:        "rotator.stickiness_bonus",
				Kind:        "missing",
				Recommended: defRot["stickiness_bonus"],
				Message:     "缺少 rotator.stickiness_bonus（推荐 2000.0，避免请求几条后提前切号）",
			})
		} else if bonus, ok := asFloatOK(bonusVal); ok && strings.EqualFold(strategy, "sticky") && bonus < 2000 {
			drift = append(drift, RotatorDriftItem{
				Path:        "rotator.stickiness_bonus",
				Kind:        "outdated",
				Current:     bonus,
				Recommended: defRot["stickiness_bonus"],
				Message:     fmt.Sprintf("stickiness_bonus 当前为 %.0f，低于推荐值 2000（旧版默认 400 会在仅用几条后过早切号）", bonus),
			})
		}
		if _, ok := curRot["stickiness_threshold"]; !ok {
			drift = append(drift, RotatorDriftItem{
				Path:        "rotator.stickiness_threshold",
				Kind:        "missing",
				Recommended: defRot["stickiness_threshold"],
				Message:     "缺少 rotator.stickiness_threshold（推荐 0.8，即 80% 软配额后切号）",
			})
		}
		curWeights, _ := curRot["tier_weights"].(map[string]any)
		if _, _, ok := lookupCaseInsensitive(curWeights, "Pro_Trial"); !ok {
			drift = append(drift, RotatorDriftItem{
				Path:        "rotator.tier_weights.Pro_Trial",
				Kind:        "missing",
				Recommended: 0.75,
				Message:     "缺少 Pro_Trial 层级权重（推荐 0.75）",
			})
		}
	}

	defTQ, _ := defaults["tier_quotas"].(map[string]any)
	curTQ, hasTQ := doc["tier_quotas"].(map[string]any)
	if !hasTQ || curTQ == nil {
		drift = append(drift, RotatorDriftItem{
			Path:        "tier_quotas",
			Kind:        "missing",
			Recommended: "embedded defaults",
			Message:     "config.yaml 缺少 tier_quotas 配额表，所有模型都会回退到默认配额 20",
		})
	} else {
		tiers := []string{"Free", "Plus", "Pro_Trial", "Pro", "Ultra", "Ultra_20X"}
		for _, tier := range tiers {
			defTierRaw, ok := defTQ[tier].(map[string]any)
			if !ok {
				continue
			}
			_, curTierAny, exists := lookupCaseInsensitive(curTQ, tier)
			curTier, isMap := curTierAny.(map[string]any)
			if !exists || !isMap {
				drift = append(drift, RotatorDriftItem{
					Path:        "tier_quotas." + tier,
					Kind:        "missing",
					Recommended: tier,
					Message:     fmt.Sprintf("tier_quotas 缺少 %s 档位配额规则", tier),
				})
				continue
			}
			defRuleKeys := make([]string, 0, len(defTierRaw))
			for k := range defTierRaw {
				if k == "default_limit" || k == "default_token_limit" {
					continue
				}
				defRuleKeys = append(defRuleKeys, k)
			}
			sort.Strings(defRuleKeys)
			var missingRules []string
			var missingTokenRules []string
			for _, rk := range defRuleKeys {
				defRule, ok := defTierRaw[rk].(map[string]any)
				if !ok {
					continue
				}
				curRuleAny, ruleExists := curTier[rk]
				curRule, ruleIsMap := curRuleAny.(map[string]any)
				if !ruleExists || !ruleIsMap {
					missingRules = append(missingRules, rk)
					continue
				}
				if defTok, ok := parseConfigInt(defRule["daily_token_limit"]); ok && defTok > 0 {
					if curTok, hasTok := parseConfigInt(curRule["daily_token_limit"]); !hasTok || curTok <= 0 {
						missingTokenRules = append(missingTokenRules, rk)
					}
				}
				if rk == "image_models" {
					matchMap, _ := curRule["match"].(map[string]any)
					if !stringSliceContainsFold(matchMap["contains"], "nano-banana") {
						drift = append(drift, RotatorDriftItem{
							Path:        fmt.Sprintf("tier_quotas.%s.image_models.match.contains", tier),
							Kind:        "missing",
							Recommended: "nano-banana",
							Message:     fmt.Sprintf("%s 的 image_models 缺少 nano-banana 匹配关键字", tier),
						})
					}
				}
			}
			if len(missingRules) > 0 {
				drift = append(drift, RotatorDriftItem{
					Path:        "tier_quotas." + tier,
					Kind:        "missing",
					Recommended: missingRules,
					Message:     fmt.Sprintf("%s 缺少 %d 条模型配额规则：%s", tier, len(missingRules), strings.Join(missingRules, ", ")),
				})
			}
			if len(missingTokenRules) > 0 {
				drift = append(drift, RotatorDriftItem{
					Path:        "tier_quotas." + tier + ".daily_token_limit",
					Kind:        "missing",
					Recommended: missingTokenRules,
					Message:     fmt.Sprintf("%s 有 %d 条规则缺少 daily_token_limit：%s", tier, len(missingTokenRules), strings.Join(missingTokenRules, ", ")),
				})
			}
		}
	}

	if paid, ok := doc["paid_model_rules"].(map[string]any); ok {
		if proReq, ok := paid["pro_required"].(map[string]any); ok {
			if !stringSliceContainsFold(proReq["contains"], "nano-banana") {
				drift = append(drift, RotatorDriftItem{
					Path:        "paid_model_rules.pro_required.contains",
					Kind:        "missing",
					Recommended: "nano-banana",
					Message:     "paid_model_rules.pro_required 缺少 nano-banana",
				})
			}
		}
	}
	if md, ok := doc["model_defaults"].(map[string]any); ok {
		if profiles, ok := md["profiles"].([]any); ok {
			for _, rawP := range profiles {
				pm, ok := rawP.(map[string]any)
				if !ok {
					continue
				}
				name, _ := pm["name"].(string)
				if name != "image_models" && name != "aux_output_models" {
					continue
				}
				matchMap, _ := pm["match"].(map[string]any)
				if !stringSliceContainsFold(matchMap["contains"], "nano-banana") {
					drift = append(drift, RotatorDriftItem{
						Path:        fmt.Sprintf("model_defaults.profiles.%s.match.contains", name),
						Kind:        "missing",
						Recommended: "nano-banana",
						Message:     fmt.Sprintf("model_defaults.profiles.%s 缺少 nano-banana", name),
					})
				}
			}
		}
	}
	return drift
}

// The settings endpoint decodes numbers as float64. A fractional number
// must not pass validation by truncation, nor a string that the scheduler ignores.
func quotaInteger(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), int64(int(n)) == n
	case float64:
		if n >= math.MinInt && n < -float64(math.MinInt) && n == math.Trunc(n) {
			return int(n), true
		}
	}
	return 0, false
}

// ValidateRotatorAndQuotas validates editable rotator and tier_quotas maps.
func ValidateRotatorAndQuotas(rotatorMap, quotasMap map[string]any) error {
	if rotatorMap != nil {
		if rawStrategy, ok := rotatorMap["strategy"]; ok && rawStrategy != nil {
			s, ok := rawStrategy.(string)
			if !ok {
				return fmt.Errorf("rotator.strategy 必须是字符串")
			}
			switch strings.TrimSpace(s) {
			case "sticky", "round_robin", "least_used":
			default:
				return fmt.Errorf("rotator.strategy 必须是 sticky、round_robin 或 least_used")
			}
		}
		if rawRetries, ok := rotatorMap["max_retries"]; ok && rawRetries != nil {
			n, ok := quotaInteger(rawRetries)
			if !ok || n < 1 || n > 20 {
				return fmt.Errorf("rotator.max_retries 必须是 1–20 的整数")
			}
		}
		if rawBonus, ok := rotatorMap["stickiness_bonus"]; ok && rawBonus != nil {
			f, ok := asFloatOK(rawBonus)
			if !ok || f < 0 || f > 1_000_000 {
				return fmt.Errorf("rotator.stickiness_bonus 必须在 0–1000000 之间")
			}
		}
		if rawThresh, ok := rotatorMap["stickiness_threshold"]; ok && rawThresh != nil {
			f, ok := asFloatOK(rawThresh)
			if !ok || f < 0 || f > 1 {
				return fmt.Errorf("rotator.stickiness_threshold 必须在 0–1 之间")
			}
		}
		if rawPenalty, ok := rotatorMap["drip_penalty"]; ok && rawPenalty != nil {
			f, ok := asFloatOK(rawPenalty)
			if !ok || f < 0 || f > 1_000_000 {
				return fmt.Errorf("rotator.drip_penalty 必须在 0–1000000 之间")
			}
		}
		if rawWeights, ok := rotatorMap["tier_weights"]; ok && rawWeights != nil {
			wm, ok := rawWeights.(map[string]any)
			if !ok {
				return fmt.Errorf("rotator.tier_weights 必须是对象")
			}
			for k, v := range wm {
				f, ok := asFloatOK(v)
				if !ok || f < -100 || f > 100 {
					return fmt.Errorf("rotator.tier_weights.%s 必须在 -100–100 之间", k)
				}
			}
		}
		if rawCD, ok := rotatorMap["cooldowns"]; ok && rawCD != nil {
			cm, ok := rawCD.(map[string]any)
			if !ok {
				return fmt.Errorf("rotator.cooldowns 必须是对象")
			}
			for _, k := range []string{"rate_limited_short", "rate_limited_drip", "rate_limited_drip_extended"} {
				if v, exists := cm[k]; exists && v != nil {
					n, ok := quotaInteger(v)
					if !ok || n < 1 || n > 86400 {
						return fmt.Errorf("rotator.cooldowns.%s 必须是 1–86400 秒的整数", k)
					}
				}
			}
		}
	}

	if quotasMap != nil {
		for tier, rawTier := range quotasMap {
			tm, ok := rawTier.(map[string]any)
			if !ok {
				return fmt.Errorf("tier_quotas.%s 必须是对象", tier)
			}
			if strings.EqualFold(tier, "overrides") {
				if err := validateQuotaOverrides(tm); err != nil {
					return err
				}
				continue
			}
			if v, exists := tm["default_limit"]; exists && v != nil {
				n, ok := quotaInteger(v)
				if !ok || n < 1 || n > 1_000_000 {
					return fmt.Errorf("tier_quotas.%s.default_limit 必须是 1–1000000 的整数", tier)
				}
			}
			if v, exists := tm["default_token_limit"]; exists && v != nil {
				n, ok := quotaInteger(v)
				if !ok || n < 0 {
					return fmt.Errorf("tier_quotas.%s.default_token_limit 必须是非负整数", tier)
				}
			}
			for rk, rv := range tm {
				if rk == "default_limit" || rk == "default_token_limit" {
					continue
				}
				rm, ok := rv.(map[string]any)
				if !ok {
					return fmt.Errorf("tier_quotas.%s.%s 必须是对象", tier, rk)
				}
				if _, hasMatch := rm["match"]; !hasMatch {
					return fmt.Errorf("tier_quotas.%s.%s 缺少 match 规则", tier, rk)
				}
				if err := validateQuotaMatch(fmt.Sprintf("tier_quotas.%s.%s.match", tier, rk), rm["match"]); err != nil {
					return err
				}
				dl, ok := quotaInteger(rm["daily_limit"])
				if !ok || dl < 1 || dl > 1_000_000 {
					return fmt.Errorf("tier_quotas.%s.%s.daily_limit 必须是 1–1000000 的整数", tier, rk)
				}
				if v, exists := rm["daily_token_limit"]; exists && v != nil {
					tl, ok := quotaInteger(v)
					if !ok || tl < 0 {
						return fmt.Errorf("tier_quotas.%s.%s.daily_token_limit 必须是非负整数", tier, rk)
					}
				}
			}
		}
	}
	return nil
}

func validateQuotaMatch(path string, match any) error {
	switch m := match.(type) {
	case string:
		if strings.TrimSpace(m) == "" {
			return fmt.Errorf("%s 不能为空", path)
		}
		return nil
	case map[string]any:
		hasAny := false
		for _, k := range []string{"exact", "prefixes", "contains"} {
			if raw, ok := m[k]; ok && raw != nil {
				list, ok := raw.([]any)
				if !ok {
					if sList, ok2 := raw.([]string); ok2 {
						for _, item := range sList {
							if strings.TrimSpace(item) == "" {
								return fmt.Errorf("%s.%s 只能包含非空字符串", path, k)
							}
							hasAny = true
						}
						continue
					}
					return fmt.Errorf("%s.%s 必须是字符串数组", path, k)
				}
				for _, item := range list {
					s, ok := item.(string)
					if !ok || strings.TrimSpace(s) == "" {
						return fmt.Errorf("%s.%s 只能包含非空字符串", path, k)
					}
					hasAny = true
				}
			}
		}
		if !hasAny {
			return fmt.Errorf("%s 至少需要一个非空匹配项", path)
		}
		return nil
	default:
		return fmt.Errorf("%s 必须是字符串或包含 exact/prefixes/contains 的对象", path)
	}
}

func validateQuotaOverrides(overrides map[string]any) error {
	seen := make(map[string]bool, len(overrides))
	for model, rv := range overrides {
		key := strings.ToLower(strings.TrimSpace(model))
		if key == "" {
			return fmt.Errorf("tier_quotas.overrides 模型名不能为空")
		}
		if seen[key] {
			return fmt.Errorf("tier_quotas.overrides 模型名 %q 重复，请合并后保存", model)
		}
		seen[key] = true
		if n, ok := quotaInteger(rv); ok {
			if n < 1 || n > 1_000_000 {
				return fmt.Errorf("tier_quotas.overrides.%s 必须是 1–1000000 的整数", model)
			}
			continue
		}
		om, ok := rv.(map[string]any)
		if !ok {
			return fmt.Errorf("tier_quotas.overrides.%s 必须是正整数或档位映射对象", model)
		}
		for k, v := range om {
			if n, ok := quotaInteger(v); ok {
				if strings.Contains(strings.ToLower(k), "token") {
					if n < 0 {
						return fmt.Errorf("tier_quotas.overrides.%s.%s 必须是非负整数", model, k)
					}
				} else if n < 1 || n > 1_000_000 {
					return fmt.Errorf("tier_quotas.overrides.%s.%s 必须是 1–1000000 的整数", model, k)
				}
				continue
			}
			tm, ok := v.(map[string]any)
			if !ok {
				return fmt.Errorf("tier_quotas.overrides.%s.%s 格式非法", model, k)
			}
			if dl, exists := tm["daily_limit"]; exists && dl != nil {
				n, ok := quotaInteger(dl)
				if !ok || n < 1 || n > 1_000_000 {
					return fmt.Errorf("tier_quotas.overrides.%s.%s.daily_limit 必须是 1–1000000 的整数", model, k)
				}
			}
			if tl, exists := tm["daily_token_limit"]; exists && tl != nil {
				n, ok := quotaInteger(tl)
				if !ok || n < 0 {
					return fmt.Errorf("tier_quotas.overrides.%s.%s.daily_token_limit 必须是非负整数", model, k)
				}
			}
		}
	}
	return nil
}

// SyncRotatorDefaults merges recommended rotator and/or tier_quotas defaults into doc
// without touching api_keys, compat, meow_wrap, enhancements, logging, or other user settings.
func SyncRotatorDefaults(doc map[string]any, syncRotator, syncQuotas, preserveOverrides bool) error {
	defRot, defTQ, err := DefaultRotatorAndQuotas()
	if err != nil {
		return err
	}
	if syncRotator && len(defRot) > 0 {
		doc["rotator"] = defRot
	}
	if syncQuotas && len(defTQ) > 0 {
		var savedOverrides map[string]any
		if preserveOverrides {
			if curTQ, ok := doc["tier_quotas"].(map[string]any); ok {
				_, rawOverrides, _ := lookupCaseInsensitive(curTQ, "overrides")
				if ov, ok := rawOverrides.(map[string]any); ok && len(ov) > 0 {
					savedOverrides = deepCloneMap(ov)
				}
			}
		}
		doc["tier_quotas"] = defTQ
		if len(savedOverrides) > 0 {
			defTQ["overrides"] = savedOverrides
		}
		// Keep paid/image model rules aligned with nano-banana without dropping user entries.
		if paid, ok := doc["paid_model_rules"].(map[string]any); ok {
			if proReq, ok := paid["pro_required"].(map[string]any); ok {
				proReq["contains"] = appendUniqueStringFold(proReq["contains"], "nano-banana")
			}
		}
		if md, ok := doc["model_defaults"].(map[string]any); ok {
			if profiles, ok := md["profiles"].([]any); ok {
				for _, rawP := range profiles {
					pm, ok := rawP.(map[string]any)
					if !ok {
						continue
					}
					name, _ := pm["name"].(string)
					if name != "image_models" && name != "aux_output_models" {
						continue
					}
					matchMap, _ := pm["match"].(map[string]any)
					if matchMap == nil {
						matchMap = map[string]any{}
						pm["match"] = matchMap
					}
					matchMap["contains"] = appendUniqueStringFold(matchMap["contains"], "nano-banana")
				}
			}
		}
	}
	return nil
}

// NormalizeWholeNumbers recursively converts whole-number float64 values (e.g.
// decoded from JSON) to int64 so YAML output avoids scientific notation like 2.5e+07.
func NormalizeWholeNumbers(v any) any {
	switch x := v.(type) {
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) && x == math.Trunc(x) && x >= math.MinInt64 && x < -float64(math.MinInt64) {
			return int64(x)
		}
		return x
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = NormalizeWholeNumbers(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = NormalizeWholeNumbers(val)
		}
		return out
	default:
		return v
	}
}
