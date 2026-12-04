package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

// What may leave this computer (spec 34.4 and 34.5), set here only: Veytriq's cloud cannot loosen it. Every result
// the connector sends is checked against its typed contract before it goes: each output says what it is (an entry's
// value, a group's label, a total), and the result must have exactly that shape. On top of the contract, the owner
// may set here that entries stay on this computer (only totals leave), and a group size under which a total is
// withheld for everyone; where the rest would reveal a withheld group, more groups are withheld with it.
//
// Details marked personal have their values indexed here (as fingerprints, never the values, and never sent), so
// text can be screened before it leaves: text that holds one of those values is refused.

type Disclosure struct {
	// Entries stay on this computer: a read that would send any entry's value is refused; totals still leave.
	KeepEntries bool `json:"keepEntries,omitempty"`
	// A total over fewer entries than this is withheld, for everyone. 0 is none; otherwise 5 or more (34.4).
	MinGroup int `json:"minGroup,omitempty"`
	// Details whose values are indexed for screening text, written list.detail ("cv.client.name").
	Personal []string `json:"personal,omitempty"`
}

func disclosureFile() string    { return filepath.Join(folder(), "disclosure.json") }
func personalIndexFile() string { return filepath.Join(folder(), "personal-index.json") }

var disclosureHeld struct {
	sync.Mutex
	loaded bool
	now    Disclosure
}

func currentDisclosure() Disclosure {
	disclosureHeld.Lock()
	defer disclosureHeld.Unlock()
	if !disclosureHeld.loaded {
		if raw, err := os.ReadFile(disclosureFile()); err == nil {
			_ = json.Unmarshal(raw, &disclosureHeld.now)
		}
		disclosureHeld.loaded = true
	}
	return disclosureHeld.now
}

// setDisclosure checks and keeps what may leave. Personal details must be details approved here. It says in words
// what is wrong, or "" when it was kept.
func setDisclosure(d Disclosure, p *Policy) string {
	if d.MinGroup != 0 && (d.MinGroup < 5 || d.MinGroup > 1000) {
		return "The group size must be from 5 to 1000, or none."
	}
	seen := map[string]bool{}
	var personal []string
	for _, name := range d.Personal {
		name = lower(strings.TrimSpace(name))
		if name == "" || seen[name] {
			continue
		}
		if !approvedDetail(p, name) {
			return fmt.Sprintf("%s is not a detail approved on this computer.", name)
		}
		seen[name] = true
		personal = append(personal, name)
	}
	sort.Strings(personal)
	d.Personal = personal
	raw, _ := json.MarshalIndent(d, "", "  ")
	if err := os.MkdirAll(folder(), 0o700); err != nil {
		return "This could not be kept on this computer."
	}
	if err := os.WriteFile(disclosureFile(), raw, 0o600); err != nil {
		return "This could not be kept on this computer."
	}
	disclosureHeld.Lock()
	disclosureHeld.now, disclosureHeld.loaded = d, true
	disclosureHeld.Unlock()
	return ""
}

func approvedDetail(p *Policy, name string) bool {
	if p == nil {
		return false
	}
	at := strings.LastIndex(name, ".")
	if at < 1 {
		return false
	}
	list, ok := p.Lists[name[:at]]
	if !ok {
		for key, each := range p.Lists {
			if lower(key) == name[:at] {
				list, ok = each, true
			}
		}
	}
	if !ok {
		return false
	}
	for _, d := range list.Details {
		if lower(d) == name[at+1:] {
			return true
		}
	}
	return false
}

// Disclosed is what a read sends when this computer withheld groups: the lines that leave, and how many did not.
// A read that withheld nothing sends its lines alone, as before.
type Disclosed struct {
	Rows         [][]any `json:"rows"`
	WithheldHere int     `json:"withheldHere"`
}

// disclose checks a result against its contract and what may leave, before it is sent. It returns the lines that
// may leave and how many groups were withheld, or a refusal in words.
func disclose(d Disclosure, plan *Plan, rows [][]any) ([][]any, int, string) {
	if len(plan.Outputs) == 0 {
		if d.KeepEntries || d.MinGroup > 0 {
			return nil, 0, "Refused here: the read does not say what it brings back, so it cannot be checked"
		}
		return rows, 0, ""
	}
	values := 0
	for _, output := range plan.Outputs {
		switch output.Kind {
		case "value":
			values++
		case "dimension", "aggregate":
		default:
			return nil, 0, "Refused here: what the read brings back does not fit its contract"
		}
	}
	if plan.Aggregate == (values > 0) {
		return nil, 0, "Refused here: what the read brings back does not fit its contract"
	}
	width := len(plan.Outputs)
	if plan.Aggregate {
		width++ // the size of each group, always last
	}
	for _, row := range rows {
		if len(row) != width {
			return nil, 0, "Refused here: what the read brings back does not fit its contract"
		}
	}
	if !plan.Aggregate {
		if d.KeepEntries {
			return nil, 0, "Refused here: entries stay on this computer; only totals may leave"
		}
		return rows, 0, ""
	}
	if d.MinGroup <= 0 {
		return rows, 0, ""
	}
	size := func(row []any) float64 {
		switch v := row[len(row)-1].(type) {
		case float64:
			return v
		case int64:
			return float64(v)
		case int:
			return float64(v)
		case string:
			var n float64
			if _, err := fmt.Sscan(v, &n); err == nil {
				return n
			}
		}
		return -1 // a size that cannot be read is withheld
	}
	withheld := map[int]bool{}
	small := 0.0
	for i, row := range rows {
		if n := size(row); n < float64(d.MinGroup) {
			withheld[i] = true
			small += max(n, 0)
		}
	}
	// The rest must not reveal what was withheld: while the withheld groups together are fewer than the group size,
	// the smallest group still shown is withheld too.
	if len(withheld) > 0 {
		order := make([]int, 0, len(rows))
		for i := range rows {
			if !withheld[i] {
				order = append(order, i)
			}
		}
		sort.SliceStable(order, func(a, b int) bool { return size(rows[order[a]]) < size(rows[order[b]]) })
		for _, i := range order {
			if small >= float64(d.MinGroup) {
				break
			}
			withheld[i] = true
			small += size(rows[i])
		}
	}
	kept := make([][]any, 0, len(rows)-len(withheld))
	for i, row := range rows {
		if !withheld[i] {
			kept = append(kept, row)
		}
	}
	return kept, len(withheld), ""
}

