package world

import "testing"

func TestCurrentTurnClaimExtractor(t *testing.T) {
	tests := []struct {
		name        string
		text        string
		key         string
		value       string
		polarity    ClaimPolarity
		temporal    ClaimTemporal
		replacement bool
	}{
		{
			name: "Chinese current residence", text: "我现在住杭州",
			key: "profile.residence", value: "杭州", polarity: ClaimAffirmed,
			temporal: ClaimTemporalCurrent, replacement: true,
		},
		{
			name: "English current residence", text: "I now live in Berlin",
			key: "profile.residence", value: "berlin", polarity: ClaimAffirmed,
			temporal: ClaimTemporalCurrent, replacement: true,
		},
		{
			name: "Chinese theme preference", text: "我现在偏好浅色模式",
			key: "profile.preference.theme", value: "light", polarity: ClaimAffirmed,
			temporal: ClaimTemporalCurrent, replacement: true,
		},
		{
			name: "Chinese no longer uses tool", text: "我已经不再使用 Java",
			key: "profile.usage.programming_language", value: "java", polarity: ClaimNegated,
			temporal: ClaimTemporalCurrent, replacement: true,
		},
		{
			name: "English editor preference", text: "I now prefer Zed as my editor",
			key: "profile.preference.editor", value: "zed", polarity: ClaimAffirmed,
			temporal: ClaimTemporalCurrent, replacement: true,
		},
		{
			name: "English no longer uses tool", text: "I no longer use Java",
			key: "profile.usage.programming_language", value: "java", polarity: ClaimNegated,
			temporal: ClaimTemporalCurrent, replacement: true,
		},
		{
			name: "historical residence", text: "The user previously lived in Paris",
			key: "profile.residence", value: "paris", polarity: ClaimAffirmed,
			temporal: ClaimTemporalHistorical, replacement: false,
		},
	}

	extractor := CurrentTurnClaimExtractor{}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			claims := extractor.Extract(test.text)
			for _, claim := range claims {
				if claim.Key == test.key && claim.Value == test.value && claim.Polarity == test.polarity {
					if claim.Temporal != test.temporal || claim.Replacement != test.replacement {
						t.Fatalf("claim = %+v, want temporal=%q replacement=%v", claim, test.temporal, test.replacement)
					}
					return
				}
			}
			t.Fatalf("Extract(%q) = %+v, missing key=%q value=%q polarity=%q", test.text, claims, test.key, test.value, test.polarity)
		})
	}
}

func TestFilterCurrentTurnConflictsUsesStructuredClaims(t *testing.T) {
	tests := []struct {
		name          string
		current       string
		candidate     RecallCandidate
		wantRetained  bool
		wantStaleMark bool
	}{
		{
			name: "Chinese affirmative residence update", current: "我现在住杭州",
			candidate: RecallCandidate{Source: "world/memory", Title: "居住地", Text: "用户居住在上海"},
		},
		{
			name: "English affirmative residence update", current: "I now live in Berlin",
			candidate: RecallCandidate{Source: "world/memory", Title: "Residence", Text: "The user lives in Paris"},
		},
		{
			name: "theme preference update", current: "我现在偏好浅色模式",
			candidate: RecallCandidate{Source: "world/memory", Title: "主题偏好", Text: "用户偏好深色模式"},
		},
		{
			name: "no longer uses old language", current: "我已经不再使用 Java，现在主要使用 Go",
			candidate: RecallCandidate{Source: "world/memory", Title: "Primary language", Text: "用户主要使用 Java"},
		},
		{
			name: "English editor preference update", current: "I now prefer Zed as my editor",
			candidate: RecallCandidate{Source: "world/memory", Title: "Editor preference", Text: "The user prefers Neovim as an editor"},
		},
		{
			name: "English no longer uses old language", current: "I no longer use Java",
			candidate: RecallCandidate{Source: "world/memory", Title: "Primary language", Text: "The user uses Java"},
		},
		{
			name: "unrelated profile claim is retained", current: "我现在住杭州",
			candidate:    RecallCandidate{Source: "world/memory", Title: "主题偏好", Text: "用户偏好深色模式"},
			wantRetained: true,
		},
		{
			name: "unrelated sentence is retained", current: "今天杭州天气不错",
			candidate:    RecallCandidate{Source: "world/memory", Title: "居住地", Text: "用户居住在上海"},
			wantRetained: true,
		},
		{
			name: "same value is retained", current: "I now live in Berlin",
			candidate:    RecallCandidate{Source: "world/memory", Title: "Residence", Text: "The user lives in Berlin"},
			wantRetained: true,
		},
		{
			name: "contextual residence can coexist", current: "我出差时住杭州",
			candidate:    RecallCandidate{Source: "world/memory", Title: "居住地", Text: "用户居住在上海"},
			wantRetained: true,
		},
		{
			name: "contextual preferences can coexist", current: "工作时我喜欢安静",
			candidate:    RecallCandidate{Source: "world/memory", Title: "Music preference", Text: "用户喜欢音乐"},
			wantRetained: true,
		},
		{
			name: "historical recalled residence can coexist", current: "I now live in Berlin",
			candidate:    RecallCandidate{Source: "world/memory", Title: "Residence history", Text: "The user previously lived in Paris"},
			wantRetained: true,
		},
		{
			name: "needs review remains possibly stale", current: "我现在住杭州",
			candidate:    RecallCandidate{Source: "world/memory", Title: "主题偏好", Text: "用户偏好深色模式", ConflictState: ConflictNeedsReview},
			wantRetained: true, wantStaleMark: true,
		},
		{
			name: "contested remains possibly stale", current: "I now live in Berlin",
			candidate:    RecallCandidate{Source: "world/memory", Title: "Theme preference", Text: "The user prefers dark mode", ConflictState: ConflictContested},
			wantRetained: true, wantStaleMark: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := filterCurrentTurnConflicts(test.current, []RecallCandidate{test.candidate})
			if test.wantRetained {
				if len(got) != 1 {
					t.Fatalf("candidate was suppressed: current=%q candidate=%+v", test.current, test.candidate)
				}
				if got[0].PossiblyStale != test.wantStaleMark {
					t.Fatalf("PossiblyStale=%v, want %v", got[0].PossiblyStale, test.wantStaleMark)
				}
				return
			}
			if len(got) != 0 {
				t.Fatalf("candidate was retained: current=%q got=%+v", test.current, got)
			}
		})
	}
}

func TestFilterCurrentTurnConflictsKeepsLexicalFallback(t *testing.T) {
	candidate := RecallCandidate{
		Source: "world/memory", Title: "Deployment dependency", Text: "Redis backs the legacy queue",
	}
	if got := filterCurrentTurnConflicts("我已经不再依赖 Redis", []RecallCandidate{candidate}); len(got) != 0 {
		t.Fatalf("lexical fallback retained negated candidate: %+v", got)
	}
}
