package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// One way out (spec 34.5). In a private install the door is the only part with internet access: the runtime inside
// reaches the internet only through this tunnel, which lets through exactly Veytriq's pinned address and the
// customer's own services approved on this computer (their mail server, SMS provider, identity provider, webhooks),
// and nothing else. It never opens what passes through: traffic to the customer's own services stays encrypted end
// to end. Every sending is recorded here: when, where, and how much went each way. Every refusal is recorded too.
//
// It runs only where it is asked for, with VEYTRIQ_EGRESS_LISTEN (for example 127.0.0.1:3128), and listens only on
// an address of this machine or its private network.

type SentEntry struct {
	At       string `json:"at"`
	To       string `json:"to"`
	Name     string `json:"name,omitempty"`
	Outcome  string `json:"outcome"`
	BytesOut int64  `json:"bytesOut"`
	BytesIn  int64  `json:"bytesIn"`
	Ms       int64  `json:"ms"`
	// For the planning link (link.go): the hash of exactly what was sent, and how many code lists were taken out.
	Hash       string `json:"hash,omitempty"`
	CodesTaken int    `json:"codesTaken,omitempty"`
}

func sentFile() string { return filepath.Join(folder(), "what-was-sent.jsonl") }

var sentLock sync.Mutex

func recordSent(entry SentEntry) {
	sentLock.Lock()
	defer sentLock.Unlock()
	raw, _ := json.Marshal(entry)
	if err := os.MkdirAll(folder(), 0o700); err != nil {
		return
	}
	f, err := os.OpenFile(sentFile(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(raw, '\n'))
}

// egressAllowed says whether host:port may be reached, and by what name: Veytriq's own pinned address on 443, or a
// destination of the policy approved on this computer. Hosts are compared whole, never by their ending, and an
// address written as numbers is let through only where a destination names it so.
func egressAllowed(veytriq string, policy *Policy, host string, port int) (string, bool) {
	host = strings.TrimSuffix(lower(host), ".")
	if pinned, err := url.Parse(veytriq); err == nil && pinned.Scheme == "https" && port == 443 && lower(pinned.Hostname()) == host {
		return "Veytriq", true
	}
	if policy == nil {
		return "", false
	}
	for _, d := range policy.Destinations {
		want := d.Port
		if want == 0 {
			want = 443
		}
		if lower(d.Host) == host && want == port {
			return d.Name, true
		}
	}
	return "", false
}

// egressHandler is the tunnel. Only CONNECT is served: a plain request through it is refused, so nothing leaves
// unencrypted.
func egressHandler(veytriq func() string, policy func() *Policy, record func(SentEntry), dial func(network, address string) (net.Conn, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		began := time.Now()
		entry := SentEntry{At: began.UTC().Format("2006-01-02T15:04:05.000Z"), To: r.Host}
		refuse := func(code int, outcome string) {
			entry.Outcome = outcome
			entry.Ms = time.Since(began).Milliseconds()
			record(entry)
			http.Error(w, "Refused by the Veytriq door: "+outcome, code)
		}
		if r.Method != http.MethodConnect {
			refuse(http.StatusMethodNotAllowed, "only an encrypted connection may pass")
			return
		}
		host, portText, err := net.SplitHostPort(r.Host)
		port, perr := strconv.Atoi(portText)
		if err != nil || perr != nil {
			refuse(http.StatusBadRequest, "not an address")
			return
		}
		name, ok := egressAllowed(veytriq(), policy(), host, port)
		if !ok {
			refuse(http.StatusForbidden, "not a destination approved on this computer")
			return
		}
		entry.Name = name
		upstream, err := dial("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			refuse(http.StatusBadGateway, "could not be reached")
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			upstream.Close()
			refuse(http.StatusInternalServerError, "the tunnel could not be opened")
			return
		}
		client, buffered, err := hijacker.Hijack()
		if err != nil {
			upstream.Close()
			return
		}
		_, _ = client.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
		var out, in atomic.Int64
		var both sync.WaitGroup
		both.Add(2)
		go func() {
			defer both.Done()
			// Anything the client sent before the tunnel opened goes first.
			if n := buffered.Reader.Buffered(); n > 0 {
				early, _ := buffered.Reader.Peek(n)
				written, _ := upstream.Write(early)
				out.Add(int64(written))
			}
			n, _ := io.Copy(upstream, client)
			out.Add(n)
			if tcp, ok := upstream.(*net.TCPConn); ok {
				_ = tcp.CloseWrite()
			} else {
				upstream.Close()
			}
		}()
		go func() {
			defer both.Done()
			n, _ := io.Copy(client, upstream)
			in.Add(n)
			client.Close()
		}()
		both.Wait()
		upstream.Close()
		entry.Outcome = "sent"
		entry.BytesOut, entry.BytesIn = out.Load(), in.Load()
		entry.Ms = time.Since(began).Milliseconds()
		record(entry)
	})
}

// startEgress runs the tunnel where VEYTRIQ_EGRESS_LISTEN asks for it, on this machine or its private network only.
func startEgress() {
	listen := os.Getenv("VEYTRIQ_EGRESS_LISTEN")
	if listen == "" {
		return
	}
	host, _, err := net.SplitHostPort(listen)
	if err != nil || !(host == "localhost" || privateHost(host)) {
		note(fmt.Sprintf("The way out was not opened: %s is not an address of this machine or its private network.", listen))
		return
	}
	handler := egressHandler(
		func() string {
			url, _ := cloudTarget()
			return url
		},
		approvedPolicy,
		recordSent,
		func(network, address string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 15 * time.Second}).Dial(network, address)
		},
	)
	go func() {
		note("The way out is open on " + listen + ", to Veytriq and the destinations approved here only.")
		if err := http.ListenAndServe(listen, handler); err != nil {
			note("The way out stopped: " + shortReason(err))
		}
	}()
}