// The index of personal values: a fingerprint of each value, as words written plainly, kept on this computer only.

var personalHeld struct {
	sync.Mutex
	loaded bool
	set    map[string]bool
	built  string
	values int
}

type personalIndex struct {
	Built  string   `json:"built"`
	Values int      `json:"values"`
	Hashes []string `json:"hashes"`
}

// words is text as plain lower-case words, so "Ada  LOVELACE," and "ada lovelace" are the same.
func words(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '@' })
}

func fingerprint(ws []string) string {
	sum := sha256.Sum256([]byte("veytriq-personal\x00" + strings.Join(ws, " ")))
	return hex.EncodeToString(sum[:16])
}

// A value is indexed when it is worth screening: at least three characters and not a bare number of fewer than
// five digits (a count, a year), which would refuse ordinary text.
func worthScreening(ws []string) bool {
	joined := strings.Join(ws, "")
	if len([]rune(joined)) < 3 {
		return false
	}
	digits := true
	for _, r := range joined {
		digits = digits && unicode.IsDigit(r)
	}
	return !digits || len(joined) >= 5
}

const longestValue = 6 // words

func loadPersonal() {
	personalHeld.Lock()
	defer personalHeld.Unlock()
	if personalHeld.loaded {
		return
	}
	personalHeld.loaded = true
	personalHeld.set = map[string]bool{}
	raw, err := os.ReadFile(personalIndexFile())
	if err != nil {
		return
	}
	var idx personalIndex
	if json.Unmarshal(raw, &idx) == nil {
		for _, h := range idx.Hashes {
			personalHeld.set[h] = true
		}
		personalHeld.built, personalHeld.values = idx.Built, idx.Values
	}
}

// keepPersonal replaces the index with the fingerprints of these values.
func keepPersonal(values []string, at time.Time) error {
	set := map[string]bool{}
	for _, v := range values {
		ws := words(v)
		if len(ws) == 0 || len(ws) > longestValue || !worthScreening(ws) {
			continue
		}
		set[fingerprint(ws)] = true
	}
	hashes := make([]string, 0, len(set))
	for h := range set {
		hashes = append(hashes, h)
	}
	sort.Strings(hashes)
	idx := personalIndex{Built: at.UTC().Format(time.RFC3339), Values: len(hashes), Hashes: hashes}
	raw, _ := json.Marshal(idx)
	if err := os.MkdirAll(folder(), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(personalIndexFile(), raw, 0o600); err != nil {
		return err
	}
	personalHeld.Lock()
	personalHeld.loaded, personalHeld.set, personalHeld.built, personalHeld.values = true, set, idx.Built, idx.Values
	personalHeld.Unlock()
	return nil
}

// screen says how many personal values a text holds: every run of up to six words is looked up.
func screen(text string) int {
	loadPersonal()
	personalHeld.Lock()
	defer personalHeld.Unlock()
	ws := words(text)
	found := 0
	for i := range ws {
		for n := 1; n <= longestValue && i+n <= len(ws); n++ {
			if personalHeld.set[fingerprint(ws[i:i+n])] {
				found++
			}
		}
	}
	return found
}

// buildPersonal reads the values of each personal detail on this computer, for every company read here, and keeps
// their fingerprints. The reads are the connector's own, written from names approved here and quoted for the
// engine; nothing is sent.
func buildPersonal(ctx context.Context, reader Reader, engine string, d Disclosure, p *Policy, at time.Time) (int, error) {
	q := quoteFor(engine)
	var values []string
	for _, name := range d.Personal {
		if !approvedDetail(p, name) {
			continue
		}
		parts := strings.Split(name, ".")
		column := parts[len(parts)-1]
		target := ""
		for _, part := range parts[:len(parts)-1] {
			if target != "" {
				target += "."
			}
			target += q(part)
		}
		text := fmt.Sprintf("select distinct %s from %s", q(column), target)
		if engine == "sqlserver" {
			text = fmt.Sprintf("select distinct top 200000 %s from %s", q(column), target)
		} else {
			text += " limit 200000"
		}
		// Under each company read here, so the database's own boundary holds as it does for any read.
		scopes := p.Scopes
		if len(scopes) == 0 {
			scopes = []Scope{{}}
		}
		for _, scope := range scopes {
			rows, err := reader.RunPlan(ctx, scope, Plan{Text: text, TimeoutMs: 60_000, LocalCap: 200_000})
			if err != nil {
				return 0, fmt.Errorf("%s could not be read: %s", name, shortReason(err))
			}
			for _, row := range rows {
				if len(row) == 1 && row[0] != nil {
					values = append(values, fmt.Sprint(row[0]))
				}
			}
		}
	}
	if err := keepPersonal(values, at); err != nil {
		return 0, err
	}
	personalHeld.Lock()
	defer personalHeld.Unlock()
	return personalHeld.values, nil
}
