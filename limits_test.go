package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

func at(hhmm string) time.Time {
	t, _ := time.Parse("15:04", hhmm)
	return t
}

func TestQuietHoursIncludingAcrossMidnight(t *testing.T) {
	day := Limits{QuietFrom: "08:00", QuietTo: "18:00"}
	for when, quiet := range map[string]bool{"07:59": false, "08:00": true, "12:30": true, "17:59": true, "18:00": false} {
		if day.quiet(at(when)) != quiet {
			t.Errorf("08:00 to 18:00 at %s: quiet should be %v", when, quiet)
		}
	}
	night := Limits{QuietFrom: "22:00", QuietTo: "06:00"}
	for when, quiet := range map[string]bool{"21:59": false, "22:00": true, "03:00": true, "05:59": true, "06:00": false, "12:00": false} {
		if night.quiet(at(when)) != quiet {
			t.Errorf("22:00 to 06:00 at %s: quiet should be %v", when, quiet)
		}
	}
	if (Limits{}).quiet(at("12:00")) {
		t.Error("no quiet hours set, yet it was quiet")
	}
}

func TestLimitsAreCheckedAndKeptHere(t *testing.T) {
	t.Setenv("VEYTRIQ_CONNECTOR_HOME", t.TempDir())
	limitsHeld.loaded = false
	t.Cleanup(func() { limitsHeld.loaded, limitsHeld.now = false, Limits{} })
	for _, wrong := range []Limits{{AtOnce: 9}, {QuietFrom: "08:00"}, {QuietFrom: "8am", QuietTo: "6pm"}, {QuietFrom: "08:00", QuietTo: "08:00"}} {
		if setLimits(wrong) == "" {
			t.Errorf("%+v was kept", wrong)
		}
	}
	if said := setLimits(Limits{AtOnce: 1, QuietFrom: "00:00", QuietTo: "23:59"}); said != "" {
		t.Fatal(said)
	}
	limitsHeld.loaded = false // read back from the file, as after a restart
	if got := currentLimits(); got.atOnce() != 1 || got.QuietFrom != "00:00" {
		t.Fatalf("the limits were not kept: %+v", got)
	}
	if (Limits{}).atOnce() != defaultAtOnce {
		t.Error("no setting is not the default")
	}
}

func TestHeavyWorkIsRefusedInQuietHours(t *testing.T) {
	t.Setenv("VEYTRIQ_CONNECTOR_HOME", t.TempDir())
	limitsHeld.loaded = false
	t.Cleanup(func() { limitsHeld.loaded, limitsHeld.now = false, Limits{} })
	// Quiet the whole day bar one minute that is not now.
	now := time.Now()
	setLimits(Limits{QuietFrom: now.Add(-time.Hour).Format("15:04"), QuietTo: now.Add(2 * time.Hour).Format("15:04")})
	for _, method := range []string{"readStructure", "readSelf", "probe"} {
		_, err := carryOut(context.Background(), nil, job{ID: "j", Method: method})
		var refused refusal
		if !errors.As(err, &refused) || refused.said != quietSaid {
			t.Errorf("%s was not refused in quiet hours: %v", method, err)
		}
	}
}
