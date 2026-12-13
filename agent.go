package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The Veytriq connector. It runs on a customer's own machine, next to a database that cannot be reached from
// outside.
//
//   - It only ever calls out to Veytriq. No port is opened in the customer's firewall.
//   - The database login stays on this machine. It is never sent anywhere.
//   - It does only the few things on its list, and it reads: anything that is not a single reading statement
//     is refused here, whatever asked for it.
const version = "1.0.2"

// Reader is the whole of what Veytriq needs from a database. Each kind of database is one file that does this.
type Reader interface {
	Close()
	Ping(ctx context.Context) error
	// ReadStructure reads the catalogue and nothing else: no entry is read.
	ReadStructure(ctx context.Context) (any, error)
	// InspectLogin says what the login is able to do, from the catalogue. It never attempts a change.
	InspectLogin(ctx context.Context) (*LoginFindings, error)
	// RunPlan runs the one statement it is given, bound to one company, under the plan's time limit.
	RunPlan(ctx context.Context, scope Scope, plan Plan) ([][]any, error)
	// ScopeLeftBehind says whether anything of a company's scope is still on the connection after a read.
	ScopeLeftBehind(ctx context.Context, setting string) (*string, error)
	// Probe counts entries under a company's scope, to test the database's own boundary.
	Probe(ctx context.Context, scope Scope, timeoutMs int, probes []ProbeAsk) ([]float64, error)
	// ReadSelf reads what the system says of itself from the catalogue (self.go): no entry, nothing executed.
	ReadSelf(ctx context.Context, schemas []string) (any, error)
}

type LoginFindings struct {
	Superuser                bool     `json:"superuser"`
	BypassRls                bool     `json:"bypassRls"`
	CreateRole               bool     `json:"createRole"`
	CanCreate                bool     `json:"canCreate"`
	WritableTables           int      `json:"writableTables"`
	OwnedTables              int      `json:"ownedTables"`
	ReadableTables           int      `json:"readableTables"`
	TablesWithoutRowSecurity []string `json:"tablesWithoutRowSecurity"`
	Replica                  bool     `json:"replica"`
	ServerVersion            string   `json:"serverVersion"`
	CanWrite                 bool     `json:"canWrite"`
}

type Scope struct {
	Level      string  `json:"level"`
	Setting    *string `json:"setting"`
	ScopeValue string  `json:"scopeValue"`
}

type Plan struct {
	Text       string  `json:"text"`
	Params     []any   `json:"params"`
	ScopeParam *int    `json:"scopeParam"`
	TimeoutMs  float64 `json:"timeoutMs"`
	// What the read names, as the cloud says: checked here against the approved policy, as is the text itself.
	Tables  []string `json:"tables"`
	Columns []string `json:"columns"`
	// Each output says what it is (spec 34.5, typed contracts): "value" (an entry's), "dimension" (a group's label)
	// or "aggregate" (a total). A grouped read brings back the size of each group last.
	Outputs   []PlanOutput `json:"outputs"`
	Aggregate bool         `json:"aggregate"`
	// The most lines read, set here from the approved policy and never from what is sent (spec 34.5).
	LocalCap int `json:"-"`
}

type PlanOutput struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
}

type ProbeAsk struct {
	Schema string `json:"schema"`
	Table  string `json:"table"`
	Column string `json:"column"`
	Op     string `json:"op"`
	Value  string `json:"value"`
}

// What a list or detail may be called for it to be reported at all: a plain name, as the product itself requires.
// jobProtocol is the version of the calls a door makes for its work (jobs:claim, jobs/:id/result).
const jobProtocol = "1"

var plainName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)

var (
	startsReading = regexp.MustCompile(`(?i)^(select|with)\b`)
	changes       = regexp.MustCompile(`(?i)\b(insert|update|delete|merge|drop|alter|create|truncate|grant|revoke|exec|execute|call|copy|into)\b`)
	trailing      = regexp.MustCompile(`;\s*$`)
)

// readOnlyStatement says whether a text is one statement, and a reading one. It is checked here as well as by
// whoever wrote it.
func readOnlyStatement(text string) bool {
	sql := trailing.ReplaceAllString(strings.TrimSpace(text), "")
	return startsReading.MatchString(sql) && !strings.Contains(sql, ";") && !changes.MatchString(sql)
}

