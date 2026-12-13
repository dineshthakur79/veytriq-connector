package main

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

// The MySQL reader (and MariaDB, which speaks the same language): the same job as the others. It opens one
// connection with the customer's own read-only login, runs the one statement it is given in a read-only
// transaction under a time limit, and returns lines. It holds no logic about what may be read.
//
// What MySQL calls a database is what the others call a schema: the lists of the one database the login was
// pointed at are the system. MySQL has no policies of its own that keep one company's lines from another's, so
// the way of binding that relies on them does not exist here and is refused.

type myReader struct {
	db   *sql.DB
	conn *sql.Conn
	// The yes/no details (tinyint(1)) of each list, by lower-case list and detail: read from the catalogue once.
	yesNo map[string]map[string]bool
}

var tlsNames int

func openMySQL(ctx context.Context, s Settings) (Reader, error) {
	port := s.Port
	if port == 0 {
		port = 3306
	}
	config := mysql.NewConfig()
	config.Net = "tcp"
	config.Addr = s.Server + ":" + strconv.Itoa(port)
	config.User = s.User
	config.Passwd = s.Password
	config.DBName = s.Database
	config.Timeout = 8 * time.Second
	config.ReadTimeout = 150 * time.Second
	config.MultiStatements = false
	switch s.Secure {
	case "off":
		config.TLSConfig = "false"
	case "strict":
		config.TLSConfig = "true"
	default:
		// Encrypted where the server can, accepting its own certificate.
		tlsNames++
		name := "veytriq-" + strconv.Itoa(tlsNames)
		if err := mysql.RegisterTLSConfig(name, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}); err != nil { //nolint:gosec
			return nil, err
		}
		config.TLSConfig = name
		config.AllowFallbackToPlaintext = true
	}
	connector, err := mysql.NewConnector(config)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(connector)
	// Exactly one connection: a company's connection is never shared.
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		db.Close()
		return nil, err
	}
	// Belt and braces: even a login that could change things opens every transaction read-only.
	if _, err := conn.ExecContext(ctx, "set session transaction read only"); err != nil {
		conn.Close()
		db.Close()
		return nil, err
	}
	return &myReader{db: db, conn: conn}, nil
}

func (r *myReader) Close() {
	_ = r.conn.Close()
	_ = r.db.Close()
}

func (r *myReader) Ping(ctx context.Context) error {
	limited, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var ok int
	return r.conn.QueryRowContext(limited, "select 1 as ok").Scan(&ok)
}

func backtick(name string) string { return "`" + strings.ReplaceAll(name, "`", "``") + "`" }

func myValueType(name string) string {
	switch name {
	case "date":
		return "date"
	case "datetime", "timestamp":
		return "datetime"
	case "tinyint", "smallint", "mediumint", "int", "bigint", "decimal", "float", "double", "year":
		return "number"
	case "char", "varchar", "tinytext", "text", "mediumtext", "longtext", "enum", "set":
		return "text"
	case "json":
		return "json"
	case "bit":
		return "boolean"
	case "binary", "varbinary", "tinyblob", "blob", "mediumblob", "longblob":
		return "binary"
	}
	return "other"
}

var namedValue = regexp.MustCompile(`:p(\d+)\b`)

// positional lays the values out in the order the statement uses them. A statement names its values `:p1`,
// `:p2` and so on, some more than once; MySQL takes values by position only.
func positional(text string, values []any) (string, []any) {
	ordered := []any{}
	rewritten := namedValue.ReplaceAllStringFunc(text, func(found string) string {
		n, _ := strconv.Atoi(found[2:])
		if n >= 1 && n <= len(values) {
			ordered = append(ordered, values[n-1])
		} else {
			ordered = append(ordered, nil)
		}
		return "?"
	})
	return rewritten, ordered
}

