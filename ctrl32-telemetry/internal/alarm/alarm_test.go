package alarm

import (
	"testing"
	"time"

	"github.com/telemetry-digital/ctrl32-telemetry/internal/ingest"
)

func fp(v float64) *float64 { return &v }

// Every rule type that can be saved is evaluated: limits, states and the silence of comm_loss.
func TestSeverityOfEveryType(t *testing.T) {
	cases := []struct {
		r    rule
		v    float64
		want string
	}{
		{rule{Type: "high", Warning: fp(7), Action: fp(8)}, 7.5, "warning"},
		{rule{Type: "high", Warning: fp(7), Action: fp(8)}, 8, "action"},
		{rule{Type: "high", Warning: fp(7), Action: fp(8)}, 6, ""},
		{rule{Type: "low", Action: fp(2)}, 1, "action"},
		{rule{Type: "low_battery", Warning: fp(20), Action: fp(10)}, 15, "warning"},
		{rule{Type: "low_battery", Warning: fp(20), Action: fp(10)}, 9, "action"},
		{rule{Type: "low_battery", Warning: fp(20), Action: fp(10)}, 80, ""},
		{rule{Type: "power_loss"}, 0, "action"},
		{rule{Type: "power_loss"}, 1, ""},
		{rule{Type: "door_open"}, 1, "warning"},
		{rule{Type: "door_open"}, 0, ""},
		{rule{Type: "comm_loss", Warning: fp(60), Action: fp(300)}, 61, "warning"},
		{rule{Type: "comm_loss", Warning: fp(60), Action: fp(300)}, 301, "action"},
		{rule{Type: "comm_loss", Warning: fp(60), Action: fp(300)}, 10, ""},
	}
	for _, c := range cases {
		if got := severity(c.r, c.v); got != c.want {
			t.Errorf("%s %v at %v = %q, want %q", c.r.Type, c.r, c.v, got, c.want)
		}
	}
	// clearing: back in band by the hysteresis, or the state back to normal
	if !backInBand(rule{Type: "low_battery", Warning: fp(20), Hysteresis: 5}, 26) || backInBand(rule{Type: "low_battery", Warning: fp(20), Hysteresis: 5}, 24) {
		t.Error("low_battery hysteresis")
	}
	if !backInBand(rule{Type: "door_open"}, 0) || backInBand(rule{Type: "door_open"}, 1) || !backInBand(rule{Type: "power_loss"}, 1) {
		t.Error("state types clear when the state is back")
	}
	found := false
	for _, typ := range Evaluated {
		found = found || typ == "sensor_fault"
	}
	if !found {
		t.Error("sensor_fault must be evaluated (0.67.0)")
	}
}

// A value with quality sensor_fault is not a reading: value rules skip it, sensor_fault and comm_loss see it.
func TestFaultyValueSkipsValueRules(t *testing.T) {
	v := -127.0
	faulty := ingest.Observation{Value: &v, Quality: FaultQuality}
	good := ingest.Observation{Value: &v, Quality: "ok"}
	noValue := ingest.Observation{Quality: FaultQuality}
	for _, typ := range []string{"high", "low", "low_battery", "power_loss", "door_open"} {
		if applies(rule{Type: typ}, faulty) {
			t.Errorf("%s evaluated on a faulty value", typ)
		}
		if !applies(rule{Type: typ}, good) {
			t.Errorf("%s not evaluated on a good value", typ)
		}
	}
	for _, typ := range []string{"sensor_fault", "comm_loss"} {
		if !applies(rule{Type: typ}, faulty) || !applies(rule{Type: typ}, noValue) || !applies(rule{Type: typ}, good) {
			t.Errorf("%s must see every value", typ)
		}
	}
}

// The delay: the condition must hold for the delay before the alarm is raised.
func TestDelayHeld(t *testing.T) {
	t0 := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	if !held(t0, t0, 0) {
		t.Error("no delay: at once")
	}
	if held(t0, t0.Add(59*time.Second), time.Minute) {
		t.Error("59 s of a 60 s delay raised")
	}
	if !held(t0, t0.Add(time.Minute), time.Minute) {
		t.Error("60 s of a 60 s delay not raised")
	}
	if worse("warning", "action") != "action" || worse("", "warning") != "warning" || worse("warning", "warning") != "warning" {
		t.Error("worse severity")
	}
}

// A delay that ran out raises nothing when a newer value removed it or began another one meanwhile (audit, phase 13):
// raiseDue holds a copy taken before, and it must not be decided again. The engine has no database here, so any
// attempt to raise would panic.
func TestStalePendingRaisesNothing(t *testing.T) {
	e := &Engine{wait: map[string]*pending{}}
	r := rule{ID: "r1", Type: "door_open", Delay: time.Second}
	old := &pending{since: time.Now().Add(-time.Minute), r: r, sev: "warning"}
	// the value that ended the condition removed the delay
	if err := e.raisePending(nil, old, time.Now()); err != nil {
		t.Fatal(err)
	}
	if len(e.wait) != 0 {
		t.Fatal("a delay was begun for a condition that is over")
	}
	// the condition ended and began again: another delay waits, the old one is void and the new one is kept
	fresh := &pending{since: time.Now(), r: r, sev: "warning"}
	e.wait["r1"] = fresh
	if err := e.raisePending(nil, old, time.Now()); err != nil {
		t.Fatal(err)
	}
	if e.wait["r1"] != fresh {
		t.Fatal("the new delay was lost")
	}
	// the very same delay, not run out yet (the clock went back): kept
	if err := e.raisePending(nil, fresh, time.Now()); err != nil || e.wait["r1"] != fresh {
		t.Fatal("a delay that has not run out was taken")
	}
}