// ReadEntry is one line of the customer's own record of what this connector did. It holds the statement that
// was run and how many lines came back, and never a value from any line.
type ReadEntry struct {
	At        string `json:"at"`
	Job       string `json:"job"`
	Did       string `json:"did"`
	Statement string `json:"statement,omitempty"`
	Outcome   string `json:"outcome"`
	Rows      *int   `json:"rows,omitempty"`
	// Groups withheld on this computer before the result was sent (disclosure.go).
	WithheldHere int   `json:"withheldHere,omitempty"`
	Ms           int64 `json:"ms"`
}

type job struct {
	ID     string          `json:"id"`
	Method string          `json:"method"`
	Args   json.RawMessage `json:"args"`
	// inside is set here, never by what is sent: the job is for the private install's own runtime, beside this door,
	// where figures stay exact (spec 34.4). Anything else is outside, and what leaves is held to the classes.
	inside bool
	// to is where the answer goes, for the record of totals already sent there.
	to string
}

type refusal struct{ said string }

func (r refusal) Error() string { return r.said }

type AgentOptions struct {
	URL       string
	Key       string
	Engine    string
	Open      func(ctx context.Context) (Reader, error)
	Lanes     int
	WaitMs    int
	Log       func(line string)
	OnContact func()
	Record    func(entry ReadEntry)
	Client    *http.Client
	// Inside: this loop answers the private install's own runtime, not anything outside (spec 34.4, 34.5).
	Inside bool
}

// writableSaid is what the connector says, here and to Veytriq, when its login can change data.
const writableSaid = "This login is allowed to change things in the database, so the connector will not read with it. Give Veytriq a login that can only read."

// The login is looked at again before entries are read, at most every ten minutes: a login given more rights after
// it was connected is refused from then on (spec 34, D5, RES-007).
var loginSeen struct {
	sync.Mutex
	at       time.Time
	writable bool
}

func loginCanWrite(ctx context.Context, reader Reader, now time.Time) (bool, error) {
	loginSeen.Lock()
	defer loginSeen.Unlock()
	if !loginSeen.at.IsZero() && now.Sub(loginSeen.at) < 10*time.Minute {
		return loginSeen.writable, nil
	}
	found, err := reader.InspectLogin(ctx)
	if err != nil {
		return false, err
	}
	loginSeen.at, loginSeen.writable = now, found.CanWrite
	return found.CanWrite, nil
}

var allowed = map[string]bool{"ping": true, "readStructure": true, "inspectLogin": true, "runPlan": true, "scopeLeftBehind": true, "probe": true, "readSelf": true, "proposePolicy": true}

