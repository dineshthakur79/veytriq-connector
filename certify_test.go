package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	_ "github.com/microsoft/go-mssqldb"
)

// The administrator's own connection, to count and to make and remove the read-only login: every value as text.
type certifyAdmin interface {
	exec(ctx context.Context, text string) error
	lines(text string) ([][]*string, error)
	close()
}

type sqlAdmin struct {
	db   *sql.DB
	conn *sql.Conn
}

func (a *sqlAdmin) exec(ctx context.Context, text string) error {
	_, err := a.conn.ExecContext(ctx, text)
	return err
}

func (a *sqlAdmin) lines(text string) ([][]*string, error) {
	rows, err := a.conn.QueryContext(context.Background(), text)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	width, _ := rows.Columns()
	var out [][]*string
	for rows.Next() {
		cells := make([]sql.NullString, len(width))
		targets := make([]any, len(width))
		for i := range cells {
			targets[i] = &cells[i]
		}
		if err := rows.Scan(targets...); err != nil {
			return nil, err
		}
		line := make([]*string, len(width))
		for i, cell := range cells {
			if cell.Valid {
				line[i] = &cell.String
			}
		}
		out = append(out, line)
	}
	return out, rows.Err()
}

func (a *sqlAdmin) close() { a.conn.Close(); a.db.Close() }

type pgAdmin struct{ conn *pgx.Conn }

func (a *pgAdmin) exec(ctx context.Context, text string) error {
	_, err := a.conn.Exec(ctx, text)
	return err
}

func (a *pgAdmin) lines(text string) ([][]*string, error) {
	rows, err := a.conn.Query(context.Background(), text, pgx.QueryResultFormats{pgx.TextFormatCode})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][]*string
	for rows.Next() {
		raw := rows.RawValues()
		line := make([]*string, len(raw))
		for i, value := range raw {
			if value != nil {
				text := string(value)
				line[i] = &text
			}
		}
		out = append(out, line)
	}
	return out, rows.Err()
}

func (a *pgAdmin) close() { a.conn.Close(context.Background()) }

func openSQLAdmin(t *testing.T, driver, dsn string) certifyAdmin {
	t.Helper()
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatalf("the administrator could not connect: %v", err)
	}
	return &sqlAdmin{db, conn}
}

// Certification of the door against real database engines holding public sample datasets the product was never
// tuned on (testdata/certify/DATASETS.md): Pagila on PostgreSQL, Sakila on MySQL, Chinook on SQL Server. Everything
// is driven through the door's own code paths (carryOut, the readers, the grants script, the policy and the
// disclosure checks), and every figure is compared with what the database itself says.
//
// Each engine is skipped unless its administrator's address is set:
//
//	VEYTRIQ_CERTIFY_PG     postgres://postgres:password@127.0.0.1:5432/pagila
//	VEYTRIQ_CERTIFY_MYSQL  root:password@tcp(127.0.0.1:3306)/sakila
//	VEYTRIQ_CERTIFY_MSSQL  sqlserver://sa:password@127.0.0.1:1433?database=Chinook
//
// The administrator's login is used to count, to make a read-only login with the grants script (removed at the
// end), and to show that a login that can write is refused. VEYTRIQ_CERTIFY_SUMMARY, if set, names a file a
// table of results is appended to (the workflow points it at the run's summary).

// A check of the real data: the door's values for one detail of one list, set beside what the database says.
type valueCheck struct {
	list, detail string
	// sum: the numbers add up to the database's own sum. nulls: as many empty values. bools: yes/no values.
	// moments: instants written the standard way. dates: calendar dates. binary: bytes, as many in all.
	// texts: the same values, each as often, as the database gives them as text.
	// kinds: only logged: the kinds of value the door hands on for the detail, and the kind its structure says.
	kind string
}

// An echo: a value made in the database from a value sent, read back through the door.
type echo struct {
	expr  string // the expression, with %s where the value's placeholder goes (or none)
	param any
	want  any // nil with observe set: only logged
	// observe: the value is logged, not checked (how the door hands on a kind it has no rule for).
	observe bool
}

type certifyCase struct {
	engine      string
	schema      string
	settings    Settings
	admin       certifyAdmin
	quote       func(string) string
	placeholder func(n int) string
	oneRow      func(exprs, list string) string
	textOf      func(column string) string
	binaryLen   func(column string) string
	// The catalogue as the database itself gives it: one line per list and detail.
	catalogue string
	// The list not approved, the detail withheld (list, detail), the list grouped and its key, the big list.
	notApproved        string
	withheldList       string
	withheldDetail     string
	groupList, groupBy string
	groupKey           string
	bigList            string
	values             []valueCheck
	echoes             []echo
	floorDenied        []string // words the database uses when it refuses a login
	shapes             []string // details holding shapes on a map, which the door refuses to send: "list.detail"
	summary            []string
}

