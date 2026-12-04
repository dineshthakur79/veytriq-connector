package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Starting by itself. The connector keeps running only while it is open, so when the person agrees (a box on its
// page, ticked when connecting) it is set to start again each time they sign in to this computer, with no page opened.
// This is the person's own, no administrator rights are needed, and it can be turned off on the same page or removed
// with everything else. Each kind of machine has its own way; what is written for each is made by a small function
// that is tested on its own, because the real thing can only be tried on that kind of machine.

const autostartName = "Veytriq connector"

// installedProgram is where the program keeps a copy of itself to start from, so that the one in Downloads can be
// moved or deleted afterwards.
func installedProgram() string {
	name := "veytriq-connector"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(folder(), "app", name)
}

const launchAgentLabel = "com.veytriq.connector"

func launchAgentPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", launchAgentLabel+".plist")
}

func desktopEntryPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "autostart", "veytriq-connector.desktop")
}

func xmlEscape(text string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(text)
}

// launchAgentPlist is what a Mac reads to start the program at sign-in and start it again if it stops by itself,
// but not when the person turned it off from its page (a clean exit).
func launchAgentPlist(program string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>` + launchAgentLabel + `</string>
	<key>ProgramArguments</key><array><string>` + xmlEscape(program) + `</string><string>--background</string></array>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
	<key>ProcessType</key><string>Background</string>
</dict>
</plist>
`
}

// windowsRunValue is the command Windows runs at sign-in.
func windowsRunValue(program string) string { return `"` + program + `" --background` }

const windowsRunKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`

// desktopEntry is what a Linux desktop reads to start the program at sign-in.
func desktopEntry(program string) string {
	return "[Desktop Entry]\nType=Application\nName=" + autostartName + "\nExec=\"" + program + "\" --background\nTerminal=false\nX-GNOME-Autostart-enabled=true\n"
}

func copyProgram(to string) error {
	from, err := os.Executable()
	if err != nil {
		return err
	}
	if from, err = filepath.EvalSymlinks(from); err != nil {
		return err
	}
	if same, _ := filepath.Abs(from); same == to {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return err
	}
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	temporary := to + ".new"
	out, err := os.OpenFile(temporary, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	_ = os.Remove(to)
	return os.Rename(temporary, to)
}

func run(name string, args ...string) error {
	command := exec.Command(name, args...)
	hideWindow(command)
	out, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %v: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// autostartOn sets the program to start by itself when this person signs in. It copies the program to a place of its
// own first.
func autostartOn() error {
	program := installedProgram()
	if err := copyProgram(program); err != nil {
		return err
	}
	switch runtime.GOOS {
	case "darwin":
		if err := os.MkdirAll(filepath.Dir(launchAgentPath()), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(launchAgentPath(), []byte(launchAgentPlist(program)), 0o644); err != nil {
			return err
		}
		// Not started now: it is already running. It starts at the next sign-in.
		return nil
	case "windows":
		return run("reg", "add", windowsRunKey, "/v", autostartName, "/t", "REG_SZ", "/d", windowsRunValue(program), "/f")
	default:
		if err := os.MkdirAll(filepath.Dir(desktopEntryPath()), 0o755); err != nil {
			return err
		}
		return os.WriteFile(desktopEntryPath(), []byte(desktopEntry(program)), 0o644)
	}
}

// autostartOff takes that away. Nothing is left behind that starts the program.
//
// On a Mac the entry is removed first and only then, when the connector is being removed altogether (stopNow), is the
// job taken out of the system's list, which also ends this program if the system started it.
func autostartOff(stopNow bool) error {
	switch runtime.GOOS {
	case "darwin":
		if err := os.Remove(launchAgentPath()); err != nil && !os.IsNotExist(err) {
			return err
		}
		if stopNow {
			_ = run("launchctl", "bootout", "gui/"+strconv.Itoa(os.Getuid())+"/"+launchAgentLabel)
		}
	case "windows":
		if autostartIsOn() {
			return run("reg", "delete", windowsRunKey, "/v", autostartName, "/f")
		}
	default:
		if err := os.Remove(desktopEntryPath()); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func autostartIsOn() bool {
	switch runtime.GOOS {
	case "darwin":
		_, err := os.Stat(launchAgentPath())
		return err == nil
	case "windows":
		return run("reg", "query", windowsRunKey, "/v", autostartName) == nil
	default:
		_, err := os.Stat(desktopEntryPath())
		return err == nil
	}
}

// leftBehind is what removing the connector from this computer deletes inside its own folder: its settings, its
// records, the working copies of files, the part it unpacked, and its own copy of itself. Nothing else is touched,
// whatever folder it was told to use.
func leftBehind(entries []string) []string {
	out := []string{}
	for _, name := range entries {
		switch {
		case name == "connector.dat", name == "what-was-read.jsonl", name == "connector-events.log", name == "app",
			name == "policy.json", name == "policy-proposed.json", name == "limits.json", name == "disclosure.json",
			name == "personal-index.json", name == "what-was-sent.jsonl":
			out = append(out, name)
		case strings.HasPrefix(name, "files-") || strings.HasPrefix(name, "working-copy-"):
			out = append(out, name)
		}
	}
	return out
}

// removalAfterExit is a command that deletes a folder a little after this program has stopped, for Windows where a
// running program cannot delete itself.
func removalAfterExit(dir string) []string {
	return []string{"cmd", "/c", `ping -n 4 127.0.0.1 >nul & rmdir /s /q "` + dir + `"`}
}
