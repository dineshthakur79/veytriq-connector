package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The connector's own short record of what happened to it, in plain words, for whoever helps when something does not
// work. It holds the time and a plain sentence: never a value from any entry, never a login, a code or a key, and
// never where a file is on this machine. It is kept small: the older half is dropped when it grows past its limit.

const eventsMost = 200 * 1024

var eventsLock sync.Mutex

func eventsFile() string { return filepath.Join(folder(), "connector-events.log") }

// note adds one line. Only fixed sentences are ever passed to it.
func note(sentence string) {
	eventsLock.Lock()
	defer eventsLock.Unlock()
	_ = os.MkdirAll(folder(), 0o700)
	if info, err := os.Stat(eventsFile()); err == nil && info.Size() > eventsMost {
		if raw, err := os.ReadFile(eventsFile()); err == nil {
			_ = os.WriteFile(eventsFile(), raw[len(raw)/2:], 0o600)
		}
	}
	file, err := os.OpenFile(eventsFile(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer file.Close()
	_, _ = file.WriteString(time.Now().UTC().Format("2006-01-02 15:04:05") + " UTC  " + sentence + "\n")
}

// eventsText is the last lines of the record, newest last.
func eventsText(most int) string {
	raw, err := os.ReadFile(eventsFile())
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) > most {
		lines = lines[len(lines)-most:]
	}
	return strings.Join(lines, "\n")
}