// myPlain turns one value MySQL sent into what the product expects: numbers as numbers, a date as its calendar
// date, a moment written the standard way.
func myPlain(kind string, value any) any {
	if value == nil {
		return nil
	}
	kind = strings.TrimPrefix(kind, "UNSIGNED ")
	text := ""
	switch v := value.(type) {
	case []byte:
		text = string(v)
	case string:
		text = v
	case int64:
		return v
	case float64:
		return v
	case float32:
		return float64(v)
	case time.Time:
		return v.UTC().Format("2006-01-02T15:04:05.000Z")
	default:
		return fmt.Sprint(v)
	}
	switch kind {
	case "TINYINT", "SMALLINT", "MEDIUMINT", "INT", "BIGINT", "DECIMAL", "FLOAT", "DOUBLE", "YEAR":
		if n, err := strconv.ParseFloat(text, 64); err == nil {
			return n
		}
		return text
	case "DATE":
		return text
	case "DATETIME", "TIMESTAMP":
		for _, layout := range []string{"2006-01-02 15:04:05.999999", "2006-01-02 15:04:05"} {
			if t, err := time.Parse(layout, text); err == nil {
				return t.UTC().Format("2006-01-02T15:04:05.000Z")
			}
		}
		return nil
	case "JSON":
		if json.Valid([]byte(text)) {
			return json.RawMessage(text)
		}
		return text
	case "BIT":
		if len(text) == 1 {
			return text[0] == 1
		}
	case "BINARY", "VARBINARY", "TINYBLOB", "BLOB", "MEDIUMBLOB", "LONGBLOB":
		data := make([]int, len(text))
		for i := 0; i < len(text); i++ {
			data[i] = int(text[i])
		}
		return map[string]any{"type": "Buffer", "data": data}
	}
	return text
}

// limited runs work in one read-only transaction with a limit on how long any statement in it may take.
func (r *myReader) limited(ctx context.Context, scope Scope, timeoutMs int, work func(ctx context.Context) error) error {
	if scope.Level == "B" {
		return refusal{"Refused: MySQL has no policies of its own to keep companies apart"}
	}
	if timeoutMs < 1 {
		timeoutMs = 1
	}
	bounded, cancel := context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond+2*time.Second)
	defer cancel()
	if _, err := r.conn.ExecContext(bounded, "start transaction read only"); err != nil {
		return err
	}
	// Whatever happens, the transaction is ended before the connection is used for anything else.
	defer func() { _, _ = r.conn.ExecContext(context.WithoutCancel(ctx), "rollback") }()
	// MySQL's own limit on a reading statement. MariaDB names it differently and counts in seconds.
	if _, err := r.conn.ExecContext(bounded, fmt.Sprintf("set session max_execution_time = %d", timeoutMs)); err != nil {
		seconds := (timeoutMs + 999) / 1000
		_, _ = r.conn.ExecContext(bounded, fmt.Sprintf("set session max_statement_time = %d", seconds))
	}
	return work(bounded)
}

// A shape on a map (GEOMETRY and its kinds) is kept in a binary form only MySQL reads; it is not sent at all.
const shapeSaid = "Refused here: the read brings back a shape on a map, which this connector does not send. Leave that detail out of the read."

var shapeKinds = map[string]bool{"GEOMETRY": true, "POINT": true, "LINESTRING": true, "POLYGON": true, "MULTIPOINT": true, "MULTILINESTRING": true, "MULTIPOLYGON": true, "GEOMETRYCOLLECTION": true}

