package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

func freshDisclosure(t *testing.T) {
	t.Helper()
	t.Setenv("VEYTRIQ_CONNECTOR_HOME", t.TempDir())
	reset := func() {
		disclosureHeld.loaded, disclosureHeld.now = false, Disclosure{}
		personalHeld.loaded, personalHeld.set, personalHeld.built, personalHeld.values = false, nil, "", 0
	}
	reset()
	t.Cleanup(reset)
}

// rowsFor makes lines of the width a plan's contract says, with a size last where the read is grouped.
func rowsFor(p Plan, sizes ...float64) [][]any {
	var rows [][]any
	for _, size := range sizes {
		row := make([]any, len(p.Outputs))
		for i := range row {
			row[i] = "x"
		}
		if p.Aggregate {
			row = append(row, size)
		}
		rows = append(rows, row)
	}
	return rows
}

// Every read Veytriq's compiler writes fits its contract here, for each kind of database: a grouped read is all
// labels and totals with the size last, a read of entries is all values.
func TestEveryReadVeytriqWritesFitsItsContract(t *testing.T) {
	_, _, plans := readFixture(t)
	entries, totals := 0, 0
	for _, f := range plans {
		p := asPlan(f)
		if _, _, refused := disclose(Disclosure{}, &p, rowsFor(p, 40, 30)); refused != "" {
			t.Fatalf("%s: %s\n%s", f.Engine, refused, f.Text)
		}
		_, _, refused := disclose(Disclosure{KeepEntries: true}, &p, rowsFor(p, 40, 30))
		if p.Aggregate {
			totals++
			if refused != "" {
				t.Fatalf("totals were refused with entries kept here: %s", refused)
			}
		} else {
			entries++
			if !strings.Contains(refused, "entries stay on this computer") {
				t.Fatalf("a read of entries left with entries kept here: %s", f.Text)
			}
		}
	}
	if entries == 0 || totals == 0 {
		t.Fatalf("the fixture should hold both kinds of read: %d entries, %d totals", entries, totals)
	}
}

func TestAResultThatDoesNotFitItsContractIsRefused(t *testing.T) {
	grouped := Plan{Aggregate: true, Outputs: []PlanOutput{{Name: "site.name", Kind: "dimension"}, {Name: "visits", Kind: "aggregate"}}}
	for name, c := range map[string]struct {
		plan Plan
		rows [][]any
	}{
		"a line one wider than said":      {grouped, [][]any{{"a", 1.0, 20.0, "extra"}}},
		"a grouped read without a size":   {grouped, [][]any{{"a", 1.0}}},
		"an output of no known kind":      {Plan{Outputs: []PlanOutput{{Name: "x", Kind: "secret"}}}, [][]any{{"v"}}},
		"values in a read said grouped":   {Plan{Aggregate: true, Outputs: []PlanOutput{{Name: "x", Kind: "value"}}}, nil},
		"totals in a read said not to be": {Plan{Outputs: []PlanOutput{{Name: "n", Kind: "aggregate"}}}, nil},
	} {
		if _, _, refused := disclose(Disclosure{}, &c.plan, c.rows); !strings.Contains(refused, "does not fit its contract") {
			t.Errorf("%s: %q", name, refused)
		}
	}
	// A read that does not say what it brings back cannot be checked where anything is held back.
	if _, _, refused := disclose(Disclosure{MinGroup: 11}, &Plan{}, [][]any{{1.0}}); refused == "" {
		t.Error("a read with no outputs left although a group size is set")
	}
}

