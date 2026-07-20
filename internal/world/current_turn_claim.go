package world

import (
	"regexp"
	"strings"
)

// ClaimPolarity describes whether a profile claim affirms or rejects a value.
type ClaimPolarity string

const (
	ClaimAffirmed ClaimPolarity = "affirmed"
	ClaimNegated  ClaimPolarity = "negated"
)

// ClaimTemporal describes how safely a claim can replace a current profile
// value. Contextual and historical claims may coexist with a current value.
type ClaimTemporal string

const (
	ClaimTemporalGeneral    ClaimTemporal = "general"
	ClaimTemporalCurrent    ClaimTemporal = "current"
	ClaimTemporalHistorical ClaimTemporal = "historical"
	ClaimTemporalContextual ClaimTemporal = "contextual"
)

// CurrentTurnClaim is a deterministic, comparable profile assertion extracted
// from either the current user turn or recalled text.
type CurrentTurnClaim struct {
	Key         string
	Value       string
	Polarity    ClaimPolarity
	Temporal    ClaimTemporal
	Replacement bool
}

// CurrentTurnClaimExtractor recognizes a deliberately small set of common
// profile assertions without network or model calls. Unknown wording is left
// to the existing lexical fallback instead of being guessed.
type CurrentTurnClaimExtractor struct{}

var (
	zhResidenceNegative   = regexp.MustCompile(`(?:我|用户|本人)(?:现在|目前|当前|已经)?(?:不再住在?|不住在?|没有住在?)\s*([\p{Han}\p{L}\p{N} .+#'_-]{1,64})`)
	zhResidencePositive   = regexp.MustCompile(`(?:我|用户|本人)(?:现在|目前|当前)?(?:住在?|居住在?|常住在?)\s*([\p{Han}\p{L}\p{N} .+#'_-]{1,64})`)
	zhResidenceHistorical = regexp.MustCompile(`(?:我|用户|本人)(?:以前|曾经|过去|之前|原来)(?:住在?|居住在?)\s*([\p{Han}\p{L}\p{N} .+#'_-]{1,64})`)
	zhResidenceNamed      = regexp.MustCompile(`(?:现在|目前|当前)?(?:居住地|所在地|位置)(?:是|为|：|:)\s*([\p{Han}\p{L}\p{N} .+#'_-]{1,64})`)

	enResidenceNegative   = regexp.MustCompile(`(?i)\b(?:i|the user|user)\s+(?:do not|don['’]?t|does not|doesn['’]?t|no longer)\s+(?:live|lives|reside|resides)\s+in\s+([\p{L}\p{N}][\p{L}\p{N} .+#'_-]{0,63})`)
	enResidencePositive   = regexp.MustCompile(`(?i)\b(?:i|the user|user)\s+(?:(?:now|currently)\s+)?(?:live|lives|reside|resides)\s+in\s+([\p{L}\p{N}][\p{L}\p{N} .+#'_-]{0,63})`)
	enResidenceHistorical = regexp.MustCompile(`(?i)\b(?:i|the user|user)\s+(?:formerly|previously)\s+(?:lived|resided)\s+in\s+([\p{L}\p{N}][\p{L}\p{N} .+#'_-]{0,63})`)
	enResidenceNamed      = regexp.MustCompile(`(?i)\b(?:(?:my|the user['’]?s|user['’]?s)\s+)?(?:current\s+)?(?:residence|location)\s*(?:is|:|-)\s*([\p{L}\p{N}][\p{L}\p{N} .+#'_-]{0,63})`)

	zhPreferenceNegative = regexp.MustCompile(`(?:我|用户|本人)(?:现在|目前|当前|已经)?(?:不再|不)(?:喜欢|偏好)\s*([\p{Han}\p{L}\p{N} .+#'_-]{1,64})`)
	zhPreferencePositive = regexp.MustCompile(`(?:我|用户|本人)(?:现在|目前|当前)?(?:更|最)?(?:喜欢|偏好)\s*([\p{Han}\p{L}\p{N} .+#'_-]{1,64})`)
	zhPreferenceNamed    = regexp.MustCompile(`(?:主题|颜色|编辑器|回答|回复|音乐)?偏好(?:是|为|：|:)\s*([\p{Han}\p{L}\p{N} .+#'_-]{1,64})`)

	enPreferenceNegative = regexp.MustCompile(`(?i)\b(?:i|the user|user)\s+(?:do not|don['’]?t|does not|doesn['’]?t|no longer)\s+(?:prefer|prefers|like|likes)\s+([\p{L}\p{N}][\p{L}\p{N} .+#'_-]{0,63})`)
	enPreferencePositive = regexp.MustCompile(`(?i)\b(?:i|the user|user)\s+(?:(?:now|currently)\s+)?(?:prefer|prefers|like|likes)\s+([\p{L}\p{N}][\p{L}\p{N} .+#'_-]{0,63})`)
	enPreferenceNamed    = regexp.MustCompile(`(?i)\b(?:theme|color|editor|response|reply|music)?\s*preference\s*(?:is|:|-)\s*([\p{L}\p{N}][\p{L}\p{N} .+#'_-]{0,63})`)

	zhUsageNegative = regexp.MustCompile(`(?:我|用户|本人)(?:现在|目前|当前|已经)?(?:不再使用|不再用|不使用|不用)\s*([\p{Han}\p{L}\p{N} .+#'_-]{1,64})`)
	zhUsagePositive = regexp.MustCompile(`(?:(?:我|用户|本人)(?:现在|目前|当前)?(?:主要|日常)?(?:使用|用)|(?:现在|目前|当前)(?:主要|日常)?(?:使用|用)|主要使用|改用|转用)\s*([\p{Han}\p{L}\p{N} .+#'_-]{1,64})`)

	enUsageNegative = regexp.MustCompile(`(?i)\b(?:i|the user|user)\s+(?:do not|don['’]?t|does not|doesn['’]?t|no longer)\s+(?:use|uses|using)\s+([\p{L}\p{N}][\p{L}\p{N} .+#'_-]{0,63})`)
	enUsagePositive = regexp.MustCompile(`(?i)\b(?:(?:i|the user|user)\s+(?:(?:now|currently)\s+)?(?:(?:primarily|mainly)\s+)?(?:use|uses|using)|(?:now|currently)\s+(?:(?:primarily|mainly)\s+)?(?:use|uses|using)|(?:switched|moved)\s+to)\s+([\p{L}\p{N}][\p{L}\p{N} .+#'_-]{0,63})`)
)

