package main

import (
	"context"
	"database/sql"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// What a system says of itself read on the customer's machine the same way Veytriq's
// server reads it: comments, the definitions of views, routines and triggers, check rules,
// starting values, unique rules, indexes, computed details and entry counts from the system's own statistics. Only
// the catalogue is read: no entry, nothing executed. Each part is one read-only statement under a time limit; a
// part the login may not see is said in "unreadable" and the rest is still read.

type selfPart struct {
	name string
	kind string
	text string
}

const selfTextMost = 4000

func clip(text string, most int) string {
	text = strings.Join(strings.Fields(text), " ")
	if len(text) > most {
		return text[:most]
	}
	return text
}

// dropSizes empties the statistics' counts of whole lists. They count every company's entries together, so none
// leave this computer where Veytriq says the system holds several companies.
func dropSizes(answer map[string]any) {
	answer["counts"] = []map[string]any{}
}

// gatherSelf runs each part with run (which gives every column as text, nil where empty) and builds the answer.
func gatherSelf(ctx context.Context, parts []selfPart, run func(ctx context.Context, text string, width int) ([][]*string, error)) map[string]any {
	out := map[string][]map[string]any{}
	for _, kind := range []string{"comments", "views", "routines", "checks", "defaults", "uniques", "indexes", "computed", "counts"} {
		out[kind] = []map[string]any{}
	}
	unreadable := []string{}
	widths := map[string]int{"comments": 3, "views": 2, "routines": 3, "checks": 2, "defaults": 3, "uniques": 2, "indexes": 3, "computed": 3, "counts": 3}
	s := func(v *string) string {
		if v == nil {
			return ""
		}
		return *v
	}
	for _, part := range parts {
		limited, cancel := context.WithTimeout(ctx, 15*time.Second)
		rows, err := run(limited, part.text, widths[part.kind])
		cancel()
		if err != nil {
			unreadable = append(unreadable, part.name)
			continue
		}
		for _, r := range rows {
			switch part.kind {
			case "comments":
				item := map[string]any{"list": s(r[0]), "text": clip(s(r[2]), 500)}
				if r[1] != nil && *r[1] != "" {
					item["detail"] = *r[1]
				}
				out["comments"] = append(out["comments"], item)
			case "views":
				out["views"] = append(out["views"], map[string]any{"name": s(r[0]), "definition": clip(s(r[1]), selfTextMost)})
			case "routines":
				if r[2] != nil {
					out["routines"] = append(out["routines"], map[string]any{"name": s(r[0]), "kind": s(r[1]), "definition": clip(s(r[2]), selfTextMost)})
				}
			case "checks":
				out["checks"] = append(out["checks"], map[string]any{"list": s(r[0]), "rule": clip(s(r[1]), 600)})
			case "defaults":
				out["defaults"] = append(out["defaults"], map[string]any{"list": s(r[0]), "detail": s(r[1]), "value": clip(s(r[2]), 120)})
			case "uniques":
				out["uniques"] = append(out["uniques"], map[string]any{"list": s(r[0]), "details": strings.Split(s(r[1]), ",")})
			case "indexes":
				out["indexes"] = append(out["indexes"], map[string]any{"list": s(r[0]), "details": strings.Split(s(r[1]), ","), "unique": s(r[2]) == "true" || s(r[2]) == "1"})
			case "computed":
				out["computed"] = append(out["computed"], map[string]any{"list": s(r[0]), "detail": s(r[1]), "formula": clip(s(r[2]), 300)})
			case "counts":
				item := map[string]any{"list": s(r[0]), "rows": nil}
				if n, err := strconv.ParseFloat(s(r[1]), 64); err == nil && n >= 0 {
					item["rows"] = int64(n)
				}
				if w := s(r[2]); len(w) >= 10 {
					item["lastWritten"] = w[:10]
				}
				out["counts"] = append(out["counts"], item)
			}
		}
	}
	answer := map[string]any{"unreadable": unreadable}
	for kind, items := range out {
		answer[kind] = items
	}
	return answer
}

// scanText reads rows of database/sql as text, nil where empty.
func scanText(rows *sql.Rows, width int) ([]*string, error) {
	values := make([]sql.NullString, width)
	targets := make([]any, width)
	for i := range values {
		targets[i] = &values[i]
	}
	if err := rows.Scan(targets...); err != nil {
		return nil, err
	}
	out := make([]*string, width)
	for i, v := range values {
		if v.Valid {
			text := v.String
			out[i] = &text
		}
	}
	return out, nil
}

var plainSchema = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

// pgReadable says that the login may read the list c, or at least one detail of it.
const pgReadable = `has_schema_privilege(c.relnamespace, 'USAGE') and has_any_column_privilege(c.oid, 'SELECT')`

// pgHiddenNames are the names no readable list shares, of the lists the login may not read, anywhere in the database.
const pgHiddenNames = `select c.relname::text, null::text from pg_class c join pg_namespace n on n.oid = c.relnamespace
	where c.relkind in ('r','p','v','m','f') and ` + userSchema + ` and not (` + pgReadable + `)
	except select c.relname::text, null::text from pg_class c join pg_namespace n on n.oid = c.relnamespace
	where c.relkind in ('r','p','v','m','f') and ` + userSchema + ` and ` + pgReadable

// pgSelfParts are the statements for PostgreSQL, for the schemas named (plain names only).
func pgSelfParts(schemas []string) []selfPart {
	kept := []string{}
	for _, schema := range schemas {
		if plainSchema.MatchString(schema) {
			kept = append(kept, "'"+schema+"'")
		}
	}
	if len(kept) == 0 {
		kept = []string{"'public'"}
	}
	in := "(" + strings.Join(kept, ",") + ")"
	// every says that each detail numbered in the array (a key's, an index's) may be read; 0 is an expression.
	every := func(details string) string {
		return ` and not exists (select 1 from unnest(` + details + `) k(num) where k.num > 0 and not has_column_privilege(c.oid, k.num, 'SELECT'))`
	}
	// columns is information_schema.columns held to the details that may be read.
	columns := `information_schema.columns i join pg_namespace n on n.nspname = i.table_schema
			join pg_class c on c.relnamespace = n.oid and c.relname = i.table_name
			join pg_attribute a on a.attrelid = c.oid and a.attname = i.column_name`
	readableColumn := pgReadable + ` and has_column_privilege(c.oid, a.attnum, 'SELECT')`
	return []selfPart{
		{"comments", "comments", `select c.relname::text, a.attname::text, d.description::text from pg_description d
			join pg_class c on c.oid = d.objoid and d.classoid = 'pg_class'::regclass join pg_namespace n on n.oid = c.relnamespace
			left join pg_attribute a on a.attrelid = c.oid and a.attnum = d.objsubid and d.objsubid > 0
			where n.nspname in ` + in + ` and c.relkind in ('r','v','m','p') and ` + pgReadable + `
			and (d.objsubid = 0 or has_column_privilege(c.oid, a.attnum, 'SELECT')) limit 5000`},
		{"views", "views", `select v.viewname::text, v.definition::text from pg_views v join pg_namespace n on n.nspname = v.schemaname
			join pg_class c on c.relnamespace = n.oid and c.relname = v.viewname where v.schemaname in ` + in + ` and ` + pgReadable + ` limit 300`},
		{"routines", "routines", `select p.proname::text, case p.prokind when 'p' then 'procedure' else 'function' end, pg_get_functiondef(p.oid)::text
			from pg_proc p join pg_namespace n on n.oid = p.pronamespace where n.nspname in ` + in + ` and p.prokind in ('f','p') limit 300`},
		{"triggers", "routines", `select t.tgname::text, 'trigger', pg_get_triggerdef(t.oid)::text from pg_trigger t join pg_class c on c.oid = t.tgrelid
			join pg_namespace n on n.oid = c.relnamespace where n.nspname in ` + in + ` and not t.tgisinternal and ` + pgReadable + ` limit 300`},
		{"rules", "checks", `select c.relname::text, pg_get_constraintdef(k.oid)::text from pg_constraint k join pg_class c on c.oid = k.conrelid
			join pg_namespace n on n.oid = c.relnamespace where n.nspname in ` + in + ` and k.contype = 'c' and ` + pgReadable + every("k.conkey") + ` limit 2000`},
		{"unique rules", "uniques", `select c.relname::text, (select string_agg(a.attname::text, ',' order by a.attnum) from pg_attribute a where a.attrelid = c.oid and a.attnum = any(k.conkey))
			from pg_constraint k join pg_class c on c.oid = k.conrelid join pg_namespace n on n.oid = c.relnamespace where n.nspname in ` + in + ` and k.contype = 'u' and ` + pgReadable + every("k.conkey") + ` limit 2000`},
		{"indexes", "indexes", `select c.relname::text, (select string_agg(a.attname::text, ',') from pg_attribute a where a.attrelid = c.oid and a.attnum = any(i.indkey::int2[])), i.indisunique::text
			from pg_index i join pg_class c on c.oid = i.indrelid join pg_namespace n on n.oid = c.relnamespace where n.nspname in ` + in + ` and not i.indisprimary and ` + pgReadable + every("i.indkey::int2[]") + ` limit 5000`},
		{"computed details", "computed", `select i.table_name::text, i.column_name::text, i.generation_expression::text from ` + columns + `
			where i.table_schema in ` + in + ` and i.is_generated = 'ALWAYS' and ` + readableColumn + ` limit 2000`},
		{"statistics", "counts", `select c.relname::text, case when c.reltuples < 0 then null else c.reltuples::text end,
			greatest(s.last_autovacuum, s.last_vacuum, s.last_autoanalyze, s.last_analyze)::text
			from pg_class c join pg_namespace n on n.oid = c.relnamespace left join pg_stat_user_tables s on s.relid = c.oid
			where n.nspname in ` + in + ` and c.relkind in ('r','p') and ` + pgReadable + ` limit 10000`},
		{"defaults", "defaults", `select i.table_name::text, i.column_name::text, i.column_default::text from ` + columns + `
			where i.table_schema in ` + in + ` and i.column_default is not null and i.column_default not like 'nextval(%' and ` + readableColumn + ` limit 5000`},
	}
}

// msSelfParts are the statements for SQL Server.
var msSelfParts = []selfPart{
	{"comments", "comments", `select top 5000 o.name, c.name, cast(ep.value as nvarchar(2000)) from sys.extended_properties ep
		join sys.objects o on o.object_id = ep.major_id left join sys.columns c on c.object_id = ep.major_id and c.column_id = ep.minor_id and ep.minor_id > 0
		where ep.class = 1 and ep.name in ('MS_Description','Description','Caption') and o.is_ms_shipped = 0`},
	{"views", "views", `select top 300 o.name, m.definition from sys.sql_modules m join sys.objects o on o.object_id = m.object_id where o.is_ms_shipped = 0 and o.type = 'V'`},
	{"routines", "routines", `select top 300 o.name, case rtrim(o.type) when 'P' then 'procedure' when 'TR' then 'trigger' else 'function' end, m.definition
		from sys.sql_modules m join sys.objects o on o.object_id = m.object_id where o.is_ms_shipped = 0 and o.type in ('P','FN','IF','TF','TR')`},
	{"rules", "checks", `select top 2000 o.name, k.definition from sys.check_constraints k join sys.objects o on o.object_id = k.parent_object_id`},
	{"defaults", "defaults", `select top 5000 o.name, c.name, d.definition from sys.default_constraints d join sys.objects o on o.object_id = d.parent_object_id
		join sys.columns c on c.object_id = d.parent_object_id and c.column_id = d.parent_column_id`},
	{"indexes", "indexes", `select top 5000 o.name, string_agg(c.name, ',') within group (order by ic.key_ordinal), cast(max(cast(i.is_unique as int)) as varchar(1))
		from sys.indexes i join sys.objects o on o.object_id = i.object_id join sys.index_columns ic on ic.object_id = i.object_id and ic.index_id = i.index_id and ic.is_included_column = 0
		join sys.columns c on c.object_id = ic.object_id and c.column_id = ic.column_id where o.is_ms_shipped = 0 and o.type = 'U' and i.is_primary_key = 0 and i.type > 0 group by o.name, i.name`},
	{"computed details", "computed", `select top 2000 o.name, c.name, c.definition from sys.computed_columns c join sys.objects o on o.object_id = c.object_id where o.is_ms_shipped = 0`},
	{"statistics", "counts", `select top 10000 o.name, cast(sum(p.rows) as varchar(30)),
		convert(varchar(30), (select max(u.last_user_update) from sys.dm_db_index_usage_stats u where u.object_id = o.object_id and u.database_id = db_id()), 23)
		from sys.objects o join sys.partitions p on p.object_id = o.object_id and p.index_id in (0, 1) where o.type = 'U' and o.is_ms_shipped = 0 group by o.name, o.object_id`},
}

// mySelfParts are the statements for MySQL, for the one database the login was pointed at.
var mySelfParts = []selfPart{
	{"comments", "comments", `select table_name, null, table_comment from information_schema.tables where table_schema = database() and table_comment <> '' limit 5000`},
	{"detail comments", "comments", `select table_name, column_name, column_comment from information_schema.columns where table_schema = database() and column_comment <> '' limit 5000`},
	{"defaults", "defaults", `select table_name, column_name, column_default from information_schema.columns where table_schema = database() and column_default is not null limit 5000`},
	{"views", "views", `select table_name, view_definition from information_schema.views where table_schema = database() limit 300`},
	{"routines", "routines", `select routine_name, lower(routine_type), routine_definition from information_schema.routines where routine_schema = database() limit 300`},
	{"triggers", "routines", `select trigger_name, 'trigger', concat(action_timing, ' ', event_manipulation, ' on ', event_object_table, ': ', action_statement) from information_schema.triggers where trigger_schema = database() limit 300`},
	{"rules", "checks", `select t.table_name, c.check_clause from information_schema.check_constraints c join information_schema.table_constraints t
		on t.constraint_schema = c.constraint_schema and t.constraint_name = c.constraint_name where c.constraint_schema = database() limit 2000`},
	{"indexes", "indexes", `select table_name, group_concat(column_name order by seq_in_index), case when max(non_unique) = 0 then 'true' else 'false' end
		from information_schema.statistics where table_schema = database() and index_name <> 'PRIMARY' group by table_name, index_name limit 5000`},
	{"statistics", "counts", `select table_name, cast(table_rows as char), cast(update_time as char) from information_schema.tables where table_schema = database() and table_type = 'BASE TABLE' limit 10000`},
	{"computed details", "computed", `select table_name, column_name, generation_expression from information_schema.columns where table_schema = database() and generation_expression is not null and generation_expression <> '' limit 2000`},
}

// sqlRunner reads every row of a statement as text through database/sql.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func sqlRunner(conn querier) func(ctx context.Context, text string, width int) ([][]*string, error) {
	return func(ctx context.Context, text string, width int) ([][]*string, error) {
		rows, err := conn.QueryContext(ctx, text)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := [][]*string{}
		for rows.Next() {
			row, err := scanText(rows, width)
			if err != nil {
				return nil, err
			}
			out = append(out, row)
		}
		return out, rows.Err()
	}
}

