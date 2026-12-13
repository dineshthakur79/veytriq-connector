package main

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The PostgreSQL reader. It holds no logic about what may be read: it opens a connection with the customer's
// own read-only login, binds it to one company, runs the one statement it is given under a time limit, and
// hands the lines back.

type pgReader struct{ conn *pgx.Conn }

const userSchema = "n.nspname not in ('pg_catalog', 'information_schema') and n.nspname !~ '^pg_'"

func openPostgres(ctx context.Context, s Settings) (Reader, error) {
	port := s.Port
	if port == 0 {
		port = 5432
	}
	config, err := pgx.ParseConfig("")
	if err != nil {
		return nil, err
	}
	config.Host = s.Server
	config.Port = uint16(port)
	config.Database = s.Database
	config.User = s.User
	config.Password = s.Password
	config.RuntimeParams["application_name"] = "veytriq-read"
	config.ConnectTimeout = 8 * time.Second
	switch s.Secure {
	case "off":
		config.TLSConfig = nil
	case "strict":
		config.TLSConfig = &tls.Config{ServerName: s.Server, MinVersion: tls.VersionTLS12}
	default:
		// Encrypted where the server can, accepting its own certificate; a server with no encryption at all is
		// still reached, as a local one usually has none.
		config.TLSConfig = &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12} //nolint:gosec
		config.Fallbacks = append(config.Fallbacks, &pgconn.FallbackConfig{Host: s.Server, Port: uint16(port), TLSConfig: nil})
	}
	// Statements are sent with their values apart from the text, and nothing is kept prepared between them.
	config.DefaultQueryExecMode = pgx.QueryExecModeExec
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return nil, err
	}
	// Belt and braces: even a login that could change things opens every transaction read-only. Money is written
	// the same way whatever the server's own setting ("$1,234.56", "-$1,234.56"), so fromText can read it exactly.
	if _, err := conn.Exec(ctx, "set default_transaction_read_only = on; set lc_monetary = 'C'"); err != nil {
		conn.Close(ctx)
		return nil, err
	}
	return &pgReader{conn}, nil
}

func (r *pgReader) Close() { _ = r.conn.Close(context.Background()) }

func (r *pgReader) Ping(ctx context.Context) error {
	_, err := r.conn.Exec(ctx, "select 1")
	return err
}

func pgValueType(category, name string) string {
	switch {
	case name == "uuid":
		return "uuid"
	case name == "json" || name == "jsonb":
		return "json"
	case name == "bytea":
		return "binary"
	case name == "date":
		return "date"
	case name == "timestamp" || name == "timestamptz":
		return "datetime"
	case category == "B":
		return "boolean"
	case category == "N":
		return "number"
	case category == "S":
		return "text"
	}
	return "other"
}

type column struct {
	Name       string `json:"name"`
	Type       string `json:"type"`
	NativeType string `json:"nativeType"`
	Nullable   bool   `json:"nullable"`
}
type foreignKey struct {
	Columns    []string `json:"columns"`
	RefSchema  string   `json:"refSchema"`
	RefTable   string   `json:"refTable"`
	RefColumns []string `json:"refColumns"`
}
type table struct {
	Schema      string       `json:"schema"`
	Name        string       `json:"name"`
	Kind        string       `json:"kind,omitempty"`
	Columns     []column     `json:"columns"`
	PrimaryKey  []string     `json:"primaryKey"`
	ForeignKeys []foreignKey `json:"foreignKeys"`
	// Partly is set where the login may read only some of the list's details.
	Partly bool `json:"partly,omitempty"`
}
type structure struct {
	Engine string  `json:"engine"`
	Tables []table `json:"tables"`
	// Unread counts the lists the login may not read at all.
	Unread int `json:"unread,omitempty"`
}

func allPlain(names ...string) bool {
	for _, name := range names {
		if !plainName.MatchString(name) {
			return false
		}
	}
	return true
}

func cut(text string, n int) string {
	if len(text) > n {
		return text[:n]
	}
	return text
}

