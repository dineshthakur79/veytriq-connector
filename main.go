package main

import (
	"bufio"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The connector's own set-up page. Whoever looks after the customer's system starts the connector and a page
// opens on that machine: they paste the connection code Veytriq showed, say where the database is and give a
// login that can only read, check it, and connect. Nothing is typed as settings and nothing is edited in a
// file. The same page then shows what the connector is doing and what it has read.
//
// The page is served to this machine only (127.0.0.1): it cannot be opened from anywhere else, and a request
// that does not carry the page's own token, or that names another host, is refused. The connector still only
// ever calls out to Veytriq.

//go:embed page.html
var pageHTML string

type Settings struct {
	// What is read: a database server (the default, and what settings saved before files could be read mean), or
	// "file": an Access, Excel, .csv or FoxPro file, or a folder of them, on this machine, read by the part in files.go.
	Place    string `json:"place,omitempty"`
	Path     string `json:"path,omitempty"`
	URL      string `json:"url"`
	Key      string `json:"key"`
	Label    string `json:"label"`
	Engine   string `json:"engine"`
	Server   string `json:"server"`
	Port     int    `json:"port,omitempty"`
	Database string `json:"database"`
	User     string `json:"user"`
	Password string `json:"password"`
	// How the connection is protected: "trust" (encrypted, the server's own certificate accepted), "strict"
	// (encrypted, the certificate must already be trusted by this machine) or "off" (not encrypted, for a
	// server too old to encrypt).
	Secure string `json:"secure"`
	// SQL Server on Windows only: sign in as the Windows user running the connector, with no login typed.
	Windows bool `json:"windows,omitempty"`
}

func folder() string {
	if home := os.Getenv("VEYTRIQ_CONNECTOR_HOME"); home != "" {
		return home
	}
	if runtime.GOOS == "windows" {
		if appData := os.Getenv("APPDATA"); appData != "" {
			return filepath.Join(appData, "Veytriq")
		}
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".veytriq")
}

func settingsFile() string { return filepath.Join(folder(), "connector.dat") }
func logFile() string      { return filepath.Join(folder(), "what-was-read.jsonl") }

func load() *Settings {
	sealed, err := os.ReadFile(settingsFile())
	if err != nil {
		return nil
	}
	raw, err := unprotect(sealed)
	if err != nil {
		return nil
	}
	var s Settings
	if json.Unmarshal(raw, &s) != nil || s.Key == "" {
		return nil
	}
	return &s
}

// save keeps the settings on this machine, for this user. On Windows they are sealed so that only this user on
// this machine can open them; elsewhere the file is closed to every other user.
func save(s Settings) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	sealed, err := protect(raw)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(folder(), 0o700); err != nil {
		return err
	}
	return os.WriteFile(settingsFile(), sealed, 0o600)
}

// readCode reads the connection code Veytriq shows once: where Veytriq is, this connector's key and its name.
func readCode(code string) (url, key, label string, ok bool) {
	code = strings.TrimPrefix(strings.TrimSpace(code), "vqc_")
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(code, "="))
	if err != nil {
		return "", "", "", false
	}
	var parsed struct {
		U string `json:"u"`
		K string `json:"k"`
		N string `json:"n"`
	}
	if json.Unmarshal(raw, &parsed) != nil || parsed.K == "" || !addressAllowed(parsed.U) {
		return "", "", "", false
	}
	return parsed.U, parsed.K, parsed.N, true
}

// addressAllowed says whether Veytriq may be reached at this address (spec 34, RES-008): always encrypted, except a
// Veytriq on this same machine or on the private network of a home or office (a trial or a demonstration), which
// may be plain http. Nothing on the public internet is ever reached without encryption. A name of one word ("api",
// as a private install's own server is called on its network) is resolved only on the local network, as a name with
// a dot could be anywhere; a word of digits is refused, since some resolvers read it as an address.
func addressAllowed(address string) bool {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Host == "" || parsed.User != nil {
		return false
	}
	switch parsed.Scheme {
	case "https":
		return true
	case "http":
		return privateHost(parsed.Hostname())
	}
	return false
}

var oneWord = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

