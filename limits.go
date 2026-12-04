package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"
)

// How hard Veytriq may work the customer's database (spec 34.5 and 34.11), set on this computer only: how many
// reads run at once, and quiet hours in which heavy work (reading the structure, summaries of what is unclear) is
// refused, so a busy database is left alone. Veytriq's cloud cannot change either.

type Limits struct {
	// How many reads run at once: 1 to 4. 0 means the default, 2.
	AtOnce int `json:"atOnce,omitempty"`
	// Quiet hours in this computer's own time, "HH:MM". Both empty means none. From after To spans midnight.
	QuietFrom string `json:"quietFrom,omitempty"`
	QuietTo   string `json:"quietTo,omitempty"`
}

const defaultAtOnce = 2

var hhmm = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d$`)

func limitsFile() string { return filepath.Join(folder(), "limits.json") }

var limitsHeld struct {
	sync.Mutex
	loaded bool
	now    Limits
}

func currentLimits() Limits {
	limitsHeld.Lock()
	defer limitsHeld.Unlock()
	if !limitsHeld.loaded {
		if raw, err := os.ReadFile(limitsFile()); err == nil {
			_ = json.Unmarshal(raw, &limitsHeld.now)
		}
		limitsHeld.loaded = true
	}
	return limitsHeld.now
}

// setLimits checks and keeps the limits. It says in words what is wrong, or "" when they were kept.
func setLimits(l Limits) string {
	if l.AtOnce < 0 || l.AtOnce > 4 {
		return "Reads at once must be from 1 to 4."
	}
	if (l.QuietFrom == "") != (l.QuietTo == "") {
		return "Give both when quiet hours start and when they end, or neither."
	}
	if l.QuietFrom != "" && (!hhmm.MatchString(l.QuietFrom) || !hhmm.MatchString(l.QuietTo) || l.QuietFrom == l.QuietTo) {
		return "Write quiet hours as two different times, such as 08:00 and 18:00."
	}
	raw, _ := json.MarshalIndent(l, "", "  ")
	if err := os.MkdirAll(folder(), 0o700); err != nil {
		return "The limits could not be kept on this computer."
	}
	if err := os.WriteFile(limitsFile(), raw, 0o600); err != nil {
		return "The limits could not be kept on this computer."
	}
	limitsHeld.Lock()
	limitsHeld.now, limitsHeld.loaded = l, true
	limitsHeld.Unlock()
	return ""
}

func (l Limits) atOnce() int {
	if l.AtOnce < 1 {
		return defaultAtOnce
	}
	return l.AtOnce
}

// quiet says whether a moment, in this computer's own time, is within the quiet hours.
func (l Limits) quiet(at time.Time) bool {
	if l.QuietFrom == "" || l.QuietTo == "" {
		return false
	}
	now := at.Format("15:04")
	if l.QuietFrom < l.QuietTo {
		return now >= l.QuietFrom && now < l.QuietTo
	}
	return now >= l.QuietFrom || now < l.QuietTo
}

// heavy is the work refused in quiet hours: reading the whole structure and summaries of what is unclear.
var heavy = map[string]bool{"readStructure": true, "readSelf": true, "probe": true}

const quietSaid = "Refused: this database's quiet hours, set on the connector's computer. Try again after they end."