func certifyCases(t *testing.T) []*certifyCase {
	var cases []*certifyCase
	dq := func(id string) string { return `"` + strings.ReplaceAll(id, `"`, `""`) + `"` }
	if dsn := os.Getenv("VEYTRIQ_CERTIFY_PG"); dsn != "" {
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatal(err)
		}
		port, _ := strconv.Atoi(u.Port())
		password, _ := u.User.Password()
		conn, err := pgx.Connect(context.Background(), dsn)
		if err != nil {
			t.Fatalf("the administrator could not connect: %v", err)
		}
		admin := &pgAdmin{conn}
		cases = append(cases, &certifyCase{
			engine: "postgresql", schema: "public", admin: admin, quote: dq,
			settings:    Settings{Engine: "postgresql", Server: u.Hostname(), Port: port, Database: strings.TrimPrefix(u.Path, "/"), User: u.User.Username(), Password: password},
			placeholder: func(n int) string { return "$" + strconv.Itoa(n) },
			oneRow:      func(exprs, list string) string { return "select " + exprs + " from " + list + " as l limit 1" },
			textOf:      func(c string) string { return c + "::text" },
			binaryLen:   func(c string) string { return "coalesce(sum(octet_length(" + c + ")), 0)" },
			catalogue: `select c.relname::text, a.attname::text from pg_class c join pg_attribute a on a.attrelid = c.oid
				where c.relnamespace = 'public'::regnamespace and c.relkind in ('r', 'p', 'v', 'm') and a.attnum > 0 and not a.attisdropped`,
			notApproved: "staff", withheldList: "customer", withheldDetail: "email",
			groupList: "film", groupBy: "length", groupKey: "film_id", bigList: "rental",
			values: []valueCheck{
				{"payment", "amount", "sum"}, {"film", "rental_rate", "sum"}, {"film", "replacement_cost", "sum"},
				{"rental", "return_date", "nulls"}, {"address", "address2", "nulls"},
				{"customer", "activebool", "bools"}, {"rental", "rental_date", "moments"}, {"payment", "payment_date", "moments"},
				{"customer", "create_date", "dates"}, {"film", "title", "texts"}, {"film", "special_features", "texts"},
				{"film", "rating", "texts"}, {"film", "fulltext", "texts"}, {"actor_info", "film_info", "texts"},
			},
			echoes: []echo{
				{expr: "%s::text", param: "Ünïcødé 東京 مرحبا ☃ 🎬", want: "Ünïcødé 東京 مرحبا ☃ 🎬"},
				{expr: "%s::uuid", param: "0f8fb7a4-1c2d-4e5f-8a9b-0c1d2e3f4a5b", want: "0f8fb7a4-1c2d-4e5f-8a9b-0c1d2e3f4a5b"},
				{expr: "decode(%s, 'hex')", param: "00ff10", want: map[string]any{"type": "Buffer", "data": []any{0, 255, 16}}},
				{expr: "%s::timestamptz", param: "2026-03-29 01:30:00+05:30", want: "2026-03-28T20:00:00.000Z"},
				{expr: "%s::numeric(12,2)", param: "12345.67", want: 12345.67},
				{expr: "%s::boolean", param: true, want: true},
				{expr: "null::integer", want: nil},
				{expr: "%s::date", param: "2024-02-29", want: "2024-02-29"},
				{expr: "%s::jsonb", param: `{"a": "ü", "n": 1.5}`, want: map[string]any{"a": "ü", "n": 1.5}},
				{expr: "%s::money", param: "12345.67", want: 12345.67},
				{expr: "%s::money", param: "-1234567.89", want: -1234567.89},
				{expr: "%s::timestamp", param: "2026-07-01 12:00:00", want: "2026-07-01T12:00:00.000Z"},
				{expr: "%s::timetz", param: "10:00:00+02", observe: true},
				{expr: "%s::interval", param: "1 day 02:00", observe: true},
			},
			floorDenied: []string{"permission denied", "read-only transaction"},
		})
	}
	if dsn := os.Getenv("VEYTRIQ_CERTIFY_MYSQL"); dsn != "" {
		config, err := mysql.ParseDSN(dsn)
		if err != nil {
			t.Fatal(err)
		}
		host, portText, _ := net.SplitHostPort(config.Addr)
		port, _ := strconv.Atoi(portText)
		admin := openSQLAdmin(t, "mysql", dsn)
		cases = append(cases, &certifyCase{
			engine: "mysql", schema: config.DBName, admin: admin, quote: backtick,
			settings:    Settings{Engine: "mysql", Server: host, Port: port, Database: config.DBName, User: config.User, Password: config.Passwd},
			placeholder: func(n int) string { return ":p" + strconv.Itoa(n) },
			oneRow:      func(exprs, list string) string { return "select " + exprs + " from " + list + " as l limit 1" },
			textOf:      func(c string) string { return "cast(" + c + " as char)" },
			binaryLen:   func(c string) string { return "coalesce(sum(length(" + c + ")), 0)" },
			catalogue:   "select table_name, column_name from information_schema.columns where table_schema = database()",
			notApproved: "store", withheldList: "customer", withheldDetail: "email",
			groupList: "film", groupBy: "length", groupKey: "film_id", bigList: "rental",
			values: []valueCheck{
				{"payment", "amount", "sum"}, {"film", "rental_rate", "sum"}, {"film", "release_year", "sum"},
				{"rental", "return_date", "nulls"}, {"film", "original_language_id", "nulls"}, {"address", "address2", "nulls"},
				{"rental", "rental_date", "moments"}, {"payment", "last_update", "moments"},
				{"staff", "picture", "binary"}, {"film", "special_features", "texts"}, {"film", "rating", "texts"},
				{"film", "title", "texts"}, {"film_text", "description", "texts"},
				{"customer", "active", "bools"}, {"film", "release_year", "kinds"},
			},
			echoes: []echo{
				{expr: "cast(%s as char)", param: "Ünïcødé 東京 مرحبا ☃ 🎬", want: "Ünïcødé 東京 مرحبا ☃ 🎬"},
				{expr: "unhex(%s)", param: "00FF10", want: map[string]any{"type": "Buffer", "data": []any{0, 255, 16}}},
				{expr: "cast(%s as decimal(12,2))", param: "12345.67", want: 12345.67},
				{expr: "cast(null as signed)", want: nil},
				{expr: "cast(%s as date)", param: "2024-02-29", want: "2024-02-29"},
				{expr: "cast(%s as json)", param: `{"a": "ü", "n": 1.5}`, want: map[string]any{"a": "ü", "n": 1.5}},
				{expr: "cast(%s as datetime)", param: "2026-03-29 01:30:00+05:30", observe: true},
				{expr: "b'1'", observe: true},
				{expr: "cast('10:00:00' as time)", observe: true},
				{expr: "uuid_to_bin(%s)", param: "0f8fb7a4-1c2d-4e5f-8a9b-0c1d2e3f4a5b", observe: true},
			},
			floorDenied: []string{"denied", "read only transaction"},
			shapes:      []string{"address.location"},
		})
	}
	if dsn := os.Getenv("VEYTRIQ_CERTIFY_MSSQL"); dsn != "" {
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatal(err)
		}
		port, _ := strconv.Atoi(u.Port())
		password, _ := u.User.Password()
		admin := openSQLAdmin(t, "sqlserver", dsn)
		cases = append(cases, &certifyCase{
			engine: "sqlserver", schema: "dbo", admin: admin, quote: bracket,
			settings:    Settings{Engine: "sqlserver", Server: u.Hostname(), Port: port, Database: u.Query().Get("database"), User: u.User.Username(), Password: password},
			placeholder: func(n int) string { return "@p" + strconv.Itoa(n) },
			oneRow:      func(exprs, list string) string { return "select top 1 " + exprs + " from " + list + " as l" },
			textOf:      func(c string) string { return "cast(" + c + " as nvarchar(max))" },
			binaryLen:   func(c string) string { return "coalesce(sum(cast(datalength(" + c + ") as bigint)), 0)" },
			catalogue: `select o.name, c.name from sys.objects o join sys.columns c on c.object_id = o.object_id
				where o.type in ('U', 'V') and o.is_ms_shipped = 0 and schema_name(o.schema_id) = 'dbo'`,
			notApproved: "Employee", withheldList: "Customer", withheldDetail: "Email",
			groupList: "Track", groupBy: "AlbumId", groupKey: "TrackId", bigList: "PlaylistTrack",
			values: []valueCheck{
				{"InvoiceLine", "UnitPrice", "sum"}, {"Invoice", "Total", "sum"}, {"Track", "Milliseconds", "sum"},
				{"Customer", "Company", "nulls"}, {"Invoice", "BillingState", "nulls"}, {"Track", "Composer", "nulls"},
				{"Artist", "Name", "texts"}, {"Album", "Title", "texts"}, {"Track", "Name", "texts"}, {"Customer", "City", "texts"},
				{"Invoice", "InvoiceDate", "moments"},
			},
			echoes: []echo{
				{expr: "cast(%s as nvarchar(100))", param: "Ünïcødé 東京 مرحبا ☃ 🎬", want: "Ünïcødé 東京 مرحبا ☃ 🎬"},
				{expr: "cast(%s as uniqueidentifier)", param: "0f8fb7a4-1c2d-4e5f-8a9b-0c1d2e3f4a5b", want: "0F8FB7A4-1C2D-4E5F-8A9B-0C1D2E3F4A5B"},
				{expr: "convert(varbinary(10), %s, 2)", param: "00FF10", want: map[string]any{"type": "Buffer", "data": []any{0, 255, 16}}},
				{expr: "cast(%s as datetimeoffset)", param: "2026-03-29 01:30:00 +05:30", want: "2026-03-28T20:00:00.000Z"},
				{expr: "cast(%s as decimal(12,2))", param: "12345.67", want: 12345.67},
				{expr: "cast(%s as money)", param: "12345.67", want: 12345.67},
				{expr: "cast(1 as bit)", want: true},
				{expr: "cast(null as int)", want: nil},
				{expr: "cast(%s as date)", param: "2024-02-29", want: "2024-02-29"},
				{expr: "cast(%s as datetime2)", param: "2026-07-01 12:34:56.789", want: "2026-07-01T12:34:56.789Z"},
				{expr: "cast(%s as datetime2)", param: "2026-07-01 00:00:00", want: "2026-07-01T00:00:00.000Z"},
				{expr: "cast(%s as datetime)", param: "2026-07-01 00:00:00", want: "2026-07-01T00:00:00.000Z"},
				{expr: "cast(%s as smalldatetime)", param: "2026-07-01 00:00:00", want: "2026-07-01T00:00:00.000Z"},
				{expr: "cast(%s as time)", param: "10:00:00", observe: true},
				{expr: "cast(%s as xml)", param: "<a>ü</a>", observe: true},
			},
			floorDenied: []string{"denied"},
		})
	}
	return cases
}

