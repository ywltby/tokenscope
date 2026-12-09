package model_test

import (
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
)

func TestCodeBuddyRequestIdentity(t *testing.T) {
	app, err := model.ParseAgentKind("codebuddy-cli")
	if err != nil || !app.IsUnknownModel("unknown") {
		t.Fatalf("CodeBuddy model registration: %v, %v", app, err)
	}
	for _, tc := range []struct{ record, scheme, value string }{
		{`["step","m|:",2]`, "codebuddy-step", `["s|:","m|:",2]`},
		{`["record","m|:"]`, "codebuddy-record", `["s|:","m|:"]`},
	} {
		e := model.UsageEvent{Agent: app, SessionID: "s|:", RecordID: tc.record}
		if scheme, value, ok := e.NativeIdentity(); !ok || scheme != tc.scheme || value != tc.value {
			t.Errorf("identity(%q) = %q, %q, %v", tc.record, scheme, value, ok)
		}
	}
	for _, id := range []string{`["step","m"]`, `["step",123,1]`, `["step","m",null]`, `["step","m",1.5]`, `["record",""]`, `["record","r",2]`, `["other","x"]`} {
		e := model.UsageEvent{Agent: app, SessionID: "s", RecordID: id}
		if _, _, ok := e.NativeIdentity(); ok {
			t.Errorf("unexpected CodeBuddy alias for %s", id)
		}
	}
}
