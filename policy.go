package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// The connector's own enforcement (spec 34.5, RES-022). Grants on the login are the floor; on top of them the
// connector holds a policy the customer approved here, on this machine, and checks every read against it,
// whatever Veytriq's cloud sends:
//
//   - Company: the company's scope value is the one held here. A value the cloud sends that is not one of them is
//     refused, and the one held here is what is put into the read.
//   - Lists and details: every list the plan and its text read, and every detail they name, must be approved.
//   - Withheld details: details whose values may not leave this machine are never read.
//   - A row cap set here stops reading at the cap, whatever the read asks.
//
// A new or wider policy sent by Veytriq waits here until a person approves it on the connector's page. A narrower
// one takes effect at once: it can only take reading away.
//
// What is checked in the text, without understanding it: every list named in it, every detail named through a
// list, and every name not read through a list must be one the read itself names as an output. A name written
// with no quotes and no list in front of it is left to the database's own grants (the floor above).

type PolicyList struct {
	// The details that may be read. Empty means none: a list approved with no details can only be counted.
	Details []string `json:"details"`
	// The list is shared reference data with no company: it may be read without a company's scope.
	Shared bool `json:"shared,omitempty"`
}

type Policy struct {
	Version int `json:"version"`
	// The companies this connector reads for. With one, it is put into every read, whatever is sent.
	Scopes []Scope `json:"scopes"`
	// The approved lists, by "schema.list".
	Lists map[string]PolicyList `json:"lists"`
	// Details whose values never leave this machine, by "schema.list.detail".
	Withheld []string `json:"withheld,omitempty"`
	// The most lines one read may bring back. 0 means the default.
	RowCap int `json:"rowCap,omitempty"`
	// The customer's own services the door lets out (egress.go): mail, SMS, sign-in, webhooks.
	Destinations []Destination `json:"destinations,omitempty"`
	// Who approved it here, and when. Set on this machine only.
	ApprovedBy string `json:"approvedBy,omitempty"`
	ApprovedAt string `json:"approvedAt,omitempty"`
}

const defaultRowCap = 10000

// A service of the customer's own that the door lets out, by its name, its host and its port (443, 465 or 587).
type Destination struct {
	Name string `json:"name"`
	Host string `json:"host"`
	Port int    `json:"port"`
}

func policyFile() string   { return filepath.Join(folder(), "policy.json") }
func proposalFile() string { return filepath.Join(folder(), "policy-proposed.json") }

var policyHeld struct {
	sync.Mutex
	loaded   bool
	approved *Policy
}

func readPolicy(path string) *Policy {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var p Policy
	if json.Unmarshal(raw, &p) != nil {
		return nil
	}
	return &p
}

func writePolicy(path string, p *Policy) error {
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(folder(), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o600)
}

// approvedPolicy is the policy in force, or nil where none has been approved on this machine yet.
func approvedPolicy() *Policy {
	policyHeld.Lock()
	defer policyHeld.Unlock()
	if !policyHeld.loaded {
		policyHeld.approved, policyHeld.loaded = readPolicy(policyFile()), true
	}
	return policyHeld.approved
}

func setApproved(p *Policy) error {
	policyHeld.Lock()
	defer policyHeld.Unlock()
	if p == nil {
		_ = os.Remove(policyFile())
	} else if err := writePolicy(policyFile(), p); err != nil {
		return err
	}
	policyHeld.approved, policyHeld.loaded = p, true
	return nil
}