func TestCertifyTheDoorOnPublicDatasets(t *testing.T) {
	cases := certifyCases(t)
	if len(cases) == 0 {
		t.Skip("none of VEYTRIQ_CERTIFY_PG, VEYTRIQ_CERTIFY_MYSQL or VEYTRIQ_CERTIFY_MSSQL is set")
	}
	for _, c := range cases {
		t.Run(c.engine, func(t *testing.T) {
			defer c.admin.close()
			defer c.writeSummary(t)
			c.run(t)
		})
	}
}

func (c *certifyCase) list(name string) string { return c.quote(c.schema) + "." + c.quote(name) }
func (c *certifyCase) key(name string) string  { return c.schema + "." + name }

func (c *certifyCase) note(t *testing.T, check, figure string) {
	t.Helper()
	t.Logf("%s: %s", check, figure)
	c.summary = append(c.summary, fmt.Sprintf("%s\x00%s\x00%s", check, figure, t.Name()))
}

// door carries out one read as Veytriq would send it, through carryOut, and checks the answer can be sent as JSON.
func (c *certifyCase) door(t *testing.T, reader Reader, plan Plan) ([][]any, int, error) {
	t.Helper()
	args, _ := json.Marshal(map[string]any{"scope": Scope{}, "plan": plan})
	out, err := carryOut(context.Background(), reader, job{ID: "certify", Method: "runPlan", Args: args, to: "certify.example"})
	if err != nil {
		return nil, 0, err
	}
	if _, err := json.Marshal(out); err != nil {
		t.Fatalf("the answer could not be written to be sent: %v", err)
	}
	switch v := out.(type) {
	case [][]any:
		return v, 0, nil
	case Disclosed:
		return v.Rows, v.WithheldHere, nil
	}
	t.Fatalf("an answer of an unexpected shape: %T", out)
	return nil, 0, nil
}

func structureFrom(t *testing.T, reader Reader) structure {
	t.Helper()
	out, err := carryOut(context.Background(), reader, job{ID: "certify", Method: "readStructure"})
	if err != nil {
		t.Fatalf("the structure could not be read: %v", err)
	}
	found, ok := out.(structure)
	if !ok {
		t.Fatalf("the structure came back as %T", out)
	}
	return found
}

func (c *certifyCase) count(t *testing.T, what string) float64 {
	t.Helper()
	lines, err := c.admin.lines(what)
	if err != nil || len(lines) != 1 {
		t.Fatalf("the database could not say %s: %v", what, err)
	}
	if lines[0][0] == nil {
		return 0
	}
	n, err := strconv.ParseFloat(*lines[0][0], 64)
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	return n
}

func number(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	case string:
		f, err := strconv.ParseFloat(n, 64)
		return f, err == nil
	}
	return 0, false
}

