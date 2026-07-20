package episode

import (
	"testing"

	"github.com/Forest-Isle/daimon/internal/agent"
	"github.com/Forest-Isle/daimon/internal/mind"
	"github.com/Forest-Isle/daimon/internal/world"
)

func TestEpisodeOutcomeMetaClassifiesExplicitMemoryIntent(t *testing.T) {
	tests := []struct {
		name     string
		request  agent.CognitiveRequest
		explicit bool
	}{
		{name: "Chinese explicit", request: agent.CognitiveRequest{Trigger: "请记住我偏好深色模式"}, explicit: true},
		{name: "English explicit", request: agent.CognitiveRequest{Trigger: "Please remember that I use Go"}, explicit: true},
		{name: "negative wins", request: agent.CognitiveRequest{Trigger: "不要记住这个临时值"}, explicit: false},
		{name: "ordinary statement", request: agent.CognitiveRequest{Trigger: "今天在调试 Go"}, explicit: false},
		{
			name: "latest user transcript wins",
			request: agent.CognitiveRequest{Trigger: "ordinary", Transcript: []mind.CompletionMessage{
				{Role: "user", Content: "记一下我的编辑器是 Zed"},
			}},
			explicit: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			meta := episodeOutcomeMeta(test.request)
			if meta.Actor != world.ActorModel || meta.ExplicitMemoryIntent != test.explicit {
				t.Fatalf("meta=%+v", meta)
			}
			wantEvidence := world.EvidenceModelInference
			if test.explicit {
				wantEvidence = world.EvidenceUserExplicit
			}
			if meta.EvidenceType != wantEvidence {
				t.Fatalf("evidence=%s want=%s", meta.EvidenceType, wantEvidence)
			}
		})
	}
}
