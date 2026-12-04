package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

const tenant = "0b6f7f3e-1a2b-4c3d-8e9f-0a1b2c3d4e5f"

func noPersonal(string) int { return 0 }

func plan(blind bool, question string, extra string) string {
	return `{"tenantId":"` + tenant + `","context":{"blind":` + map[bool]string{true: "true", false: "false"}[blind] + `,"today":"2026-12-04","system":[{"entity":"invoice","fields":[{"name":"status","statesMean":{"V":"void"},"statusValues":["V","P"]}]}],"runsBy":[],"recorded":[],"lessons":[]` + extra + `},"messages":[{"role":"user","content":` + mustJSON(question) + `}]}`
}

func mustJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func TestLinkHoldsMessagesToTheirContract(t *testing.T) {
	for name, raw := range map[string]string{
		"unknown field":        strings.Replace(plan(true, "How much was invoiced?", ""), `"lessons":[]`, `"lessons":[],"rows":[[1,2]]`, 1),
		"another company form": strings.Replace(plan(true, "How much?", ""), tenant, "acme", 1),
		"not a day":            strings.Replace(plan(true, "How much?", ""), "2026-12-04", "today", 1),
		"no question":          `{"tenantId":"` + tenant + `","context":{"blind":true,"today":"2026-12-04","system":[],"runsBy":[],"recorded":[],"lessons":[]},"messages":[]}`,
		"two messages":         plan(true, "a", "") + plan(true, "b", ""),
		"a role of its own":    strings.Replace(plan(true, "How much?", ""), `"role":"user"`, `"role":"system"`, 1),
	} {
		if _, _, refusal := checkLink("plan", []byte(raw), LinkPolicy{}, noPersonal); refusal == "" {
			t.Errorf("%s: let through", name)
		}
	}
	if _, _, refusal := checkLink("understanding", []byte(`{"tenantId":"`+tenant+`"}`), LinkPolicy{}, noPersonal); refusal != "" {
		t.Errorf("a request for what was understood was refused: %s", refusal)
	}
	if _, _, refusal := checkLink("understanding", []byte(`{"tenantId":"`+tenant+`","system":[]}`), LinkPolicy{}, noPersonal); refusal == "" {
		t.Error("a request for what was understood carried more than the company's id")
	}
	if _, _, refusal := checkLink("delete", []byte(`{}`), LinkPolicy{Totals: true, Codes: true}, noPersonal); refusal == "" {
		t.Error("a kind of message that does not exist was let through")
	}
}

func TestLinkTakesOutCodeListsUnlessAllowed(t *testing.T) {
	sent, taken, refusal := checkLink("plan", []byte(plan(true, "How much was invoiced?", "")), LinkPolicy{}, noPersonal)
	if refusal != "" || taken != 2 || strings.Contains(string(sent), "statesMean") || strings.Contains(string(sent), `"V"`) {
		t.Fatalf("codes not taken out: %s %d %q", sent, taken, refusal)
	}
	sent, taken, _ = checkLink("plan", []byte(plan(true, "How much was invoiced?", "")), LinkPolicy{Codes: true}, noPersonal)
	if taken != 0 || !strings.Contains(string(sent), "statesMean") {
		t.Fatalf("codes the owner allowed were taken out: %s", sent)
	}
}

func TestLinkKeepsAnswersBlindUnlessTotalsAreAllowed(t *testing.T) {
	if _, _, refusal := checkLink("plan", []byte(plan(false, "How much was invoiced?", "")), LinkPolicy{}, noPersonal); refusal == "" {
		t.Error("a question that was not blind was let through")
	}
	if _, _, refusal := checkLink("plan", []byte(plan(true, "Revenue for {v1}, the top 5, since 2026-12-04?", "")), LinkPolicy{}, noPersonal); refusal != "" {
		t.Errorf("a blind question was refused: %s", refusal)
	}
	for _, leak := range []string{"Revenue above 12500?", "Invoices in 2022?", "Total of 3.5 million"} {
		if _, _, refusal := checkLink("plan", []byte(plan(true, leak, "")), LinkPolicy{}, noPersonal); refusal == "" {
			t.Errorf("a figure left in a blind message: %q", leak)
		}
	}
	write := `{"tenantId":"` + tenant + `","context":{"blind":false,"today":"2026-12-04","language":"en","asked":"en"},"messages":[{"role":"user","content":"The results: [{\"total\":48211.5}]"}]}`
	if _, _, refusal := checkLink("write", []byte(write), LinkPolicy{}, noPersonal); refusal == "" {
		t.Error("totals went to the AI without the owner allowing it")
	}
	if _, _, refusal := checkLink("write", []byte(write), LinkPolicy{Totals: true}, noPersonal); refusal != "" {
		t.Errorf("totals the owner allowed were refused: %s", refusal)
	}
}

func TestLinkScreensEveryTextForPersonalValues(t *testing.T) {
	personal := func(text string) int {
		if strings.Contains(strings.ToLower(text), "ada lovelace") {
			return 1
		}
		return 0
	}
	for name, raw := range map[string]string{
		"question": plan(true, "What did Ada Lovelace buy?", ""),
		"lesson":   strings.Replace(plan(true, "How much?", ""), `"lessons":[]`, `"lessons":["Ada Lovelace is our best customer"]`, 1),
		"bill":     plan(true, "How much?", `,"billWord":"ada lovelace"`),
	} {
		if _, _, refusal := checkLink("plan", []byte(raw), LinkPolicy{Totals: true, Codes: true}, personal); !strings.Contains(refusal, "personal") {
			t.Errorf("%s: a personal value was let through (%q)", name, refusal)
		}
	}
}