// Extract returns only claims whose attribute and value can be normalized
// deterministically. The result is stable and duplicate-free.
func (CurrentTurnClaimExtractor) Extract(text string) []CurrentTurnClaim {
	text = compactLine(text)
	if text == "" {
		return nil
	}

	claims := make([]CurrentTurnClaim, 0, 4)
	claims = appendPatternClaims(claims, text, zhResidenceNegative, "profile.residence", ClaimNegated, nil)
	claims = appendPatternClaims(claims, text, enResidenceNegative, "profile.residence", ClaimNegated, nil)
	claims = appendPatternClaims(claims, text, zhResidencePositive, "profile.residence", ClaimAffirmed, nil)
	claims = appendPatternClaims(claims, text, enResidencePositive, "profile.residence", ClaimAffirmed, nil)
	claims = appendPatternClaims(claims, text, zhResidenceHistorical, "profile.residence", ClaimAffirmed, nil)
	claims = appendPatternClaims(claims, text, enResidenceHistorical, "profile.residence", ClaimAffirmed, nil)
	claims = appendPatternClaims(claims, text, zhResidenceNamed, "profile.residence", ClaimAffirmed, nil)
	claims = appendPatternClaims(claims, text, enResidenceNamed, "profile.residence", ClaimAffirmed, nil)

	claims = appendPatternClaims(claims, text, zhPreferenceNegative, "", ClaimNegated, preferenceClaimKey)
	claims = appendPatternClaims(claims, text, enPreferenceNegative, "", ClaimNegated, preferenceClaimKey)
	claims = appendPatternClaims(claims, text, zhPreferencePositive, "", ClaimAffirmed, preferenceClaimKey)
	claims = appendPatternClaims(claims, text, enPreferencePositive, "", ClaimAffirmed, preferenceClaimKey)
	claims = appendPatternClaims(claims, text, zhPreferenceNamed, "", ClaimAffirmed, preferenceClaimKey)
	claims = appendPatternClaims(claims, text, enPreferenceNamed, "", ClaimAffirmed, preferenceClaimKey)

	claims = appendPatternClaims(claims, text, zhUsageNegative, "", ClaimNegated, usageClaimKey)
	claims = appendPatternClaims(claims, text, enUsageNegative, "", ClaimNegated, usageClaimKey)
	claims = appendPatternClaims(claims, text, zhUsagePositive, "", ClaimAffirmed, usageClaimKey)
	claims = appendPatternClaims(claims, text, enUsagePositive, "", ClaimAffirmed, usageClaimKey)
	return dedupeCurrentTurnClaims(claims)
}

