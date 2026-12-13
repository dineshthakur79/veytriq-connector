package main

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	mssql "github.com/microsoft/go-mssqldb"
)

// The SQL Server reader: the same job as the PostgreSQL one. It opens one connection with the customer's own
// read-only login, binds it to one company, runs the one statement it is given under a time limit, and returns
// lines. It holds no logic about what may be read.

type msReader struct {
	db   *sql.DB
	conn *sql.Conn
}

func openSqlServer(ctx context.Context, s Settings) (Reader, error) {
	host, instance, _ := strings.Cut(s.Server, `\`)
	address := url.URL{Scheme: "sqlserver", Host: host}
	// With no login given, the driver signs in as the Windows user running the connector.
	if !s.Windows {
		address.User = url.UserPassword(s.User, s.Password)
	}
	if s.Port != 0 {
		address.Host = host + ":" + strconv.Itoa(s.Port)
	}
	if instance != "" {
		address.Path = "/" + instance
	}
	query := url.Values{}
	query.Set("database", s.Database)
	query.Set("app name", "veytriq-read")
	// On an availability group this routes to a readable secondary where there is one.
	query.Set("ApplicationIntent", "ReadOnly")
	query.Set("dial timeout", "8")
	query.Set("connection timeout", "120")
	switch s.Secure {
	case "off":
		// For a server too old to encrypt. Said plainly on the page; never the default.
		query.Set("encrypt", "disable")
	case "strict":
		query.Set("encrypt", "true")
		query.Set("TrustServerCertificate", "false")
	default:
		query.Set("encrypt", "true")
		query.Set("TrustServerCertificate", "true")
	}
	address.RawQuery = query.Encode()
	db, err := sql.Open("sqlserver", address.String())
	if err != nil {
		return nil, err
	}
	// Exactly one connection: a company's connection is never shared.
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &msReader{db, conn}, nil
}

func (r *msReader) Close() {
	_ = r.conn.Close()
	_ = r.db.Close()
}

func (r *msReader) Ping(ctx context.Context) error {
	limited, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var ok int
	return r.conn.QueryRowContext(limited, "select 1 as ok").Scan(&ok)
}

func bracket(name string) string { return "[" + strings.ReplaceAll(name, "]", "]]") + "]" }

// msAnyDetail is the condition, for the list o of schema s, that the login holds a permission on the whole list or
// on any one of its details. SQL Server answers a question about the whole list with no when only details were granted.
func msAnyDetail(permission string) string {
	object := "quotename(s.name) + '.' + quotename(o.name)"
	return "(has_perms_by_name(" + object + ", 'OBJECT', '" + permission + "') = 1 or exists (select 1 from sys.columns dc where dc.object_id = o.object_id and has_perms_by_name(" + object + ", 'OBJECT', '" + permission + "', dc.name, 'COLUMN') = 1))"
}

func msValueType(name string) string {
	switch name {
	case "uniqueidentifier":
		return "uuid"
	case "bit":
		return "boolean"
	case "date":
		return "date"
	case "datetime", "datetime2", "smalldatetime", "datetimeoffset":
		return "datetime"
	case "tinyint", "smallint", "int", "bigint", "decimal", "numeric", "money", "smallmoney", "float", "real":
		return "number"
	case "char", "varchar", "nchar", "nvarchar", "text", "ntext", "sysname":
		return "text"
	case "binary", "varbinary", "image", "timestamp":
		return "binary"
	}
	return "other"
}

// msPlain turns one value SQL Server sent into what the product expects: a date as its calendar date, a moment
// written the standard way (a moment at midnight stays a moment), whole and decimal numbers as numbers.
func msPlain(kind string, value any) any {
	switch v := value.(type) {
	case nil:
		return nil
	case time.Time:
		if kind == "DATE" {
			return v.Format("2006-01-02")
		}
		return v.UTC().Format("2006-01-02T15:04:05.000Z")
	case []byte:
		switch kind {
		case "DECIMAL", "NUMERIC", "MONEY", "SMALLMONEY":
			if n, err := strconv.ParseFloat(string(v), 64); err == nil {
				return n
			}
			return string(v)
		case "UNIQUEIDENTIFIER":
			var id mssql.UniqueIdentifier
			if err := id.Scan(v); err == nil {
				return strings.ToUpper(id.String())
			}
			return nil
		case "BINARY", "VARBINARY", "IMAGE", "TIMESTAMP", "ROWVERSION":
			data := make([]int, len(v))
			for i, b := range v {
				data[i] = int(b)
			}
			return map[string]any{"type": "Buffer", "data": data}
		}
		return string(v)
	case int64:
		return v
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil
		}
		return v
	case bool:
		return v
	case string:
		return v
	}
	return fmt.Sprint(value)
}

// scoped runs work inside one transaction, with the company set for the database's own policies at level B
// and cleared again before the connection is used for anything else.
func (r *msReader) scoped(ctx context.Context, scope Scope, timeoutMs int, work func(ctx context.Context, tx *sql.Tx) error) error {
	if timeoutMs < 1 {
		timeoutMs = 1
	}
	// The whole of it gives up at the time limit, cancelling the statement in the database.
	limited, cancel := context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond+2*time.Second)
	defer cancel()
	tx, err := r.conn.BeginTx(limited, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	setting := ""
	if scope.Setting != nil {
		setting = *scope.Setting
	}
	context2 := func(value any) error {
		_, err := tx.ExecContext(context.WithoutCancel(ctx), "exec sp_set_session_context @key = @k, @value = @v", sql.Named("k", setting), sql.Named("v", value))
		return err
	}
	defer func() {
		if scope.Level == "B" {
			_ = context2(nil)
		}
		_ = tx.Rollback()
	}()
	// A reader that waits on a writer's lock gives up rather than queueing behind the customer's own work.
	if _, err := tx.ExecContext(limited, fmt.Sprintf("set lock_timeout %d", timeoutMs)); err != nil {
		return err
	}
	if scope.Level == "B" {
		if err := context2(scope.ScopeValue); err != nil {
			return err
		}
	}
	statement, stop := context.WithTimeout(limited, time.Duration(timeoutMs)*time.Millisecond)
	defer stop()
	return work(statement, tx)
}

func (r *msReader) RunPlan(ctx context.Context, scope Scope, plan Plan) ([][]any, error) {
	out := [][]any{}
	err := r.scoped(ctx, scope, int(plan.TimeoutMs), func(ctx context.Context, tx *sql.Tx) error {
		args := make([]any, 0, len(plan.Params)+1)
		named := func(i int, value any) {
			switch v := value.(type) {
			case float64:
				// A whole number is sent as one, as the product's own reader does.
				if v == math.Trunc(v) && math.Abs(v) < 9e15 {
					value = int64(v)
				}
			case []any, map[string]any:
				value = fmt.Sprint(v)
			}
			args = append(args, sql.Named("p"+strconv.Itoa(i+1), value))
		}
		count := len(plan.Params)
		if plan.ScopeParam != nil && *plan.ScopeParam > count {
			count = *plan.ScopeParam
		}
		for i := 0; i < count; i++ {
			if plan.ScopeParam != nil && *plan.ScopeParam == i+1 {
				named(i, scope.ScopeValue)
			} else if i < len(plan.Params) {
				named(i, plan.Params[i])
			} else {
				named(i, nil)
			}
		}
		rows, err := tx.QueryContext(ctx, plan.Text, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		kinds, err := rows.ColumnTypes()
		if err != nil {
			return err
		}
		for rows.Next() {
			values := make([]any, len(kinds))
			targets := make([]any, len(kinds))
			for i := range values {
				targets[i] = &values[i]
			}
			if err := rows.Scan(targets...); err != nil {
				return err
			}
			line := make([]any, len(values))
			for i, value := range values {
				line[i] = msPlain(strings.ToUpper(kinds[i].DatabaseTypeName()), value)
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

func (r *msReader) ScopeLeftBehind(ctx context.Context, setting string) (*string, error) {
	limited, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var value sql.NullString
	if err := r.conn.QueryRowContext(limited, "select cast(session_context(@k) as nvarchar(200)) as v", sql.Named("k", setting)).Scan(&value); err != nil {
		return nil, err
	}
	if !value.Valid || value.String == "" {
		return nil, nil
	}
	return &value.String, nil
}

func (r *msReader) Probe(ctx context.Context, scope Scope, timeoutMs int, probes []ProbeAsk) ([]float64, error) {
	counts := []float64{}
	err := r.scoped(ctx, scope, timeoutMs, func(ctx context.Context, tx *sql.Tx) error {
		for _, probe := range probes {
			op := "<>"
			if probe.Op == "eq" {
				op = "="
			}
			var n int64
			text := fmt.Sprintf("select count_big(*) as n from %s.%s where cast(%s as nvarchar(400)) %s @v", bracket(probe.Schema), bracket(probe.Table), bracket(probe.Column), op)
			if err := tx.QueryRowContext(ctx, text, sql.Named("v", probe.Value)).Scan(&n); err != nil {
				return err
			}
			counts = append(counts, float64(n))
		}
		return nil
	})
	return counts, err
}

func (r *msReader) query(ctx context.Context, text string, each func(rows *sql.Rows) error) error {
	limited, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	rows, err := r.conn.QueryContext(limited, text)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := each(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// ReadStructure reads the catalogue and nothing else: the lists, details, kinds and keys the login can see.
func (r *msReader) ReadStructure(ctx context.Context) (any, error) {
	type found struct {
		schema, name, kind string
		id                 int64
	}
	var tables []found
	known := map[int64]bool{}
	err := r.query(ctx, `select s.name as [schema], o.name as name, o.object_id as id, o.type as kind
           from sys.objects o join sys.schemas s on s.schema_id = o.schema_id
           where o.type in ('U', 'V') and o.is_ms_shipped = 0
             and `+msAnyDetail("SELECT")+`
           order by s.name, o.name`, func(rows *sql.Rows) error {
		var f found
		var kind string
		if err := rows.Scan(&f.schema, &f.name, &f.id, &kind); err != nil {
			return err
		}
		f.kind = "table"
		if strings.TrimSpace(kind) == "V" {
			f.kind = "view"
		}
		if allPlain(f.schema, f.name) {
			tables = append(tables, f)
			known[f.id] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	columns := map[int64][]column{}
	err = r.query(ctx, `select c.object_id as id, c.name as name, bt.name as [type],
                  t.name + case when bt.name in ('varchar', 'nvarchar', 'char', 'nchar', 'varbinary')
                    then '(' + case when c.max_length = -1 then 'max' else cast(c.max_length as varchar(10)) end + ')'
                    else '' end as native,
                  c.is_nullable as nullable
           from sys.columns c
           join sys.objects o on o.object_id = c.object_id
           join sys.schemas s on s.schema_id = o.schema_id
           join sys.types t on t.user_type_id = c.user_type_id
           join sys.types bt on bt.user_type_id = t.system_type_id
           where o.type in ('U', 'V') and o.is_ms_shipped = 0
             and has_perms_by_name(quotename(s.name) + '.' + quotename(o.name), 'OBJECT', 'SELECT', c.name, 'COLUMN') = 1
           order by c.object_id, c.column_id`, func(rows *sql.Rows) error {
		var id int64
		var name, kind, native string
		var nullable bool
		if err := rows.Scan(&id, &name, &kind, &native, &nullable); err != nil {
			return err
		}
		if known[id] && plainName.MatchString(name) {
			columns[id] = append(columns[id], column{name, msValueType(kind), cut(native, 100), nullable})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	primary := map[int64][]string{}
	err = r.query(ctx, `select i.object_id as id, c.name as name
         from sys.indexes i
         join sys.index_columns ic on ic.object_id = i.object_id and ic.index_id = i.index_id
         join sys.columns c on c.object_id = ic.object_id and c.column_id = ic.column_id
         where i.is_primary_key = 1 order by i.object_id, ic.key_ordinal`, func(rows *sql.Rows) error {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return err
		}
		primary[id] = append(primary[id], name)
		return nil
	})
	if err != nil {
		return nil, err
	}

	type part struct{ col, refSchema, refTable, refCol string }
	type key struct {
		table int64
		parts []part
	}
	keys := map[int64]*key{}
	var order []int64
	err = r.query(ctx, `select fk.object_id as fk, fk.parent_object_id as id, pc.name as col,
                rs.name as ref_schema, ro.name as ref_table, rc.name as ref_col
         from sys.foreign_keys fk
         join sys.foreign_key_columns k on k.constraint_object_id = fk.object_id
         join sys.columns pc on pc.object_id = k.parent_object_id and pc.column_id = k.parent_column_id
         join sys.columns rc on rc.object_id = k.referenced_object_id and rc.column_id = k.referenced_column_id
         join sys.objects ro on ro.object_id = fk.referenced_object_id
         join sys.schemas rs on rs.schema_id = ro.schema_id
         order by fk.object_id, k.constraint_column_id`, func(rows *sql.Rows) error {
		var fk, id int64
		var p part
		if err := rows.Scan(&fk, &id, &p.col, &p.refSchema, &p.refTable, &p.refCol); err != nil {
			return err
		}
		if keys[fk] == nil {
			keys[fk] = &key{table: id}
			order = append(order, fk)
		}
		keys[fk].parts = append(keys[fk].parts, p)
		return nil
	})
	if err != nil {
		return nil, err
	}
	foreign := map[int64][]foreignKey{}
	for _, fk := range order {
		k := keys[fk]
		entry := foreignKey{RefSchema: k.parts[0].refSchema, RefTable: k.parts[0].refTable}
		plain := true
		for _, p := range k.parts {
			if !allPlain(p.col, p.refSchema, p.refTable, p.refCol) {
				plain = false
			}
			entry.Columns = append(entry.Columns, p.col)
			entry.RefColumns = append(entry.RefColumns, p.refCol)
		}
		if plain {
			foreign[k.table] = append(foreign[k.table], entry)
		}
	}

	out := structure{Engine: "sqlserver", Tables: []table{}}
	for _, t := range tables {
		entry := table{Schema: t.schema, Name: t.name, Kind: t.kind, Columns: columns[t.id], PrimaryKey: primary[t.id], ForeignKeys: foreign[t.id]}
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
func (r *msReader) InspectLogin(ctx context.Context) (*LoginFindings, error) {
	limited, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var sysadmin, owner, createTable, alterRole, alterPolicy sql.NullInt64
	var updateability, serverVersion sql.NullString
	err := r.conn.QueryRowContext(limited, `select is_srvrolemember('sysadmin') as sysadmin, is_member('db_owner') as owner,
                has_perms_by_name(db_name(), 'DATABASE', 'CREATE TABLE') as create_table,
                has_perms_by_name(db_name(), 'DATABASE', 'ALTER ANY ROLE') as alter_role,
                has_perms_by_name(db_name(), 'DATABASE', 'ALTER ANY SECURITY POLICY') as alter_policy,
                cast(databasepropertyex(db_name(), 'Updateability') as nvarchar(20)) as updateability,
                cast(serverproperty('ProductVersion') as nvarchar(40)) as version`).Scan(&sysadmin, &owner, &createTable, &alterRole, &alterPolicy, &updateability, &serverVersion)
	if err != nil {
		return nil, err
	}
	found := &LoginFindings{
		Superuser: sysadmin.Int64 == 1 || owner.Int64 == 1,
		// Someone who can alter the security policy can switch the database's own boundary between companies off.
		BypassRls:                alterPolicy.Int64 == 1,
		CreateRole:               alterRole.Int64 == 1,
		CanCreate:                createTable.Int64 == 1,
		Replica:                  updateability.String == "READ_ONLY",
		ServerVersion:            serverVersion.String,
		TablesWithoutRowSecurity: []string{},
	}
	if !serverVersion.Valid {
		found.ServerVersion = "unknown"
	}
	// A list counts as readable when any of its details may be read (a login made by the grants script reads by
	// detail), and as writable when any detail may be changed, whether or not it may also be read.
	err = r.query(ctx, `select s.name + '.' + o.name as name,
                case when has_perms_by_name(quotename(s.name) + '.' + quotename(o.name), 'OBJECT', 'INSERT') = 1
                       or `+msAnyDetail("UPDATE")+`
                       or has_perms_by_name(quotename(s.name) + '.' + quotename(o.name), 'OBJECT', 'DELETE') = 1
                     then 1 else 0 end as writable,
                case when has_perms_by_name(quotename(s.name) + '.' + quotename(o.name), 'OBJECT', 'ALTER') = 1
                     then 1 else 0 end as alterable,
                case when exists (select 1 from sys.security_predicates p
                                  join sys.security_policies sp on sp.object_id = p.object_id
                                  where p.target_object_id = o.object_id and sp.is_enabled = 1)
                     then 1 else 0 end as rls,
                case when `+msAnyDetail("SELECT")+` then 1 else 0 end as readable
         from sys.objects o join sys.schemas s on s.schema_id = o.schema_id
         where o.type = 'U' and o.is_ms_shipped = 0
         order by 1`, func(rows *sql.Rows) error {
		var name string
		var writable, alterable, rls, readable int64
		if err := rows.Scan(&name, &writable, &alterable, &rls, &readable); err != nil {
			return err
		}
		if writable == 1 {
			found.WritableTables++
		}
		if alterable == 1 {
			found.OwnedTables++
		}
		if readable != 1 {
			return nil
		}
		found.ReadableTables++
		if rls != 1 {
			found.TablesWithoutRowSecurity = append(found.TablesWithoutRowSecurity, name)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	found.CanWrite = found.Superuser || found.CreateRole || found.CanCreate || found.WritableTables > 0 || found.OwnedTables > 0
	return found, nil
}
