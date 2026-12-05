package e2e

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestTrayObservationAccountsForPreExistingDisplayEntriesAndStillRequiresKnownOwner(t *testing.T) {
	value := func(n int) *int { return &n }
	owner := json.RawMessage(`{"hwnd":"11","uid":44}`)
	base := trayObservation{Display: value(18)}
	before := trayObservation{Display: value(19), Owner: value(1), Icons: []json.RawMessage{owner}}
	after := before
	c := &Case{details: map[string]any{}}
	if err := assessTray(c, base, before, after); err != nil {
		t.Fatal(err)
	}
	if len(c.pending) != 0 {
		t.Fatalf("unexpected pending with unchanged owned icon: %v", c.pending)
	}
	after.Icons = []json.RawMessage{json.RawMessage(`{"hwnd":"99","uid":44}`)}
	c = &Case{details: map[string]any{}}
	if err := assessTray(c, base, before, after); err == nil {
		t.Fatal("same counts hid a changed owned HWND")
	}
}

func TestTrayObservationPersistsMainAreaWithoutPromotingTotals(t *testing.T) {
	raw := []byte(`{"ok":false,"main_area":{"scope":"main-area-only","method":"UIAutomation","observable":true,"onscreen_label_matches":1,
		"matches":[{"area":"visible","text":"TokenScope","rect":"3,4,18,18","offscreen":false}]},"error":"notification overflow button unavailable"}`)
	var limited trayObservation
	limited.readProbe("display", false, raw)
	limited.readProbe("owner", true, []byte(`{"ok":false,"error":"notification overflow button unavailable"}`))
	c := &Case{details: map[string]any{}}
	if err := assessTray(c, trayObservation{}, limited, limited); err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	record, err := json.Marshal(c.details["tray_before"])
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(record, &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields["main_area"]) == 0 {
		t.Fatalf("main area observation was lost from the evidence: %s", record)
	}
	if fields["display"] != nil || fields["owner"] != nil {
		t.Fatalf("main area label sighting was promoted to total or ownership: %s", record)
	}
	want := []string{"single_tray_icon_before_second", "single_tray_icon_after_second", "tray_count_unchanged_after_second",
		"tray_owner_single_icon_before_second", "tray_owner_single_icon_after_second", "tray_owner_unchanged_after_second"}
	if !slices.Equal(c.pending, want) {
		t.Fatalf("partial observation did not leave just the six tray checks pending: %v", c.pending)
	}
}

func TestTrayObservationCannotDeferFailedPanelRestoration(t *testing.T) {
	var observation trayObservation
	observation.readProbe("display", false, []byte(`{"ok":false,"error":"failed to restore","panel_opened_by_observer":true,"panel_restored":false}`))
	c := &Case{details: map[string]any{}}
	if err := assessTray(c, trayObservation{}, observation, observation); err == nil {
		t.Fatal("an observed restoration failure was converted to a tray pending item")
	}
	if len(c.pending) != 0 || len(c.checks) != 1 || c.checks[0].OK == nil || *c.checks[0].OK {
		t.Fatalf("restoration failure was not recorded as a blocking check: %#v", c)
	}
}
