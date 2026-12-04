package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The planning link (spec 34.2 and 34.5). A private install asks Veytriq's cloud to plan a question, write an
// answer's words, suggest questions, build a document from a description, or send what it understood of a company (the understanding pack, signed by
// Veytriq and checked by the install before its administrator approves it). Those messages leave through here and nowhere else, as plain text this door
// can check, never through the tunnel (egress.go), which cannot see inside:
//
//   - Each message kind has a contract: a fixed shape, every field tagged with its class (34.4). A message that does
//     not fit its contract exactly is refused.
//   - Code lists (C4) leave only where the owner allowed them here; otherwise they are taken out before sending.
//   - Unless the owner allowed totals to go to the AI here, every answer must be blind (34.6): the runtime must say
//     so, and no figure may be in what is sent beyond the small whole numbers of a question's own words.
//   - Every text is screened against the index of personal values kept here (disclosure.go). A message holding one
//     is refused, whatever it is.
//   - It goes to Veytriq's pinned address only, over HTTPS, under this door's own key: the install's identity. The
//     runtime holds no key. Every call says the link's protocol version.
//
// Everything sent and everything refused is recorded, with the hash of what was sent. It runs only where asked, with
// VEYTRIQ_LINK_LISTEN, on this machine or its private network.

const linkProtocol = 1

type linkMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// C0 structure, except: lessons and messages are C7 (free text); the code lists inside the system are C4.
type planContext struct {
	Blind    bool     `json:"blind"`
	Today    string   `json:"today"`
	BillWord *string  `json:"billWord,omitempty"`
	System   []any    `json:"system"`
	RunsBy   []any    `json:"runsBy"`
	Recorded any      `json:"recorded"`
	Lessons  []string `json:"lessons"`
}

type planAsked struct {
	TenantID string        `json:"tenantId"`
	Context  planContext   `json:"context"`
	Messages []linkMessage `json:"messages"`
}

type writeContext struct {
	Blind    bool   `json:"blind"`
	Today    string `json:"today"`
	Language string `json:"language"`
	Asked    string `json:"asked"`
}

type writeAsked struct {
	TenantID string        `json:"tenantId"`
	Context  writeContext  `json:"context"`
	Messages []linkMessage `json:"messages"`
}

type suggestContext struct {
	Locale   string `json:"locale"`
	Admin    bool   `json:"admin"`
	Lists    any    `json:"lists"`
	Recorded any    `json:"recorded"`
}

// What was understood of a company is asked for by the company's id alone: nothing of theirs goes with it.
type understandingAsked struct {
	TenantID string `json:"tenantId"`
}

type suggestAsked struct {
	TenantID string         `json:"tenantId"`
	Context  suggestContext `json:"context"`
}

// A document to build from a person's description (34.6: the builder is given names and kinds, never an entry).
// The catalog and the draft so far are C0 structure, except the entries of the company's shared lists, which are
// code lists (C4); the description and the conversation are C7, written by the administrator building it, and
// screened like every text. A paper form is never sent: in a private install the file stays here.
type documentAsked struct {
	TenantID      string        `json:"tenantId"`
	Catalog       any           `json:"catalog"`
	History       []linkMessage `json:"history"`
	Previous      any           `json:"previous,omitempty"`
	Message       string        `json:"message"`
	Effort        string        `json:"effort,omitempty"`
	SignedOutside string        `json:"signedOutside,omitempty"`
}

var effortShape = regexp.MustCompile(`^(low|medium|high)$`)

// withoutListEntries takes the entries out of the shared lists a catalog names (C4), keeping each list's name.
func withoutListEntries(catalog any) (any, int) {
	m, ok := catalog.(map[string]any)
	if !ok {
		return catalog, 0
	}
	lists, ok := m["sharedLists"].([]any)
	if !ok {
		return catalog, 0
	}
	taken := 0
	for _, each := range lists {
		if list, ok := each.(map[string]any); ok {
			if entries, ok := list["entries"].([]any); ok && len(entries) > 0 {
				list["entries"] = []any{}
				taken++
			}
		}
	}
	return m, taken
}

