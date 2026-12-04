package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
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
	// What the system says of itself, by class (34.4). Each stays here until the owner lets it leave here:
	// C1 sizes (entries per list) leave rounded to two significant figures;
	Sizes bool `json:"sizes,omitempty"`
	// C3 ranges (when a list was last written) leave as years only;
	Ranges bool `json:"ranges,omitempty"`
	// C4 code lists (the rules and starting values that list codes) leave as written;
	Codes bool `json:"codes,omitempty"`
	// C7 what is written in the system (its comments, and the text of its views and routines) leaves as written.
	// C0 structure leaves for the lists approved here; C8 secrets never leave, whatever is chosen.
	Notes bool `json:"notes,omitempty"`
}

// disclosureFrom is what the page asked to keep: every choice it shows, the classes of what a system says of itself
// included. A choice left out stays as it is by default, which keeps it here.
func disclosureFrom(in map[string]any) Disclosure {
	var d Disclosure
	d.KeepEntries, _ = in["keepEntries"].(bool)
	if n, ok := in["minGroup"].(float64); ok {
		d.MinGroup = int(n)
	}
	if list, ok := in["personal"].([]any); ok {
		for _, each := range list {
			if name, ok := each.(string); ok {
				d.Personal = append(d.Personal, name)
			}
		}
	}
	d.Sizes, _ = in["sizes"].(bool)
	d.Ranges, _ = in["ranges"].(bool)
	d.Codes, _ = in["codes"].(bool)
	d.Notes, _ = in["notes"].(bool)
	return d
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

// The classes of what a system says of itself (34.4): which choice above lets each part leave.
var selfClass = map[string]string{
	"comments": "C7", "views": "C7", "routines": "C7",
	"checks": "C4", "defaults": "C4",
	"counts":  "C1",
	"uniques": "C0", "indexes": "C0", "computed": "C0",
}

func (d Disclosure) lets(class string) bool {
	switch class {
	case "C0":
		return true
	case "C1":
		return d.Sizes
	case "C4":
		return d.Codes
	case "C7":
		return d.Notes
	}
	return false
}

// Secrets written into a system's own code (a password in a routine, a key in a view) never leave (C8).
var secretWritten = regexp.MustCompile(`(?i)((?:password|passwd|pwd|secret|api[_-]?key|access[_-]?key|token|private[_-]?key)\s*(?:=|:|=>|\bas\b|\bis\b)?\s*)('[^']*'|"[^"]*"|[^\s,;)]+)`)

func withoutSecrets(text string) string {
	return secretWritten.ReplaceAllString(text, "${1}[kept here]")
}

// approvedList says whether a list, named as the system names it (no schema), was approved here.
func approvedList(p *Policy, name string) bool {
	name = lower(name)
	for key := range p.Lists {
		key = lower(key)
		if key == name || strings.HasSuffix(key, "."+name) {
			return true
		}
	}
	return false
}

// discloseSelf keeps of what a system says of itself only what may leave: by class, as chosen here, and once a
// policy is approved only about the lists it approves. Before any approval (while the owner is still choosing), the
// structure leaves so a policy can be proposed; the classes hold all the same.
func discloseSelf(d Disclosure, p *Policy, answer map[string]any) map[string]any {
	out := map[string]any{}
	for kind, value := range answer {
		class, typed := selfClass[kind]
		items, isList := value.([]map[string]any)
		if !typed || !isList {
			out[kind] = value
			continue
		}
		kept := []map[string]any{}
		withheld := 0
		for _, item := range items {
			if !d.lets(class) {
				withheld++
				continue
			}
			if list, named := item["list"].(string); named && p != nil && !approvedList(p, list) {
				withheld++
				continue
			}
			if kind == "views" && p != nil && !approvedList(p, fmt.Sprint(item["name"])) {
				withheld++
				continue
			}
			copied := map[string]any{}
			for k, v := range item {
				copied[k] = v
			}
			for _, field := range []string{"definition", "text", "rule", "value", "formula"} {
				if text, ok := copied[field].(string); ok {
					copied[field] = withoutSecrets(text)
				}
			}
			if kind == "counts" {
				if n, ok := copied["rows"].(int64); ok {
					copied["rows"] = int64(twoFigures(float64(n)))
				}
				if w, ok := copied["lastWritten"].(string); ok && d.Ranges && len(w) >= 4 {
					copied["lastWritten"] = w[:4]
				} else {
					delete(copied, "lastWritten")
				}
			}
			kept = append(kept, copied)
		}
		out[kind] = kept
		if withheld > 0 {
			held, _ := out["keptHere"].(map[string]int)
			if held == nil {
				held = map[string]int{}
			}
			held[kind] = withheld
			out["keptHere"] = held
		}
	}
	return out
}

// twoFigures rounds a size to two significant figures (C1, 34.4): 1,234 is 1,200; 87 stays 87.
func twoFigures(n float64) float64 {
	if n == 0 {
		return 0
	}
	scale := math.Pow(10, math.Floor(math.Log10(math.Abs(n)))-1)
	if scale < 1 {
		return math.Round(n)
	}
	return math.Round(n/scale) * scale
}

// discloseSizes is what leaves of counts asked for (C1): rounded, or only whether there are any.
func discloseSizes(d Disclosure, counts []float64) []float64 {
	out := make([]float64, len(counts))
	for i, n := range counts {
		switch {
		case d.Sizes:
			out[i] = twoFigures(n)
		case n > 0:
			out[i] = 1
		}
	}
	return out
}

// Totals already sent, by where they went (34.4, RES-020): what a total was of, the group, the read that made it
// (a fingerprint of its text and values) and how many entries it covered. Kept here only, never sent.
type sentTotal struct {
	Of   string  `json:"of"`
	Read string  `json:"read"`
	Size float64 `json:"size"`
	At   string  `json:"at"`
}

const sentTotalsMost = 20000

func totalsFile() string { return filepath.Join(folder(), "totals-sent.json") }

// totalsHeld serialises this process's answers; totalsLock serialises processes sharing the folder (a second door
// started on the same computer, or the same folder mounted by two containers). The record is read afresh under both
// for every answer, so no process answers from a stale copy, and it is replaced whole (written aside, then renamed),
// so a stop part-way through never leaves half a record behind.
var totalsHeld sync.Mutex

const totalsLockStale = 30 * time.Second

func totalsLockFile() string { return filepath.Join(folder(), "totals-sent.lock") }

// lockTotals takes the folder's lock, waiting up to ten seconds. A lock older than totalsLockStale was left by a
// process that stopped while holding it, and is taken over.
func lockTotals() (func(), error) {
	if err := os.MkdirAll(folder(), 0o700); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		f, err := os.OpenFile(totalsLockFile(), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			f.Close()
			return func() { _ = os.Remove(totalsLockFile()) }, nil
		}
		if !os.IsExist(err) {
			return nil, err
		}
		if info, statErr := os.Stat(totalsLockFile()); statErr == nil && time.Since(info.ModTime()) > totalsLockStale {
			_ = os.Remove(totalsLockFile())
			continue
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// readTotals reads the record. A record that cannot be read (changed by hand, or from an older door) is set aside
// beside it, never silently dropped, and the record starts again.
func readTotals() map[string][]sentTotal {
	all := map[string][]sentTotal{}
	raw, err := os.ReadFile(totalsFile())
	if err != nil {
		return all
	}
	if json.Unmarshal(raw, &all) != nil {
		_ = os.Rename(totalsFile(), totalsFile()+".unreadable-"+time.Now().UTC().Format("20060102T150405Z"))
		return map[string][]sentTotal{}
	}
	return all
}

func writeTotals(all map[string][]sentTotal) error {
	raw, err := json.Marshal(all)
	if err != nil {
		return err
	}
	aside := totalsFile() + ".writing"
	if err := os.WriteFile(aside, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(aside, totalsFile())
}

// discloseRepeated withholds a group whose total, set beside one already sent to the same place for the same group
// by a different read, would show fewer entries than the group size: "all" against "all but one". The same read
// asked again (the same question tomorrow) is not held against itself. It records what it lets go.
func discloseRepeated(d Disclosure, to string, plan *Plan, rows [][]any, now time.Time) ([][]any, int) {
	if d.MinGroup <= 0 || !plan.Aggregate || len(rows) == 0 {
		return rows, 0
	}
	names := []string{}
	dims := []int{}
	for i, output := range plan.Outputs {
		names = append(names, output.Kind+":"+output.Name)
		if output.Kind == "dimension" {
			dims = append(dims, i)
		}
	}
	tables := append([]string{}, plan.Tables...)
	sort.Strings(tables)
	base := strings.Join(tables, ",") + "|" + strings.Join(names, ",")
	readSum := sha256.Sum256([]byte(fmt.Sprintf("%s|%v", plan.Text, plan.Params)))
	read := hex.EncodeToString(readSum[:8])
	totalsHeld.Lock()
	defer totalsHeld.Unlock()
	unlock, err := lockTotals()
	if err != nil {
		// Without the record, nothing can be checked against what went before: every group is withheld this once.
		return [][]any{}, len(rows)
	}
	defer unlock()
	all := readTotals()
	sent := all[to]
	kept := make([][]any, 0, len(rows))
	withheld := 0
	at := now.UTC().Format("2006-01-02T15:04:05Z")
	for _, row := range rows {
		label := make([]string, 0, len(dims))
		for _, i := range dims {
			label = append(label, fmt.Sprint(row[i]))
		}
		ofSum := sha256.Sum256([]byte(base + "|" + strings.Join(label, "\x1f")))
		of := hex.EncodeToString(ofSum[:12])
		size := -1.0
		switch v := row[len(row)-1].(type) {
		case float64:
			size = v
		case int64:
			size = float64(v)
		case int:
			size = float64(v)
		}
		refused := false
		for _, before := range sent {
			if before.Of == of && before.Read != read {
				if gap := math.Abs(before.Size - size); gap > 0 && gap < float64(d.MinGroup) {
					refused = true
					break
				}
			}
		}
		if refused {
			withheld++
			continue
		}
		kept = append(kept, row)
		sent = append(sent, sentTotal{Of: of, Read: read, Size: size, At: at})
	}
	if len(sent) > sentTotalsMost {
		sent = sent[len(sent)-sentTotalsMost:]
	}
	all[to] = sent
	if writeTotals(all) != nil {
		// What cannot be remembered is not sent: a later read could not be checked against it.
		return [][]any{}, len(rows)
	}
	return kept, withheld
}
