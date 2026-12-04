package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// The database's own floor (spec 34.5): the script grants exactly what was approved here, never a withheld detail.
func TestTheGrantsScriptGrantsOnlyWhatWasApprovedHere(t *testing.T) {
	policy, _, _ := readFixture(t)
	policy.Withheld = []string{"cv.person.national_id"}
	policy.Lists["cv.person"] = PolicyList{Details: []string{"id", "org_id", "city", "national_id"}}
	for _, engine := range []string{"postgresql", "mysql", "sqlserver"} {
		script, err := grantsScript(engine, &policy, "veytriq_reader")
		if err != nil {
			t.Fatalf("%s: %v", engine, err)
		}
		for name := range policy.Lists {
			table := strings.SplitN(name, ".", 2)[1]
			if !strings.Contains(script, table) {
				t.Errorf("%s: the approved list %s is not granted", engine, name)
			}
		}
		grantLines := []string{}
		for _, line := range strings.Split(script, "\n") {
			if strings.HasPrefix(line, "GRANT SELECT") {
				grantLines = append(grantLines, line)
			}
		}
		if len(grantLines) != len(policy.Lists) {
			t.Errorf("%s: %d grants for %d lists", engine, len(grantLines), len(policy.Lists))
		}
		for _, line := range grantLines {
			if strings.Contains(line, "national_id") {
				t.Errorf("%s: a withheld detail was granted: %s", engine, line)
			}
			if strings.Contains(line, "payroll") || strings.Contains(line, "api_credential") {
				t.Errorf("%s: a list that was not approved was granted: %s", engine, line)
			}
		}
		if strings.Contains(script, "GRANT ALL") || strings.Contains(script, "INSERT") || strings.Contains(script, "UPDATE") {
			t.Errorf("%s: the script grants more than reading", engine)
		}
		if !strings.Contains(script, "<choose a password>") {
			t.Errorf("%s: the script must leave the password to the administrator", engine)
		}
	}
	pg, _ := grantsScript("postgresql", &policy, "veytriq_reader")
	if !strings.Contains(pg, `GRANT SELECT ("city", "id", "org_id") ON "cv"."person" TO "veytriq_reader";`) {
		t.Errorf("the person list was not granted as approved:\n%s", pg)
	}
	if !strings.Contains(pg, "default_transaction_read_only = on") || !strings.Contains(pg, `GRANT USAGE ON SCHEMA "cv"`) {
		t.Errorf("the PostgreSQL login is not read-only or cannot reach its schema:\n%s", pg)
	}
}

func TestTheGrantsScriptRefusesWhatItCannotWriteSafely(t *testing.T) {
	policy, _, _ := readFixture(t)
	if _, err := grantsScript("postgresql", &policy, `x"; drop table cv.person; --`); err == nil {
		t.Error("a login name that is not a plain name was accepted")
	}
	if _, err := grantsScript("postgresql", nil, "veytriq_reader"); err == nil {
		t.Error("a script was written with nothing approved")
	}
	odd := Policy{Lists: map[string]PolicyList{`cv.we"ird`: {Details: []string{`a"b`}}}}
	pg, _ := grantsScript("postgresql", &odd, "r")
	if !strings.Contains(pg, `"we""ird"`) || !strings.Contains(pg, `"a""b"`) {
		t.Errorf("a name holding a quote was not written safely:\n%s", pg)
	}
	ms, _ := grantsScript("sqlserver", &Policy{Lists: map[string]PolicyList{"dbo.t]x": {Details: []string{"c"}}}}, "r")
	if !strings.Contains(ms, "[t]]x]") {
		t.Errorf("a SQL Server name holding ] was not written safely:\n%s", ms)
	}
}

// The script, run by a database administrator on a real PostgreSQL inside a transaction that is rolled back: the
// login it makes reads an approved detail and is refused one that was not approved. Needs a login that may make
// logins (VEYTRIQ_GRANTS_DB, for example postgres:///veytriq_source?host=/tmp); skipped without one.
func TestTheGrantsScriptHoldsOnARealDatabase(t *testing.T) {
	url := os.Getenv("VEYTRIQ_GRANTS_DB")
	if url == "" {
		t.Skip("VEYTRIQ_GRANTS_DB is not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	policy := Policy{Lists: map[string]PolicyList{"cv.site": {Details: []string{"id", "org_id", "city"}}}}
	login := fmt.Sprintf("veytriq_grants_test_%d", time.Now().UnixNano()%1_000_000)
	script, err := grantsScript("postgresql", &policy, login)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, strings.ReplaceAll(script, "<choose a password>", "not-used-"+login)); err != nil {
		t.Fatalf("the script did not run: %v\n%s", err, script)
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf(`set local role %q`, login)); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "savepoint s"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "select city from cv.site limit 1"); err != nil {
		t.Fatalf("an approved detail could not be read: %v", err)
	}
	for _, refused := range []string{"select name from cv.site limit 1", "select * from cv.person limit 1", "select secret from cv.api_credential limit 1"} {
		if _, err := tx.Exec(ctx, refused); err == nil {
			t.Errorf("the database let the login read what was not approved: %s", refused)
		} else if !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("%s was refused for another reason: %v", refused, err)
		}
		if _, err := tx.Exec(ctx, "rollback to savepoint s"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(ctx, "update cv.site set city = city where false"); err == nil {
		t.Error("the login could change data")
	}
}