// The keys under which a description of their system holds stored codes and what they mean (C4).
var codeKeys = map[string]bool{"statusValues": true, "statesMean": true, "namedInTheirSystem": true, "codesSeemToMean": true}

var (
	uuidShape  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	dayShape   = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	langShape  = regexp.MustCompile(`^[a-zA-Z]{2,3}([-_][a-zA-Z0-9]{2,8})?$`)
	slotShape  = regexp.MustCompile(`\{v\d+\}`)
	figureRun  = regexp.MustCompile(`\d+(?:[.,]\d+)*`)
	smallWords = 100 // "the top 5", "over 90 days": the person's own words for the shape of the answer (answer-blind.ts)
)

// strict decodes exactly one value of the contract's shape: an unknown field, a wrong kind or anything after it is
// a message that does not fit.
func strict(raw []byte, into any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(into); err != nil {
		return err
	}
	if d.More() {
		return fmt.Errorf("more than one message")
	}
	return nil
}

// withoutCodes takes the code lists out of a description, and says how many it took.
func withoutCodes(node any) (any, int) {
	switch v := node.(type) {
	case map[string]any:
		out, taken := map[string]any{}, 0
		for key, each := range v {
			if codeKeys[key] {
				taken++
				continue
			}
			kept, n := withoutCodes(each)
			out[key], taken = kept, taken+n
		}
		return out, taken
	case []any:
		out, taken := make([]any, len(v)), 0
		for i, each := range v {
			kept, n := withoutCodes(each)
			out[i], taken = kept, taken+n
		}
		return out, taken
	}
	return node, 0
}

// strings of every text in a value, for screening.
func textsOf(node any, into *[]string) {
	switch v := node.(type) {
	case string:
		*into = append(*into, v)
	case map[string]any:
		for key, each := range v {
			*into = append(*into, key)
			textsOf(each, into)
		}
	case []any:
		for _, each := range v {
			textsOf(each, into)
		}
	}
}

// blindFigure finds a figure in blind text that is not allowed out: anything but a placeholder, today, and a small
// whole number. It returns the first such figure, or "".
func blindFigure(text, today string) string {
	text = slotShape.ReplaceAllString(text, " ")
	text = strings.ReplaceAll(text, today, " ")
	for _, run := range figureRun.FindAllString(text, -1) {
		n, err := strconv.Atoi(run)
		if err != nil || n > smallWords {
			return run
		}
	}
	return ""
}

// LinkPolicy is what the owner allows the planning link here. Both are off unless set on this computer.
type LinkPolicy struct {
	// Totals may go to the AI for an answer's words (the "approved totals" depth). Off: every answer is blind.
	Totals bool `json:"totals,omitempty"`
	// The codes their system keeps, and what they mean, may go with the description of their system (C4).
	Codes bool `json:"codes,omitempty"`
}

