/**
 * WHAT A SYSTEM SAYS OF ITSELF (spec 33.22c). A database of many years carries its own documentation: comments on
 * lists and details, the definitions of its views (the vendor saying how lists go together and what the result is
 * called), the text of its routines and triggers (how the business is operated: what is checked, what is written
 * when, how a total is worked out), check rules and default values (the allowed states and the starting one), and
 * unique rules. All of it is read from the catalogue, each as one read-only statement under a time limit; nothing is
 * executed and no entry is read. A login that may not see a part is told apart ("unreadable"), never a failure.
 */
export interface SelfDescription {
  comments: { list: string; detail?: string; text: string }[];
  views: { name: string; definition: string }[];
  routines: { name: string; kind: string; definition: string }[];
  checks: { list: string; rule: string }[];
  defaults: { list: string; detail: string; value: string }[];
  uniques: { list: string; details: string[] }[];
  /** Indexes: what the system's people search and sort by. */
  indexes: { list: string; details: string[]; unique: boolean }[];
  /** Details the system works out itself, with the vendor's own formula. */
  computed: { list: string; detail: string; formula: string }[];
  /** Entries in each list from the system's own statistics (no list is scanned), and when it was last written where kept. */
  counts: { list: string; rows: number | null; lastWritten?: string }[];
  /** What could not be read with this login, in plain words. */
  unreadable: string[];
}

/** The most kept of any one definition, and of each kind. */
const MOST_TEXT = 4000;
const MOST = { comments: 5000, views: 300, routines: 300, checks: 2000, defaults: 5000, uniques: 2000, indexes: 5000, computed: 2000, counts: 10000 };

export const emptySelf = (): SelfDescription => ({ comments: [], views: [], routines: [], checks: [], defaults: [], uniques: [], indexes: [], computed: [], counts: [], unreadable: [] });

const clip = (text: unknown, most = MOST_TEXT) => String(text ?? "").replace(/\s+/g, " ").trim().slice(0, most);

/** Runs each part on its own, so a part the login may not see leaves the rest. */
export async function gatherSelf(parts: { name: string; run: () => Promise<void> }[], into: SelfDescription): Promise<SelfDescription> {
  for (const part of parts)
    try {
      await part.run();
    } catch {
      into.unreadable.push(part.name);
    }
  return into;
}

type Q = <T>(text: string, values?: unknown[]) => Promise<T[]>;