// ReadSelf for PostgreSQL: each statement in its own read-only transaction.
func (r *pgReader) ReadSelf(ctx context.Context, schemas []string) (any, error) {
	run := func(ctx context.Context, text string, width int) ([][]*string, error) {
		tx, err := r.conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			return nil, err
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		rows, err := tx.Query(ctx, text)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := [][]*string{}
		for rows.Next() {
			values := make([]*string, width)
			targets := make([]any, width)
			for i := range values {
				targets[i] = &values[i]
			}
			if err := rows.Scan(targets...); err != nil {
				return nil, err
			}
			out = append(out, values)
		}
		return out, rows.Err()
	}
	answer := gatherSelf(ctx, pgSelfParts(schemas), run)
	rows, err := run(ctx, pgHiddenNames, 2)
	if err != nil {
		// Without knowing which names to hold back, nothing that could carry one is sent.
		keepItems(answer, func(string, map[string]any) bool { return false })
		answer["unreadable"] = append(answer["unreadable"].([]string), "list rights")
		return answer, nil
	}
	hidden := []string{}
	for _, row := range rows {
		if row[0] != nil {
			hidden = append(hidden, *row[0])
		}
	}
	withoutHiddenNames(answer, hidden)
	return answer, nil
}

// ReadSelf for SQL Server.
func (r *msReader) ReadSelf(ctx context.Context, _ []string) (any, error) {
	run := sqlRunner(r.conn)
	return heldToReadable(ctx, gatherSelf(ctx, msSelfParts, run), run,
		`select s.name, o.name from sys.objects o join sys.schemas s on s.schema_id = o.schema_id
		where o.type in ('U','V','IF','TF','SN') and o.is_ms_shipped = 0 and `+msAnyDetail("SELECT")), nil
}

// ReadSelf for MySQL.
func (r *myReader) ReadSelf(ctx context.Context, _ []string) (any, error) {
	run := sqlRunner(r.conn)
	return heldToReadable(ctx, gatherSelf(ctx, mySelfParts, run), run,
		`select distinct table_schema, table_name from information_schema.columns
		where table_schema = database() and find_in_set('select', privileges) > 0`), nil
}