// checkLink checks one message against its contract and what may leave. It returns what may be sent, how many code
// lists were taken out, and a refusal in words ("" when it may go).
func checkLink(kind string, raw []byte, allow LinkPolicy, screenText func(string) int) ([]byte, int, string) {
	var texts []string
	var out any
	taken := 0
	blind, today := true, ""
	var messages []linkMessage
	switch kind {
	case "plan":
		var m planAsked
		if err := strict(raw, &m); err != nil {
			return nil, 0, "Refused here: the message does not fit what a question to plan may hold"
		}
		if !uuidShape.MatchString(m.TenantID) || !dayShape.MatchString(m.Context.Today) || len(m.Messages) == 0 {
			return nil, 0, "Refused here: the message does not fit what a question to plan may hold"
		}
		if !allow.Codes {
			system, n := withoutCodes(m.Context.System)
			m.Context.System, taken = system.([]any), n
			runsBy, k := withoutCodes(m.Context.RunsBy)
			m.Context.RunsBy, taken = runsBy.([]any), taken+k
		}
		textsOf(m.Context.System, &texts)
		textsOf(m.Context.RunsBy, &texts)
		textsOf(m.Context.Recorded, &texts)
		texts = append(texts, m.Context.Lessons...)
		if m.Context.BillWord != nil {
			texts = append(texts, *m.Context.BillWord)
		}
		blind, today, messages, out = m.Context.Blind, m.Context.Today, m.Messages, m
	case "write":
		var m writeAsked
		if err := strict(raw, &m); err != nil {
			return nil, 0, "Refused here: the message does not fit what an answer to write may hold"
		}
		if !uuidShape.MatchString(m.TenantID) || !dayShape.MatchString(m.Context.Today) || !langShape.MatchString(m.Context.Language) || !langShape.MatchString(m.Context.Asked) || len(m.Messages) == 0 {
			return nil, 0, "Refused here: the message does not fit what an answer to write may hold"
		}
		blind, today, messages, out = m.Context.Blind, m.Context.Today, m.Messages, m
	case "suggest":
		var m suggestAsked
		if err := strict(raw, &m); err != nil {
			return nil, 0, "Refused here: the message does not fit what a request for questions may hold"
		}
		if !uuidShape.MatchString(m.TenantID) || !langShape.MatchString(m.Context.Locale) {
			return nil, 0, "Refused here: the message does not fit what a request for questions may hold"
		}
		if !allow.Codes {
			lists, n := withoutCodes(m.Context.Lists)
			m.Context.Lists, taken = lists, n
		}
		textsOf(m.Context.Lists, &texts)
		textsOf(m.Context.Recorded, &texts)
		// Names and kinds only: nothing of any entry is asked for, so there is nothing for blindness to hide.
		out = m
	case "document":
		var m documentAsked
		if err := strict(raw, &m); err != nil {
			return nil, 0, "Refused here: the message does not fit what a document to build may hold"
		}
		if _, isMap := m.Catalog.(map[string]any); !uuidShape.MatchString(m.TenantID) || !isMap || strings.TrimSpace(m.Message) == "" || (m.Effort != "" && !effortShape.MatchString(m.Effort)) {
			return nil, 0, "Refused here: the message does not fit what a document to build may hold"
		}
		for _, each := range m.History {
			if each.Role != "user" && each.Role != "assistant" {
				return nil, 0, "Refused here: the message does not fit its contract"
			}
			texts = append(texts, each.Content)
		}
		if !allow.Codes {
			m.Catalog, taken = withoutListEntries(m.Catalog)
		}
		textsOf(m.Catalog, &texts)
		textsOf(m.Previous, &texts)
		texts = append(texts, m.Message, m.SignedOutside)
		// What a form asks is written by the person building it, not read from any entry: there is nothing for
		// blindness to hide, and the figures in it ("up to 500 words") are the form's own.
		out = m
	case "understanding":
		var m understandingAsked
		if err := strict(raw, &m); err != nil || !uuidShape.MatchString(m.TenantID) {
			return nil, 0, "Refused here: the message does not fit what a request for what was understood may hold"
		}
		out = m
	default:
		return nil, 0, "Refused here: there is no such message"
	}
	for _, each := range messages {
		if each.Role != "user" && each.Role != "assistant" {
			return nil, 0, "Refused here: the message does not fit its contract"
		}
		texts = append(texts, each.Content)
		if !allow.Totals {
			if !blind {
				return nil, 0, "Refused here: figures may not go to the AI from this computer, and the answer was not blind"
			}
			if figure := blindFigure(each.Content, today); figure != "" {
				return nil, 0, "Refused here: a blind message held a figure"
			}
		}
	}
	for _, text := range texts {
		if screenText(text) > 0 {
			return nil, 0, "Refused here: the message holds a value of a detail marked personal"
		}
	}
	sent, _ := json.Marshal(out)
	return sent, taken, ""
}

func linkPolicyFile() string { return filepath.Join(folder(), "link.json") }

