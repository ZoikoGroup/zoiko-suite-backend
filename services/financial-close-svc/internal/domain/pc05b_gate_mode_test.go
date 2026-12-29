package domain

import (
	"testing"
	"time"
)

// Tracker PC-05b (ZS-FIN-CTO-002 D4): every branch of the close gate mode resolution.
func TestEffectiveGateMode(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	future, past := now.Add(time.Hour), now.Add(-time.Hour)
	row := func(id, book, mode string, until *time.Time) GateModeSetting {
		return GateModeSetting{ModeID: id, BookID: book, Mode: mode, Version: 3, ProvisionalUntil: until}
	}
	prod := GateModePolicy{}
	local := GateModePolicy{Local: true, LocalDefault: GateModeOff}
	for _, c := range []struct {
		name       string
		rows       []GateModeSetting
		p          GateModePolicy
		now        time.Time
		mode, from string
	}{
		{"no row outside local is default deny", nil, prod, now, GateModeEnforce, "default_deny"},
		{"no row in local is the deployment setting", nil, local, now, GateModeOff, "deployment_setting"},
		{"no row in local with an unknown setting", nil, GateModePolicy{Local: true, LocalDefault: "x"}, now, GateModeEnforce, "deployment_setting"},
		{"entity-wide enforce", []GateModeSetting{row("m1", "", GateModeEnforce, nil)}, prod, now, GateModeEnforce, "mode m1 v3"},
		{"provisional observe", []GateModeSetting{row("m1", "", GateModeObserve, &future)}, prod, now, GateModeObserve, "mode m1 v3"},
		{"provisional off", []GateModeSetting{row("m1", "", GateModeOff, &future)}, prod, now, GateModeOff, "mode m1 v3"},
		{"provisional period over", []GateModeSetting{row("m1", "", GateModeOff, &past)}, prod, now, GateModeEnforce, "mode m1 v3 (provisional period over)"},
		{"provisional ends exactly now", []GateModeSetting{row("m1", "", GateModeOff, &now)}, prod, now, GateModeEnforce, "mode m1 v3 (provisional period over)"},
		{"off without expiry outside local", []GateModeSetting{row("m1", "", GateModeOff, nil)}, prod, now, GateModeEnforce, "mode m1 v3 (provisional period over)"},
		{"off without expiry in local", []GateModeSetting{row("m1", "", GateModeOff, nil)}, GateModePolicy{Local: true, LocalDefault: GateModeEnforce}, now, GateModeOff, "mode m1 v3"},
		{"unknown mode", []GateModeSetting{row("m1", "", "AUDIT", &future)}, prod, now, GateModeEnforce, "mode m1 v3"},
		{"stricter book wins", []GateModeSetting{row("m1", "", GateModeOff, &future), row("m2", "STATUTORY", GateModeObserve, &future)}, prod, now, GateModeObserve, "mode m2 v3"},
		{"looser book ignored", []GateModeSetting{row("m1", "", GateModeObserve, &future), row("m2", "STATUTORY", GateModeOff, &future)}, prod, now, GateModeObserve, "mode m1 v3"},
		{"only a book row: entity default deny", []GateModeSetting{row("m2", "STATUTORY", GateModeOff, &future)}, prod, now, GateModeEnforce, "default_deny"},
		{"only a book row in local: setting", []GateModeSetting{row("m2", "STATUTORY", GateModeObserve, nil)}, local, now, GateModeObserve, "mode m2 v3"},
		{"deployment setting raises", []GateModeSetting{row("m1", "", GateModeOff, &future)}, GateModePolicy{Enforce: true}, now, GateModeEnforce, "deployment_setting"},
		{"deployment setting keeps an enforce row's source", []GateModeSetting{row("m1", "", GateModeEnforce, nil)}, GateModePolicy{Enforce: true}, now, GateModeEnforce, "mode m1 v3"},
	} {
		t.Run(c.name, func(t *testing.T) {
			mode, from := EffectiveGateMode(c.rows, c.p, c.now)
			if mode != c.mode || from != c.from {
				t.Fatalf("got %s (%s), want %s (%s)", mode, from, c.mode, c.from)
			}
		})
	}
}

func TestGateModeVocabulary(t *testing.T) {
	if !ValidGate(GateFinancialControl) || !ValidGate(GateSubledgerControl) || ValidGate("BANK") || ValidGate("") {
		t.Fatal("ValidGate")
	}
	if !ValidGateMode(GateModeOff) || !ValidGateMode(GateModeObserve) || !ValidGateMode(GateModeEnforce) || ValidGateMode("off") {
		t.Fatal("ValidGateMode")
	}
	if GateModeStrength(GateModeOff) != 0 || GateModeStrength(GateModeObserve) != 1 || GateModeStrength(GateModeEnforce) != 2 || GateModeStrength("?") != 2 {
		t.Fatal("GateModeStrength")
	}
}