// policyHash is the policy's fingerprint without who approved it and when, so the same approval matches at both ends.
func policyHash(p *Policy) string {
	if p == nil {
		return ""
	}
	bare := *p
	bare.ApprovedBy, bare.ApprovedAt = "", ""
	raw, _ := json.Marshal(bare)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func lower(s string) string { return strings.ToLower(s) }

// within says whether a proposal reads nothing the approved policy does not: the same companies or fewer, the same
// lists and details or fewer, every withheld detail still withheld, and a cap no higher.
func within(next, now *Policy) bool {
	if now == nil || next == nil {
		return false
	}
	have := map[string]bool{}
	for _, s := range now.Scopes {
		have[s.ScopeValue] = true
	}
	for _, s := range next.Scopes {
		if !have[s.ScopeValue] {
			return false
		}
	}
	for key, list := range next.Lists {
		old, ok := now.Lists[lower(key)]
		if !ok {
			old, ok = now.Lists[key]
		}
		if !ok || (list.Shared && !old.Shared) {
			return false
		}
		allowed := map[string]bool{}
		for _, d := range old.Details {
			allowed[lower(d)] = true
		}
		for _, d := range list.Details {
			if !allowed[lower(d)] {
				return false
			}
		}
	}
	still := map[string]bool{}
	for _, w := range next.Withheld {
		still[lower(w)] = true
	}
	for _, w := range now.Withheld {
		if !still[lower(w)] {
			return false
		}
	}
	// A destination not approved here before is wider: it waits for a person.
	out := map[string]bool{}
	for _, d := range now.Destinations {
		out[fmt.Sprintf("%s:%d", lower(d.Host), d.Port)] = true
	}
	for _, d := range next.Destinations {
		if !out[fmt.Sprintf("%s:%d", lower(d.Host), d.Port)] {
			return false
		}
	}
	capOf := func(p *Policy) int {
		if p.RowCap <= 0 {
			return defaultRowCap
		}
		return p.RowCap
	}
	return capOf(next) <= capOf(now)
}

// propose takes a policy sent by Veytriq. One that reads no more than the approved one takes effect at once; any
// other waits on this machine for a person to approve it here.
func propose(next Policy, now time.Time) (map[string]any, error) {
	current := approvedPolicy()
	next.ApprovedBy, next.ApprovedAt = "", ""
	if policyHash(&next) == policyHash(current) {
		_ = os.Remove(proposalFile())
		return map[string]any{"approved": true, "hash": policyHash(current)}, nil
	}
	if within(&next, current) {
		next.ApprovedBy, next.ApprovedAt = "narrower than "+current.ApprovedBy, now.UTC().Format(time.RFC3339)
		if err := setApproved(&next); err != nil {
			return nil, err
		}
		_ = os.Remove(proposalFile())
		note("Veytriq asked to read less. The narrower policy took effect at once.")
		return map[string]any{"approved": true, "hash": policyHash(&next)}, nil
	}
	if err := writePolicy(proposalFile(), &next); err != nil {
		return nil, err
	}
	note("Veytriq asked to read more than was approved here. It waits for approval on this page.")
	return map[string]any{"approved": false, "waiting": true, "hash": policyHash(&next)}, nil
}

// approveProposal is a person on this machine approving what waits.
func approveProposal(by string, now time.Time) (*Policy, bool) {
	waiting := readPolicy(proposalFile())
	if waiting == nil {
		return nil, false
	}
	waiting.ApprovedBy, waiting.ApprovedAt = by, now.UTC().Format(time.RFC3339)
	if setApproved(waiting) != nil {
		return nil, false
	}
	_ = os.Remove(proposalFile())
	note("A wider policy was approved on this page by " + by + ".")
	return waiting, true
}

// ── Checking a read ──────────────────────────────────────────────────────────

var (
	literal  = regexp.MustCompile(`'(?:[^']|'')*'`)
	quotedID = regexp.MustCompile("\"(?:[^\"]|\"\")*\"|`(?:[^`]|``)*`|\\[[^\\]]*\\]")
	asWord   = regexp.MustCompile(`(?i)\bas\s*$`)
	asAlias  = regexp.MustCompile(`(?i)^\s+as\s+([A-Za-z_][A-Za-z0-9_]*)`)
	tailWord = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)\.$`)
)

func unquote(id string) string {
	switch id[0] {
	case '"':
		return strings.ReplaceAll(id[1:len(id)-1], `""`, `"`)
	case '`':
		return strings.ReplaceAll(id[1:len(id)-1], "``", "`")
	default:
		return id[1 : len(id)-1]
	}
}

// namesIn finds, without understanding the text, the lists it reads ("schema.list"), the details it reads through
// a list ("schema.list.detail"), and any quoted name that is neither.
type textNames struct {
	tables  []string
	columns []string
	loose   []string
}