/** PostgreSQL: comments, views, functions and procedures, triggers, check and unique rules, defaults. */
export function postgresSelf(q: Q, schemas: string[]): Promise<SelfDescription> {
  const out = emptySelf();
  return gatherSelf(
    [
      {
        name: "comments",
        run: async () => {
          for (const row of await q<{ list: string; detail: string | null; text: string }>(
            `select c.relname as list, a.attname as detail, d.description as text
             from pg_description d join pg_class c on c.oid = d.objoid and d.classoid = 'pg_class'::regclass
             join pg_namespace n on n.oid = c.relnamespace
             left join pg_attribute a on a.attrelid = c.oid and a.attnum = d.objsubid and d.objsubid > 0
             where n.nspname = any($1) and c.relkind in ('r', 'v', 'm', 'p') limit ${MOST.comments}`,
            [schemas],
          ))
            out.comments.push({ list: row.list, ...(row.detail ? { detail: row.detail } : {}), text: clip(row.text, 500) });
        },
      },
      {
        name: "views",
        run: async () => {
          for (const row of await q<{ name: string; definition: string }>(
            `select viewname as name, definition from pg_views where schemaname = any($1) limit ${MOST.views}`,
            [schemas],
          ))
            out.views.push({ name: row.name, definition: clip(row.definition) });
        },
      },
      {
        name: "routines",
        run: async () => {
          for (const row of await q<{ name: string; kind: string; definition: string }>(
            `select p.proname as name, case p.prokind when 'p' then 'procedure' else 'function' end as kind, pg_get_functiondef(p.oid) as definition
             from pg_proc p join pg_namespace n on n.oid = p.pronamespace
             where n.nspname = any($1) and p.prokind in ('f', 'p') limit ${MOST.routines}`,
            [schemas],
          ))
            out.routines.push({ name: row.name, kind: row.kind, definition: clip(row.definition) });
          for (const row of await q<{ name: string; definition: string }>(
            `select t.tgname as name, pg_get_triggerdef(t.oid) as definition
             from pg_trigger t join pg_class c on c.oid = t.tgrelid join pg_namespace n on n.oid = c.relnamespace
             where n.nspname = any($1) and not t.tgisinternal limit ${MOST.routines}`,
            [schemas],
          ))
            out.routines.push({ name: row.name, kind: "trigger", definition: clip(row.definition) });
        },
      },
      {
        name: "rules",
        run: async () => {
          for (const row of await q<{ list: string; type: string; rule: string; details: string[] | null }>(
            `select c.relname as list, k.contype as type, pg_get_constraintdef(k.oid) as rule,
                    (select array_agg(a.attname::text order by a.attnum) from pg_attribute a where a.attrelid = c.oid and a.attnum = any(k.conkey)) as details
             from pg_constraint k join pg_class c on c.oid = k.conrelid join pg_namespace n on n.oid = c.relnamespace
             where n.nspname = any($1) and k.contype in ('c', 'u') limit ${MOST.checks}`,
            [schemas],
          ))
            if (row.type === "c") out.checks.push({ list: row.list, rule: clip(row.rule, 600) });
            else out.uniques.push({ list: row.list, details: row.details ?? [] });
        },
      },
      {
        name: "indexes",
        run: async () => {
          for (const row of await q<{ list: string; unique: boolean; details: string[] | null }>(
            `select c.relname as list, i.indisunique as unique,
                    (select array_agg(a.attname::text order by array_position(i.indkey::int2[], a.attnum)) from pg_attribute a where a.attrelid = c.oid and a.attnum = any(i.indkey::int2[])) as details
             from pg_index i join pg_class c on c.oid = i.indrelid join pg_namespace n on n.oid = c.relnamespace
             where n.nspname = any($1) and not i.indisprimary limit ${MOST.indexes}`,
            [schemas],
          ))
            if (row.details?.length) out.indexes.push({ list: row.list, details: row.details, unique: row.unique });
        },
      },
      {
        name: "computed details",
        run: async () => {
          for (const row of await q<{ list: string; detail: string; formula: string }>(
            `select table_name as list, column_name as detail, generation_expression as formula from information_schema.columns
             where table_schema = any($1) and is_generated = 'ALWAYS' limit ${MOST.computed}`,
            [schemas],
          ))
            out.computed.push({ list: row.list, detail: row.detail, formula: clip(row.formula, 300) });
        },
      },
      {
        name: "statistics",
        run: async () => {
          for (const row of await q<{ list: string; rows: number | null; written: Date | null }>(
            `select c.relname as list, case when c.reltuples < 0 then null else c.reltuples::float8 end as rows,
                    greatest(s.last_autovacuum, s.last_vacuum, s.last_autoanalyze, s.last_analyze) as written
             from pg_class c join pg_namespace n on n.oid = c.relnamespace left join pg_stat_user_tables s on s.relid = c.oid
             where n.nspname = any($1) and c.relkind in ('r', 'p') limit ${MOST.counts}`,
            [schemas],
          ))
            out.counts.push({ list: row.list, rows: row.rows === null ? null : Math.round(Number(row.rows)), ...(row.written ? { lastWritten: new Date(row.written).toISOString().slice(0, 10) } : {}) });
        },
      },
      {
        name: "defaults",
        run: async () => {
          for (const row of await q<{ list: string; detail: string; value: string }>(
            `select table_name as list, column_name as detail, column_default as value from information_schema.columns
             where table_schema = any($1) and column_default is not null and column_default not like 'nextval(%' limit ${MOST.defaults}`,
            [schemas],
          ))
            out.defaults.push({ list: row.list, detail: row.detail, value: clip(row.value, 120) });
        },
      },
    ],
    out,
  );
}

