package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOnlyVeytriqAndApprovedDestinationsMayBeReached(t *testing.T) {
	policy := &Policy{Destinations: []Destination{{Name: "Our mail", Host: "smtp.example.com", Port: 587}, {Name: "Sign-in", Host: "login.example.com", Port: 443}}}
	cases := []struct {
		host string
		port int
		ok   bool
	}{
		{"app.veytriq.example", 443, true},
		{"APP.Veytriq.example.", 443, true},
		{"app.veytriq.example", 80, false},
		{"evil.app.veytriq.example", 443, false},
		{"app.veytriq.example.evil.com", 443, false},
		{"smtp.example.com", 587, true},
		{"smtp.example.com", 443, false},
		{"login.example.com", 443, true},
		{"example.com", 443, false},
		{"1.2.3.4", 443, false},
		{"api.anthropic.com", 443, false},
	}
	for _, c := range cases {
		if _, ok := egressAllowed("https://app.veytriq.example", policy, c.host, c.port); ok != c.ok {
			t.Errorf("%s:%d allowed=%v, want %v", c.host, c.port, ok, c.ok)
		}
	}
	if _, ok := egressAllowed("http://app.veytriq.example", nil, "app.veytriq.example", 443); ok {
		t.Error("an address that is not https was pinned")
	}
	if _, ok := egressAllowed("https://app.veytriq.example", nil, "smtp.example.com", 587); ok {
		t.Error("a destination was let out with no policy approved here")
	}
}

// The tunnel itself: an approved destination is reached, what passes is counted and recorded and never read; any
// other address and any plain request are refused and recorded.
func TestTheTunnelLetsOutOnlyWhatIsApprovedAndRecordsEverySending(t *testing.T) {
	far, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer far.Close()
	go func() {
		for {
			conn, err := far.Accept()
			if err != nil {
				return
			}
			go func() { defer conn.Close(); io.Copy(conn, conn) }() // the destination answers with what it is sent
		}
	}()
	_, farPort, _ := net.SplitHostPort(far.Addr().String())
	var mu sync.Mutex
	var sent []SentEntry
	dialled := []string{}
	handler := egressHandler(
		func() string { return "https://app.veytriq.example" },
		func() *Policy {
			return &Policy{Destinations: []Destination{{Name: "Our mail", Host: "smtp.example.com", Port: 587}}}
		},
		func(e SentEntry) { mu.Lock(); sent = append(sent, e); mu.Unlock() },
		func(network, address string) (net.Conn, error) {
			dialled = append(dialled, address)
			return net.Dial(network, "127.0.0.1:"+farPort) // every allowed address is the stand-in here
		},
	)
	door := httptest.NewServer(handler)
	defer door.Close()
	connect := func(target string) (int, net.Conn, *bufio.Reader) {
		conn, err := net.Dial("tcp", strings.TrimPrefix(door.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
		reader := bufio.NewReader(conn)
		response, err := http.ReadResponse(reader, nil)
		if err != nil {
			t.Fatal(err)
		}
		return response.StatusCode, conn, reader
	}
	code, conn, reader := connect("smtp.example.com:587")
	if code != 200 {
		t.Fatalf("an approved destination was refused: %d", code)
	}
	fmt.Fprint(conn, "hello")
	got := make([]byte, 5)
	if _, err := io.ReadFull(reader, got); err != nil || string(got) != "hello" {
		t.Fatalf("nothing came back through the tunnel: %q %v", got, err)
	}
	conn.(*net.TCPConn).CloseWrite()
	io.Copy(io.Discard, reader)
	conn.Close()
	for _, target := range []string{"attacker.example.net:443", "smtp.example.com:25"} {
		if code, conn, _ := connect(target); code != http.StatusForbidden {
			t.Errorf("%s was not refused: %d", target, code)
		} else {
			conn.Close()
		}
	}
	plain, _ := http.Get(door.URL + "/anything")
	if plain == nil || plain.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("a plain request was not refused")
	}
	door.Close()
	// A tunnel is recorded once both its directions have ended, which closing the server does not wait for.
	for until := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		mu.Lock()
		n := len(sent)
		mu.Unlock()
		if n >= 4 || time.Now().After(until) {
			break
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(dialled) != 1 || dialled[0] != "smtp.example.com:587" {
		t.Errorf("the door reached more than the approved destination: %v", dialled)
	}
	outcomes := map[string]int{}
	for _, e := range sent {
		outcomes[e.Outcome]++
		if e.Outcome == "sent" && (e.Name != "Our mail" || e.BytesOut != 5 || e.BytesIn != 5) {
			t.Errorf("the sending was not recorded as it was: %+v", e)
		}
	}
	if outcomes["sent"] != 1 || len(sent) != 4 {
		t.Errorf("not every sending and refusal was recorded: %+v", sent)
	}
}

// The same fingerprint at both ends with destinations in the policy: the value is what Veytriq's own code
// (its policy code, in Veytriq's own repository) works out for this policy.
func TestTheFingerprintWithDestinationsMatchesVeytriqs(t *testing.T) {
	setting := "app.org_id"
	p := Policy{
		Version:      1,
		Scopes:       []Scope{{Level: "B", Setting: &setting, ScopeValue: "org-a"}},
		Lists:        map[string]PolicyList{"cv.site": {Details: []string{"city", "id"}}},
		RowCap:       1001,
		Destinations: []Destination{{Name: "Sign-in", Host: "login.example.com", Port: 443}, {Name: "Our mail", Host: "smtp.example.com", Port: 587}},
	}
	if got := policyHash(&p); got != "6c07d73c426cf64fdc5b602813588c7fabf7aa53de55801f37644250266b0f2b" {
		t.Fatalf("the connector works out %s", got)
	}
	// And a policy with none is written exactly as before destinations existed.
	p.Destinations = nil
	if raw, _ := json.Marshal(p); strings.Contains(string(raw), "destinations") {
		t.Fatal("an empty list of destinations changes the fingerprint")
	}
}