func TestLinkSendsOnlyToVeytriqUnderTheDoorsKey(t *testing.T) {
	var got *http.Request
	var body string
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		_, _ = w.Write([]byte(`{"object":{"queries":[]},"result":{"text":"{}","model":"m","stopReason":"end","usage":{"inputTokens":1,"outputTokens":1},"provider":"p","hosting":"managed","usedFallback":false,"latencyMs":3}}`))
	}))
	defer cloud.Close()
	var recorded []SentEntry
	door := httptest.NewServer(linkHandler(func() (string, string) { return cloud.URL, "vqa_door" }, func() LinkPolicy { return LinkPolicy{} }, noPersonal, func(e SentEntry) { recorded = append(recorded, e) }, &http.Client{Timeout: 5 * time.Second}))
	defer door.Close()

	response, err := http.Post(door.URL+"/link/plan", "application/json", strings.NewReader(plan(true, "How much was invoiced?", "")))
	if err != nil || response.StatusCode != 200 {
		t.Fatalf("not relayed: %v %v", err, response)
	}
	if got.URL.Path != "/v1/link/plan" || got.Header.Get("authorization") != "Bearer vqa_door" || got.Header.Get("x-veytriq-protocol") != "1" {
		t.Fatalf("not sent as the door: %s %v", got.URL.Path, got.Header)
	}
	if strings.Contains(body, "statesMean") || len(recorded) != 1 || recorded[0].Hash != hashOf([]byte(body)) || recorded[0].CodesTaken != 2 || recorded[0].Outcome != "sent" {
		t.Fatalf("not what was checked, or not recorded: %s %+v", body, recorded)
	}

	// A refusal is recorded and nothing is sent.
	got = nil
	refused, _ := http.Post(door.URL+"/link/plan", "application/json", strings.NewReader(plan(false, "How much?", "")))
	if refused.StatusCode != http.StatusForbidden || got != nil || len(recorded) != 2 || !strings.HasPrefix(recorded[1].Outcome, "Refused here") {
		t.Fatalf("a refused message was sent or not recorded: %d %+v", refused.StatusCode, recorded)
	}

	// Veytriq on the public internet without encryption is never reached.
	plain := httptest.NewServer(linkHandler(func() (string, string) { return "http://veytriq.example.com", "vqa_door" }, func() LinkPolicy { return LinkPolicy{} }, noPersonal, func(SentEntry) {}, http.DefaultClient))
	defer plain.Close()
	if r, _ := http.Post(plain.URL+"/link/plan", "application/json", strings.NewReader(plan(true, "How much?", ""))); r.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("plain http to a public address was allowed: %d", r.StatusCode)
	}
}

func TestTheCloudIsPinnedApartInAPrivateInstall(t *testing.T) {
	t.Setenv("VEYTRIQ_CONNECTOR_HOME", t.TempDir())
	keyFile := t.TempDir() + "/cloud.key"
	if err := os.WriteFile(keyFile, []byte("vqa_cloud\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VEYTRIQ_CLOUD_URL", "https://veytriq.example.com")
	t.Setenv("VEYTRIQ_CLOUD_KEY_FILE", keyFile)
	if url, key := cloudTarget(); url != "https://veytriq.example.com" || key != "vqa_cloud" {
		t.Fatalf("the cloud is not where it was pinned: %s %s", url, key)
	}
	// Pinned without its key, nothing is sent under another key.
	t.Setenv("VEYTRIQ_CLOUD_KEY_FILE", keyFile+".missing")
	if _, key := cloudTarget(); key != "" {
		t.Fatalf("a key was found where none was given: %s", key)
	}
}

func TestLinkBuildsADocumentFromStructureOnly(t *testing.T) {
	doc := func(message string, extra string) string {
		return `{"tenantId":"` + tenant + `","catalog":{"tables":[],"roles":["admin"],"anchors":["order"],"sharedLists":[{"key":"regions","name":"Regions","entries":["North","South"]}]},"history":[],"message":` + mustJSON(message) + extra + `}`
	}
	sent, taken, refusal := checkLink("document", []byte(doc("A delivery check with up to 500 words of notes", `,"effort":"medium"`)), LinkPolicy{}, noPersonal)
	if refusal != "" || taken != 1 || strings.Contains(string(sent), "North") || !strings.Contains(string(sent), "Regions") {
		t.Fatalf("a description was refused, or the shared list's entries left: %s %d %q", sent, taken, refusal)
	}
	if sent, _, _ := checkLink("document", []byte(doc("A delivery check", "")), LinkPolicy{Codes: true}, noPersonal); !strings.Contains(string(sent), "North") {
		t.Errorf("entries the owner allowed were taken out: %s", sent)
	}
	for name, raw := range map[string]string{
		"a file":            doc("Build it from this form", `,"attachments":[{"data":"JVBERi0="}]`),
		"no description":    doc("  ", ""),
		"an effort unknown": doc("A delivery check", `,"effort":"max"`),
		"a catalog of rows": strings.Replace(doc("A delivery check", ""), `"catalog":{`, `"catalog":[{`, 1),
	} {
		if _, _, refusal := checkLink("document", []byte(raw), LinkPolicy{Totals: true, Codes: true}, noPersonal); refusal == "" {
			t.Errorf("%s: let through", name)
		}
	}
	personal := func(text string) int {
		if strings.Contains(strings.ToLower(text), "ada lovelace") {
			return 1
		}
		return 0
	}
	if _, _, refusal := checkLink("document", []byte(doc("A complaint form for Ada Lovelace", "")), LinkPolicy{Totals: true, Codes: true}, personal); !strings.Contains(refusal, "personal") {
		t.Errorf("a personal value in a description was let through (%q)", refusal)
	}
}