/** SQL Server: MS_Description, views, procedures, functions and triggers, check and unique rules, defaults. */
export function sqlServerSelf(q: Q): Promise<SelfDescription> {
  const out = emptySelf();
  return gatherSelf(
    [
      {
        name: "comments",
        run: async () => {
          for (const row of await q<{ list: string; detail: string | null; text: string }>(
            `select top ${MOST.comments} o.name as list, c.name as detail, cast(ep.value as nvarchar(2000)) as text
             from sys.extended_properties ep join sys.objects o on o.object_id = ep.major_id
             left join sys.columns c on c.object_id = ep.major_id and c.column_id = ep.minor_id and ep.minor_id > 0
             where ep.class = 1 and ep.name in ('MS_Description', 'Description', 'Caption') and o.is_ms_shipped = 0`,
          ))
            out.comments.push({ list: row.list, ...(row.detail ? { detail: row.detail } : {}), text: clip(row.text, 500) });
        },
      },
      {
        name: "views and routines",
        run: async () => {
          for (const row of await q<{ name: string; type: string; definition: string | null }>(
            `select top ${MOST.views + MOST.routines} o.name as name, o.type as type, m.definition as definition
             from sys.sql_modules m join sys.objects o on o.object_id = m.object_id
             where o.is_ms_shipped = 0 and o.type in ('V', 'P', 'FN', 'IF', 'TF', 'TR')`,
          )) {
            if (!row.definition) continue;
            if (row.type.trim() === "V") out.views.push({ name: row.name, definition: clip(row.definition) });
            else out.routines.push({ name: row.name, kind: row.type.trim() === "P" ? "procedure" : row.type.trim() === "TR" ? "trigger" : "function", definition: clip(row.definition) });
          }
        },
      },
      {
        name: "rules",
        run: async () => {
          for (const row of await q<{ list: string; rule: string }>(
            `select top ${MOST.checks} o.name as list, k.definition as rule from sys.check_constraints k join sys.objects o on o.object_id = k.parent_object_id`,
          ))
            out.checks.push({ list: row.list, rule: clip(row.rule, 600) });
          for (const row of await q<{ list: string; details: string }>(
            `select top ${MOST.uniques} o.name as list, string_agg(c.name, ',') as details
             from sys.key_constraints k join sys.objects o on o.object_id = k.parent_object_id
             join sys.index_columns ic on ic.object_id = k.parent_object_id and ic.index_id = k.unique_index_id
             join sys.columns c on c.object_id = ic.object_id and c.column_id = ic.column_id
             where k.type = 'UQ' group by o.name, k.name`,
          ))
            out.uniques.push({ list: row.list, details: row.details.split(",") });
        },
      },
      {
        name: "defaults",
        run: async () => {
          for (const row of await q<{ list: string; detail: string; value: string }>(
            `select top ${MOST.defaults} o.name as list, c.name as detail, d.definition as value
             from sys.default_constraints d join sys.objects o on o.object_id = d.parent_object_id
             join sys.columns c on c.object_id = d.parent_object_id and c.column_id = d.parent_column_id`,
          ))
            out.defaults.push({ list: row.list, detail: row.detail, value: clip(row.value, 120) });
        },
      },
      {
        name: "indexes",
        run: async () => {
          for (const row of await q<{ list: string; details: string; unique: boolean }>(
            `select top ${MOST.indexes} o.name as list, string_agg(c.name, ',') within group (order by ic.key_ordinal) as details, cast(i.is_unique as bit) as [unique]
             from sys.indexes i join sys.objects o on o.object_id = i.object_id
             join sys.index_columns ic on ic.object_id = i.object_id and ic.index_id = i.index_id and ic.is_included_column = 0
             join sys.columns c on c.object_id = ic.object_id and c.column_id = ic.column_id
             where o.is_ms_shipped = 0 and o.type = 'U' and i.is_primary_key = 0 and i.type > 0 group by o.name, i.name, i.is_unique`,
          ))
            out.indexes.push({ list: row.list, details: row.details.split(","), unique: Boolean(row.unique) });
        },
      },
      {
        name: "computed details",
        run: async () => {
          for (const row of await q<{ list: string; detail: string; formula: string }>(
            `select top ${MOST.computed} o.name as list, c.name as detail, c.definition as formula
             from sys.computed_columns c join sys.objects o on o.object_id = c.object_id where o.is_ms_shipped = 0`,
          ))
            out.computed.push({ list: row.list, detail: row.detail, formula: clip(row.formula, 300) });
        },
      },
      {
        name: "statistics",
        run: async () => {
          for (const row of await q<{ list: string; rows: number | null; written: Date | null }>(
            `select top ${MOST.counts} o.name as list, sum(p.rows) as rows,
                    (select max(u.last_user_update) from sys.dm_db_index_usage_stats u where u.object_id = o.object_id and u.database_id = db_id()) as written
             from sys.objects o join sys.partitions p on p.object_id = o.object_id and p.index_id in (0, 1)
             where o.type = 'U' and o.is_ms_shipped = 0 group by o.name, o.object_id`,
          ))
            out.counts.push({ list: row.list, rows: row.rows === null ? null : Number(row.rows), ...(row.written ? { lastWritten: new Date(row.written).toISOString().slice(0, 10) } : {}) });
        },
      },
    ],
    out,
  );
}

