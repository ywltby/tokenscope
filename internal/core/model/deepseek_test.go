package model_test

import (
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
)

func TestDeepSeekHarnessRegistration(t *testing.T) {
	agent, err := model.ParseAgentKind("deepseek-harness")
	if err != nil || !agent.IsUnknownModel("unknown") {
		t.Fatalf("DeepSeek Harness must recognize its unknown sentinel: %v", err)
	}
}
