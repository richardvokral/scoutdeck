package main

import (
	"context"
	"testing"
	"time"
)

func TestROSPower(t *testing.T) {
	batteryMu.Lock()
	state, at := batteryChargeState, batteryAt
	batteryMu.Unlock()
	set := func(s int, when time.Time) {
		batteryMu.Lock()
		batteryChargeState, batteryAt = s, when
		batteryMu.Unlock()
	}
	defer set(state, at)

	now := time.Now()
	for _, c := range []struct {
		name      string
		state     int
		at        time.Time
		connected bool
		fails     bool
	}{
		{"charging", 0, now, true, false},
		{"on battery", 1, now, false, false},
		{"full", 2, now, true, false},
		{"unknown", 3, now, false, true},
		{"last regular report", 0, now.Add(-batteryReportEvery - 5*time.Second), true, false},
		{"stale", 0, now.Add(-batteryFreshFor - time.Second), false, true},
		{"never reported", -1, time.Time{}, false, true},
	} {
		set(c.state, c.at)
		p, err := rosPower(context.Background())
		if p.Connected != c.connected || (err != nil) != c.fails {
			t.Errorf("%s: %+v, %v", c.name, p, err)
		}
		if err == nil && !p.ObservedAt.Equal(c.at) {
			t.Errorf("%s: observed at %v, reported at %v", c.name, p.ObservedAt, c.at)
		}
	}
}