func privateHost(host string) bool {
	host = strings.ToLower(host)
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
		return true
	}
	if oneWord.MatchString(host) {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate())
}

func open(ctx context.Context, s Settings) (Reader, error) {
	if s.Engine == "postgresql" {
		return openPostgres(ctx, s)
	}
	if s.Engine == "mysql" {
		return openMySQL(ctx, s)
	}
	return openSqlServer(ctx, s)
}

// What the page shows about the connector as it runs. Names and counts, never a value from any line.
type running struct {
	sync.Mutex
	on          bool
	contact     string
	lastContact string
	said        string
	problem     string
	done        int
	stop        context.CancelFunc
}

var state = &running{contact: "never"}

// changeContact records how the last call to Veytriq went, and writes a line when it changed. The caller holds the lock.
func changeContact(now string) {
	if state.contact == now {
		return
	}
	state.contact = now
	switch now {
	case "connected":
		note("In touch with Veytriq.")
	case "refused":
		note("Veytriq no longer accepts this connector's key.")
	case "unreachable":
		note("Veytriq could not be reached from this computer.")
	}
}

func start(s Settings) {
	state.Lock()
	if state.stop != nil {
		state.stop()
		state.stop = nil
	}
	state.problem = ""
	if s.Place == "file" {
		state.on = true
		state.Unlock()
		go startFile(s)
		return
	}
	state.Unlock()
	filesPart.stop()
	state.Lock()
	ctx, cancel := context.WithCancel(context.Background())
	state.stop = cancel
	state.on = true
	state.contact = "never"
	state.said = ""
	state.Unlock()
	go func() {
		cloudURL, _ := cloudTarget()
		runAgent(ctx, AgentOptions{
			URL:    s.URL,
			Key:    s.Key,
			Engine: s.Engine,
			// In a private install this loop answers the install's own runtime beside it, where figures are exact;
			// Veytriq's cloud, pinned apart, is answered by the second loop below, held to the classes (34.4).
			Inside: os.Getenv("VEYTRIQ_CLOUD_URL") != "" && cloudURL != s.URL,
			// How many reads run at once, as set on this computer (limits.go).
			Lanes: currentLimits().atOnce(),
			Open:  func(ctx context.Context) (Reader, error) { return open(ctx, s) },
			Log: func(line string) {
				state.Lock()
				state.said = line
				if strings.Contains(line, "does not accept this agent's key") {
					changeContact("refused")
				} else if strings.Contains(line, "Could not reach Veytriq") {
					changeContact("unreachable")
				}
				state.Unlock()
			},
			OnContact: func() {
				state.Lock()
				changeContact("connected")
				state.lastContact = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
				state.Unlock()
			},
			Record: func(entry ReadEntry) {
				state.Lock()
				state.done++
				state.Unlock()
				_ = os.MkdirAll(folder(), 0o700)
				if file, err := os.OpenFile(logFile(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
					line, _ := json.Marshal(entry)
					_, _ = file.Write(append(line, '\n'))
					file.Close()
				}
			},
		})
		state.Lock()
		if ctx.Err() == nil || state.contact == "refused" {
			state.on = false
		}
		state.Unlock()
	}()
	// In a private install this door answers its own runtime (above), and also Veytriq's cloud, which understands the
	// company's system through it under the same policy approved here (spec 34.9). Every read of either is recorded.
	if cloudURL, cloudKey := cloudTarget(); os.Getenv("VEYTRIQ_CLOUD_URL") != "" && cloudURL != s.URL && cloudKey != "" {
		go runAgent(ctx, AgentOptions{
			URL:    cloudURL,
			Key:    cloudKey,
			Engine: s.Engine,
			Lanes:  1,
			Open:   func(ctx context.Context) (Reader, error) { return open(ctx, s) },
			Log:    func(line string) { note("Veytriq's cloud: " + line) },
			Record: func(entry ReadEntry) {
				_ = os.MkdirAll(folder(), 0o700)
				if file, err := os.OpenFile(logFile(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
					line, _ := json.Marshal(entry)
					_, _ = file.Write(append(line, '\n'))
					file.Close()
				}
			},
		})
	}
}

// cloudTarget is where Veytriq's cloud is, and this door's key there. In a private install the door's own settings
// point at its runtime, so the cloud is pinned apart: VEYTRIQ_CLOUD_URL, and the key in the file VEYTRIQ_CLOUD_KEY_FILE
// names. Otherwise (Cloud, connected) the cloud is where the settings point.
func cloudTarget() (string, string) {
	if pinned := os.Getenv("VEYTRIQ_CLOUD_URL"); pinned != "" {
		raw, err := os.ReadFile(os.Getenv("VEYTRIQ_CLOUD_KEY_FILE"))
		if err != nil {
			return pinned, ""
		}
		return pinned, strings.TrimSpace(string(raw))
	}
	if s := load(); s != nil {
		return s.URL, s.Key
	}
	return "", ""
}

func inWords(entry ReadEntry) string {
	switch entry.Did {
	case "runPlan":
		if entry.Rows != nil {
			return "Read " + strconv.Itoa(*entry.Rows) + " lines"
		}
		return "Read"
	case "readStructure":
		return "Looked at the names of lists and details"
	case "ping":
		return "Checked that the database answers"
	case "probe":
		return "Checked that only one company's entries come back"
	case "inspectLogin":
		return "Checked what its own login is allowed to do"
	}
	return entry.Did
}

func recent() []map[string]any {
	out := []map[string]any{}
	file, err := os.Open(logFile())
	if err != nil {
		return out
	}
	defer file.Close()
	var lines []string
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		if text := strings.TrimSpace(scanner.Text()); text != "" {
			lines = append(lines, text)
			if len(lines) > 30 {
				lines = lines[1:]
			}
		}
	}
	for i := len(lines) - 1; i >= 0; i-- {
		var entry ReadEntry
		if json.Unmarshal([]byte(lines[i]), &entry) != nil {
			continue
		}
		line := map[string]any{"at": entry.At, "what": inWords(entry), "outcome": entry.Outcome}
		if entry.Statement != "" {
			line["statement"] = entry.Statement
		}
		out = append(out, line)
	}
	return out
}

// check tries the database with what was typed: does it answer, and can this login change anything?
func check(ctx context.Context, s Settings) map[string]any {
	if s.Place == "file" {
		return checkFile(ctx, s)
	}
	limited, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	reader, err := open(limited, s)
	if err == nil {
		defer reader.Close()
		err = reader.Ping(limited)
	}
	var login *LoginFindings
	if err == nil {
		login, err = reader.InspectLogin(limited)
	}
	if err != nil {
		reason := strings.ToLower(err.Error())
		said := "The database could not be opened with these details."
		switch {
		case strings.Contains(reason, "login") || strings.Contains(reason, "password") || strings.Contains(reason, "authentic"):
			said = "The database refused this login. Check the login name and the password."
		case strings.Contains(reason, "certificate") || strings.Contains(reason, "x509"):
			said = "The server's certificate was not accepted. For a server in your own office, choose \"Encrypted, trusting this server's own certificate\"."
		case strings.Contains(reason, "tls") || strings.Contains(reason, "handshake") || strings.Contains(reason, "protocol version") || strings.Contains(reason, "encrypt"):
			said = "An encrypted connection could not be agreed with this server. A very old server may not be able to encrypt at all: if it is on this same machine or network, choose \"Not encrypted\" and check again."
		case strings.Contains(reason, "timeout") || strings.Contains(reason, "no such host") || strings.Contains(reason, "refused") || strings.Contains(reason, "unable to open tcp") || strings.Contains(reason, "dial") || strings.Contains(reason, "connect"):
			said = "The database could not be reached at that address. Check the server name, and that it accepts connections (for SQL Server: TCP/IP switched on, and the SQL Server Browser running if you named an instance)."
		case strings.Contains(reason, "database") && (strings.Contains(reason, "cannot open") || strings.Contains(reason, "does not exist")):
			said = "There is no database of that name that this login can open. Check the database's name."
		}
		return map[string]any{"ok": false, "said": said}
	}
	if login.CanWrite {
		// Refused, not warned about (spec 34, D5, RES-007): Veytriq never reads through a login that can change data.
		return map[string]any{"ok": false, "canWrite": true, "said": writableSaid}
	}
	return map[string]any{"ok": true, "canWrite": false, "said": "The database answers, and this login can only read. That is what is wanted."}
}

// checkFile asks the file-reading part whether the file can be opened, and passes on what it found.
func checkFile(ctx context.Context, s Settings) map[string]any {
	if problem := filesPart.ensure(); problem != "" {
		return map[string]any{"ok": false, "said": problem}
	}
	status, answer, err := filesPart.call(ctx, "POST", "/check", fileBody(s))
	if err != nil {
		return map[string]any{"ok": false, "said": "The file could not be read."}
	}
	if _, ok := answer["ok"]; !ok || status != 200 {
		answer["ok"] = false
		if _, said := answer["said"].(string); !said {
			answer["said"] = "The file could not be read."
		}
	}
	return answer
}

// A code that points at this same machine is right while Veytriq is being tried out here, and wrong when Veytriq is
// hosted elsewhere: it is said, not refused.
func pointsAtThisMachine(address string) bool {
	host := regexp.MustCompile(`^https?://([^/:]+)`).FindStringSubmatch(address)
	return host != nil && (host[1] == "localhost" || host[1] == "127.0.0.1" || host[1] == "[::1]")
}

// typed is what was entered into the page, checked and tidied. The password is kept from before when left blank.
func typed(input map[string]any, before *Settings) (Settings, string) {
	text := func(name string) string {
		if value, ok := input[name].(string); ok {
			return strings.TrimSpace(value)
		}
		return ""
	}
	var s Settings
	if code := text("code"); code != "" {
		url, key, label, ok := readCode(code)
		if !ok {
			return s, "That is not a connection code from Veytriq. Copy it again from the screen where it was shown."
		}
		s.URL, s.Key, s.Label = url, key, label
	} else if before != nil {
		s.URL, s.Key, s.Label = before.URL, before.Key, before.Label
	} else {
		// Nothing was pasted at all: say that, not that what was pasted is wrong.
		return s, "Paste the connection code into the first box. Veytriq shows it on the screen where this connector was made."
	}
	if text("place") == "file" {
		path := strings.Trim(strings.TrimSpace(text("path")), "\"'")
		if path == "" {
			return s, "Say where the file is on this machine, or press Browse to choose it."
		}
		s.Place, s.Path, s.Engine, s.Secure = "file", path, "postgresql", "trust"
		return s, ""
	}
	s.Engine = "sqlserver"
	if engine := text("engine"); engine == "postgresql" || engine == "mysql" {
		s.Engine = engine
	}
	s.Server, s.Database, s.User = text("server"), text("database"), text("user")
	if password, ok := input["password"].(string); ok && password != "" {
		s.Password = password
	} else if before != nil {
		s.Password = before.Password
	}
	if port, err := strconv.Atoi(text("port")); err == nil && port > 0 && port < 65536 {
		s.Port = port
	}
	s.Secure = "trust"
	if secure := text("secure"); secure == "strict" || secure == "off" {
		s.Secure = secure
	}
	if windows, ok := input["windows"].(bool); ok && windows && s.Engine == "sqlserver" && runtime.GOOS == "windows" {
		s.Windows = true
		s.User, s.Password = "", ""
	}
	if s.Server == "" || s.Database == "" {
		return s, "Give the server and the database's name."
	}
	if !s.Windows && (s.User == "" || s.Password == "") {
		return s, "Give a login and its password."
	}
	return s, ""
}

func filesExist(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func (s Settings) placeOf() string {
	if s.Place == "file" {
		return "file"
	}
	return "database"
}

// setAutostart turns starting by itself on or off, and says how it stands afterwards.
func setAutostart(on bool) bool {
	if on == autostartIsOn() && (!on || filesExist(installedProgram())) {
		return on
	}
	if on {
		if err := autostartOn(); err != nil {
			note("Starting by itself could not be set up.")
			return autostartIsOn()
		}
		note("Set to start by itself when this person signs in.")
	} else {
		if err := autostartOff(false); err != nil {
			note("Starting by itself could not be turned off.")
		} else {
			note("No longer set to start by itself.")
		}
	}
	return autostartIsOn()
}

// disconnect stops reading and forgets what was saved. A file's working copy is deleted from this machine.
func disconnect(ctx context.Context, was *Settings) {
	state.Lock()
	if state.stop != nil {
		state.stop()
		state.stop = nil
	}
	state.on, state.problem, state.said = false, "", ""
	state.contact = "never"
	state.Unlock()
	if filesPart.alive() {
		_, _, _ = filesPart.call(ctx, "POST", "/disconnect", map[string]any{})
	}
	filesPart.stop()
	_ = os.Remove(settingsFile())
	note("Disconnected. What was saved on this computer was deleted.")
}

// removeEverything is the clean removal: reading stops, starting by itself is turned off, and everything the connector
// kept in its own folder goes, working copies of files included. Only the program the person downloaded is left for
// them to delete.
func removeEverything(ctx context.Context, was *Settings) string {
	// A working copy of a file is deleted by the part that made it, before it is stopped.
	disconnect(ctx, was)
	removing = true
	if entries, err := os.ReadDir(folder()); err == nil {
		names := []string{}
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		for _, name := range leftBehind(names) {
			if name == "app" && runtime.GOOS == "windows" {
				continue // a running program cannot delete itself: shutDown does it after this one has stopped
			}
			_ = os.RemoveAll(filepath.Join(folder(), name))
		}
		_ = os.Remove(folder()) // only if nothing else is in it
	}
	_ = autostartOff(false)
	return "The connector was removed from this computer. Its settings, its records, the working copies of files and its start-up entry are deleted. You can now delete the file you downloaded."
}

// shutDown ends the program. Where a running program could not delete its own copy, that is left to a command that
// waits for it to end.
var removing bool

func shutDown(code int) {
	state.Lock()
	if state.stop != nil {
		state.stop()
	}
	state.Unlock()
	filesPart.stop()
	if removing && runtime.GOOS == "darwin" {
		_ = autostartOff(true)
	}
	if runtime.GOOS == "windows" && removing {
		if _, err := os.Stat(filepath.Join(folder(), "app")); err == nil {
			command := removalAfterExit(filepath.Join(folder(), "app"))
			c := exec.Command(command[0], command[1:]...)
			hideWindow(c)
			_ = c.Start()
		}
	}
	os.Exit(code)
}

func serve(port int) (string, error) {
	seed := make([]byte, 24)
	if _, err := rand.Read(seed); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(seed)
	page := strings.Replace(pageHTML, `"{{TOKEN}}"`, strconv.Quote(token), 1)

	reply := func(w http.ResponseWriter, status int, value any) {
		w.Header().Set("content-type", "application/json")
		w.Header().Set("cache-control", "no-store")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(value)
	}
	body := func(r *http.Request) map[string]any {
		input := map[string]any{}
		_ = json.NewDecoder(http.MaxBytesReader(nil, r.Body, 100_000)).Decode(&input)
		return input
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only this machine, by its own name: a page elsewhere that points a name at this machine is refused.
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		if host != "127.0.0.1" && host != "localhost" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/" {
			w.Header().Set("x-veytriq-connector", version)
			w.Header().Set("content-type", "text/html; charset=utf-8")
			w.Header().Set("cache-control", "no-store")
			w.Header().Set("content-security-policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'")
			_, _ = w.Write([]byte(page))
			return
		}
		if r.Header.Get("x-connector-token") != token {
			reply(w, http.StatusForbidden, map[string]any{"said": "Open this page again from the connector."})
			return
		}
		now := load()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/state":
			state.Lock()
			out := map[string]any{"version": version, "onWindows": runtime.GOOS == "windows", "set": nil, "running": state.on, "contact": state.contact, "said": state.said, "done": state.done, "keptIn": folder(), "filesPart": filesPartAvailable(), "autostart": autostartIsOn()}
			if state.problem != "" {
				out["problem"] = state.problem
			}
			if state.lastContact != "" {
				out["lastContact"] = state.lastContact
			}
			state.Unlock()
			if now != nil {
				var port any
				if now.Port != 0 {
					port = now.Port
				}
				out["set"] = map[string]any{"place": now.placeOf(), "path": now.Path, "label": now.Label, "veytriq": now.URL, "engine": now.Engine, "server": now.Server, "port": port, "database": now.Database, "user": now.User, "secure": now.Secure, "windows": now.Windows, "local": pointsAtThisMachine(now.URL)}
				if now.Place == "file" {
					mergeFile(r.Context(), out)
				}
			}
			out["recent"] = recent()
			reply(w, http.StatusOK, out)
		case r.Method == http.MethodPost && r.URL.Path == "/check":
			settings, wrong := typed(body(r), now)
			if wrong != "" {
				reply(w, http.StatusBadRequest, map[string]any{"ok": false, "said": wrong})
				return
			}
			reply(w, http.StatusOK, check(r.Context(), settings))
		case r.Method == http.MethodPost && r.URL.Path == "/connect":
			input := body(r)
			settings, wrong := typed(input, now)
			if wrong != "" {
				reply(w, http.StatusBadRequest, map[string]any{"ok": false, "said": wrong})
				return
			}
			checked := check(r.Context(), settings)
			if checked["ok"] != true {
				reply(w, http.StatusBadRequest, checked)
				return
			}
			if settings.Place == "file" {
				// The part has read the file once for the check; what it holds the place as is what is kept.
				if _, answer, err := filesPart.call(r.Context(), "POST", "/connect", fileBody(settings)); err != nil || answer["ok"] != true {
					said := "The file could not be read."
					if text, ok := answer["said"].(string); ok && text != "" {
						said = text
					}
					reply(w, http.StatusBadRequest, map[string]any{"ok": false, "said": said})
					return
				} else if found, ok := answer["found"]; ok {
					checked["found"] = found
				}
			}
			if err := save(settings); err != nil {
				reply(w, http.StatusInternalServerError, map[string]any{"ok": false, "said": "The details could not be kept on this machine. Check that this user may write to " + folder() + "."})
				return
			}
			note("Connected to Veytriq" + map[bool]string{true: " to read a file.", false: " to read a database."}[settings.Place == "file"])
			if settings.Place == "file" {
				state.Lock()
				state.on, state.problem = true, ""
				if state.stop != nil {
					state.stop()
					state.stop = nil
				}
				state.Unlock()
			} else {
				start(settings)
			}
			if wanted, ok := input["autostart"].(bool); ok {
				checked["autostart"] = setAutostart(wanted)
			}
			reply(w, http.StatusOK, checked)
		case r.Method == http.MethodPost && r.URL.Path == "/browse":
			if problem := filesPart.ensure(); problem != "" {
				reply(w, http.StatusOK, map[string]any{"ok": false, "said": problem})
				return
			}
			_, answer, err := filesPart.call(r.Context(), "POST", "/browse", map[string]any{})
			if err != nil {
				answer = map[string]any{"ok": false, "said": "The window for choosing a file could not be opened. Type where the file is instead."}
			}
			reply(w, http.StatusOK, answer)
		case r.Method == http.MethodGet && r.URL.Path == "/policy":
			// What this connector lets Veytriq read, as approved here, and anything wider that waits (spec 34.5).
			out := map[string]any{"approved": approvedPolicy(), "waiting": readPolicy(proposalFile())}
			if current := approvedPolicy(); current != nil {
				out["hash"] = policyHash(current)
			}
			reply(w, http.StatusOK, out)
		case r.Method == http.MethodGet && r.URL.Path == "/limits":
			reply(w, http.StatusOK, map[string]any{"limits": currentLimits(), "atOnce": currentLimits().atOnce()})
		case r.Method == http.MethodPost && r.URL.Path == "/limits":
			in := body(r)
			var l Limits
			if n, ok := in["atOnce"].(float64); ok {
				l.AtOnce = int(n)
			}
			l.QuietFrom, _ = in["quietFrom"].(string)
			l.QuietTo, _ = in["quietTo"].(string)
			if said := setLimits(l); said != "" {
				reply(w, http.StatusBadRequest, map[string]any{"ok": false, "said": said})
				return
			}
			// Reads at once take effect when the connector next starts reading.
			if now != nil && now.URL != "" && now.Key != "" && now.Place != "file" {
				start(*now)
			}
			reply(w, http.StatusOK, map[string]any{"ok": true, "said": "Kept. Veytriq cannot change these."})
		case r.Method == http.MethodGet && r.URL.Path == "/disclosure":
			loadPersonal()
			personalHeld.Lock()
			built, values := personalHeld.built, personalHeld.values
			personalHeld.Unlock()
			reply(w, http.StatusOK, map[string]any{"disclosure": currentDisclosure(), "index": map[string]any{"built": built, "values": values}})
		case r.Method == http.MethodPost && r.URL.Path == "/disclosure":
			d := disclosureFrom(body(r))
			if said := setDisclosure(d, approvedPolicy()); said != "" {
				reply(w, http.StatusBadRequest, map[string]any{"ok": false, "said": said})
				return
			}
			reply(w, http.StatusOK, map[string]any{"ok": true, "said": "Kept. Veytriq cannot change this."})
		case r.Method == http.MethodPost && r.URL.Path == "/disclosure/index":
			// The fingerprints of personal values, read here and kept here (disclosure.go).
			if now == nil || now.Place == "file" || now.URL == "" {
				reply(w, http.StatusBadRequest, map[string]any{"ok": false, "said": "Connect to your database first."})
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
			defer cancel()
			reader, err := open(ctx, *now)
			if err != nil {
				reply(w, http.StatusOK, map[string]any{"ok": false, "said": "Your database could not be reached: " + shortReason(err)})
				return
			}
			defer reader.Close()
			n, err := buildPersonal(ctx, reader, now.Engine, currentDisclosure(), approvedPolicy(), time.Now())
			if err != nil {
				reply(w, http.StatusOK, map[string]any{"ok": false, "said": err.Error()})
				return
			}
			reply(w, http.StatusOK, map[string]any{"ok": true, "values": n, "said": fmt.Sprintf("%d values are indexed on this computer. None of them is sent.", n)})
		case r.Method == http.MethodGet && r.URL.Path == "/link":
			// What the planning link may send from here (link.go): off unless the owner allows it on this computer.
			reply(w, http.StatusOK, map[string]any{"link": currentLinkPolicy()})
		case r.Method == http.MethodPost && r.URL.Path == "/link":
			in := body(r)
			var p LinkPolicy
			p.Totals, _ = in["totals"].(bool)
			p.Codes, _ = in["codes"].(bool)
			if said := setLinkPolicy(p); said != "" {
				reply(w, http.StatusBadRequest, map[string]any{"ok": false, "said": said})
				return
			}
			reply(w, http.StatusOK, map[string]any{"ok": true, "said": "Kept. Veytriq cannot change this."})
		case r.Method == http.MethodPost && r.URL.Path == "/screen":
			// For what runs beside the door (spec 34.5): whether a text holds a personal value. The values are not said.
			text, _ := body(r)["text"].(string)
			found := screen(text)
			reply(w, http.StatusOK, map[string]any{"ok": found == 0, "holds": found})
		case r.Method == http.MethodGet && r.URL.Path == "/grants":
			// The script for a login that can only read what was approved here (spec 34.5): the database's own floor.
			engine := r.URL.Query().Get("engine")
			if engine == "" && now != nil {
				engine = now.Engine
			}
			login := r.URL.Query().Get("login")
			if login == "" {
				login = "veytriq_reader"
			}
			script, err := grantsScript(engine, approvedPolicy(), login)
			if err != nil {
				reply(w, http.StatusOK, map[string]any{"ok": false, "said": "The script cannot be written: " + err.Error() + "."})
				return
			}
			reply(w, http.StatusOK, map[string]any{"ok": true, "script": script})
		case r.Method == http.MethodPost && r.URL.Path == "/policy/approve":
			by, _ := body(r)["by"].(string)
			by = strings.TrimSpace(by)
			if by == "" || len(by) > 120 {
				reply(w, http.StatusBadRequest, map[string]any{"ok": false, "said": "Type your name, so the record says who approved it."})
				return
			}
			if _, ok := approveProposal(by, time.Now()); !ok {
				reply(w, http.StatusBadRequest, map[string]any{"ok": false, "said": "Nothing is waiting for approval."})
				return
			}
			reply(w, http.StatusOK, map[string]any{"ok": true, "said": "Approved. The connector reads only what this allows."})
		case r.Method == http.MethodPost && r.URL.Path == "/disconnect":
			disconnect(r.Context(), now)
			reply(w, http.StatusOK, map[string]any{"ok": true})
		case r.Method == http.MethodPost && r.URL.Path == "/autostart":
			wanted, _ := body(r)["on"].(bool)
			reply(w, http.StatusOK, map[string]any{"ok": true, "autostart": setAutostart(wanted)})
		case r.Method == http.MethodGet && r.URL.Path == "/events":
			reply(w, http.StatusOK, map[string]any{"text": eventsText(200), "file": eventsFile()})
		case r.Method == http.MethodPost && r.URL.Path == "/quit":
			note("Turned off from its page.")
			reply(w, http.StatusOK, map[string]any{"ok": true})
			go func() { time.Sleep(300 * time.Millisecond); shutDown(0) }()
		case r.Method == http.MethodPost && r.URL.Path == "/remove":
			said := removeEverything(r.Context(), now)
			reply(w, http.StatusOK, map[string]any{"ok": true, "said": said})
			go func() { time.Sleep(500 * time.Millisecond); shutDown(0) }()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	// Inside a container (a private install's Compose file) the page listens on the container's private address,
	// published on the server's own loopback only; it still answers only requests addressed to 127.0.0.1 or localhost.
	if listen := os.Getenv("VEYTRIQ_PAGE_LISTEN"); listen != "" {
		host, _, err := net.SplitHostPort(listen)
		if err != nil || !privateHost(host) {
			return "", fmt.Errorf("%s is not an address of this machine or its private network", listen)
		}
		listener, err := net.Listen("tcp", listen)
		if err != nil {
			return "", err
		}
		go func() { _ = http.Serve(listener, handler) }()
		return "http://127.0.0.1:" + strconv.Itoa(port) + "/", nil
	}
	listener, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		// The usual port is taken: any free one will do, since the page is opened for the person.
		listener, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return "", err
		}
	}
	go func() { _ = http.Serve(listener, handler) }()
	return "http://127.0.0.1:" + strconv.Itoa(listener.Addr().(*net.TCPAddr).Port) + "/", nil
}

func openBrowser(address string) {
	switch runtime.GOOS {
	case "windows":
		_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", address).Start()
	case "darwin":
		_ = exec.Command("open", address).Start()
	default:
		_ = exec.Command("xdg-open", address).Start()
	}
}

// alreadyRunning says whether this connector is already open on its usual page on this machine (for example started by
// itself at sign-in), so that opening it again shows that one instead of starting a second.
func alreadyRunning(port int) (string, bool) {
	client := http.Client{Timeout: 1500 * time.Millisecond}
	address := "http://127.0.0.1:" + strconv.Itoa(port) + "/"
	response, err := client.Get(address)
	if err != nil {
		return "", false
	}
	defer response.Body.Close()
	return address, response.Header.Get("x-veytriq-connector") != ""
}

func main() {
	noOpen := false
	for _, word := range os.Args[1:] {
		switch word {
		case "no-open", "--no-open", "background", "--background":
			// Started by itself at sign-in: no page is opened in front of the person.
			noOpen = true
		case "version", "--version":
			fmt.Println("Veytriq connector", version)
			return
		}
	}
	if address, yes := alreadyRunning(47600); yes {
		if !noOpen {
			openBrowser(address)
		}
		return
	}
	note("Started, version " + version + ".")
	if saved := load(); saved != nil {
		start(*saved)
	}
	// The way out for a private install, where it is asked for (egress.go).
	startEgress()
	startLink()
	address, err := serve(47600)
	if err != nil {
		fmt.Println("The connector could not open its page on this machine:", err)
		os.Exit(1)
	}
	fmt.Println("Veytriq connector", version)
	fmt.Println("Its page is open on this machine at", address)
	fmt.Println("It keeps running without this window. Turn it off from its page.")
	if !noOpen {
		openBrowser(address)
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
	shutDown(0)
}
