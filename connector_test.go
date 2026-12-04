package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestOnlyASingleReadingStatementIsAllowed(t *testing.T) {
	allowed := []string{
		"select count(*) from invoices where co = $1",
		"  SELECT a, b FROM t ;  ",
		"with x as (select 1 as n) select n from x",
	}
	for _, text := range allowed {
		if !readOnlyStatement(text) {
			t.Errorf("should be allowed: %q", text)
		}
	}
	refused := []string{
		"",
		"delete from invoices",
		"update invoices set total = 0",
		"select 1; drop table invoices",
		"select * into copy_of_invoices from invoices",
		"exec sp_who",
		"with x as (select 1) insert into t select * from x",
		"select 1; select 2",
		"truncate table invoices",
		"grant select on invoices to someone",
	}
	for _, text := range refused {
		if readOnlyStatement(text) {
			t.Errorf("should be refused: %q", text)
		}
	}
}

func TestTheConnectionCodeIsReadAndABadOneRefused(t *testing.T) {
	raw, _ := json.Marshal(map[string]string{"u": "https://app.veytriq.test", "k": "vqa_secret", "n": "Our office"})
	code := "vqc_" + base64.RawURLEncoding.EncodeToString(raw)
	url, key, label, ok := readCode("  " + code + "\n")
	if !ok || url != "https://app.veytriq.test" || key != "vqa_secret" || label != "Our office" {
		t.Fatalf("code not read: %v %q %q %q", ok, url, key, label)
	}
	for _, bad := range []string{"", "vqc_not-base64!!", "hello", "vqc_" + base64.RawURLEncoding.EncodeToString([]byte(`{"u":"ftp://x","k":"k"}`))} {
		if _, _, _, ok := readCode(bad); ok {
			t.Errorf("should be refused: %q", bad)
		}
	}
}

func TestVeytriqIsOnlyReachedEncryptedOverTheInternet(t *testing.T) {
	for _, good := range []string{"https://app.veytriq.example", "https://acme.veytriq.example/", "http://localhost:4100", "http://127.0.0.1:3100", "http://192.168.1.20:4100", "http://10.0.0.5", "http://mac.local:4100", "http://[::1]:4100", "http://api:3000/c/summit"} {
		if !addressAllowed(good) {
			t.Errorf("should be allowed: %q", good)
		}
	}
	for _, bad := range []string{"http://app.veytriq.example", "http://203.0.113.7", "http://3405803777", "http://0xcb007107", "ftp://x", "https://", "https://user:pw@app.veytriq.example", "app.veytriq.example", ""} {
		if addressAllowed(bad) {
			t.Errorf("should be refused: %q", bad)
		}
	}
}

type loginOnly struct {
	Reader
	writable bool
	looked   int
}

func (l *loginOnly) InspectLogin(context.Context) (*LoginFindings, error) {
	l.looked++
	return &LoginFindings{CanWrite: l.writable}, nil
}

func (l *loginOnly) RunPlan(context.Context, Scope, Plan) ([][]any, error) { return [][]any{{1}}, nil }

func TestALoginThatCanWriteIsNeverReadWith(t *testing.T) {
	reset := func() { loginSeen.Lock(); loginSeen.at = time.Time{}; loginSeen.Unlock() }
	reset()
	defer reset()
	plan, _ := json.Marshal(map[string]any{"scope": map[string]any{}, "plan": map[string]any{"text": "select 1", "params": []any{}}})
	writes := &loginOnly{writable: true}
	if _, err := carryOut(context.Background(), writes, job{Method: "runPlan", Args: plan}); err == nil || !strings.Contains(err.Error(), "can only read") {
		t.Fatalf("a login that can write was read with: %v", err)
	}
	reset()
	reads := &loginOnly{}
	for range 3 {
		if _, err := carryOut(context.Background(), reads, job{Method: "runPlan", Args: plan}); err != nil {
			t.Fatalf("a read-only login was refused: %v", err)
		}
	}
	if reads.looked != 1 {
		t.Errorf("the login was looked at %d times in ten minutes, want once", reads.looked)
	}
}

