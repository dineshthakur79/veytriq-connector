package main

import (
	"context"
	"os"
	"strings"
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