func TestSmallGroupsAreWithheldAndCannotBeWorkedOutFromTheRest(t *testing.T) {
	p := Plan{Aggregate: true, Outputs: []PlanOutput{{Name: "site.name", Kind: "dimension"}, {Name: "visits", Kind: "aggregate"}}}
	rows := [][]any{{"North", 50.0, 50.0}, {"Quay", 3.0, 3.0}, {"Mill", 20.0, 20.0}, {"Dock", 12.0, 12.0}}
	kept, withheld, refused := disclose(Disclosure{MinGroup: 11}, &p, rows)
	if refused != "" {
		t.Fatal(refused)
	}
	// Quay (3) is under 11. Alone it could be worked out from a total, so the smallest shown, Dock (12), goes with it.
	if withheld != 2 || len(kept) != 2 || kept[0][0] != "North" || kept[1][0] != "Mill" {
		t.Fatalf("kept %v, withheld %d", kept, withheld)
	}
	// Withheld groups that together reach the size need nothing more.
	rows = [][]any{{"A", 1.0, 6.0}, {"B", 1.0, 7.0}, {"C", 1.0, 30.0}}
	if kept, withheld, _ := disclose(Disclosure{MinGroup: 11}, &p, rows); withheld != 2 || len(kept) != 1 {
		t.Fatalf("kept %v, withheld %d", kept, withheld)
	}
	// A single total over too few is withheld; a size written as text is read; one that cannot be read is withheld.
	total := Plan{Aggregate: true, Outputs: []PlanOutput{{Name: "n", Kind: "aggregate"}}}
	if kept, _, _ := disclose(Disclosure{MinGroup: 5}, &total, [][]any{{4.0, 4.0}}); len(kept) != 0 {
		t.Fatal("a total over four entries left with a group size of five")
	}
	if kept, _, _ := disclose(Disclosure{MinGroup: 5}, &total, [][]any{{9.0, "9"}}); len(kept) != 1 {
		t.Fatal("a size written as text was not read")
	}
	if kept, _, _ := disclose(Disclosure{MinGroup: 5}, &total, [][]any{{9.0, nil}}); len(kept) != 0 {
		t.Fatal("a size that cannot be read was let out")
	}
	// No group size: everything leaves, as before.
	if kept, withheld, _ := disclose(Disclosure{}, &p, [][]any{{"Quay", 3.0, 3.0}}); withheld != 0 || len(kept) != 1 {
		t.Fatal("a group was withheld with no group size set")
	}
}

func TestWhatMayLeaveIsSetHereAndChecked(t *testing.T) {
	freshDisclosure(t)
	policy, _, _ := readFixture(t)
	if said := setDisclosure(Disclosure{MinGroup: 3}, &policy); !strings.Contains(said, "5 to 1000") {
		t.Errorf("a group size of 3 was kept: %q", said)
	}
	if said := setDisclosure(Disclosure{Personal: []string{"cv.person.password"}}, &policy); !strings.Contains(said, "not a detail approved") {
		t.Errorf("a detail never approved was kept as personal: %q", said)
	}
	if said := setDisclosure(Disclosure{KeepEntries: true, MinGroup: 11, Personal: []string{" CV.Organisation.Name ", "cv.organisation.name"}}, &policy); said != "" {
		t.Fatal(said)
	}
	disclosureHeld.loaded = false // read back from the file, as after a restart
	got := currentDisclosure()
	if !got.KeepEntries || got.MinGroup != 11 || len(got.Personal) != 1 || got.Personal[0] != "cv.organisation.name" {
		t.Fatalf("%+v", got)
	}
}