type claimKeyFunc func(value, text string) string

func appendPatternClaims(claims []CurrentTurnClaim, text string, pattern *regexp.Regexp, fixedKey string, polarity ClaimPolarity, keyFunc claimKeyFunc) []CurrentTurnClaim {
	for _, match := range pattern.FindAllStringSubmatch(text, -1) {
		if len(match) < 2 {
			continue
		}
		value := normalizeClaimValue(match[1])
		if value == "" || startsWithClaimNegation(value) {
			continue
		}
		key := fixedKey
		if keyFunc != nil {
			key = keyFunc(value, text)
		}
		if key == "" {
			continue
		}
		claims = append(claims, CurrentTurnClaim{
			Key:         key,
			Value:       value,
			Polarity:    polarity,
			Temporal:    classifyClaimTemporal(text),
			Replacement: explicitClaimReplacement(match[0]),
		})
	}
	return claims
}

func normalizeClaimValue(value string) string {
	value = strings.TrimSpace(strings.ToLower(value))
	for _, boundary := range []string{
		"，", "。", "；", "！", "？", "、", ". ", ", ", "; ", "! ", "? ", "现在", "目前", "当前", "而是", "改用", "转用", "并且", "并", "但是", "但", "不过", "作为", " anymore",
		" rather than ", " instead of ", " instead", " but ", " and ", " now ", " currently ", " while ", " when ", " during ", " as my ", " as the ", " as an ", " as a ", " for ",
	} {
		if index := strings.Index(value, boundary); index >= 0 {
			value = value[:index]
		}
	}
	value = strings.Trim(value, " \t\r\n.,;:!?，。；：！？'\"“”‘’()[]{}")
	value = strings.TrimPrefix(value, "the ")
	value = compactLine(value)
	if len([]rune(value)) > 48 {
		return ""
	}
	switch value {
	case "dark mode", "dark theme", "深色模式", "深色主题", "暗色模式", "暗色主题":
		return "dark"
	case "light mode", "light theme", "浅色模式", "浅色主题", "亮色模式", "亮色主题":
		return "light"
	case "visual studio code", "vs code", "vscode":
		return "vscode"
	case "nvim", "neovim":
		return "neovim"
	case "golang":
		return "go"
	}
	return value
}

func startsWithClaimNegation(value string) bool {
	return strings.HasPrefix(value, "not ") || strings.HasPrefix(value, "no longer ") ||
		strings.HasPrefix(value, "不") || strings.HasPrefix(value, "没")
}

func classifyClaimTemporal(text string) ClaimTemporal {
	lower := " " + strings.ToLower(text) + " "
	if containsAny(lower,
		"工作时", "工作中", "运动时", "跑步时", "出差", "旅行", "旅游", "周末", "偶尔", "有时", "临时", "暂住", "同时", "也使用", "也喜欢",
		" when ", " while ", " during ", " for work", " for personal", " on weekends", " sometimes ", " temporarily ", " also ", " as well") {
		return ClaimTemporalContextual
	}
	if containsAny(lower, "以前", "曾经", "过去", "之前", "原来", "从前", " formerly ", " previously ", " used to ", " in the past ") {
		return ClaimTemporalHistorical
	}
	if containsAny(lower, "现在", "目前", "当前", "如今", "不再", "改用", "转用", " now ", " currently ", " no longer ", " switched to ", " moved to ") {
		return ClaimTemporalCurrent
	}
	return ClaimTemporalGeneral
}

func explicitClaimReplacement(text string) bool {
	lower := " " + strings.ToLower(text) + " "
	return containsAny(lower, "现在", "目前", "当前", "如今", "不再", "改用", "转用", " now ", " currently ", " no longer ", " switched to ", " moved to ")
}

