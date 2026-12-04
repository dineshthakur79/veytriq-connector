package main

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	_ "github.com/microsoft/go-mssqldb"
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

// The script is written for a database administrator to run as a whole. Here it is cut into its statements so each can
// be run in turn: comment lines are dropped and the placeholder password is replaced by the one the test chose.
func grantsStatements(script, password string) []string {
	var kept []string
	for _, line := range strings.Split(script, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			kept = append(kept, line)
		}
	}
	var out []string
	for _, statement := range strings.Split(strings.ReplaceAll(strings.Join(kept, "\n"), "<choose a password>", password), ";") {
		if strings.TrimSpace(statement) != "" {
			out = append(out, strings.TrimSpace(statement))
		}
	}
	return out
}

// What the login made by the script must and must not be able to do, the same on every engine: read the approved
// details of the approved list; be refused a detail that was not approved, a detail that was withheld, another list,
// and every kind of change. Each refusal must be the database saying no, not some other failure.
func checkTheLoginHolds(t *testing.T, db *sql.DB, list, other string) {
	t.Helper()
	if _, err := db.Exec("select id, org_id, city from " + list); err != nil {
		t.Fatalf("approved details could not be read: %v", err)
	}
	refused := map[string]string{
		"a detail that was not approved": "select name from " + list,
		"a detail that was withheld":     "select tax_number from " + list,
		"every detail of the list":       "select * from " + list,
		"another list":                   "select * from " + other,
		"an insert":                      "insert into " + list + " (id, org_id, city) values (99, 1, 'x')",
		"an update":                      "update " + list + " set city = 'x'",
		"a delete":                       "delete from " + list,
	}
	for what, statement := range refused {
		if _, err := db.Exec(statement); err == nil {
			t.Errorf("the database let the login through on %s: %s", what, statement)
		} else if !strings.Contains(strings.ToLower(err.Error()), "denied") {
			t.Errorf("%s was refused for another reason: %v", what, err)
		}
	}
}

// The same proof on a real MySQL (VEYTRIQ_GRANTS_MYSQL: an administrator's address, for example
// root:password@tcp(127.0.0.1:3306)/). MySQL has no rollback for making users, so the test makes its own database
// and login and removes both at the end, even when it fails. Skipped without the address.
func TestTheGrantsScriptHoldsOnARealMySQL(t *testing.T) {
	dsn := os.Getenv("VEYTRIQ_GRANTS_MYSQL")
	if dsn == "" {
		t.Skip("VEYTRIQ_GRANTS_MYSQL is not set")
	}
	admin, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	suffix := time.Now().UnixNano() % 1_000_000
	schema := fmt.Sprintf("veytriq_grants_test_%d", suffix)
	login := fmt.Sprintf("veytriq_grants_test_%d", suffix)
	password := fmt.Sprintf("Vq-test-%d-pw", suffix)
	defer func() {
		admin.Exec("drop user if exists '" + login + "'@'%'")
		admin.Exec("drop database if exists `" + schema + "`")
	}()
	for _, statement := range []string{
		"create database `" + schema + "`",
		"create table `" + schema + "`.site (id int primary key, org_id int, city varchar(40), name varchar(40), tax_number varchar(40))",
		"create table `" + schema + "`.person (id int primary key, name varchar(40))",
		"insert into `" + schema + "`.site values (1, 1, 'Leeds', 'North', '123')",
		"insert into `" + schema + "`.person values (1, 'Ann')",
	} {
		if _, err := admin.Exec(statement); err != nil {
			t.Fatalf("the test's own data could not be made: %v", err)
		}
	}
	policy := Policy{
		Lists:    map[string]PolicyList{schema + ".site": {Details: []string{"id", "org_id", "city", "tax_number"}}},
		Withheld: []string{schema + ".site.tax_number"},
	}
	script, err := grantsScript("mysql", &policy, login)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range grantsStatements(script, password) {
		if _, err := admin.Exec(statement); err != nil {
			t.Fatalf("the script did not run: %v\n%s", err, script)
		}
	}
	config, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.User, config.Passwd, config.DBName = login, password, ""
	user, err := sql.Open("mysql", config.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer user.Close()
	checkTheLoginHolds(t, user, "`"+schema+"`.site", "`"+schema+"`.person")
}

// The same proof on a real SQL Server (VEYTRIQ_GRANTS_MSSQL: an administrator's address, for example
// sqlserver://sa:password@127.0.0.1:1433). The test makes its own database and login and removes both at the end,
// even when it fails. Skipped without the address.
func TestTheGrantsScriptHoldsOnARealSQLServer(t *testing.T) {
	dsn := os.Getenv("VEYTRIQ_GRANTS_MSSQL")
	if dsn == "" {
		t.Skip("VEYTRIQ_GRANTS_MSSQL is not set")
	}
	base, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	open := func(user *url.Userinfo, database string) *sql.DB {
		u := *base
		u.User = user
		q := u.Query()
		if database != "" {
			q.Set("database", database)
		}
		u.RawQuery = q.Encode()
		db, err := sql.Open("sqlserver", u.String())
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	admin := open(base.User, "master")
	defer admin.Close()
	suffix := time.Now().UnixNano() % 1_000_000
	database := fmt.Sprintf("veytriq_grants_test_%d", suffix)
	login := fmt.Sprintf("veytriq_grants_test_%d", suffix)
	password := fmt.Sprintf("Vq-test-%d-Pw!x", suffix)
	defer func() {
		admin.Exec("if db_id('" + database + "') is not null begin alter database [" + database + "] set single_user with rollback immediate; drop database [" + database + "] end")
		admin.Exec("if exists (select 1 from sys.server_principals where name = '" + login + "') drop login [" + login + "]")
	}()
	if _, err := admin.Exec("create database [" + database + "]"); err != nil {
		t.Fatalf("the test's own database could not be made: %v", err)
	}
	inside := open(base.User, database)
	defer inside.Close()
	// One connection only, so that every statement runs in the same database.
	inside.SetMaxOpenConns(1)
	for _, statement := range []string{
		"create schema cv",
		"create table cv.site (id int primary key, org_id int, city varchar(40), name varchar(40), tax_number varchar(40))",
		"create table cv.person (id int primary key, name varchar(40))",
		"insert into cv.site values (1, 1, 'Leeds', 'North', '123')",
		"insert into cv.person values (1, 'Ann')",
	} {
		if _, err := inside.Exec(statement); err != nil {
			t.Fatalf("the test's own data could not be made: %v", err)
		}
	}
	policy := Policy{
		Lists:    map[string]PolicyList{"cv.site": {Details: []string{"id", "org_id", "city", "tax_number"}}},
		Withheld: []string{"cv.site.tax_number"},
	}
	script, err := grantsScript("sqlserver", &policy, login)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range grantsStatements(script, password) {
		if _, err := inside.Exec(statement); err != nil {
			t.Fatalf("the script did not run: %v\n%s", err, script)
		}
	}
	user := open(url.UserPassword(login, password), database)
	defer user.Close()
	checkTheLoginHolds(t, user, "cv.site", "cv.person")
}
