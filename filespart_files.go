//go:build files

package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Reading a file (Access, Excel, .csv, FoxPro) is a second part inside this same download. The databases are read by
// this program itself. A file is read by a part that is written in another language and that holds the readers for
// those files: it is packed into this program (payload/files.zip), unpacked into the connector's own folder the first
// time it is needed, and run from there by this program, hidden, on this machine. The person sees one connector and
// one page: this program passes on what the page asks and what the part answers. The part listens only on this
// machine's own address, answers only to a token this program made, and stops when this program stops.
//
// The part needs Node. When the build had a runtime to put inside (payload/node.bin) nothing else is needed;
// otherwise Node is looked for on this machine and the page says plainly what to do when it is not there.

//go:embed payload
var payload embed.FS

func payloadFile(name string) []byte {
	raw, err := payload.ReadFile("payload/" + name)
	if err != nil {
		return nil
	}
	return raw
}

// filesPartAvailable says whether this build holds the part that reads files.
func filesPartAvailable() bool { return len(payloadFile("files.zip")) > 0 }

// unpackFilesPart puts the part where it runs from, once for each version of it, and says where.
func unpackFilesPart() (dir string, err error) {
	archive := payloadFile("files.zip")
	if len(archive) == 0 {
		return "", errors.New("This build of the connector does not hold the part that reads files.")
	}
	sum := sha256.Sum256(archive)
	dir = filepath.Join(folder(), "files-"+hex.EncodeToString(sum[:])[:10])
	mark := filepath.Join(dir, ".complete")
	if _, err := os.Stat(mark); err == nil {
		return dir, nil
	}
	// Older versions of the part are not needed again.
	if entries, err := os.ReadDir(folder()); err == nil {
		for _, entry := range entries {
			if entry.IsDir() && strings.HasPrefix(entry.Name(), "files-") && filepath.Join(folder(), entry.Name()) != dir {
				_ = os.RemoveAll(filepath.Join(folder(), entry.Name()))
			}
		}
	}
	_ = os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return "", err
	}
	for _, entry := range reader.File {
		name := filepath.Base(entry.Name) // flat: nothing in the archive can name a place outside the folder
		if entry.FileInfo().IsDir() || name == "." || name == "" {
			continue
		}
		in, err := entry.Open()
		if err != nil {
			return "", err
		}
		out, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			in.Close()
			return "", err
		}
		_, err = io.Copy(out, in)
		in.Close()
		if closed := out.Close(); err == nil {
			err = closed
		}
		if err != nil {
			return "", err
		}
	}
	if node := payloadFile("node.bin"); len(node) > 0 {
		name := "node"
		if runtime.GOOS == "windows" {
			name = "node.exe"
		}
		if err := os.WriteFile(filepath.Join(dir, name), node, 0o700); err != nil {
			return "", err
		}
	}
	return dir, os.WriteFile(mark, []byte("ok"), 0o600)
}

var nodeVersion = regexp.MustCompile(`^v(\d+)\.`)

// nodeIsNewEnough says whether the answer to "node -v" is version 20 or later.
func nodeIsNewEnough(said string) bool {
	found := nodeVersion.FindStringSubmatch(strings.TrimSpace(said))
	if found == nil {
		return false
	}
	major, _ := strconv.Atoi(found[1])
	return major >= 20
}

// nodeCandidates are the places looked in after the one inside this program, in order. A program opened by double
// clicking does not get the search path a terminal has, so the usual places are named.
func nodeCandidates(goos string, getenv func(string) string) []string {
	switch goos {
	case "windows":
		out := []string{}
		for _, base := range []string{getenv("ProgramFiles"), getenv("ProgramFiles(x86)"), filepath.Join(getenv("LOCALAPPDATA"), "Programs")} {
			if base != "" {
				out = append(out, filepath.Join(base, "nodejs", "node.exe"))
			}
		}
		return out
	case "darwin":
		return []string{"/usr/local/bin/node", "/opt/homebrew/bin/node", "/usr/bin/node"}
	default:
		return []string{"/usr/local/bin/node", "/usr/bin/node", "/opt/node/bin/node"}
	}
}

// findNode gives the program that runs the part, or says why there is none.
func findNode(inside string) (string, string) {
	tried := []string{}
	if inside != "" {
		tried = append(tried, inside)
	}
	if found, err := exec.LookPath("node"); err == nil {
		tried = append(tried, found)
	}
	tried = append(tried, nodeCandidates(runtime.GOOS, os.Getenv)...)
	older := false
	for _, candidate := range tried {
		if _, err := os.Stat(candidate); err != nil {
			continue
		}
		command := exec.Command(candidate, "-v")
		hideWindow(command)
		out, err := command.Output()
		if err != nil {
			continue
		}
		if nodeIsNewEnough(string(out)) {
			return candidate, ""
		}
		older = true
	}
	if older {
		return "", "Reading an Access, Excel or FoxPro file needs Node.js, version 20 or newer, and an older one is installed on this computer. Install the current one free from nodejs.org, then press the button again."
	}
	return "", "Reading an Access, Excel or FoxPro file needs a free helper on this computer: Node.js, version 20 or newer. Install it from nodejs.org (the version marked LTS), then press the button again. Reading a database needs nothing extra."
}

// The part, as it runs.
type worker struct {
	sync.Mutex
	cmd     *exec.Cmd
	pipe    io.WriteCloser
	port    int
	token   string
	exited  chan struct{}
	problem string
}

var filesPart = &worker{}

func (w *worker) alive() bool {
	if w.cmd == nil {
		return false
	}
	select {
	case <-w.exited:
		return false
	default:
		return true
	}
}