func currentLinkPolicy() LinkPolicy {
	var p LinkPolicy
	if raw, err := os.ReadFile(linkPolicyFile()); err == nil {
		_ = json.Unmarshal(raw, &p)
	}
	return p
}

func setLinkPolicy(p LinkPolicy) string {
	raw, _ := json.MarshalIndent(p, "", "  ")
	if err := os.MkdirAll(folder(), 0o700); err != nil {
		return "This could not be kept on this computer."
	}
	if err := os.WriteFile(linkPolicyFile(), raw, 0o600); err != nil {
		return "This could not be kept on this computer."
	}
	return ""
}

func hashOf(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// linkHandler relays checked messages to Veytriq. `veytriq` gives the pinned address and this door's key.
func linkHandler(veytriq func() (string, string), allow func() LinkPolicy, screenText func(string) int, record func(SentEntry), client *http.Client) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		began := time.Now()
		kind := strings.TrimPrefix(r.URL.Path, "/link/")
		entry := SentEntry{At: began.UTC().Format("2006-01-02T15:04:05.000Z"), Name: "Veytriq planning: " + kind}
		answer := func(code int, outcome string, body []byte) {
			entry.Outcome = outcome
			entry.Ms = time.Since(began).Milliseconds()
			record(entry)
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(code)
			if body == nil {
				body, _ = json.Marshal(map[string]any{"code": "ai_disabled", "title": outcome, "detail": outcome})
			}
			_, _ = w.Write(body)
		}
		if r.Method != http.MethodPost || !strings.HasPrefix(r.URL.Path, "/link/") {
			answer(http.StatusNotFound, "Refused here: there is no such message", nil)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			answer(http.StatusBadRequest, "Refused here: the message could not be read", nil)
			return
		}
		sent, taken, refusal := checkLink(kind, raw, allow(), screenText)
		if refusal != "" {
			answer(http.StatusForbidden, refusal, nil)
			return
		}
		address, key := veytriq()
		if address == "" || key == "" || !addressAllowed(address) {
			answer(http.StatusServiceUnavailable, "This door is not connected to Veytriq, so new questions wait", nil)
			return
		}
		entry.To = address
		entry.Hash = hashOf(sent)
		entry.CodesTaken = taken
		request, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, strings.TrimRight(address, "/")+"/v1/link/"+kind, bytes.NewReader(sent))
		request.Header.Set("authorization", "Bearer "+key)
		request.Header.Set("content-type", "application/json")
		request.Header.Set("x-veytriq-protocol", strconv.Itoa(linkProtocol))
		response, err := client.Do(request)
		if err != nil {
			answer(http.StatusBadGateway, "Veytriq could not be reached, so new questions wait", nil)
			return
		}
		defer response.Body.Close()
		back, _ := io.ReadAll(io.LimitReader(response.Body, 4<<20))
		entry.BytesOut, entry.BytesIn = int64(len(sent)), int64(len(back))
		outcome := "sent"
		if response.StatusCode >= 300 {
			outcome = "sent; Veytriq answered " + strconv.Itoa(response.StatusCode)
		}
		answer(response.StatusCode, outcome, back)
	})
}

// startLink runs the planning link where VEYTRIQ_LINK_LISTEN asks for it, on this machine or its private network.
func startLink() {
	listen := os.Getenv("VEYTRIQ_LINK_LISTEN")
	if listen == "" {
		return
	}
	host, _, err := net.SplitHostPort(listen)
	if err != nil || !(host == "localhost" || privateHost(host)) {
		note(fmt.Sprintf("The planning link was not opened: %s is not an address of this machine or its private network.", listen))
		return
	}
	handler := linkHandler(
		cloudTarget,
		currentLinkPolicy,
		screen,
		recordSent,
		&http.Client{Timeout: 120 * time.Second},
	)
	go func() {
		note("The planning link is open on " + listen + ": questions go to Veytriq checked here, and nothing else.")
		if err := http.ListenAndServe(listen, handler); err != nil {
			note("The planning link stopped: " + shortReason(err))
		}
	}()
}