func preferenceClaimKey(value, text string) string {
	valueText := strings.ToLower(value)
	switch {
	case containsAny(valueText, "模式", "theme", " mode", "dark", "light", "深色", "浅色", "暗色", "亮色"):
		return "profile.preference.theme"
	case containsAny(valueText, "编辑器", "editor", "neovim", "nvim", "vim", "vscode", "visual studio code", "zed", "helix", "kakoune", "emacs", "intellij"):
		return "profile.preference.editor"
	case containsAny(valueText, "回答", "回复", "答复", "response", "reply", "answer", "中文", "英文", "chinese", "english"):
		return "profile.preference.response_language"
	case containsAny(valueText, "简洁", "详细", "精炼", "verbose", "concise", "detailed", "brief"):
		return "profile.preference.response_style"
	case containsAny(valueText, "音乐", "安静", "music", "silence", "quiet"):
		return "profile.preference.audio"
	}
	lower := strings.ToLower(text)
	switch {
	case containsAny(lower, "主题偏好", "颜色偏好", "theme preference", "color preference"):
		return "profile.preference.theme"
	case containsAny(lower, "编辑器偏好", "editor preference", "as my editor", "as an editor", "as the editor"):
		return "profile.preference.editor"
	case containsAny(lower, "回答偏好", "回复偏好", "response preference", "reply preference"):
		return "profile.preference.response_language"
	case containsAny(lower, "音乐偏好", "music preference"):
		return "profile.preference.audio"
	default:
		return "profile.preference." + value
	}
}

func usageClaimKey(value, text string) string {
	switch {
	case valueIn(value, "go", "golang", "java", "python", "rust", "typescript", "javascript", "kotlin", "swift", "c", "c++", "c#", "ruby", "php"):
		return "profile.usage.programming_language"
	case valueIn(value, "neovim", "vim", "vscode", "zed", "helix", "kakoune", "emacs", "intellij", "idea"):
		return "profile.usage.editor"
	case valueIn(value, "chrome", "chromium", "firefox", "safari", "edge", "arc"):
		return "profile.usage.browser"
	case valueIn(value, "zsh", "bash", "fish", "powershell"):
		return "profile.usage.shell"
	}
	lower := strings.ToLower(text)
	switch {
	case containsAny(lower, "主要语言", "编程语言", "primary language", "programming language"):
		return "profile.usage.programming_language"
	case containsAny(lower, "编辑器", "editor"):
		return "profile.usage.editor"
	case containsAny(lower, "浏览器", "browser"):
		return "profile.usage.browser"
	case containsAny(lower, "shell", "终端"):
		return "profile.usage.shell"
	default:
		return "profile.usage." + value
	}
}

func valueIn(value string, values ...string) bool {
	for _, candidate := range values {
		if value == candidate {
			return true
		}
	}
	return false
}

func containsAny(text string, values ...string) bool {
	for _, value := range values {
		if strings.Contains(text, value) {
			return true
		}
	}
	return false
}

func dedupeCurrentTurnClaims(claims []CurrentTurnClaim) []CurrentTurnClaim {
	result := make([]CurrentTurnClaim, 0, len(claims))
	seen := make(map[string]struct{}, len(claims))
	for _, claim := range claims {
		key := claim.Key + "\x00" + claim.Value + "\x00" + string(claim.Polarity) + "\x00" + string(claim.Temporal)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, claim)
	}
	return result
}

func compareCurrentTurnClaims(current, recalled []CurrentTurnClaim) (comparable, conflict bool) {
	for _, active := range current {
		for _, candidate := range recalled {
			if active.Key != candidate.Key {
				continue
			}
			comparable = true
			if active.Temporal == ClaimTemporalHistorical || active.Temporal == ClaimTemporalContextual ||
				candidate.Temporal == ClaimTemporalHistorical || candidate.Temporal == ClaimTemporalContextual {
				continue
			}
			if active.Value == candidate.Value {
				if active.Polarity != candidate.Polarity {
					return true, true
				}
				continue
			}
			if active.Polarity == ClaimAffirmed && candidate.Polarity == ClaimAffirmed && active.Replacement && exclusiveClaimKey(active.Key) {
				return true, true
			}
		}
	}
	return comparable, false
}

func exclusiveClaimKey(key string) bool {
	if key == "profile.residence" {
		return true
	}
	return strings.HasPrefix(key, "profile.preference.") || strings.HasPrefix(key, "profile.usage.")
}