func TestTextIsScreenedForPersonalValuesWithoutKeepingThem(t *testing.T) {
	freshDisclosure(t)
	if err := keepPersonal([]string{"Ada Lovelace", "ada@example.com", "Northfield Centre", "12", "2024", "Jo", "4471234567"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	for text, holds := range map[string]bool{
		"How many visits did ADA  lovelace have?":   true,
		"Send it to ada@example.com please":         true,
		"Visits at northfield centre last month":    true,
		"Who called from 4471234567?":               true,
		"How many visits in 2024, top 12 by site?":  false, // short numbers are not screened: they are counts and years
		"What did Jo say?":                          false, // two letters are too short to screen
		"How many visits were there at each site?":  false,
		"Northfield alone is a word, not the value": false,
	} {
		if got := screen(text) > 0; got != holds {
			t.Errorf("%q: holds a personal value %v, want %v", text, got, holds)
		}
	}
	// The index keeps fingerprints only: no value is written down, and it survives a restart.
	raw, err := os.ReadFile(personalIndexFile())
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"ada", "lovelace", "example", "northfield", "4471234567"} {
		if strings.Contains(strings.ToLower(string(raw)), value) {
			t.Fatalf("the index holds %q as written", value)
		}
	}
	personalHeld.loaded = false
	if screen("ada lovelace") != 1 {
		t.Fatal("the index was not read back from this computer")
	}
}

// A reader that answers the connector's own reads of personal values, and records what it was asked.
type valuesReader struct {
	Reader
	asked []string
	under []string
}

func (r *valuesReader) RunPlan(_ context.Context, scope Scope, plan Plan) ([][]any, error) {
	r.asked = append(r.asked, plan.Text)
	r.under = append(r.under, scope.ScopeValue)
	if scope.ScopeValue == "org-a" {
		return [][]any{{"Quayside Care"}, {nil}}, nil
	}
	return [][]any{{"Mill Lane Clinic"}}, nil
}

func TestThePersonalIndexIsReadHereUnderEachCompany(t *testing.T) {
	freshDisclosure(t)
	policy, _, _ := readFixture(t)
	reader := &valuesReader{}
	n, err := buildPersonal(context.Background(), reader, "postgresql", Disclosure{Personal: []string{"cv.organisation.name"}}, &policy, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 || len(reader.asked) != 2 || reader.under[0] != "org-a" || reader.under[1] != "org-b" {
		t.Fatalf("%d values; asked %v under %v", n, reader.asked, reader.under)
	}
	if want := `select distinct "name" from "cv"."organisation" limit 200000`; reader.asked[0] != want || !readOnlyStatement(reader.asked[0]) {
		t.Fatalf("asked %q", reader.asked[0])
	}
	if screen("visits at quayside care") != 1 || screen("mill lane clinic") != 1 {
		t.Fatal("the values read were not indexed")
	}
}

func TestWhatASystemSaysOfItselfLeavesByClass(t *testing.T) {
	answer := map[string]any{
		"unreadable": []string{},
		"comments":   []map[string]any{{"list": "client", "text": "Clients we bill"}, {"list": "payroll", "text": "Salaries"}},
		"views":      []map[string]any{{"name": "client", "definition": "select * from client where password = 'hunter2'"}},
		"routines":   []map[string]any{{"name": "connect", "kind": "function", "definition": "conn := 'host=db password=s3cret'; api_key: abc123"}},
		"checks":     []map[string]any{{"list": "client", "rule": "status in ('A','B')"}},
		"defaults":   []map[string]any{{"list": "client", "detail": "status", "value": "'A'"}},
		"counts":     []map[string]any{{"list": "client", "rows": int64(1234), "lastWritten": "2026-11-30"}, {"list": "payroll", "rows": int64(87)}},
		"indexes":    []map[string]any{{"list": "client", "details": []string{"name"}, "unique": false}, {"list": "payroll", "details": []string{"pay"}}},
	}
	policy := &Policy{Lists: map[string]PolicyList{"cv.client": {Details: []string{"name", "status"}}}}
	// Nothing chosen: only structure of approved lists leaves.
	got := discloseSelf(Disclosure{}, policy, answer)
	for _, kind := range []string{"comments", "views", "routines", "checks", "defaults", "counts"} {
		if n := len(got[kind].([]map[string]any)); n != 0 {
			t.Errorf("%s left with nothing chosen: %d", kind, n)
		}
	}
	if idx := got["indexes"].([]map[string]any); len(idx) != 1 || idx[0]["list"] != "client" {
		t.Errorf("structure of a list not approved left, or of one approved did not: %v", idx)
	}
	if held := got["keptHere"].(map[string]int); held["counts"] != 2 || held["indexes"] != 1 {
		t.Errorf("what was kept here was not said: %v", held)
	}
	// Everything chosen: sizes rounded, the year only, secrets never, lists not approved still not at all.
	got = discloseSelf(Disclosure{Sizes: true, Ranges: true, Codes: true, Notes: true}, policy, answer)
	counts := got["counts"].([]map[string]any)
	if len(counts) != 1 || counts[0]["rows"] != int64(1200) || counts[0]["lastWritten"] != "2026" {
		t.Errorf("sizes and ranges did not leave as their classes say: %v", counts)
	}
	if text := got["views"].([]map[string]any)[0]["definition"].(string); strings.Contains(text, "hunter2") {
		t.Errorf("a secret written in a view left: %s", text)
	}
	if text := got["routines"].([]map[string]any)[0]["definition"].(string); strings.Contains(text, "s3cret") || strings.Contains(text, "abc123") || !strings.Contains(text, "[kept here]") {
		t.Errorf("a secret written in a routine left: %s", text)
	}
	if c := got["comments"].([]map[string]any); len(c) != 1 || c[0]["text"] != "Clients we bill" {
		t.Errorf("notes of a list not approved left, or of one approved did not: %v", c)
	}
	// Ranges not chosen: the date does not leave at all.
	if c := discloseSelf(Disclosure{Sizes: true}, policy, answer)["counts"].([]map[string]any); c[0]["lastWritten"] != nil {
		t.Errorf("a date left with ranges kept here: %v", c)
	}
	// Sizes asked for one by one: rounded, or only whether there are any.
	if got := discloseSizes(Disclosure{Sizes: true}, []float64{0, 7, 87, 1234, 98765}); fmt.Sprint(got) != "[0 7 87 1200 99000]" {
		t.Errorf("sizes rounded as %v", got)
	}
	if got := discloseSizes(Disclosure{}, []float64{0, 7, 1234}); fmt.Sprint(got) != "[0 1 1]" {
		t.Errorf("sizes kept here left as %v", got)
	}
}

func TestAskingTwiceDoesNotRevealAWithheldGroup(t *testing.T) {
	t.Setenv("VEYTRIQ_CONNECTOR_HOME", t.TempDir())
	d := Disclosure{MinGroup: 11}
	all := Plan{Text: "select sum(amount), count(*) from invoice", Tables: []string{"invoice"}, Aggregate: true, Outputs: []PlanOutput{{Name: "amount", Kind: "aggregate"}}}
	butOne := all
	butOne.Text = "select sum(amount), count(*) from invoice where id <> $1"
	butOne.Params = []any{"inv-42"}
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	if kept, withheld := discloseRepeated(d, "https://cloud", &all, [][]any{{91000.0, 120.0}}, now); withheld != 0 || len(kept) != 1 {
		t.Fatal("the first total was withheld")
	}
	// All but one entry, beside all: the difference is one entry's amount. Refused.
	if kept, withheld := discloseRepeated(d, "https://cloud", &butOne, [][]any{{90200.0, 119.0}}, now); withheld != 1 || len(kept) != 0 {
		t.Fatalf("all but one was let out beside all: %v", kept)
	}
	// The same question asked again is not held against itself; a difference of the group size or more is fine.
	if _, withheld := discloseRepeated(d, "https://cloud", &all, [][]any{{91500.0, 121.0}}, now); withheld != 0 {
		t.Error("the same read asked again was withheld")
	}
	far := all
	far.Text = "select sum(amount), count(*) from invoice where year = 2025"
	if _, withheld := discloseRepeated(d, "https://cloud", &far, [][]any{{40000.0, 60.0}}, now); withheld != 0 {
		t.Error("a total far from any sent was withheld")
	}
	// Remembered across a restart (the record is read afresh for every answer), and per destination: another place
	// has had nothing.
	if _, withheld := discloseRepeated(d, "https://cloud", &butOne, [][]any{{90200.0, 119.0}}, now); withheld != 1 {
		t.Error("what was sent was forgotten after a restart")
	}
	if _, withheld := discloseRepeated(d, "https://elsewhere", &butOne, [][]any{{90200.0, 119.0}}, now); withheld != 0 {
		t.Error("a total sent to one place was held against another")
	}
	// With no group size, as before, nothing is held back or remembered.
	if _, withheld := discloseRepeated(Disclosure{}, "https://cloud", &butOne, [][]any{{1.0, 1.0}}, now); withheld != 0 {
		t.Error("withheld with no group size")
	}
}

// The record holds when answers come at once, when another process shares the folder, when a door stopped holding
// the lock, and when the record cannot be read or written.
func TestTheRecordOfTotalsSentHoldsUnderStrain(t *testing.T) {
	home := t.TempDir()
	t.Setenv("VEYTRIQ_CONNECTOR_HOME", home)
	d := Disclosure{MinGroup: 11}
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	plan := func(i int) Plan {
		return Plan{Text: fmt.Sprintf("select sum(amount), count(*) from invoice where id <> $%d", i), Tables: []string{"invoice"}, Aggregate: true, Outputs: []PlanOutput{{Name: "amount", Kind: "aggregate"}}}
	}
	// Forty different reads at once, each a total one entry apart from the next: only totals at least the group size
	// apart from every other one let out may leave, whatever the order they ran in.
	var wg sync.WaitGroup
	var mu sync.Mutex
	let := []float64{}
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			p := plan(i)
			size := float64(100 + i)
			if kept, _ := discloseRepeated(d, "https://cloud", &p, [][]any{{1.0, size}}, now); len(kept) == 1 {
				mu.Lock()
				let = append(let, size)
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	sort.Float64s(let)
	for i := 1; i < len(let); i++ {
		if let[i]-let[i-1] < 11 {
			t.Fatalf("two totals fewer than the group size apart both left: %v", let)
		}
	}
	if len(let) < 2 {
		t.Errorf("legitimate totals far apart were withheld: %v", let)
	}
	// Another process sharing the folder wrote to the record: this one answers from it, not from a copy of its own.
	other := map[string][]sentTotal{}
	raw, _ := os.ReadFile(totalsFile())
	_ = json.Unmarshal(raw, &other)
	p := plan(500)
	probe := [][]any{{1.0, 600.0}}
	ofKept, _ := discloseRepeated(d, "https://cloud", &p, probe, now)
	if len(ofKept) != 1 {
		t.Fatal("a fresh total was withheld")
	}
	_ = os.WriteFile(totalsFile(), raw, 0o600) // the other process's record, without the 600 just let out
	all := readTotals()
	all["https://cloud"] = append(all["https://cloud"], sentTotal{Of: all["https://cloud"][0].Of, Read: "other-process", Size: 700, At: "2026-12-04T10:00:00Z"})
	_ = writeTotals(all)
	q := plan(501)
	if kept, withheld := discloseRepeated(d, "https://cloud", &q, [][]any{{1.0, 699.0}}, now); withheld != 1 || len(kept) != 0 {
		t.Error("a total sent by another process sharing the folder was not seen")
	}
	// A lock left by a door that stopped holding it is taken over once stale; a fresh one is waited for.
	_ = os.WriteFile(totalsLockFile(), nil, 0o600)
	old := time.Now().Add(-time.Minute)
	_ = os.Chtimes(totalsLockFile(), old, old)
	r := plan(502)
	if _, withheld := discloseRepeated(d, "https://cloud", &r, [][]any{{1.0, 900.0}}, now); withheld != 0 {
		t.Error("a stale lock blocked answers")
	}
	// A record that cannot be read is set aside beside it, not lost.
	_ = os.WriteFile(totalsFile(), []byte("{half"), 0o600)
	s := plan(503)
	discloseRepeated(d, "https://cloud", &s, [][]any{{1.0, 1000.0}}, now)
	if aside, _ := filepath.Glob(totalsFile() + ".unreadable-*"); len(aside) != 1 {
		t.Error("an unreadable record was not set aside")
	}
	// What cannot be remembered is not sent. Not as root (a server build): root writes into a read-only folder.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		_ = os.Chmod(home, 0o500)
		defer os.Chmod(home, 0o700)
		u := plan(504)
		if kept, withheld := discloseRepeated(d, "https://cloud", &u, [][]any{{1.0, 2000.0}}, now); len(kept) != 0 || withheld != 1 {
			t.Error("a total left though it could not be remembered")
		}
	}
}

func TestThePageKeepsEveryChoiceItShows(t *testing.T) {
	var in map[string]any
	if err := json.Unmarshal([]byte(`{"keepEntries":true,"minGroup":11,"personal":["gymdesk.mbr_mast.mbr_nm"],"sizes":true,"ranges":false,"codes":true,"notes":false}`), &in); err != nil {
		t.Fatal(err)
	}
	got := disclosureFrom(in)
	want := Disclosure{KeepEntries: true, MinGroup: 11, Personal: []string{"gymdesk.mbr_mast.mbr_nm"}, Sizes: true, Codes: true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("kept %+v, want %+v", got, want)
	}
	// Nothing said is nothing let out.
	if !reflect.DeepEqual(disclosureFrom(map[string]any{}), Disclosure{}) {
		t.Fatal("an empty choice let something out")
	}
}