func carryOut(ctx context.Context, reader Reader, j job) (any, error) {
	// Heavy work waits for the end of the quiet hours set on this computer (limits.go).
	if heavy[j.Method] && currentLimits().quiet(time.Now()) {
		return nil, refusal{quietSaid}
	}
	switch j.Method {
	case "ping":
		return nil, reader.Ping(ctx)
	case "readStructure":
		return reader.ReadStructure(ctx)
	case "inspectLogin":
		return reader.InspectLogin(ctx)
	case "readSelf":
		var args struct {
			Schemas []string `json:"schemas"`
			Sizes   *bool    `json:"sizes"`
		}
		_ = json.Unmarshal(j.Args, &args)
		self, err := reader.ReadSelf(ctx, args.Schemas)
		if answer, ok := self.(map[string]any); ok && args.Sizes != nil && !*args.Sizes {
			dropSizes(answer)
		}
		if err != nil || j.inside {
			return self, err
		}
		// What the system says of itself leaves by class (disclosure.go): sizes, code lists, ranges and what is
		// written in it only as the owner chose here; secrets never; lists not approved here not at all.
		if answer, ok := self.(map[string]any); ok {
			return discloseSelf(currentDisclosure(), approvedPolicy(), answer), nil
		}
		return self, nil
	case "runPlan":
		var args struct {
			Scope Scope `json:"scope"`
			Plan  Plan  `json:"plan"`
		}
		if err := json.Unmarshal(j.Args, &args); err != nil {
			return nil, refusal{"Refused: not a single reading statement"}
		}
		if !readOnlyStatement(args.Plan.Text) {
			return nil, refusal{"Refused: not a single reading statement"}
		}
		if writable, err := loginCanWrite(ctx, reader, time.Now()); err != nil {
			return nil, err
		} else if writable {
			return nil, refusal{writableSaid}
		}
		scope, refused := checkRead(approvedPolicy(), args.Scope, &args.Plan)
		if refused != "" {
			return nil, refusal{refused}
		}
		rows, err := reader.RunPlan(ctx, scope, args.Plan)
		if err != nil {
			return nil, err
		}
		// Checked against its contract and what may leave this computer, before it is sent (disclosure.go).
		d := currentDisclosure()
		if j.inside {
			// Inside, figures are exact (34.4): only the contract is checked, and nothing is withheld.
			d = Disclosure{}
		}
		kept, withheld, refusedOut := disclose(d, &args.Plan, rows)
		if refusedOut == "" && !j.inside {
			// Asking twice does not reveal a withheld group: a total that differs from one already sent there by
			// fewer than the group size is withheld too (34.4, RES-020).
			var again int
			kept, again = discloseRepeated(d, j.to, &args.Plan, kept, time.Now())
			withheld += again
		}
		if refusedOut != "" {
			recordSent(SentEntry{At: time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), To: "Veytriq", Name: "Veytriq", Outcome: refusedOut})
			return nil, refusal{refusedOut}
		}
		if withheld > 0 {
			return Disclosed{Rows: kept, WithheldHere: withheld}, nil
		}
		return kept, nil
	case "scopeLeftBehind":
		var args struct {
			Setting string `json:"setting"`
		}
		_ = json.Unmarshal(j.Args, &args)
		return reader.ScopeLeftBehind(ctx, args.Setting)
	case "probe":
		var args struct {
			Scope     Scope      `json:"scope"`
			TimeoutMs float64    `json:"timeoutMs"`
			Probes    []ProbeAsk `json:"probes"`
		}
		if err := json.Unmarshal(j.Args, &args); err != nil {
			return nil, refusal{"Refused: this connector does not do that"}
		}
		if args.TimeoutMs <= 0 {
			args.TimeoutMs = 5000
		}
		if writable, err := loginCanWrite(ctx, reader, time.Now()); err != nil {
			return nil, err
		} else if writable {
			return nil, refusal{writableSaid}
		}
		scope, refused := checkProbe(approvedPolicy(), args.Scope, args.Probes)
		if refused != "" {
			return nil, refusal{refused}
		}
		counts, err := reader.Probe(ctx, scope, int(args.TimeoutMs), args.Probes)
		if err != nil || j.inside {
			return counts, err
		}
		// Sizes are class C1: rounded to two significant figures if the owner lets sizes leave, else only whether
		// there are any (34.4).
		return discloseSizes(currentDisclosure(), counts), nil
	case "proposePolicy":
		var next Policy
		if err := json.Unmarshal(j.Args, &next); err != nil {
			return nil, refusal{"Refused: this connector does not do that"}
		}
		return propose(next, time.Now())
	}
	return nil, refusal{"Refused: this connector does not do that"}
}