// yesNoDetails reads, once per connection, which details the catalogue holds as tinyint(1): what the structure
// reports as yes/no.
func (r *myReader) yesNoDetails(ctx context.Context) (map[string]map[string]bool, error) {
	if r.yesNo != nil {
		return r.yesNo, nil
	}
	found := map[string]map[string]bool{}
	err := r.each(ctx, "select table_schema, table_name, column_name from information_schema.columns where table_schema = database() and lower(column_type) = 'tinyint(1)'", func(rows *sql.Rows) error {
		var schema, list, detail string
		if err := rows.Scan(&schema, &list, &detail); err != nil {
			return err
		}
		key := lower(schema + "." + list)
		if found[key] == nil {
			found[key] = map[string]bool{}
		}
		found[key][lower(detail)] = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	r.yesNo = found
	return found, nil
}

// yesNoAt says which of a read's results are yes/no: a whole number of the kind MySQL keeps yes/no in, brought back
// under the name of a tinyint(1) detail of a list the read names.
func yesNoAt(lists []string, names, kinds []string, known map[string]map[string]bool) []bool {
	at := make([]bool, len(names))
	for i, name := range names {
		if kinds[i] != "TINYINT" {
			continue
		}
		for _, list := range lists {
			if known[lower(list)][lower(name)] {
				at[i] = true
			}
		}
	}
	return at
}

// asYesNo hands on 0 and 1 as no and yes. Any other number is handed on as it is, so nothing is lost.
func asYesNo(value any) any {
	if n, ok := value.(float64); ok && (n == 0 || n == 1) {
		return n == 1
	}
	if n, ok := value.(int64); ok && (n == 0 || n == 1) {
		return n == 1
	}
	return value
}

func (r *myReader) RunPlan(ctx context.Context, scope Scope, plan Plan) ([][]any, error) {
	values := make([]any, len(plan.Params))
	for i, value := range plan.Params {
		switch v := value.(type) {
		case bool:
			if v {
				values[i] = 1
			} else {
				values[i] = 0
			}
		case []any, map[string]any:
			raw, _ := json.Marshal(v)
			values[i] = string(raw)
		default:
			values[i] = value
		}
	}
	if plan.ScopeParam != nil && *plan.ScopeParam >= 1 {
		for len(values) < *plan.ScopeParam {
			values = append(values, nil)
		}
		values[*plan.ScopeParam-1] = scope.ScopeValue
	}
	text, ordered := positional(plan.Text, values)
	out := [][]any{}
	err := r.limited(ctx, scope, int(plan.TimeoutMs), func(ctx context.Context) error {
		// Read before the statement: the one connection cannot be asked anything while its lines are coming back.
		known, err := r.yesNoDetails(ctx)
		if err != nil {
			return err
		}
		rows, err := r.conn.QueryContext(ctx, text, ordered...)
		if err != nil {
			return err
		}
		defer rows.Close()
		kinds, err := rows.ColumnTypes()
		if err != nil {
			return err
		}
		names, types := make([]string, len(kinds)), make([]string, len(kinds))
		for i, kind := range kinds {
			names[i], types[i] = kind.Name(), strings.ToUpper(kind.DatabaseTypeName())
			if shapeKinds[types[i]] {
				return refusal{shapeSaid}
			}
		}
		lists := append([]string{}, plan.Tables...)
		if found, ok := namesIn(plan.Text); ok {
			lists = append(lists, found.tables...)
		}
		yesNo := yesNoAt(lists, names, types, known)
		for rows.Next() {
			cells := make([]any, len(kinds))
			targets := make([]any, len(kinds))
			for i := range cells {
				targets[i] = &cells[i]
			}
			if err := rows.Scan(targets...); err != nil {
				return err
			}
			line := make([]any, len(cells))
			for i, cell := range cells {
				line[i] = myPlain(types[i], cell)
				if yesNo[i] {
					line[i] = asYesNo(line[i])
				}
			}
			out = append(out, line)
			if plan.LocalCap > 0 && len(out) >= plan.LocalCap {
				break // the cap set on this machine: nothing past it is read
			}
		}
		return rows.Err()
	})
	return out, err
}

// ScopeLeftBehind: there is nothing a read could leave behind. MySQL holds no company on the connection.
func (r *myReader) ScopeLeftBehind(context.Context, string) (*string, error) { return nil, nil }

func (r *myReader) Probe(ctx context.Context, scope Scope, timeoutMs int, probes []ProbeAsk) ([]float64, error) {
	counts := []float64{}
	err := r.limited(ctx, scope, timeoutMs, func(ctx context.Context) error {
		for _, probe := range probes {
			op := "<>"
			if probe.Op == "eq" {
				op = "="
			}
			var n int64
			text := fmt.Sprintf("select count(*) as n from %s.%s where cast(%s as char) %s ?", backtick(probe.Schema), backtick(probe.Table), backtick(probe.Column), op)
			if err := r.conn.QueryRowContext(ctx, text, probe.Value).Scan(&n); err != nil {
				return err
			}
			counts = append(counts, float64(n))
		}
		return nil
	})
	return counts, err
}

func (r *myReader) each(ctx context.Context, text string, scan func(rows *sql.Rows) error) error {
	limited, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	rows, err := r.conn.QueryContext(limited, text)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// ReadStructure reads the catalogue and nothing else: the lists, details, kinds and keys of the one database
// the login was pointed at.
func (r *myReader) ReadStructure(ctx context.Context) (any, error) {
	type found struct{ schema, name, kind string }
	var tables []found
	err := r.each(ctx, "select table_schema, table_name, table_type from information_schema.tables where table_schema = database() and table_type in ('BASE TABLE', 'VIEW') order by table_schema, table_name", func(rows *sql.Rows) error {
		var f found
		var tableType string
		if err := rows.Scan(&f.schema, &f.name, &tableType); err != nil {
			return err
		}
		f.kind = "table"
		if strings.EqualFold(tableType, "VIEW") {
			f.kind = "view"
		}
		if allPlain(f.schema, f.name) {
			tables = append(tables, f)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	columns := map[string][]column{}
	err = r.each(ctx, "select table_name, column_name, data_type, column_type, is_nullable from information_schema.columns where table_schema = database() order by table_name, ordinal_position", func(rows *sql.Rows) error {
		var tableName, name, kind, native, nullable string
		if err := rows.Scan(&tableName, &name, &kind, &native, &nullable); err != nil {
			return err
		}
		if !plainName.MatchString(name) {
			return nil
		}
		valueKind := myValueType(strings.ToLower(kind))
		// A one-digit whole number is how MySQL keeps a yes/no.
		if strings.ToLower(native) == "tinyint(1)" {
			valueKind = "boolean"
		}
		columns[tableName] = append(columns[tableName], column{name, valueKind, cut(native, 100), nullable == "YES"})
		return nil
	})
	if err != nil {
		return nil, err
	}
	primary := map[string][]string{}
	type part struct{ col, refSchema, refTable, refCol string }
	foreignParts := map[string][]part{}
	var order []string
	err = r.each(ctx, "select table_name, constraint_name, column_name, referenced_table_schema, referenced_table_name, referenced_column_name from information_schema.key_column_usage where table_schema = database() order by table_name, constraint_name, ordinal_position", func(rows *sql.Rows) error {
		var tableName, constraint, col string
		var refSchema, refTable, refCol sql.NullString
		if err := rows.Scan(&tableName, &constraint, &col, &refSchema, &refTable, &refCol); err != nil {
			return err
		}
		if constraint == "PRIMARY" {
			primary[tableName] = append(primary[tableName], col)
		}
		if refTable.Valid {
			key := tableName + "\x00" + constraint
			if _, seen := foreignParts[key]; !seen {
				order = append(order, key)
			}
			foreignParts[key] = append(foreignParts[key], part{col, refSchema.String, refTable.String, refCol.String})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	foreign := map[string][]foreignKey{}
	for _, key := range order {
		parts := foreignParts[key]
		entry := foreignKey{RefSchema: parts[0].refSchema, RefTable: parts[0].refTable}
		plain := true
		for _, p := range parts {
			if !allPlain(p.col, p.refSchema, p.refTable, p.refCol) {
				plain = false
			}
			entry.Columns = append(entry.Columns, p.col)
			entry.RefColumns = append(entry.RefColumns, p.refCol)
		}
		if plain {
			tableName := strings.SplitN(key, "\x00", 2)[0]
			foreign[tableName] = append(foreign[tableName], entry)
		}
	}
	out := structure{Engine: "mysql", Tables: []table{}}
	for _, t := range tables {
		entry := table{Schema: t.schema, Name: t.name, Kind: t.kind, Columns: columns[t.name], PrimaryKey: primary[t.name], ForeignKeys: foreign[t.name]}
		if entry.Columns == nil {
			entry.Columns = []column{}
		}
		if entry.PrimaryKey == nil {
			entry.PrimaryKey = []string{}
		}
		if entry.ForeignKeys == nil {
			entry.ForeignKeys = []foreignKey{}
		}
		out.Tables = append(out.Tables, entry)
	}
	onlyReadableLinks(out.Tables)
	return out, nil
}

var (
	writing    = regexp.MustCompile(`\b(INSERT|UPDATE|DELETE|DROP|ALTER|TRIGGER|REFERENCES|INDEX)\b`)
	creating   = regexp.MustCompile(`\bCREATE( VIEW| ROUTINE| TEMPORARY TABLES)?\b`)
	everyRight = regexp.MustCompile(`\bALL PRIVILEGES\b`)
	roles      = regexp.MustCompile(`\b(CREATE USER|CREATE ROLE|GRANT OPTION)\b`)
	super      = regexp.MustCompile(`\b(SUPER|SYSTEM_USER)\b`)
	rowWrites  = regexp.MustCompile(`\b(INSERT|UPDATE|DELETE|ALL PRIVILEGES)\b`)
	oneTable   = regexp.MustCompile("ON `[^`]+`\\.`([^`]+)`")
	wholeDb    = regexp.MustCompile(" ON (\\*|`[^`]+`)\\.\\* ")
)

// InspectLogin checks what the login is able to do, from what the database says it was granted. It never
// attempts a change. MySQL keeps no ownership of a list, so nothing is counted as owned.
func (r *myReader) InspectLogin(ctx context.Context) (*LoginFindings, error) {
	var grants []string
	err := r.each(ctx, "show grants", func(rows *sql.Rows) error {
		var grant string
		if err := rows.Scan(&grant); err != nil {
			return err
		}
		grants = append(grants, strings.ToUpper(grant))
		return nil
	})
	if err != nil {
		return nil, err
	}
	limited, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var serverVersion string
	var readOnly int
	var database sql.NullString
	if err := r.conn.QueryRowContext(limited, "select version(), @@global.read_only, database()").Scan(&serverVersion, &readOnly, &database); err != nil {
		return nil, err
	}
	name := strings.ToUpper(database.String)
	before := func(grant string) string { return strings.SplitN(grant, " ON ", 2)[0] }
	var here []string
	for _, grant := range grants {
		// A grant covers this database when it is on everything, on this database, or on one of its lists.
		if strings.Contains(grant, " ON *.* ") || strings.Contains(grant, " ON `"+name+"`.") || strings.Contains(grant, " ON `"+strings.ReplaceAll(name, "_", `\_`)+"`.") {
			here = append(here, grant)
		}
	}
	has := func(words *regexp.Regexp) bool {
		for _, grant := range here {
			if words.MatchString(before(grant)) {
				return true
			}
		}
		return false
	}
	everything := has(everyRight)
	found := &LoginFindings{ServerVersion: serverVersion, Replica: readOnly == 1, TablesWithoutRowSecurity: []string{}}
	found.CanCreate = everything || has(creating)
	for _, grant := range grants {
		if roles.MatchString(grant) {
			found.CreateRole = true
		}
		if super.MatchString(before(grant)) {
			found.Superuser = true
		}
	}
	err = r.each(ctx, "select concat(table_schema, '.', table_name) from information_schema.tables where table_schema = database() and table_type = 'BASE TABLE' order by 1", func(rows *sql.Rows) error {
		var list string
		if err := rows.Scan(&list); err != nil {
			return err
		}
		found.ReadableTables++
		// MySQL has no policies of its own between companies: every list is without one.
		found.TablesWithoutRowSecurity = append(found.TablesWithoutRowSecurity, list)
		return nil
	})
	if err != nil {
		return nil, err
	}
	named := map[string]bool{}
	wide := false
	for _, grant := range here {
		if !rowWrites.MatchString(before(grant)) {
			continue
		}
		if wholeDb.MatchString(grant) {
			wide = true
		} else if one := oneTable.FindStringSubmatch(grant); one != nil {
			named[one[1]] = true
		}
	}
	found.WritableTables = len(named)
	if wide {
		found.WritableTables = found.ReadableTables
	}
	found.CanWrite = found.Superuser || found.CreateRole || found.CanCreate || everything || has(writing) || found.WritableTables > 0
	return found, nil
}