func TestValuesAreHandedOnAsTheProductExpectsThem(t *testing.T) {
	if got := fromText(20, []byte("42")); got != float64(42) {
		t.Errorf("whole number: %v", got)
	}
	if got := fromText(1700, []byte("885697.50")); got != 885697.5 {
		t.Errorf("decimal: %v", got)
	}
	if got := fromText(1082, []byte("2026-11-23")); got != "2026-11-23" {
		t.Errorf("date keeps its calendar day: %v", got)
	}
	if got := fromText(16, []byte("t")); got != true {
		t.Errorf("yes/no: %v", got)
	}
	if got := fromText(25, nil); got != nil {
		t.Errorf("nothing stays nothing: %v", got)
	}
	if got := fromText(1184, []byte("2026-11-23 10:00:00+00")); got != "2026-11-23T10:00:00.000Z" {
		t.Errorf("a moment with its zone: %v", got)
	}
	if got := asText(float64(5)); got != "5" {
		t.Errorf("number sent as text: %v", got)
	}
	if got := asText([]any{"a", "b\"c"}); got != `{"a","b\"c"}` {
		t.Errorf("a set of values: %v", got)
	}
	if got := msPlain("DECIMAL", []byte("12.50")); got != 12.5 {
		t.Errorf("SQL Server decimal: %v", got)
	}
}

// The page is for this machine only: it needs its own token, and refuses to be asked for under another name.
func TestThePageIsForThisMachineOnly(t *testing.T) {
	t.Setenv("VEYTRIQ_CONNECTOR_HOME", t.TempDir())
	address, err := serve(0)
	if err != nil {
		t.Fatal(err)
	}
	get := func(path, host, token string) (int, string) {
		request, _ := http.NewRequest(http.MethodGet, address+strings.TrimPrefix(path, "/"), nil)
		if host != "" {
			request.Host = host
		}
		if token != "" {
			request.Header.Set("x-connector-token", token)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(body)
	}
	status, page := get("/", "", "")
	if status != 200 || !strings.Contains(page, "Veytriq connector") {
		t.Fatalf("page: %d", status)
	}
	if strings.Contains(page, "{{TOKEN}}") {
		t.Fatal("the page was served without its token")
	}
	token := regexp.MustCompile(`const token = "([^"]+)"`).FindStringSubmatch(page)[1]
	if status, _ := get("/state", "", ""); status != 403 {
		t.Errorf("without the token: %d", status)
	}
	if status, _ := get("/state", "", "wrong"); status != 403 {
		t.Errorf("with a wrong token: %d", status)
	}
	if status, _ := get("/", "evil.example", ""); status != 403 {
		t.Errorf("asked for under another name: %d", status)
	}
	status, body := get("/state", "", token)
	if status != 200 || !strings.Contains(body, `"set":null`) || !strings.Contains(body, `"contact":"never"`) {
		t.Errorf("state: %d %s", status, body)
	}
	// Nothing is saved, and nothing connects, on a code that is not Veytriq's.
	request, _ := http.NewRequest(http.MethodPost, address+"connect", strings.NewReader(`{"code":"nonsense","server":"x","database":"y","user":"z","password":"p"}`))
	request.Header.Set("x-connector-token", token)
	response, _ := http.DefaultClient.Do(request)
	if response.StatusCode != 400 || load() != nil {
		t.Errorf("a bad code was accepted: %d", response.StatusCode)
	}
}

func TestMySQLValuesAreLaidOutInTheOrderTheStatementUsesThem(t *testing.T) {
	text, values := positional("select count(*) from `t` where `co` = :p2 and `d` < cast(:p1 as date) and `x` = :p2", []any{"2026-08-25", "01"})
	if text != "select count(*) from `t` where `co` = ? and `d` < cast(? as date) and `x` = ?" {
		t.Errorf("text: %s", text)
	}
	if len(values) != 3 || values[0] != "01" || values[1] != "2026-08-25" || values[2] != "01" {
		t.Errorf("values: %v", values)
	}
	if got := myPlain("DECIMAL", []byte("885697.50")); got != 885697.5 {
		t.Errorf("decimal: %v", got)
	}
	if got := myPlain("DATE", []byte("2026-11-23")); got != "2026-11-23" {
		t.Errorf("date: %v", got)
	}
	if got := myPlain("DATETIME", []byte("2026-11-23 10:00:00")); got != "2026-11-23T10:00:00.000Z" {
		t.Errorf("moment: %v", got)
	}
}