// ReadStructure reads the catalogue and nothing else: the lists, details, kinds and keys the login can see.
func (r *pgReader) ReadStructure(ctx context.Context) (any, error) {
	type found struct {
		schema, name, kind string
		oid                uint32
		partly             bool
	}
	rows, err := r.conn.Query(ctx, `select n.nspname::text, c.relname::text, c.oid::int8, c.relkind::text,
         exists (select 1 from pg_attribute a where a.attrelid = c.oid and a.attnum > 0 and not a.attisdropped
           and not has_column_privilege(c.oid, a.attnum, 'SELECT'))
       from pg_class c join pg_namespace n on n.oid = c.relnamespace
       where c.relkind in ('r', 'p', 'v', 'm') and `+userSchema+`
         and has_schema_privilege(n.oid, 'USAGE') and has_any_column_privilege(c.oid, 'SELECT')
       order by 1, 2`)
	if err != nil {
		return nil, err
	}
	var tables []found
	for rows.Next() {
		var f found
		var oid int64
		var relkind string
		if err := rows.Scan(&f.schema, &f.name, &oid, &relkind, &f.partly); err != nil {
			rows.Close()
			return nil, err
		}
		f.oid = uint32(oid)
		f.kind = "table"
		if relkind == "v" || relkind == "m" {
			f.kind = "view"
		}
		if allPlain(f.schema, f.name) {
			tables = append(tables, f)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	oids := make([]string, len(tables))
	for i, t := range tables {
		oids[i] = strconv.FormatUint(uint64(t.oid), 10)
	}
	list := "{" + strings.Join(oids, ",") + "}"

	columns := map[uint32][]column{}
	rows, err = r.conn.Query(ctx, `select a.attrelid::int8, a.attname::text, format_type(a.atttypid, a.atttypmod),
         a.attnotnull, t.typcategory::text, t.typname::text
       from pg_attribute a join pg_type t on t.oid = a.atttypid
       where a.attrelid = any($1::oid[]) and a.attnum > 0 and not a.attisdropped
         and has_column_privilege(a.attrelid, a.attnum, 'SELECT')
       order by a.attrelid, a.attnum`, list)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var oid int64
		var name, native, category, typname string
		var notnull bool
		if err := rows.Scan(&oid, &name, &native, &notnull, &category, &typname); err != nil {
			rows.Close()
			return nil, err
		}
		if !plainName.MatchString(name) {
			continue
		}
		columns[uint32(oid)] = append(columns[uint32(oid)], column{name, pgValueType(category, typname), cut(native, 100), !notnull})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	primary := map[uint32][]string{}
	foreign := map[uint32][]foreignKey{}
	rows, err = r.conn.Query(ctx, `select con.conrelid::int8, con.contype::text,
         (select array_agg(att.attname::text order by k.ord) from unnest(con.conkey) with ordinality k(num, ord)
            join pg_attribute att on att.attrelid = con.conrelid and att.attnum = k.num),
         fn.nspname::text, fc.relname::text,
         (select array_agg(att.attname::text order by k.ord) from unnest(con.confkey) with ordinality k(num, ord)
            join pg_attribute att on att.attrelid = con.confrelid and att.attnum = k.num)
       from pg_constraint con
       left join pg_class fc on fc.oid = con.confrelid
       left join pg_namespace fn on fn.oid = fc.relnamespace
       where con.conrelid = any($1::oid[]) and con.contype in ('p', 'f')
       order by con.conrelid, con.conname`, list)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var oid int64
		var kind string
		var cols, refCols []string
		var refSchema, refTable *string
		if err := rows.Scan(&oid, &kind, &cols, &refSchema, &refTable, &refCols); err != nil {
			rows.Close()
			return nil, err
		}
		if kind == "p" {
			if _, seen := primary[uint32(oid)]; !seen {
				primary[uint32(oid)] = cols
			}
			continue
		}
		if refSchema == nil || refTable == nil || refCols == nil {
			continue
		}
		if !allPlain(append(append(append([]string{}, cols...), *refSchema, *refTable), refCols...)...) {
			continue
		}
		foreign[uint32(oid)] = append(foreign[uint32(oid)], foreignKey{cols, *refSchema, *refTable, refCols})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := structure{Engine: "postgresql", Tables: []table{}}
	if err := r.conn.QueryRow(ctx, `select count(*)::int from pg_class c join pg_namespace n on n.oid = c.relnamespace
       where c.relkind in ('r', 'p', 'v', 'm') and `+userSchema+`
         and has_schema_privilege(n.oid, 'USAGE') and not has_any_column_privilege(c.oid, 'SELECT')`).Scan(&out.Unread); err != nil {
		return nil, err
	}
	for _, t := range tables {
		entry := table{Schema: t.schema, Name: t.name, Kind: t.kind, Columns: columns[t.oid], PrimaryKey: primary[t.oid], ForeignKeys: foreign[t.oid], Partly: t.partly}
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

// InspectLogin checks what the login is able to do, from the catalogue. It never attempts a change.
func (r *pgReader) InspectLogin(ctx context.Context) (*LoginFindings, error) {
	var super, bypass, createRole, createDb, replica, dbCreate, schemaCreate bool
	var serverVersion string
	err := r.conn.QueryRow(ctx, `select r.rolsuper, r.rolbypassrls, r.rolcreaterole, r.rolcreatedb, pg_is_in_recovery(),
         current_setting('server_version'),
         has_database_privilege(current_database(), 'CREATE'),
         exists (select 1 from pg_namespace n where `+userSchema+` and has_schema_privilege(n.oid, 'CREATE'))
       from pg_roles r where r.rolname = current_user`).Scan(&super, &bypass, &createRole, &createDb, &replica, &serverVersion, &dbCreate, &schemaCreate)
	if err != nil {
		return nil, err
	}
	// A list counts as readable when any of its details may be read (a login made by the grants script reads by
	// detail), and as writable when any detail may be written, whether or not it may also be read.
	rows, err := r.conn.Query(ctx, `select n.nspname || '.' || c.relname,
         (has_any_column_privilege(c.oid, 'INSERT') or has_any_column_privilege(c.oid, 'UPDATE')
           or has_table_privilege(c.oid, 'DELETE') or has_table_privilege(c.oid, 'TRUNCATE')),
         pg_get_userbyid(c.relowner) = current_user, c.relrowsecurity, has_any_column_privilege(c.oid, 'SELECT')
       from pg_class c join pg_namespace n on n.oid = c.relnamespace
       where c.relkind in ('r', 'p') and `+userSchema+`
         and has_schema_privilege(n.oid, 'USAGE')
       order by 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := &LoginFindings{Superuser: super, BypassRls: bypass, CreateRole: createRole, Replica: replica, ServerVersion: serverVersion, TablesWithoutRowSecurity: []string{}}
	for rows.Next() {
		var name string
		var writable, owned, rls, readable bool
		if err := rows.Scan(&name, &writable, &owned, &rls, &readable); err != nil {
			return nil, err
		}
		if writable {
			found.WritableTables++
		}
		if owned {
			found.OwnedTables++
		}
		if !readable {
			continue
		}
		found.ReadableTables++
		if !rls {
			found.TablesWithoutRowSecurity = append(found.TablesWithoutRowSecurity, name)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	found.CanCreate = dbCreate || schemaCreate || createDb
	found.CanWrite = super || createRole || found.CanCreate || found.WritableTables > 0 || found.OwnedTables > 0
	return found, nil
}

// asText turns a value from a plan into the text PostgreSQL is sent, as the product's own reader sends it.
func asText(value any) any {
	switch v := value.(type) {
	case nil:
		return nil
	case string:
		return v
	case bool:
		if v {
			return "true"
		}
		return "false"
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case []any:
		parts := make([]string, len(v))
		for i, each := range v {
			switch e := asText(each).(type) {
			case nil:
				parts[i] = "NULL"
			case string:
				parts[i] = `"` + strings.ReplaceAll(strings.ReplaceAll(e, `\`, `\\`), `"`, `\"`) + `"`
			}
		}
		return "{" + strings.Join(parts, ",") + "}"
	default:
		raw, _ := json.Marshal(v)
		return string(raw)
	}
}

// fromText turns one value PostgreSQL sent, as text, into what the product expects: whole and decimal numbers as
// numbers, a date as its calendar date, a moment as the same instant written the standard way.
func fromText(oid uint32, raw []byte) any {
	if raw == nil {
		return nil
	}
	text := string(raw)
	switch oid {
	case 16: // boolean
		return text == "t"
	case 20, 21, 23, 26, 700, 701, 1700: // whole numbers, decimals
		if n, err := strconv.ParseFloat(text, 64); err == nil {
			return n
		}
		return text
	case 790: // money, written as the connection sets it (lc_monetary C): "$1,234.56" or "-$1,234.56"
		plain := strings.NewReplacer("$", "", ",", "").Replace(text)
		if n, err := strconv.ParseFloat(plain, 64); err == nil && plain != "" {
			return n
		}
		return text
	case 1082: // date: the calendar date, no shift
		return text
	case 1114: // a moment with no zone: the clock time it holds, unshifted, whatever this machine's own zone (as MySQL
		// and SQL Server moments with no zone are handed on)
		for _, layout := range []string{"2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05"} {
			if t, err := time.ParseInLocation(layout, text, time.UTC); err == nil {
				return t.UTC().Format("2006-01-02T15:04:05.000Z")
			}
		}
		return text
	case 1184: // a moment with its zone
		for _, layout := range []string{"2006-01-02 15:04:05.999999999Z07:00:00", "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999Z07"} {
			if t, err := time.Parse(layout, text); err == nil {
				return t.UTC().Format("2006-01-02T15:04:05.000Z")
			}
		}
		return text
	case 114, 3802: // json
		if json.Valid(raw) {
			return json.RawMessage(append([]byte{}, raw...))
		}
		return text
	case 17: // bytes, as the product's reader hands them on
		if strings.HasPrefix(text, `\x`) {
			if bytes, err := hex.DecodeString(text[2:]); err == nil {
				data := make([]int, len(bytes))
				for i, b := range bytes {
					data[i] = int(b)
				}
				return map[string]any{"type": "Buffer", "data": data}
			}
		}
		return text
	}
	return text
}

func (r *pgReader) inTransaction(ctx context.Context, scope Scope, timeoutMs int, work func(tx pgx.Tx) error) error {
	tx, err := r.conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	// Whatever happens, nothing of this read or its company stays on the connection.
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if timeoutMs < 1 {
		timeoutMs = 1
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf("set local statement_timeout = %d", timeoutMs)); err != nil {
		return err
	}
	if scope.Level == "B" {
		setting := ""
		if scope.Setting != nil {
			setting = *scope.Setting
		}
		if _, err := tx.Exec(ctx, "select set_config($1, $2, true)", setting, scope.ScopeValue); err != nil {
			return err
		}
	}
	return work(tx)
}

// RunPlan runs the one statement in a read-only transaction bound to one company, with a time limit. The
// company's value is set here, from the binding, and nowhere else.
func (r *pgReader) RunPlan(ctx context.Context, scope Scope, plan Plan) ([][]any, error) {
	values := make([]any, len(plan.Params))
	for i, value := range plan.Params {
		values[i] = asText(value)
	}
	if plan.ScopeParam != nil && *plan.ScopeParam >= 1 {
		for len(values) < *plan.ScopeParam {
			values = append(values, nil)
		}
		values[*plan.ScopeParam-1] = scope.ScopeValue
	}
	out := [][]any{}
	err := r.inTransaction(ctx, scope, int(plan.TimeoutMs), func(tx pgx.Tx) error {
		// Every value is asked for as text, and turned into what the product expects by its kind.
		args := append([]any{pgx.QueryResultFormats{pgx.TextFormatCode}}, values...)
		rows, err := tx.Query(ctx, plan.Text, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		fields := rows.FieldDescriptions()
		for rows.Next() {
			raw := rows.RawValues()
			line := make([]any, len(raw))
			for i, value := range raw {
				line[i] = fromText(fields[i].DataTypeOID, value)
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

// ScopeLeftBehind: after a transaction ends, nothing of its company may remain on the connection.
func (r *pgReader) ScopeLeftBehind(ctx context.Context, setting string) (*string, error) {
	var value *string
	if err := r.conn.QueryRow(ctx, "select current_setting($1, true)", setting).Scan(&value); err != nil {
		return nil, err
	}
	if value == nil || *value == "" {
		return nil, nil
	}
	return value, nil
}

func (r *pgReader) Probe(ctx context.Context, scope Scope, timeoutMs int, probes []ProbeAsk) ([]float64, error) {
	counts := []float64{}
	err := r.inTransaction(ctx, scope, timeoutMs, func(tx pgx.Tx) error {
		for _, probe := range probes {
			quoted := make([]string, 3)
			for i, name := range []string{probe.Schema, probe.Table, probe.Column} {
				quoted[i] = `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
			}
			op := "<>"
			if probe.Op == "eq" {
				op = "="
			}
			var n float64
			if err := tx.QueryRow(ctx, fmt.Sprintf("select count(*)::float8 from %s.%s where %s::text %s $1", quoted[0], quoted[1], quoted[2], op), probe.Value).Scan(&n); err != nil {
				return err
			}
			counts = append(counts, n)
		}
		return nil
	})
	return counts, err
}