// ensure starts the part when it is not running. The answer is a sentence a person can act on when it cannot.
func (w *worker) ensure() string {
	w.Lock()
	defer w.Unlock()
	if w.alive() {
		return ""
	}
	dir, err := unpackFilesPart()
	if err != nil {
		w.problem = "The part that reads files could not be set up on this computer: " + firstLine(err.Error())
		note("The part that reads files could not be unpacked.")
		return w.problem
	}
	inside := filepath.Join(dir, "node")
	if runtime.GOOS == "windows" {
		inside += ".exe"
	}
	node, problem := findNode(inside)
	if node == "" {
		w.problem = problem
		note("Node.js, which reading files needs, was not found on this computer.")
		return problem
	}
	seed := make([]byte, 24)
	_, _ = rand.Read(seed)
	w.token = base64.RawURLEncoding.EncodeToString(seed)
	command := exec.Command(node, filepath.Join(dir, "veytriq-files.mjs"), "worker")
	command.Dir = dir
	// Its own copy of the settings it needs, and nothing of ours: no key and no database login.
	command.Env = append(os.Environ(), "VEYTRIQ_WORKER_TOKEN="+w.token, "VEYTRIQ_CONNECTOR_HOME="+folder())
	hideWindow(command)
	stdout, err := command.StdoutPipe()
	if err != nil {
		w.problem = "The part that reads files could not be started."
		return w.problem
	}
	pipe, err := command.StdinPipe()
	if err != nil {
		w.problem = "The part that reads files could not be started."
		return w.problem
	}
	if err := command.Start(); err != nil {
		w.problem = "The part that reads files could not be started on this computer."
		note("The part that reads files could not be started.")
		return w.problem
	}
	exited := make(chan struct{})
	go func() { _ = command.Wait(); close(exited) }()
	ready := make(chan int, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			if rest, ok := strings.CutPrefix(scanner.Text(), "VEYTRIQ_WORKER "); ok {
				if port, err := strconv.Atoi(strings.TrimSpace(rest)); err == nil {
					ready <- port
				}
			}
		}
	}()
	select {
	case port := <-ready:
		w.cmd, w.pipe, w.port, w.exited, w.problem = command, pipe, port, exited, ""
		note("The part that reads files started.")
		go func() {
			<-exited
			note("The part that reads files stopped.")
		}()
		return ""
	case <-exited:
		w.problem = "The part that reads files stopped as it started. Node.js may be too old: it needs version 20 or newer."
	case <-time.After(60 * time.Second):
		_ = command.Process.Kill()
		w.problem = "The part that reads files did not start within a minute."
	}
	note("The part that reads files did not start.")
	return w.problem
}

func firstLine(text string) string { return strings.SplitN(strings.TrimSpace(text), "\n", 2)[0] }

// stop ends the part, which also ends anything it was reading.
func (w *worker) stop() {
	w.Lock()
	defer w.Unlock()
	if w.cmd == nil {
		return
	}
	_ = w.pipe.Close() // it stops by itself when this goes
	select {
	case <-w.exited:
	case <-time.After(3 * time.Second):
		_ = w.cmd.Process.Kill()
	}
	w.cmd = nil
}

// call passes one request to the part and gives its answer. It waits as long as the part takes: reading a large file
// takes minutes, and its progress is asked for meanwhile by other calls.
func (w *worker) call(ctx context.Context, method, path string, body map[string]any) (int, map[string]any, error) {
	w.Lock()
	port, token, ok := w.port, w.token, w.alive()
	w.Unlock()
	if !ok {
		return 0, nil, errors.New("The part that reads files is not running.")
	}
	var reader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	}
	request, err := http.NewRequestWithContext(ctx, method, "http://127.0.0.1:"+strconv.Itoa(port)+path, reader)
	if err != nil {
		return 0, nil, err
	}
	request.Header.Set("x-connector-token", token)
	request.Header.Set("content-type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	out := map[string]any{}
	_ = json.NewDecoder(io.LimitReader(response.Body, 8<<20)).Decode(&out)
	return response.StatusCode, out, nil
}

// fileBody is what the part is told about a file: where Veytriq is, the key, and where the file is. The key goes to
// a program on this same machine, over its own address, and nowhere else.
func fileBody(s Settings) map[string]any {
	return map[string]any{"place": "file", "path": s.Path, "url": s.URL, "key": s.Key, "label": s.Label}
}

// startFile makes the part read the saved file and call Veytriq. It runs at start-up and after connecting.
func startFile(s Settings) {
	if problem := filesPart.ensure(); problem != "" {
		state.Lock()
		state.said, state.problem = problem, problem
		state.Unlock()
		return
	}
	state.Lock()
	state.problem = ""
	state.Unlock()
	status, answer, err := filesPart.call(context.Background(), "POST", "/connect", fileBody(s))
	if err != nil || status != 200 {
		said := "The file could not be read."
		if text, ok := answer["said"].(string); ok && text != "" {
			said = text
		}
		state.Lock()
		state.said, state.problem = said, said
		state.Unlock()
		note("The saved file could not be read when the connector started.")
		return
	}
	note("Reading the saved file again.")
}

// mergeFile adds what the part says of the file to what the page is shown.
func mergeFile(ctx context.Context, out map[string]any) {
	if !filesPart.alive() {
		return
	}
	status, answer, err := filesPart.call(ctx, "GET", "/state", nil)
	if err != nil || status != 200 {
		return
	}
	for _, key := range []string{"running", "contact", "lastContact", "said", "done", "file", "reading"} {
		if value, ok := answer[key]; ok {
			out[key] = value
		}
	}
}
