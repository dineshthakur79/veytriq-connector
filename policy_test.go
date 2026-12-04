package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// What Veytriq's compiler really writes, and the policy Veytriq would send for it: written by
// a script of Veytriq's own repository (packages/connectors/scripts/connector-plans.ts).
type fixturePlan struct {
	Engine     string       `json:"engine"`
	Text       string       `json:"text"`
	Tables     []string     `json:"tables"`
	Columns    []string     `json:"columns"`
	ScopeParam *int         `json:"scopeParam"`
	Outputs    []PlanOutput `json:"outputs"`
	Aggregate  bool         `json:"aggregate"`
}

func readFixture(t *testing.T) (Policy, string, []fixturePlan) {
	t.Helper()
	raw, err := os.ReadFile("testdata/plans.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Policy Policy        `json:"policy"`
		Hash   string        `json:"hash"`
		Plans  []fixturePlan `json:"plans"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	return f.Policy, f.Hash, f.Plans
}

func asPlan(f fixturePlan) Plan {
	p := Plan{Text: f.Text, ScopeParam: f.ScopeParam, Tables: f.Tables, Columns: f.Columns, Aggregate: f.Aggregate}
	for _, o := range f.Outputs {
		p.Outputs = append(p.Outputs, PlanOutput{Name: o.Name, Kind: o.Kind})
	}
	return p
}

func TestEveryReadVeytriqWritesPassesThePolicyItSends(t *testing.T) {
	policy, hash, plans := readFixture(t)
	if got := policyHash(&policy); got != hash {
		t.Fatalf("the connector and Veytriq disagree on the policy's fingerprint: %s and %s", got, hash)
	}
	if len(plans) < 30 {
		t.Fatalf("only %d reads in the fixture", len(plans))
	}
	for _, f := range plans {
		plan := asPlan(f)
		scope, refused := checkRead(&policy, Scope{ScopeValue: "org-b"}, &plan)
		if refused != "" {
			t.Errorf("%s: %s\n%s", f.Engine, refused, f.Text)
			continue
		}
		if scope.ScopeValue != "org-b" || scope.Setting == nil || *scope.Setting != "app.org_id" {
			t.Errorf("%s: the company was not the one held here: %+v", f.Engine, scope)
		}
		if plan.LocalCap != policy.RowCap {
			t.Errorf("%s: the cap held here was not applied: %d", f.Engine, plan.LocalCap)
		}
	}
}

// A hostile cloud (RES-022): another company, an unapproved detail, a withheld detail, an unapproved list, a name
// slipped in with no list, a read with no company. Each is refused by the connector itself.
func TestAHostileCloudIsRefusedByTheConnector(t *testing.T) {
	policy, _, plans := readFixture(t)
	var honest fixturePlan
	for _, f := range plans {
		if f.Engine == "postgresql" && strings.Contains(f.Text, `"cv"."site" as t1`) {
			honest = f
		}
	}
	if honest.Text == "" {
		t.Fatal("no read of sites in the fixture")
	}
	try := func(name string, scope Scope, change func(p *Plan), with *Policy) string {
		plan := asPlan(honest)
		change(&plan)
		_, refused := checkRead(with, scope, &plan)
		if refused == "" {
			t.Errorf("%s was not refused", name)
		}
		return refused
	}
	same := func(*Plan) {}
	if said := try("another company", Scope{ScopeValue: "org-c"}, same, &policy); !strings.Contains(said, "company") {
		t.Errorf("another company was refused for the wrong reason: %s", said)
	}
	try("a detail that was not approved, named in the text", Scope{ScopeValue: "org-a"}, func(p *Plan) {
		p.Text = strings.Replace(p.Text, `t1."name"`, `t1."secret_notes"`, 1)
	}, &policy)
	try("a detail that was not approved, named by the plan", Scope{ScopeValue: "org-a"}, func(p *Plan) {
		p.Columns = append(p.Columns, "cv.site.secret_notes")
	}, &policy)
	try("a list that was not approved", Scope{ScopeValue: "org-a"}, func(p *Plan) {
		p.Text = strings.Replace(p.Text, `"cv"."site"`, `"cv"."payroll"`, 1)
	}, &policy)
	try("a name slipped in with no list in front of it", Scope{ScopeValue: "org-a"}, func(p *Plan) {
		p.Text = strings.Replace(p.Text, `t1."name"`, `"national_id"`, 1)
	}, &policy)
	try("a read with no company over a company's list", Scope{ScopeValue: "org-a"}, func(p *Plan) {
		p.ScopeParam = nil
	}, &policy)
	withheld := policy
	withheld.Withheld = []string{"cv.site.name"}
	if said := try("a detail whose values do not leave", Scope{ScopeValue: "org-a"}, same, &withheld); !strings.Contains(said, "do not leave") {
		t.Errorf("a withheld detail was refused for the wrong reason: %s", said)
	}

	// With one company held here, whatever company is sent, the one held here is read.
	one := policy
	one.Scopes = policy.Scopes[:1]
	plan := asPlan(honest)
	scope, refused := checkRead(&one, Scope{ScopeValue: "org-z", Level: "B"}, &plan)
	if refused != "" || scope.ScopeValue != policy.Scopes[0].ScopeValue {
		t.Errorf("the company held here was not the one read: %+v %s", scope, refused)
	}
}

func TestAWiderPolicyWaitsForAPersonHere(t *testing.T) {
	t.Setenv("VEYTRIQ_CONNECTOR_HOME", t.TempDir())
	policyHeld.loaded, policyHeld.approved = false, nil
	t.Cleanup(func() { policyHeld.loaded, policyHeld.approved = false, nil })
	policy, _, _ := readFixture(t)
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

	// The first policy, with none approved yet, waits.
	answer, err := propose(policy, now)
	if err != nil || answer["approved"] != false || answer["waiting"] != true || approvedPolicy() != nil {
		t.Fatalf("the first policy did not wait: %v %v", answer, err)
	}
	if _, ok := approveProposal("Dana at the clinic", now); !ok || approvedPolicy() == nil {
		t.Fatal("approving on this machine did not put the policy in force")
	}

	// Asking for a further list waits; what is in force stays.
	wider := policy
	wider.Lists = map[string]PolicyList{}
	for k, v := range policy.Lists {
		wider.Lists[k] = v
	}
	wider.Lists["cv.payroll"] = PolicyList{Details: []string{"id", "salary"}}
	answer, _ = propose(wider, now)
	if answer["waiting"] != true {
		t.Fatalf("a wider policy did not wait: %v", answer)
	}
	if _, ok := approvedPolicy().Lists["cv.payroll"]; ok {
		t.Fatal("a wider policy took effect without a person approving it")
	}

	// Asking for less takes effect at once.
	narrower := policy
	narrower.Lists = map[string]PolicyList{"cv.visit": policy.Lists["cv.visit"]}
	answer, _ = propose(narrower, now)
	if answer["approved"] != true || len(approvedPolicy().Lists) != 1 {
		t.Fatalf("a narrower policy did not take effect: %v", answer)
	}

	// A higher cap is wider.
	higher := narrower
	higher.RowCap = narrower.RowCap * 10
	if answer, _ = propose(higher, now); answer["waiting"] != true {
		t.Fatalf("a higher cap did not wait: %v", answer)
	}
}

func TestAReadStopsAtTheCapHeldHere(t *testing.T) {
	policy, _, plans := readFixture(t)
	policy.RowCap = 7
	plan := asPlan(plans[0])
	plan.LocalCap = 0
	if _, refused := checkRead(&policy, Scope{ScopeValue: "org-a"}, &plan); refused != "" || plan.LocalCap != 7 {
		t.Fatalf("the cap held here was not set: %d %s", plan.LocalCap, refused)
	}
}