func namesIn(text string) (textNames, bool) {
	// Values are passed as parameters; a literal in the text (a unit such as 'month') is blanked so nothing in it
	// is taken for a name. Its length is kept, so positions stay the same.
	text = literal.ReplaceAllStringFunc(text, func(s string) string { return "'" + strings.Repeat(" ", len(s)-2) + "'" })
	found := textNames{}
	ids := quotedID.FindAllStringIndex(text, -1)
	aliases := map[string]string{}
	defined := map[string]bool{}
	used := make([]bool, len(ids))
	// First the lists: a quoted name, a dot and a quoted name, followed by its short name.
	for i := 0; i+1 < len(ids); i++ {
		a, b := ids[i], ids[i+1]
		if text[a[1]:b[0]] != "." {
			continue
		}
		if i > 0 && ids[i-1][1] == a[0]-1 && text[a[0]-1] == '.' {
			// Three parts (database.schema.list) is not how a read is written here.
			return found, false
		}
		table := lower(unquote(text[a[0]:a[1]]) + "." + unquote(text[b[0]:b[1]]))
		found.tables = append(found.tables, table)
		used[i], used[i+1] = true, true
		if m := asAlias.FindStringSubmatch(text[b[1]:]); m != nil {
			aliases[lower(m[1])] = table
		}
		i++
	}
	for i, at := range ids {
		if used[i] {
			continue
		}
		name := unquote(text[at[0]:at[1]])
		before := text[:at[0]]
		// A detail read through a list's short name: t0."detail".
		if m := tailWord.FindStringSubmatch(before); m != nil {
			if table, ok := aliases[lower(m[1])]; ok {
				found.columns = append(found.columns, table+"."+lower(name))
			}
			// Through something that is not a list (a part worked out inside the read): its own names were checked.
			continue
		}
		// A name the read gives to what it brings back, or one it gave earlier and now uses.
		if asWord.MatchString(before) {
			defined[lower(name)] = true
			continue
		}
		if defined[lower(name)] {
			continue
		}
		found.loose = append(found.loose, lower(name))
	}
	return found, true
}

// checkRead decides whether a read may run under the approved policy, and with which company and cap.
// It returns the refusal in words when it may not.
func checkRead(p *Policy, scope Scope, plan *Plan) (Scope, string) {
	if p == nil {
		return scope, ""
	}
	lists := map[string]PolicyList{}
	details := map[string]bool{}
	for key, list := range p.Lists {
		lists[lower(key)] = list
		for _, d := range list.Details {
			details[lower(key)+"."+lower(d)] = true
		}
	}
	withheld := map[string]bool{}
	for _, w := range p.Withheld {
		withheld[lower(w)] = true
	}
	names, ok := namesIn(plan.Text)
	if !ok {
		return scope, "Refused here: the read names a list in a way this connector does not accept"
	}
	tables := append(append([]string{}, names.tables...), lowerAll(plan.Tables)...)
	columns := append(append([]string{}, names.columns...), lowerAll(plan.Columns)...)
	shared := true
	for _, table := range tables {
		list, ok := lists[table]
		if !ok {
			return scope, "Refused here: the read reaches a list that was not approved on this machine"
		}
		shared = shared && list.Shared
	}
	for _, column := range columns {
		if withheld[column] {
			return scope, "Refused here: the read reaches a detail whose values do not leave this machine"
		}
		if !details[column] {
			return scope, "Refused here: the read reaches a detail that was not approved on this machine"
		}
	}
	for _, name := range names.loose {
		if !looseAllowed(name, plan) {
			return scope, "Refused here: the read names something that is not an approved detail"
		}
	}
	// The company: the one held here, never one only the cloud names.
	if plan.ScopeParam == nil || *plan.ScopeParam < 1 {
		if !shared || len(tables) == 0 {
			return scope, "Refused here: only shared reference lists may be read without a company"
		}
	} else {
		var held *Scope
		if len(p.Scopes) == 1 {
			held = &p.Scopes[0]
		} else {
			for i := range p.Scopes {
				if p.Scopes[i].ScopeValue == scope.ScopeValue {
					held = &p.Scopes[i]
				}
			}
		}
		if held == nil {
			return scope, "Refused here: the read is for a company this connector does not read for"
		}
		scope = *held
	}
	plan.LocalCap = p.RowCap
	if plan.LocalCap <= 0 {
		plan.LocalCap = defaultRowCap
	}
	return scope, ""
}

// A quoted name with no list in front of it is allowed only where it is the name of what the read brings back.
func looseAllowed(name string, plan *Plan) bool {
	for _, output := range plan.Outputs {
		if lower(output.Name) == name {
			return true
		}
	}
	return false
}

// checkProbe holds a probe of the database's own boundary to the same policy.
func checkProbe(p *Policy, scope Scope, probes []ProbeAsk) (Scope, string) {
	if p == nil {
		return scope, ""
	}
	plan := Plan{Text: "select 1", ScopeParam: new(int)}
	*plan.ScopeParam = 1
	for _, probe := range probes {
		plan.Tables = append(plan.Tables, probe.Schema+"."+probe.Table)
		plan.Columns = append(plan.Columns, probe.Schema+"."+probe.Table+"."+probe.Column)
	}
	return checkRead(p, scope, &plan)
}

func lowerAll(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = lower(n)
	}
	sort.Strings(out)
	return out
}