// runAgent runs until the context is cancelled. It returns how many jobs it carried out.
func runAgent(ctx context.Context, o AgentOptions) int {
	logLine := o.Log
	if logLine == nil {
		logLine = func(string) {}
	}
	client := o.Client
	if client == nil {
		client = &http.Client{Timeout: 90 * time.Second}
	}
	base := strings.TrimRight(o.URL, "/")
	lanes := o.Lanes
	if lanes < 1 {
		lanes = 2
	}
	if lanes > 4 {
		lanes = 4
	}
	wait := o.WaitMs
	if wait <= 0 {
		wait = 20000
	}
	post := func(ctx context.Context, path string, body any) (*http.Response, error) {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		request.Header.Set("authorization", "Bearer "+o.Key)
		request.Header.Set("content-type", "application/json")
		// The version of the job protocol this door speaks, on every call: a runtime or cloud that does not serve it
		// says so plainly, instead of misreading it.
		request.Header.Set("x-veytriq-protocol", jobProtocol)
		return client.Do(request)
	}

	readers := make([]Reader, lanes)
	defer func() {
		for _, reader := range readers {
			if reader != nil {
				reader.Close()
			}
		}
	}()
	done := 0
	var counting sync.Mutex
	pause := time.Duration(0)
	greeted := false

	for ctx.Err() == nil {
		// The first call does not wait for work: it is how Veytriq, and whoever is watching here, learn at once
		// that the connector is in touch.
		ask := map[string]any{"waitMs": wait, "engine": o.Engine, "version": version}
		if !greeted {
			ask["waitMs"] = 0
		}
		var jobs []job
		response, err := post(ctx, "/v1/agent/jobs:claim", ask)
		if err == nil {
			raw, _ := io.ReadAll(response.Body)
			response.Body.Close()
			if response.StatusCode == http.StatusUnauthorized {
				logLine("Veytriq does not accept this agent's key. It may have been revoked. Stopping.")
				return done
			}
			if response.StatusCode < 200 || response.StatusCode > 299 {
				err = fmt.Errorf("Veytriq answered %d", response.StatusCode)
			} else {
				var answer struct {
					Jobs []job `json:"jobs"`
				}
				err = json.Unmarshal(raw, &answer)
				jobs = answer.Jobs
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			// Veytriq cannot be reached: wait longer each time, up to a minute, and try again.
			if pause == 0 {
				pause = time.Second
			} else {
				pause *= 2
			}
			if pause > time.Minute {
				pause = time.Minute
			}
			logLine(fmt.Sprintf("Could not reach Veytriq (%s). Trying again in %ds.", shortReason(err), int(pause.Seconds())))
			select {
			case <-ctx.Done():
			case <-time.After(pause):
			}
			continue
		}
		pause = 0
		greeted = true
		if o.OnContact != nil {
			o.OnContact()
		}

		// Each lane takes the next piece of work as soon as it has finished the last, so one slow read never
		// holds up the others.
		next := make(chan job, len(jobs))
		for _, j := range jobs {
			next <- j
		}
		close(next)
		var working sync.WaitGroup
		for lane := 0; lane < lanes; lane++ {
			working.Add(1)
			go func(lane int) {
				defer working.Done()
				for j := range next {
					began := time.Now()
					outcome := "done"
					var answer map[string]any
					var result any
					var failure error
					if !allowed[j.Method] {
						failure = refusal{"Refused: this connector does not do that"}
					} else {
						if readers[lane] == nil {
							readers[lane], failure = o.Open(ctx)
						}
						if failure == nil {
							j.inside, j.to = o.Inside, base
							result, failure = carryOut(ctx, readers[lane], j)
						}
					}
					if failure != nil {
						// The database's own message can name hosts, users and lists. Only a short, fixed kind of
						// reason leaves this machine.
						var refused refusal
						if errors.As(failure, &refused) {
							outcome = "refused"
							answer = map[string]any{"ok": false, "error": refused.said}
						} else {
							outcome = "failed"
							answer = map[string]any{"ok": false, "error": "The local database could not be opened or read"}
						}
						logLine("A request failed here: " + shortReason(failure))
						// A connection that failed is not reused.
						if readers[lane] != nil {
							readers[lane].Close()
							readers[lane] = nil
						}
					} else {
						answer = map[string]any{"ok": true, "result": result}
					}
					entry := ReadEntry{At: time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), Job: j.ID, Did: j.Method, Outcome: outcome, Ms: time.Since(began).Milliseconds()}
					if j.Method == "runPlan" {
						var args struct {
							Plan struct {
								Text string `json:"text"`
							} `json:"plan"`
						}
						if json.Unmarshal(j.Args, &args) == nil {
							entry.Statement = args.Plan.Text
						}
						if rows, ok := result.([][]any); ok && failure == nil {
							n := len(rows)
							entry.Rows = &n
						} else if out, ok := result.(Disclosed); ok && failure == nil {
							n := len(out.Rows)
							entry.Rows, entry.WithheldHere = &n, out.WithheldHere
						}
					}
					if o.Record != nil {
						o.Record(entry)
					}
					sent, err := post(context.WithoutCancel(ctx), "/v1/agent/jobs/"+j.ID+"/result", answer)
					if err != nil {
						logLine("The answer could not be sent back; Veytriq will ask again.")
					} else {
						sent.Body.Close()
					}
					counting.Lock()
					done++
					counting.Unlock()
				}
			}(lane)
		}
		working.Wait()
	}
	return done
}

func shortReason(err error) string {
	said := err.Error()
	if len(said) > 200 {
		said = said[:200]
	}
	return said
}
