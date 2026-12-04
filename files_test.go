//go:build files

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNodeMustBeVersionTwentyOrLater(t *testing.T) {
	for said, want := range map[string]bool{"v24.22.2\n": true, "v20.0.0": true, "v18.19.0": false, "v8.1.0": false, "": false, "not node": false} {
		if nodeIsNewEnough(said) != want {
			t.Errorf("%q should be %v", said, want)
		}
	}
}

func TestNodeIsLookedForWhereAPageOpenedByDoubleClickingCanFindIt(t *testing.T) {
	env := map[string]string{"ProgramFiles": `C:\Program Files`, "LOCALAPPDATA": `C:\Users\a\AppData\Local`}
	got := nodeCandidates("windows", func(name string) string { return env[name] })
	if len(got) == 0 || !strings.HasSuffix(got[0], "node.exe") || !strings.Contains(got[0], "Program Files") {
		t.Errorf("windows candidates: %v", got)
	}
	mac := nodeCandidates("darwin", func(string) string { return "" })
	if len(mac) == 0 || mac[0] != "/usr/local/bin/node" {
		t.Errorf("mac candidates: %v", mac)
	}
}

func TestWithoutNodeTheWordsSayWhatToDo(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	node, said := findNode(filepath.Join(t.TempDir(), "node"))
	if node != "" {
		t.Skip("a Node is installed in one of the usual places on this machine")
	}
	for _, want := range []string{"Node.js", "nodejs.org", "needs nothing extra"} {
		if !strings.Contains(said, want) && want != "needs nothing extra" {
			t.Errorf("the words do not say %q: %s", want, said)
		}
	}
	if !strings.Contains(said, "Reading a database needs nothing extra") {
		t.Errorf("should say a database needs nothing: %s", said)
	}
}

func TestOnlyTheConnectorsOwnThingsAreDeletedOnRemoval(t *testing.T) {
	got := leftBehind([]string{"connector.dat", "what-was-read.jsonl", "connector-events.log", "app", "files-abc", "working-copy-123", "holiday-photos", "notes.txt", "pg", "policy.json", "personal-index.json"})
	want := []string{"connector.dat", "what-was-read.jsonl", "connector-events.log", "app", "files-abc", "working-copy-123", "policy.json", "personal-index.json"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("got %v", got)
	}
}

func TestWhatIsWrittenToStartByItself(t *testing.T) {
	plist := launchAgentPlist(`/Users/a b/.veytriq/app/veytriq-connector`)
	for _, want := range []string{"com.veytriq.connector", "<string>--background</string>", "RunAtLoad", "SuccessfulExit", "/Users/a b/.veytriq/app/veytriq-connector"} {
		if !strings.Contains(plist, want) {
			t.Errorf("the Mac entry lacks %q", want)
		}
	}
	if strings.Contains(launchAgentPlist("/x/a&b"), "a&b") {
		t.Error("an ampersand in a path must be escaped")
	}
	if got := windowsRunValue(`C:\Users\a b\AppData\Roaming\Veytriq\app\veytriq-connector.exe`); got != `"C:\Users\a b\AppData\Roaming\Veytriq\app\veytriq-connector.exe" --background` {
		t.Errorf("windows value: %s", got)
	}
	if got := desktopEntry("/home/a/.veytriq/app/veytriq-connector"); !strings.Contains(got, `Exec="/home/a/.veytriq/app/veytriq-connector" --background`) {
		t.Errorf("linux entry: %s", got)
	}
	if cmd := removalAfterExit(`C:\Users\a\AppData\Roaming\Veytriq\app`); cmd[0] != "cmd" || !strings.Contains(cmd[2], "rmdir /s /q") {
		t.Errorf("removal command: %v", cmd)
	}
}

func TestStartingByItselfCopiesTheProgramAndRemovalTakesItAway(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("VEYTRIQ_CONNECTOR_HOME", filepath.Join(home, "v"))
	t.Setenv("USERPROFILE", home)
	if _, err := os.Executable(); err != nil {
		t.Skip()
	}
	if !setAutostart(true) {
		t.Skip("this kind of machine's own tool did not accept it here")
	}
	if _, err := os.Stat(installedProgram()); err != nil {
		t.Fatalf("the program was not copied: %v", err)
	}
	if setAutostart(false) {
		t.Fatal("still set after turning it off")
	}
}

func TestACodeThatPointsAtThisMachineIsSaidNotRefused(t *testing.T) {
	for address, want := range map[string]bool{"http://localhost:4100": true, "http://127.0.0.1:3100": true, "https://acme.veytriq.example": false, "https://localhost.example.com": false} {
		if pointsAtThisMachine(address) != want {
			t.Errorf("%s should be %v", address, want)
		}
	}
}

func TestEventsHoldOnlyWhatIsPassedAndStaySmall(t *testing.T) {
	t.Setenv("VEYTRIQ_CONNECTOR_HOME", t.TempDir())
	note("Started, version 1.")
	if !strings.Contains(eventsText(10), "Started, version 1.") {
		t.Fatal("the line was not kept")
	}
	big := strings.Repeat("x", 1000)
	for i := 0; i < 400; i++ {
		note(big)
	}
	info, _ := os.Stat(eventsFile())
	if info.Size() > eventsMost+2000 {
		t.Errorf("the record grew to %d", info.Size())
	}
}