/** MySQL: comments of lists and details, views, routines, triggers, check rules (8.0.16 on), defaults. */
export function mySqlSelf(q: Q): Promise<SelfDescription> {
  const out = emptySelf();
  return gatherSelf(
    [
      {
        name: "comments",
        run: async () => {
          for (const row of await q<{ list: string; text: string }>(
            `select table_name as list, table_comment as text from information_schema.tables where table_schema = database() and table_comment <> '' limit ${MOST.comments}`,
          ))
            out.comments.push({ list: row.list, text: clip(row.text, 500) });
          for (const row of await q<{ list: string; detail: string; text: string; value: string | null }>(
            `select table_name as list, column_name as detail, column_comment as text, column_default as value
             from information_schema.columns where table_schema = database() and (column_comment <> '' or column_default is not null) limit ${MOST.comments}`,
          )) {
            if (row.text) out.comments.push({ list: row.list, detail: row.detail, text: clip(row.text, 500) });
            if (row.value !== null) out.defaults.push({ list: row.list, detail: row.detail, value: clip(row.value, 120) });
          }
        },
      },
      {
        name: "views",
        run: async () => {
          for (const row of await q<{ name: string; definition: string }>(
            `select table_name as name, view_definition as definition from information_schema.views where table_schema = database() limit ${MOST.views}`,
          ))
            out.views.push({ name: row.name, definition: clip(row.definition) });
        },
      },
      {
        name: "routines",
        run: async () => {
          for (const row of await q<{ name: string; kind: string; definition: string | null }>(
            `select routine_name as name, lower(routine_type) as kind, routine_definition as definition from information_schema.routines where routine_schema = database() limit ${MOST.routines}`,
          ))
            if (row.definition) out.routines.push({ name: row.name, kind: row.kind, definition: clip(row.definition) });
          for (const row of await q<{ name: string; definition: string }>(
            `select trigger_name as name, concat(action_timing, ' ', event_manipulation, ' on ', event_object_table, ': ', action_statement) as definition
             from information_schema.triggers where trigger_schema = database() limit ${MOST.routines}`,
          ))
            out.routines.push({ name: row.name, kind: "trigger", definition: clip(row.definition) });
        },
      },
      {
        name: "indexes and statistics",
        run: async () => {
          for (const row of await q<{ list: string; details: string; nonunique: number }>(
            `select table_name as list, group_concat(column_name order by seq_in_index) as details, max(non_unique) as nonunique
             from information_schema.statistics where table_schema = database() and index_name <> 'PRIMARY' group by table_name, index_name limit ${MOST.indexes}`,
          ))
            out.indexes.push({ list: row.list, details: row.details.split(","), unique: Number(row.nonunique) === 0 });
          for (const row of await q<{ list: string; rows: number | null; written: Date | null }>(
            `select table_name as list, table_rows as \`rows\`, update_time as written from information_schema.tables where table_schema = database() and table_type = 'BASE TABLE' limit ${MOST.counts}`,
          ))
            out.counts.push({ list: row.list, rows: row.rows === null ? null : Number(row.rows), ...(row.written ? { lastWritten: new Date(row.written).toISOString().slice(0, 10) } : {}) });
          for (const row of await q<{ list: string; detail: string; formula: string }>(
            `select table_name as list, column_name as detail, generation_expression as formula from information_schema.columns
             where table_schema = database() and generation_expression is not null and generation_expression <> '' limit ${MOST.computed}`,
          ))
            out.computed.push({ list: row.list, detail: row.detail, formula: clip(row.formula, 300) });
        },
      },
      {
        name: "rules",
        run: async () => {
          for (const row of await q<{ list: string; rule: string }>(
            `select t.table_name as list, c.check_clause as rule from information_schema.check_constraints c
             join information_schema.table_constraints t on t.constraint_schema = c.constraint_schema and t.constraint_name = c.constraint_name
             where c.constraint_schema = database() limit ${MOST.checks}`,
          ))
            out.checks.push({ list: row.list, rule: clip(row.rule, 600) });
        },
      },
    ],
    out,
  );
}