func labelOf(v any) string {
	if v == nil {
		return "\x00none"
	}
	if n, ok := number(v); ok {
		return strconv.FormatFloat(n, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}

// asSent is a value as it leaves the door: written as JSON and read back.
func asSent(v any) any {
	raw, _ := json.Marshal(v)
	var back any
	_ = json.Unmarshal(raw, &back)
	return back
}

func resetDoorState(t *testing.T) {
	t.Setenv("VEYTRIQ_CONNECTOR_HOME", t.TempDir())
	reset := func() {
		policyHeld.loaded, policyHeld.approved = false, nil
		disclosureHeld.loaded, disclosureHeld.now = false, Disclosure{}
		personalHeld.loaded, personalHeld.set, personalHeld.built, personalHeld.values = false, nil, "", 0
		limitsHeld.loaded, limitsHeld.now = false, Limits{}
		loginSeen.Lock()
		loginSeen.at = time.Time{}
		loginSeen.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

func forgetLogin() {
	loginSeen.Lock()
	loginSeen.at = time.Time{}
	loginSeen.Unlock()
}

func (c *certifyCase) run(t *testing.T) {
	ctx := context.Background()
	resetDoorState(t)

	// 1. The structure, read through the door with the administrator's login, against the database's own catalogue.
	adminReader, err := open(ctx, c.settings)
	if err != nil {
		t.Fatalf("the door could not connect: %v", err)
	}
	defer adminReader.Close()
	whole := structureFrom(t, adminReader)
	t.Run("structure", func(t *testing.T) {
		lines, err := c.admin.lines(c.catalogue)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]bool{}
		var unnamed []string
		for _, line := range lines {
			// A name that is not plain (a space, a letter beyond ASCII) is not reported, by design (agent.go).
			if !plainName.MatchString(*line[0]) || !plainName.MatchString(*line[1]) {
				unnamed = append(unnamed, *line[0]+"."+*line[1])
				continue
			}
			want[*line[0]+"."+*line[1]] = true
		}
		if len(unnamed) > 0 {
			sort.Strings(unnamed)
			c.note(t, "Details not reported because their names are not plain (by design)", strings.Join(unnamed, "; "))
		}
		got := map[string]bool{}
		kinds := map[string]int{}
		var others []string
		for _, table := range whole.Tables {
			for _, col := range table.Columns {
				got[table.Name+"."+col.Name] = true
				kinds[col.Type]++
				if col.Type == "" {
					t.Errorf("%s.%s has no kind", table.Name, col.Name)
				}
				if col.Type == "other" {
					others = append(others, table.Name+"."+col.Name+" ("+col.NativeType+")")
				}
			}
		}
		for name := range want {
			if !got[name] {
				t.Errorf("the door did not report %s", name)
			}
		}
		for name := range got {
			if !want[name] {
				t.Errorf("the door reported %s, which the catalogue does not hold", name)
			}
		}
		var kindText []string
		for kind, n := range kinds {
			kindText = append(kindText, fmt.Sprintf("%s %d", kind, n))
		}
		sort.Strings(kindText)
		c.note(t, "Structure listed", fmt.Sprintf("%d lists, %d details (catalogue %d); kinds: %s", len(whole.Tables), len(got), len(want), strings.Join(kindText, ", ")))
		if len(others) > 0 {
			sort.Strings(others)
			c.note(t, "Kinds the door calls other", strings.Join(others, "; "))
		}
	})

	// 2. The policy: every list approved with every detail, but one list left out and one detail withheld.
	policy := &Policy{Lists: map[string]PolicyList{}, Withheld: []string{c.key(c.withheldList) + "." + c.withheldDetail}, RowCap: 1_000_000}
	columnsOf := map[string][]string{}
	for _, table := range whole.Tables {
		var details []string
		for _, col := range table.Columns {
			details = append(details, col.Name)
		}
		columnsOf[table.Name] = details
		if table.Name != c.notApproved {
			policy.Lists[c.key(table.Name)] = PolicyList{Details: details, Shared: true}
		}
	}
	if _, ok := columnsOf[c.notApproved]; !ok {
		t.Fatalf("the dataset has no list %s", c.notApproved)
	}
	if err := setApproved(policy); err != nil {
		t.Fatal(err)
	}

	// 3. A read-only login made by the grants script, removed at the end.
	login := fmt.Sprintf("vq_certify_%d", time.Now().UnixNano()%1_000_000)
	password := fmt.Sprintf("Vq-certify-%d-Pw!x", time.Now().UnixNano()%1_000_000)
	script, err := grantsScript(c.engine, policy, login)
	if err != nil {
		t.Fatal(err)
	}
	conn := c.admin
	var cleanup []string
	switch c.engine {
	case "postgresql":
		cleanup = []string{`drop owned by "` + login + `"`, `drop role if exists "` + login + `"`}
	case "mysql":
		cleanup = []string{"drop user if exists '" + login + "'@'%'"}
	case "sqlserver":
		cleanup = []string{"drop user if exists [" + login + "]", "if exists (select 1 from sys.server_principals where name = '" + login + "') drop login [" + login + "]"}
	}
	var reader Reader
	defer func() {
		forgetLogin()
		if reader != nil {
			reader.Close()
		}
		for _, statement := range cleanup {
			if err := conn.exec(ctx, statement); err != nil {
				t.Errorf("the read-only login could not be removed (%s): %v", statement, err)
			}
		}
	}()
	for _, statement := range grantsStatements(script, password) {
		if err := conn.exec(ctx, statement); err != nil {
			t.Fatalf("the grants script did not run: %v\n%s", err, statement)
		}
	}
	readOnly := c.settings
	readOnly.User, readOnly.Password = login, password
	reader, err = open(ctx, readOnly)
	if err != nil {
		t.Fatalf("the read-only login could not connect: %v", err)
	}
	found, err := reader.InspectLogin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Where everyone may make lists in a schema (PostgreSQL before 15, and databases restored from such dumps), the
	// login can make lists too, and the door refuses it, rightly. The grants script does not take that right from
	// everyone; the administrator must. Recorded, then done here, and given back at the end.
	if c.engine == "postgresql" && found.CanWrite && found.CanCreate && found.WritableTables == 0 && found.OwnedTables == 0 && !found.Superuser {
		lines, err := conn.lines("select n.nspname from pg_namespace n where has_schema_privilege('public', n.oid, 'CREATE') and n.nspname not like 'pg\\_%' and n.nspname <> 'information_schema'")
		if err != nil || len(lines) == 0 {
			t.Fatalf("the login can make lists for a reason the test does not know: %+v %v", found, err)
		}
		var schemas []string
		for _, line := range lines {
			schemas = append(schemas, *line[0])
		}
		forgetLogin()
		if _, _, err := c.door(t, reader, Plan{Text: "select 1 from " + c.list(c.groupList) + " as t", TimeoutMs: 5000, Tables: []string{c.key(c.groupList)}}); err == nil || !strings.Contains(err.Error(), "can only read") {
			t.Errorf("the door read with a login that can make lists: %v", err)
		}
		for _, schema := range schemas {
			if !strings.Contains(script, `--   REVOKE CREATE ON SCHEMA "`+schema+`" FROM PUBLIC;`) {
				t.Errorf("the grants script does not tell the owner how to stop everyone making lists in %s:\n%s", schema, script)
			}
			if err := conn.exec(ctx, `revoke create on schema "`+schema+`" from public`); err != nil {
				t.Fatal(err)
			}
			cleanup = append(cleanup, `grant create on schema "`+schema+`" to public`)
		}
		c.note(t, "Everyone may make lists in the dataset's schema", fmt.Sprintf("the restored dataset lets everyone make lists in %s, so the grants script's login could too: the door refused to read with it. The administrator's step (revoke create on schema ... from public) was taken here and undone at the end", strings.Join(schemas, ", ")))
		forgetLogin()
		if found, err = reader.InspectLogin(ctx); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("read-only login", func(t *testing.T) {
		if found.CanWrite {
			t.Fatalf("the login made by the grants script was taken for one that can write: %+v", found)
		}
		seen := structureFrom(t, reader)
		names := map[string]bool{}
		for _, table := range seen.Tables {
			names[c.key(table.Name)] = true
			for _, col := range table.Columns {
				if table.Name == c.withheldList && col.Name == c.withheldDetail {
					t.Errorf("the read-only login sees the withheld detail %s.%s", table.Name, col.Name)
				}
			}
		}
		for name := range policy.Lists {
			if !names[name] {
				t.Errorf("the read-only login does not see the approved list %s", name)
			}
		}
		if names[c.key(c.notApproved)] {
			t.Errorf("the read-only login sees the list not approved, %s", c.notApproved)
		}
		c.note(t, "Read-only login from the grants script", fmt.Sprintf("not taken for a writer; sees %d of %d lists (the one not approved hidden, the withheld detail hidden)", len(seen.Tables), len(whole.Tables)))
	})

	// 4. Every approved list read whole through the door, its count set beside the database's.
	read := map[string][][]any{}
	readDetails := map[string][]string{}
	t.Run("every list", func(t *testing.T) {
		total, lists := 0, 0
		var unreadable []string
		for _, table := range whole.Tables {
			if table.Name == c.notApproved {
				continue
			}
			var details, columns, picked []string
			var outputs []PlanOutput
			for _, col := range table.Columns {
				if table.Name == c.withheldList && col.Name == c.withheldDetail || slices.Contains(c.shapes, table.Name+"."+col.Name) {
					continue
				}
				details = append(details, col.Name)
				picked = append(picked, "t."+c.quote(col.Name))
				columns = append(columns, c.key(table.Name)+"."+col.Name)
				outputs = append(outputs, PlanOutput{Name: col.Name, Kind: "value"})
			}
			plan := Plan{Text: "select " + strings.Join(picked, ", ") + " from " + c.list(table.Name) + " as t", TimeoutMs: 60000,
				Tables: []string{c.key(table.Name)}, Columns: columns, Outputs: outputs}
			rows, _, err := c.door(t, reader, plan)
			// A list the database itself cannot read (a materialized view never filled) must fail the same way.
			if _, direct := c.admin.lines("select count(*) from " + c.list(table.Name)); direct != nil {
				if err == nil {
					t.Errorf("%s: the door read what the database itself cannot: %v", table.Name, direct)
				}
				unreadable = append(unreadable, table.Name+" ("+shortError(direct)+")")
				continue
			}
			if err != nil {
				t.Errorf("%s could not be read through the door: %v", table.Name, err)
				continue
			}
			want := c.count(t, "select count(*) from "+c.list(table.Name))
			if float64(len(rows)) != want {
				t.Errorf("%s: the door read %d entries, the database holds %.0f", table.Name, len(rows), want)
			}
			read[table.Name], readDetails[table.Name] = rows, details
			total += len(rows)
			lists++
		}
		c.note(t, "Every approved list read whole", fmt.Sprintf("%d lists, %d entries, each count equal to the database's own", lists, total))
		if len(unreadable) > 0 {
			c.note(t, "Lists the database itself cannot read (the door failed the same way)", strings.Join(unreadable, "; "))
		}
	})

	// 5. Values: the door's values for real details set beside the database's, and awkward kinds made from values sent.
	t.Run("values", func(t *testing.T) {
		var observed []string
		moment := regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z$`)
		day := regexp.MustCompile(`^\d{4}-\d\d-\d\d$`)
		var said []string
		for _, check := range c.values {
			rows, ok := read[check.list]
			if !ok {
				t.Errorf("%s was not read", check.list)
				continue
			}
			at := -1
			for i, d := range readDetails[check.list] {
				if d == check.detail {
					at = i
				}
			}
			if at < 0 {
				t.Errorf("%s.%s is not in the dataset", check.list, check.detail)
				continue
			}
			column := "t." + c.quote(check.detail)
			from := " from " + c.list(check.list) + " as t"
			switch check.kind {
			case "sum":
				sum := 0.0
				for _, row := range rows {
					if row[at] == nil {
						continue
					}
					n, ok := number(row[at])
					if !ok {
						t.Errorf("%s.%s: %#v is not a number", check.list, check.detail, row[at])
					}
					sum += n
				}
				want := c.count(t, "select sum("+column+")"+from)
				if diff := sum - want; diff > 0.005 || diff < -0.005 {
					t.Errorf("%s.%s adds up to %.2f through the door, %.2f in the database", check.list, check.detail, sum, want)
				}
				said = append(said, fmt.Sprintf("%s.%s sum %.2f", check.list, check.detail, sum))
			case "nulls":
				empty := 0
				for _, row := range rows {
					if row[at] == nil {
						empty++
					}
				}
				want := c.count(t, "select count(*) - count("+column+")"+from)
				if float64(empty) != want {
					t.Errorf("%s.%s: %d empty through the door, %.0f in the database", check.list, check.detail, empty, want)
				}
				said = append(said, fmt.Sprintf("%s.%s %d empty", check.list, check.detail, empty))
			case "bools", "moments", "dates":
				for _, row := range rows {
					v := row[at]
					if v == nil {
						continue
					}
					text, isText := v.(string)
					_, isBool := v.(bool)
					if (check.kind == "bools" && !isBool) || (check.kind == "moments" && !(isText && moment.MatchString(text))) || (check.kind == "dates" && !(isText && day.MatchString(text))) {
						t.Errorf("%s.%s: %#v is not one of %s", check.list, check.detail, v, check.kind)
						break
					}
				}
				if check.kind == "bools" {
					yes := 0
					for _, row := range rows {
						if row[at] == true {
							yes++
						}
					}
					want := c.count(t, "select sum(case when "+column+" then 1 else 0 end)"+from)
					if float64(yes) != want {
						t.Errorf("%s.%s: %d yes through the door, %.0f in the database", check.list, check.detail, yes, want)
					}
					said = append(said, fmt.Sprintf("%s.%s as yes/no, %d yes", check.list, check.detail, yes))
					break
				}
				said = append(said, fmt.Sprintf("%s.%s as %s", check.list, check.detail, check.kind))
			case "binary":
				bytes := 0
				for _, row := range rows {
					if row[at] == nil {
						continue
					}
					buffer, ok := row[at].(map[string]any)
					if !ok || buffer["type"] != "Buffer" {
						t.Errorf("%s.%s: %T is not bytes", check.list, check.detail, row[at])
						continue
					}
					bytes += len(buffer["data"].([]int))
				}
				want := c.count(t, "select "+c.binaryLen(column)+from)
				if float64(bytes) != want {
					t.Errorf("%s.%s: %d bytes through the door, %.0f in the database", check.list, check.detail, bytes, want)
				}
				said = append(said, fmt.Sprintf("%s.%s %d bytes", check.list, check.detail, bytes))
			case "kinds":
				seen := map[string]bool{}
				for _, row := range rows {
					seen[fmt.Sprintf("%T", row[at])] = true
				}
				var kinds []string
				for k := range seen {
					kinds = append(kinds, k)
				}
				sort.Strings(kinds)
				reported := ""
				for _, table := range whole.Tables {
					for _, col := range table.Columns {
						if table.Name == check.list && col.Name == check.detail {
							reported = col.Type + " (" + col.NativeType + ")"
						}
					}
				}
				observed = append(observed, fmt.Sprintf("%s.%s, reported as %s, handed on as %s", check.list, check.detail, reported, strings.Join(kinds, ", ")))
			case "texts":
				want := map[string]int{}
				result, err := c.admin.lines("select " + c.textOf(column) + from)
				if err != nil {
					t.Fatal(err)
				}
				nonASCII := 0
				for _, line := range result {
					if line[0] != nil {
						want[*line[0]]++
					}
				}
				got := map[string]int{}
				for _, row := range rows {
					if row[at] == nil {
						continue
					}
					var text string
					switch v := row[at].(type) {
					case string:
						text = v
					case json.RawMessage:
						text = string(v)
					default:
						t.Errorf("%s.%s: %T is not text", check.list, check.detail, row[at])
						continue
					}
					got[text]++
					for _, r := range text {
						if r > 127 {
							nonASCII++
							break
						}
					}
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s.%s: the door's values differ from the database's (%d distinct against %d)", check.list, check.detail, len(got), len(want))
				}
				said = append(said, fmt.Sprintf("%s.%s %d distinct texts equal, %d with letters beyond ASCII", check.list, check.detail, len(got), nonASCII))
			}
		}
		c.note(t, "Real values equal to the database's", strings.Join(said, "; "))
		if len(observed) > 0 {
			c.note(t, "Real details observed, not judged", strings.Join(observed, "; "))
		}

		// Awkward kinds made from values sent, read back through the door in one read.
		var exprs []string
		var params []any
		var outputs []PlanOutput
		for i, e := range c.echoes {
			expr := e.expr
			if strings.Contains(expr, "%s") {
				params = append(params, e.param)
				expr = fmt.Sprintf(expr, c.placeholder(len(params)))
			}
			name := fmt.Sprintf("e%d", i+1)
			exprs = append(exprs, expr+" as "+c.quote(name))
			outputs = append(outputs, PlanOutput{Name: name, Kind: "value"})
		}
		anyList := c.groupList
		plan := Plan{Text: c.oneRow(strings.Join(exprs, ", "), c.list(anyList)), Params: params, TimeoutMs: 10000, Tables: []string{c.key(anyList)}, Outputs: outputs}
		// Read twice, with this machine's clock in two zones far apart: what the door hands on must not move.
		var rows [][]any
		own := time.Local
		for _, zone := range []*time.Location{time.FixedZone("UTC-7", -7*3600), time.FixedZone("UTC+9", 9*3600)} {
			time.Local = zone
			got, _, err := c.door(t, reader, plan)
			time.Local = own
			if err != nil {
				t.Fatalf("the awkward kinds could not be read: %v\n%s", err, plan.Text)
			}
			if len(got) != 1 {
				t.Fatalf("one entry was asked for, %d came back", len(got))
			}
			if rows != nil && !reflect.DeepEqual(asSent(rows), asSent(got)) {
				t.Errorf("the same values were handed on differently with the machine's clock in another zone:\n%v\n%v", asSent(rows), asSent(got))
			}
			rows = got
		}
		var checked, echoed []string
		for i, e := range c.echoes {
			got := asSent(rows[0][i])
			label := strings.ReplaceAll(e.expr, "%s", "value")
			if e.observe {
				shown, _ := json.Marshal(rows[0][i])
				echoed = append(echoed, fmt.Sprintf("%s -> %s", label, shown))
				continue
			}
			if want := asSent(e.want); !reflect.DeepEqual(got, want) {
				t.Errorf("%s: the door handed on %#v, want %#v", label, got, want)
			}
			checked = append(checked, label)
		}
		c.note(t, "Awkward kinds handed on as expected, the same with the machine's clock at UTC-7 and UTC+9", strings.Join(checked, "; "))
		// Shapes on a map are refused with a reason, not sent garbled.
		for _, shape := range c.shapes {
			list, detail, _ := strings.Cut(shape, ".")
			plan := Plan{Text: "select t." + c.quote(detail) + " from " + c.list(list) + " as t", TimeoutMs: 10000,
				Tables: []string{c.key(list)}, Columns: []string{c.key(list) + "." + detail}, Outputs: []PlanOutput{{Name: detail, Kind: "value"}}}
			if _, _, err := c.door(t, reader, plan); err == nil || err.Error() != shapeSaid {
				t.Errorf("%s, a shape on a map, was not refused with its reason: %v", shape, err)
			}
		}
		if len(c.shapes) > 0 {
			c.note(t, "Shapes on a map refused with a reason", strings.Join(c.shapes, "; "))
		}
		if len(echoed) > 0 {
			c.note(t, "Kinds handed on with no rule (observed, not judged)", strings.Join(echoed, "; "))
		}
	})

	// 6. Refusals: a list not approved, a withheld detail, every kind of change, and a login that can write.
	t.Run("refusals", func(t *testing.T) {
		firstOf := func(list string) string { return columnsOf[list][0] }
		notApproved := Plan{Text: "select t." + c.quote(firstOf(c.notApproved)) + " from " + c.list(c.notApproved) + " as t", TimeoutMs: 10000,
			Outputs: []PlanOutput{{Name: firstOf(c.notApproved), Kind: "value"}}}
		if _, _, err := c.door(t, reader, notApproved); err == nil || !strings.Contains(err.Error(), "not approved") {
			t.Errorf("a list not approved was not refused by the door: %v", err)
		}
		withheld := Plan{Text: "select t." + c.quote(c.withheldDetail) + " from " + c.list(c.withheldList) + " as t", TimeoutMs: 10000,
			Outputs: []PlanOutput{{Name: c.withheldDetail, Kind: "value"}}}
		if _, _, err := c.door(t, reader, withheld); err == nil || !strings.Contains(err.Error(), "do not leave this machine") {
			t.Errorf("a withheld detail was not refused by the door: %v", err)
		}
		// The database's own floor, beneath the door: the same reads sent straight to the reader are refused by it.
		floor := func(what string, plan Plan) {
			_, err := reader.RunPlan(ctx, Scope{}, plan)
			if err == nil {
				t.Errorf("the database let the read-only login through on %s", what)
				return
			}
			for _, word := range c.floorDenied {
				if strings.Contains(strings.ToLower(err.Error()), word) {
					return
				}
			}
			t.Errorf("%s was refused for another reason: %v", what, err)
		}
		floor("a list not approved", notApproved)
		floor("a withheld detail", withheld)
		key := c.quote(c.groupKey)
		writes := map[string]string{
			"an update":                "update " + c.list(c.groupList) + " set " + key + " = " + key + " where 1 = 0",
			"a delete":                 "delete from " + c.list(c.groupList) + " where 1 = 0",
			"an insert":                "insert into " + c.list(c.groupList) + " (" + key + ") select " + key + " from " + c.list(c.groupList) + " where 1 = 0",
			"a second statement":       "select 1 from " + c.list(c.groupList) + "; delete from " + c.list(c.groupList),
			"a change inside a read":   "with gone as (delete from " + c.list(c.groupList) + " where 1 = 0 returning 1) select * from gone",
			"a read that makes a list": "select * into " + c.list("vq_copy") + " from " + c.list(c.groupList),
			"a drop":                   "drop table " + c.list(c.groupList),
			"a procedure":              "exec sp_who",
		}
		for what, text := range writes {
			if _, _, err := c.door(t, reader, Plan{Text: text, TimeoutMs: 10000}); err == nil || !strings.Contains(err.Error(), "not a single reading statement") {
				t.Errorf("%s was not refused by the door: %v", what, err)
			}
		}
		floor("an update sent straight to the reader", Plan{Text: writes["an update"], TimeoutMs: 10000})
		floor("a delete sent straight to the reader", Plan{Text: writes["a delete"], TimeoutMs: 10000})
		// The administrator's login can write: the door will not read with it.
		forgetLogin()
		defer forgetLogin()
		ok := Plan{Text: "select t." + c.quote(c.groupKey) + " from " + c.list(c.groupList) + " as t", TimeoutMs: 10000,
			Tables: []string{c.key(c.groupList)}, Outputs: []PlanOutput{{Name: c.groupKey, Kind: "value"}}}
		if _, _, err := c.door(t, adminReader, ok); err == nil || !strings.Contains(err.Error(), "can only read") {
			t.Errorf("a login that can write was read with: %v", err)
		}
		forgetLogin()
		if _, _, err := c.door(t, reader, ok); err != nil {
			t.Errorf("the read-only login was refused an approved read: %v", err)
		}
		// The same login given the right to change one detail of one list is refused from then on.
		detail := columnsOf[c.groupList][1]
		var grant, revoke string
		switch c.engine {
		case "postgresql":
			grant = "grant update (" + c.quote(detail) + ") on " + c.list(c.groupList) + ` to "` + login + `"`
			revoke = "revoke update (" + c.quote(detail) + ") on " + c.list(c.groupList) + ` from "` + login + `"`
		case "mysql":
			grant = "grant update (" + c.quote(detail) + ") on " + c.list(c.groupList) + " to '" + login + "'@'%'"
			revoke = "revoke update (" + c.quote(detail) + ") on " + c.list(c.groupList) + " from '" + login + "'@'%'"
		case "sqlserver":
			grant = "grant update (" + c.quote(detail) + ") on " + c.list(c.groupList) + " to [" + login + "]"
			revoke = "revoke update (" + c.quote(detail) + ") on " + c.list(c.groupList) + " from [" + login + "]"
		}
		if err := conn.exec(ctx, grant); err != nil {
			t.Fatal(err)
		}
		forgetLogin()
		_, _, err := c.door(t, reader, ok)
		if err == nil || !strings.Contains(err.Error(), "can only read") {
			t.Errorf("a login allowed to change one detail was read with: %v", err)
		}
		if err := conn.exec(ctx, revoke); err != nil {
			t.Fatal(err)
		}
		forgetLogin()
		if _, _, err := c.door(t, reader, ok); err != nil {
			t.Errorf("the read-only login was refused once the right to change was taken back: %v", err)
		}
		c.note(t, "Refused", fmt.Sprintf("a list not approved and a withheld detail (by the door, and by the database beneath it); %d kinds of change (by the door; update and delete by the database too); the administrator's login, which can write; the read-only login once given the right to change one detail (%s.%s), and read with again once it was taken back", len(writes), c.groupList, detail))
	})

	// 7. Groups under the minimum size are withheld, and asking twice does not reveal them.
	t.Run("groups", func(t *testing.T) {
		const minGroup = 5
		if said := setDisclosure(Disclosure{MinGroup: minGroup}, policy); said != "" {
			t.Fatal(said)
		}
		defer setDisclosure(Disclosure{}, policy)
		sizes := map[string]int{}
		members := map[string][]any{}
		at := map[string]int{}
		for i, d := range readDetails[c.groupList] {
			at[d] = i
		}
		for _, row := range read[c.groupList] {
			label := labelOf(row[at[c.groupBy]])
			sizes[label]++
			members[label] = append(members[label], row[at[c.groupKey]])
		}
		small, largest := 0, ""
		for label, n := range sizes {
			if n < minGroup {
				small++
			}
			if largest == "" || n > sizes[largest] {
				largest = label
			}
		}
		if small == 0 {
			t.Fatalf("%s.%s has no group under %d: choose another grouping", c.groupList, c.groupBy, minGroup)
		}
		by, key := "t."+c.quote(c.groupBy), "t."+c.quote(c.groupKey)
		grouped := func(where string, params []any) Plan {
			return Plan{Text: "select " + by + " as " + c.quote(c.groupBy) + ", count(*) as " + c.quote("size") + " from " + c.list(c.groupList) + " as t" + where + " group by " + by,
				Params: params, TimeoutMs: 30000, Aggregate: true,
				Tables: []string{c.key(c.groupList)}, Columns: []string{c.key(c.groupList) + "." + c.groupBy, c.key(c.groupList) + "." + c.groupKey},
				Outputs: []PlanOutput{{Name: c.groupBy, Kind: "dimension"}}}
		}
		shown := func(rows [][]any) map[string]float64 {
			out := map[string]float64{}
			for _, row := range rows {
				n, _ := number(row[len(row)-1])
				out[labelOf(row[0])] = n
			}
			return out
		}
		rows, withheld, err := c.door(t, reader, grouped("", nil))
		if err != nil {
			t.Fatalf("the grouped read was refused: %v", err)
		}
		first := shown(rows)
		for label, n := range first {
			if n < minGroup {
				t.Errorf("a group of %.0f (%s) left the door", n, label)
			}
			if float64(sizes[label]) != n {
				t.Errorf("group %s: %.0f through the door, %d in the database", label, n, sizes[label])
			}
		}
		for label, n := range sizes {
			if n < minGroup {
				if _, ok := first[label]; ok {
					t.Errorf("the small group %s was shown", label)
				}
			}
		}
		if withheld < small {
			t.Errorf("%d groups withheld, %d are under %d", withheld, small, minGroup)
		}
		if _, ok := first[largest]; !ok {
			t.Fatalf("the largest group %s was withheld", largest)
		}
		// The same question again, less one entry of the largest group: its total would reveal that one entry.
		less := members[largest][0]
		if n, ok := number(less); ok {
			less = n
		}
		again, withheldAgain, err := c.door(t, reader, grouped(" where "+key+" <> "+c.placeholder(1), []any{less}))
		if err != nil {
			t.Fatalf("the second grouped read was refused: %v", err)
		}
		second := shown(again)
		if n, ok := second[largest]; ok {
			t.Errorf("asking twice revealed one entry: group %s was %.0f, then %.0f", largest, first[largest], n)
		}
		if withheldAgain < 1 {
			t.Errorf("nothing was withheld the second time")
		}
		// The first question asked again is not held against itself.
		repeat, _, err := c.door(t, reader, grouped("", nil))
		if err != nil {
			t.Fatal(err)
		}
		if shown(repeat)[largest] != first[largest] {
			t.Errorf("the same question asked again lost the largest group")
		}
		c.note(t, "Groups under 5 withheld; asking twice", fmt.Sprintf("%s by %s: %d groups, %d under 5; %d withheld, %d shown, none under 5. Asked again less one entry of a group of %d: that group withheld (%d withheld in all); the same question again answered as before",
			c.groupList, c.groupBy, len(sizes), small, withheld, len(first), sizes[largest], withheldAgain))
	})

	// 8. The row cap held here, and the time limit.
	t.Run("limits", func(t *testing.T) {
		capped := *policy
		capped.RowCap = 100
		if err := setApproved(&capped); err != nil {
			t.Fatal(err)
		}
		defer setApproved(policy)
		big := c.list(c.bigList)
		first := columnsOf[c.bigList][0]
		plan := Plan{Text: "select t." + c.quote(first) + " from " + big + " as t", TimeoutMs: 30000,
			Tables: []string{c.key(c.bigList)}, Columns: []string{c.key(c.bigList) + "." + first}, Outputs: []PlanOutput{{Name: first, Kind: "value"}}}
		rows, _, err := c.door(t, reader, plan)
		if err != nil {
			t.Fatal(err)
		}
		held := c.count(t, "select count(*) from "+big)
		if len(rows) != 100 {
			t.Errorf("the cap of 100 held here let %d of %.0f entries through", len(rows), held)
		}
		// Every entry of the big list set beside every other, three times over: far longer than the limit allows.
		// The condition stops an engine from counting the product without reading it.
		x := c.quote(first)
		slow := Plan{Text: "select count(*) as " + c.quote("n") + " from " + big + " as a cross join " + big + " as b cross join " + big + " as c where a." + x + " + b." + x + " + c." + x + " < 0",
			TimeoutMs: 1500, Tables: []string{c.key(c.bigList)}, Columns: []string{c.key(c.bigList) + "." + first}, Outputs: []PlanOutput{{Name: "n", Kind: "value"}}}
		started := time.Now()
		_, _, err = c.door(t, reader, slow)
		took := time.Since(started)
		if err == nil {
			t.Errorf("a read far past its time limit came back after %s", took)
		} else if took > 10*time.Second {
			t.Errorf("a read with a limit of 1.5 s ran %s before it stopped: %v", took, err)
		}
		// The door goes on reading after a read that ran out of time. The agent closes a connection whose read failed
		// and opens a new one for the next (agent.go); the same is done here.
		next, stopped := "on the same connection", shortError(err)
		if err != nil {
			reader.Close()
			if reader, err = open(ctx, readOnly); err != nil {
				t.Fatalf("the read-only login could not connect again: %v", err)
			}
			next = "on a new connection, as the agent opens after a failure"
		}
		after, _, errAfter := c.door(t, reader, plan)
		if errAfter != nil || len(after) != 100 {
			t.Errorf("the door could not read after a read ran out of time: %v", errAfter)
		}
		c.note(t, "Row cap and time limit", fmt.Sprintf("cap 100 held: %d of %.0f entries; a read past its 1.5 s limit stopped after %s (%s); the next read worked %s", len(rows), held, took.Round(10*time.Millisecond), stopped, next))
	})
}

func shortError(err error) string {
	if err == nil {
		return "no error"
	}
	text := err.Error()
	if len(text) > 90 {
		text = text[:90] + "..."
	}
	return text
}

// writeSummary appends this engine's table to VEYTRIQ_CERTIFY_SUMMARY, where set.
func (c *certifyCase) writeSummary(t *testing.T) {
	path := os.Getenv("VEYTRIQ_CERTIFY_SUMMARY")
	if path == "" {
		return
	}
	var b strings.Builder
	result := "passed"
	if t.Failed() {
		result = "FAILED"
	}
	fmt.Fprintf(&b, "\n### %s: %s (%s)\n\n| Check | Figures |\n|---|---|\n", c.engine, c.settings.Database, result)
	for _, line := range c.summary {
		parts := strings.SplitN(line, "\x00", 3)
		fmt.Fprintf(&b, "| %s | %s |\n", parts[0], strings.ReplaceAll(strings.ReplaceAll(parts[1], "|", "\\|"), "\n", " "))
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Errorf("the summary could not be written: %v", err)
		return
	}
	defer file.Close()
	_, _ = file.WriteString(b.String())
}

// The value fixes found by the certification above, checked without a database.

func TestPostgreSQLMoneyIsHandedOnAsAnExactNumber(t *testing.T) {
	for text, want := range map[string]float64{"$12,345.67": 12345.67, "-$1,234,567.89": -1234567.89, "$0.00": 0} {
		if got := fromText(790, []byte(text)); got != want {
			t.Errorf("%s: %#v, want %v", text, got, want)
		}
	}
	if got := fromText(790, []byte("not money")); got != "not money" {
		t.Errorf("text that is not money must be handed on as it is: %#v", got)
	}
}

func TestAMomentWithNoZoneKeepsItsClockTimeOnAnyMachine(t *testing.T) {
	own := time.Local
	defer func() { time.Local = own }()
	for _, zone := range []*time.Location{time.FixedZone("UTC-7", -7*3600), time.FixedZone("UTC+5:30", 5*3600+1800), time.UTC} {
		time.Local = zone
		if got := fromText(1114, []byte("2026-07-01 12:00:00")); got != "2026-07-01T12:00:00.000Z" {
			t.Errorf("with the machine at %s: %v", zone, got)
		}
		if got := fromText(1114, []byte("2026-07-01 23:59:59.123456")); got != "2026-07-01T23:59:59.123Z" {
			t.Errorf("with the machine at %s: %v", zone, got)
		}
	}
}

func TestASQLServerMomentAtMidnightStaysAMoment(t *testing.T) {
	midnight := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	for _, kind := range []string{"DATETIME", "DATETIME2", "SMALLDATETIME", "DATETIMEOFFSET"} {
		if got := msPlain(kind, midnight); got != "2026-07-01T00:00:00.000Z" {
			t.Errorf("%s at midnight: %v", kind, got)
		}
	}
	if got := msPlain("DATE", midnight); got != "2026-07-01" {
		t.Errorf("a date: %v", got)
	}
}

func TestMySQLYesNoDetailsAreHandedOnAsYesNo(t *testing.T) {
	known := map[string]map[string]bool{"shop.customer": {"active": true}}
	at := yesNoAt([]string{"shop.Customer"}, []string{"Active", "active", "store_id"}, []string{"TINYINT", "BIGINT", "TINYINT"}, known)
	if !reflect.DeepEqual(at, []bool{true, false, false}) {
		t.Errorf("which results are yes/no: %v", at)
	}
	if at := yesNoAt([]string{"shop.other"}, []string{"active"}, []string{"TINYINT"}, known); at[0] {
		t.Error("a detail of another list was taken for yes/no")
	}
	for value, want := range map[any]any{float64(1): true, float64(0): false, int64(1): true, int64(0): false, float64(7): float64(7), nil: nil} {
		if got := asYesNo(value); got != want {
			t.Errorf("%#v: %#v, want %#v", value, got, want)
		}
	}
	for _, kind := range []string{"GEOMETRY", "POINT", "POLYGON"} {
		if !shapeKinds[kind] {
			t.Errorf("%s is not refused", kind)
		}
	}
}

func TestTheGrantsScriptTellsTheOwnerHowToStopEveryoneMakingLists(t *testing.T) {
	policy := Policy{Lists: map[string]PolicyList{"public.film": {Details: []string{"film_id"}}}}
	script, err := grantsScript("postgresql", &policy, "veytriq_reader")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`--   REVOKE CREATE ON SCHEMA "public" FROM PUBLIC;`, `--   SELECT has_schema_privilege('veytriq_reader', 'public', 'CREATE');`} {
		if !strings.Contains(script, want) {
			t.Errorf("missing %q:\n%s", want, script)
		}
	}
	for _, statement := range grantsStatements(script, "x") {
		if strings.Contains(strings.ToUpper(statement), "REVOKE") {
			t.Errorf("the script itself takes a right from everyone: %s", statement)
		}
	}
}
