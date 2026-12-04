import { z } from "zod";
import { keySchema, localeMapSchema, sensitivitySchema } from "../common";

/** A name as it exists in a connected database. Always quoted when compiled, never interpolated. */
export const sourceIdentSchema = z.string().regex(/^[A-Za-z_][A-Za-z0-9_]{0,62}$/, "a plain table or column name");

export const valueTypes = ["text", "number", "date", "datetime", "boolean", "uuid", "json", "binary", "other"] as const;
export type ValueType = (typeof valueTypes)[number];

/** A database's catalogue and nothing else: no rows, no statistics (technical design, stage 2). */
export const sourceStructureSchema = z.strictObject({
  engine: z.enum(["postgresql", "sqlserver", "mysql"]),
  tables: z.array(
    z.strictObject({
      schema: sourceIdentSchema,
      name: sourceIdentSchema,
      columns: z.array(
        z.strictObject({
          name: sourceIdentSchema,
          type: z.enum(valueTypes),
          nativeType: z.string().max(100),
          nullable: z.boolean(),
        }),
      ),
      primaryKey: z.array(sourceIdentSchema),
      foreignKeys: z.array(
        z.strictObject({
          columns: z.array(sourceIdentSchema).min(1),
          refSchema: sourceIdentSchema,
          refTable: sourceIdentSchema,
          refColumns: z.array(sourceIdentSchema).min(1),
        }),
      ),
    }),
  ),
});
export type SourceStructure = z.infer<typeof sourceStructureSchema>;
export type SourceTable = SourceStructure["tables"][number];

// ── Typed queries: the only way a read is requested (4.1 step 1) ────────────────

/** `field` on the root entity, or `entity.field` on one reached through a confirmed join. */
export const fieldRefSchema = z.string().regex(/^[a-z][a-z0-9_]{0,62}(\.[a-z][a-z0-9_]{0,62})?$/);

const scalar = z.union([z.string().max(200), z.number().finite(), z.boolean()]);

export const conditionSchema = z.union([
  z.strictObject({ field: fieldRefSchema, op: z.enum(["eq", "ne", "lt", "lte", "gt", "gte"]), value: scalar }),
  z.strictObject({ field: fieldRefSchema, op: z.literal("in"), values: z.array(scalar).min(1).max(100) }),
  z.strictObject({ field: fieldRefSchema, op: z.literal("between"), from: scalar, to: scalar }),
  z.strictObject({ field: fieldRefSchema, op: z.enum(["is_null", "not_null"]) }),
  /** Words that hold this text, whatever the capitals: for finding a record by part of its name. */
  z.strictObject({ field: fieldRefSchema, op: z.literal("contains"), value: z.string().min(2).max(100) }),
  /** Rows that have (or, negated, lack) at least one row in a child entity joined to this one. */
  z.strictObject({ exists: keySchema, negate: z.boolean().optional() }),
]);
export type Condition = z.infer<typeof conditionSchema>;

export const aggregateFns = ["count", "count_distinct", "sum", "avg", "min", "max"] as const;
/** `weekday` is 1 for Monday to 7 for Sunday, and `hour` 0 to 23: for when in the week or the day, not which date. */
export const buckets = ["day", "week", "month", "quarter", "year", "weekday", "hour"] as const;

export const typedQuerySchema = z
  .strictObject({
    entity: keySchema,
    select: z.array(fieldRefSchema).min(1).max(50).optional(),
    aggregates: z
      .array(
        z.strictObject({
          fn: z.enum(aggregateFns),
          field: fieldRefSchema.optional(),
          /**
           * In place of a field: the time from one date to another on the same entry (how long a visit ran,
           * how soon after it a note was written), in the unit named. For an average, a least, a most or a sum.
           */
          span: z
            .strictObject({ from: fieldRefSchema, to: fieldRefSchema, unit: z.enum(["minutes", "hours", "days"]) })
            .optional(),
          as: keySchema,
        }),
      )
      .min(1)
      .max(20)
      .optional(),
    groupBy: z
      .array(z.strictObject({ field: fieldRefSchema, bucket: z.enum(buckets).optional() }))
      .max(5)
      .optional(),
    where: z.array(conditionSchema).max(20).optional(),
    orderBy: z
      .array(z.strictObject({ by: z.string().max(130), dir: z.enum(["asc", "desc"]) }))
      .max(5)
      .optional(),
    limit: z.number().int().min(1).max(10_000).optional(),
  })
  .superRefine((query, ctx) => {
    if ((query.select === undefined) === (query.aggregates === undefined))
      ctx.addIssue({ code: "custom", path: [], message: "a query has either select or aggregates, never both" });
    if (query.groupBy?.length && !query.aggregates)
      ctx.addIssue({ code: "custom", path: ["groupBy"], message: "groupBy needs aggregates" });
    query.aggregates?.forEach((aggregate, i) => {
      if (aggregate.span && aggregate.field)
        ctx.addIssue({ code: "custom", path: ["aggregates", i], message: "give a field or a span, not both" });
      if (aggregate.span && !["avg", "min", "max", "sum"].includes(aggregate.fn))
        ctx.addIssue({ code: "custom", path: ["aggregates", i, "fn"], message: "a span takes avg, min, max or sum" });
      if (aggregate.fn !== "count" && !aggregate.field && !aggregate.span)
        ctx.addIssue({ code: "custom", path: ["aggregates", i, "field"], message: `${aggregate.fn} needs a field` });
    });
  });
export type TypedQuery = z.infer<typeof typedQuerySchema>;

// ── The read map: what a named person approved (GRD-003, GRD-004, GRD-008) ──────

export const aiLevels = ["aggregates", "reference", "record"] as const;
export const aiLevelSchema = z.enum(aiLevels);
export type AiLevel = z.infer<typeof aiLevelSchema>;

export const scopeRuleSchema = z.union([
  z.strictObject({
    column: sourceIdentSchema,
    /**
     * Some systems keep what is the same for every company (what each status code is called, the currencies,
     * the units) in the same lists as a company's own entries, under a company value of the system's own.
     * Where a named person has said so, entries under exactly these values are read beside the company's own.
     * Nothing else is ever read: an entry of any other company stays out, as before. Left out, only the
     * company's own entries are read.
     */
    shared: z
      .strictObject({ values: z.array(z.string().min(1).max(100)).min(1).max(5), confirmedBy: z.uuid() })
      .optional(),
  }),
  z.strictObject({ through: keySchema }),
  z.strictObject({ sharedReference: z.literal(true) }),
]);
export type ScopeRule = z.infer<typeof scopeRuleSchema>;

// ── What a detail is, worked out from its values, and how its values are kept (spec 33.20, UND-010 and UND-011) ──

/** The kind of a detail, from its values as well as its name. Readers use it; nothing is guessed from a name alone. */
export const detailKinds = [
  "identifier",
  "pointer",
  "name",
  "code",
  "yesno",
  "date",
  "datetime",
  "time",
  "money",
  "quantity",
  "percentage",
  "number",
  "free_text",
  "text",
  "email",
  "phone",
  "address",
] as const;
export type DetailKind = (typeof detailKinds)[number];

/**
 * How a date is kept when the database does not keep it as a date. `C` is the century digit of the old IBM
 * form (0 is 1900, 1 is 2000: CYYMMDD 1240315 is 2024-03-15). `JP_ERA` is a Japanese era year: a letter or the
 * era's name, then the year of the era, month and day (R6.03.15, H31/04/30, 令和6年3月15日); M 1868, T 1912,
 * S 1926, H 1989, R 2019 (year 1 of each). `EPOCH_S` and `EPOCH_MS` count from 1970-01-01 UTC.
 */
export const datePatterns = [
  "YYYYMMDD",
  "YYMMDD",
  "CYYMMDD",
  "DDMMYYYY",
  "MMDDYYYY",
  "YYYY-MM-DD",
  "YYYY/MM/DD",
  "DD.MM.YYYY",
  "DD/MM/YYYY",
  "MM/DD/YYYY",
  "DD-MM-YYYY",
  "JP_ERA",
  "EPOCH_S",
  "EPOCH_MS",
] as const;
export type DatePattern = (typeof datePatterns)[number];
export const timePatterns = ["HHMM", "HHMMSS", "HH:MM", "HH:MM:SS"] as const;
export type TimePattern = (typeof timePatterns)[number];

/**
 * How a detail's values are kept where that is not the form its kind needs. Every reader converts before it
 * compares, adds, groups, sorts or shows: a date kept as 20240315 is 15 March 2024, an amount kept as 12550 with
 * `scale` 2 is 125.50, a yes/no kept as "J" is yes. `empty` lists stored values that mean "no value" (0,
 * "00000000", "99991231"): read as nothing, never as a date or a figure.
 * - `date`: kept as text or a whole number in `pattern`.
 * - `time`: a time of day kept as text or a number (HHMM 930 is 09:30).
 * - `number`: kept as text with `decimal` (and `group` between thousands: "1.234,50" is decimal "," group "."),
 *   and/or in minor units: the figure is the value divided by 10 to the power `scale` (cents: 2, fils: 3).
 * - `yesno`: the stored values that mean yes and those that mean no ("J"/"N", "O"/"N", -1/0, "T"/"F").
 */
export const storedFormSchema = z.discriminatedUnion("as", [
  z.strictObject({
    as: z.literal("date"),
    pattern: z.enum(datePatterns),
    empty: z.array(z.string().max(20)).max(5).optional(),
  }),
  z.strictObject({
    as: z.literal("time"),
    pattern: z.enum(timePatterns),
    empty: z.array(z.string().max(20)).max(5).optional(),
  }),
  z.strictObject({
    as: z.literal("number"),
    decimal: z.enum([".", ","]).optional(),
    group: z.enum([".", ",", " ", "'", ""]).optional(),
    scale: z.number().int().min(1).max(4).optional(),
    empty: z.array(z.string().max(20)).max(5).optional(),
  }),
  z.strictObject({
    as: z.literal("yesno"),
    yes: z.array(z.string().max(10)).min(1).max(4),
    no: z.array(z.string().max(10)).min(1).max(4),
  }),
]);
export type StoredForm = z.infer<typeof storedFormSchema>;

/**
 * What codes meant for a stretch of time, where an administrator said a code's meaning changed (UND-013):
 * entries whose date detail `by` falls on or after `from` and before `until` take these labels and states.
 * Outside every stretch, the column's own `labels` and `states` apply.
 */
export const codeEraSchema = z.strictObject({
  by: keySchema,
  from: z.string().regex(/^\d{4}-\d{2}-\d{2}$/).optional(),
  until: z.string().regex(/^\d{4}-\d{2}-\d{2}$/).optional(),
  labels: z.record(z.string().min(1).max(100), z.string().min(1).max(200)).optional(),
  states: z.record(keySchema, z.array(z.string().max(100)).min(1)).optional(),
});
export type CodeEra = z.infer<typeof codeEraSchema>;

export const approvedColumnSchema = z.strictObject({
  column: sourceIdentSchema,
  /** The name requests use. Defaults to the column name, which must then be lowercase. */
  key: keySchema.optional(),
  type: z.enum(valueTypes),
  sensitivity: sensitivitySchema,
  aiLevel: aiLevelSchema,
  freeText: z.boolean().default(false),
  /** Free text needs its own approval, separate from the allow-list (decided 2026-11-21). */
  freeTextApprovedBy: z.uuid().optional(),
  approvedBy: z.uuid(),
  /** The concept field this column carries, when mapped. Patterns are resolved through it. */
  conceptField: keySchema.optional(),
  /** For a status column: which of this system's values mean each concept state. */
  states: z.record(keySchema, z.array(z.string().max(100)).min(1)).optional(),
  /**
   * For a detail kept as a code: what their own system calls each value ("CO" is "Completed"), read from the
   * system's own list of such names. Reference words, the same for every entry; never a value of an entry.
   */
  labels: z.record(z.string().min(1).max(100), z.string().min(1).max(200)).optional(),
  /** What kind of detail this is, worked out from its values and its name (UND-010). */
  kind: z.enum(detailKinds).optional(),
  /** How its values are kept, where that is not the form its kind needs; readers convert (UND-011). */
  stored: storedFormSchema.optional(),
  /** In plain words, what this detail seems to hold where no concept field says it ("the date it was paid"). */
  meaning: z.string().min(1).max(120).optional(),
  /** What codes meant for stretches of time, where a person said a meaning changed (UND-013). */
  eras: z.array(codeEraSchema).max(6).optional(),
});
export type ApprovedColumn = z.infer<typeof approvedColumnSchema>;

/**
 * What may be read of a list whose entries kept for the system as a whole (company value of the system's own)
 * are read beside the company's own: its key, the group a name belongs to, and its code, symbol and name. Never
 * an amount, a date, a person or anything else. Applied to the whole list, the company's own entries too, so
 * nothing more can be read through that list than this.
 */
export const SYSTEM_ROW_DETAILS = ["id", "group", "code", "symbol", "name"] as const;
export const systemRowsReadable = (column: ApprovedColumn): boolean => {
  if (column.freeText || column.sensitivity > 1 || !column.conceptField) return false;
  if (column.conceptField === "id" || column.conceptField === "group")
    return column.type === "number" || column.type === "text" || column.type === "uuid";
  return (column.conceptField === "code" || column.conceptField === "symbol" || column.conceptField === "name") && column.type === "text";
};

// ── Worked-out details: what people ask for that a system works out instead of storing ─────────────────────

/** A stored amount of an entry, or the sum of amounts on the entries of a child list that belong to it. */
const workedOutOperandSchema = z.union([
  z.strictObject({ field: keySchema }),
  z.strictObject({
    sum: z.strictObject({
      /** The child list: one with a confirmed link to this list. */
      of: keySchema,
      /** The child's details that are added together for each entry (an amount, a discount, a write-off). */
      fields: z.array(keySchema).min(1).max(4),
    }),
  }),
]);

/**
 * A small, closed language. Each form names details that were understood; none carries text that could
 * reach a database. The connector turns a form into SQL by itself, for each kind of database.
 *
 * - `date_plus_days`: a date of the entry plus a number of days, the days read from the entry itself or from
 *   a list the entry points at (an invoice's date plus its payment term's days).
 * - `days_since`: whole days from a date of the entry (stored or worked out) to today.
 * - `minus`: one amount less another (a total less what was allocated; on hand less reserved).
 * - `latest`: the latest date on the entries of a child list that point at this entry (when a product last
 *   moved, from the list of stock movements).
 */
export const workedOutExprSchema = z.union([
  z.strictObject({ op: z.literal("date_plus_days"), date: keySchema, days: fieldRefSchema }),
  z.strictObject({ op: z.literal("days_since"), date: keySchema }),
  z.strictObject({ op: z.literal("minus"), left: workedOutOperandSchema, right: workedOutOperandSchema }),
  /** One figure times another of the same entry (a line's quantity times its unit price). */
  z.strictObject({ op: z.literal("times"), left: workedOutOperandSchema, right: workedOutOperandSchema }),
  z.strictObject({ op: z.literal("latest"), of: keySchema, field: keySchema }),
]);
export type WorkedOutExpr = z.infer<typeof workedOutExprSchema>;

export const workedOutDetailSchema = z.strictObject({
  /** The name requests use, exactly as for a stored detail. */
  key: keySchema,
  type: z.enum(["number", "date"]),
  /** The concept field it stands for (an invoice's "due_on"), so everything written against concepts finds it. */
  conceptField: keySchema.optional(),
  expr: workedOutExprSchema,
  /** The named person who confirmed that this is how it is worked out. */
  confirmedBy: z.uuid(),
});
export type WorkedOutDetail = z.infer<typeof workedOutDetailSchema>;

const aiCeiling = z.enum(["none", ...aiLevels]);

export const readMapDefSchema = z
  .strictObject({
    key: keySchema,
    labels: localeMapSchema,
    /** The key of the connected system this map governs. */
    source: keySchema,
    /** The most the tenant lets AI use (spec 26.6). */
    aiLevel: aiLevelSchema,
    /** The most AI may use per sensitivity level. Missing entries fall back to the defaults. */
    aiSensitivity: z.partialRecord(z.enum(["0", "1", "2", "3"]), aiCeiling).optional(),
    /** Aggregates over fewer rows than this are withheld (GRD-009). */
    minGroupSize: z.number().int().min(1).max(1000).default(11),
    entities: z
      .array(
        z.strictObject({
          key: keySchema,
          concept: keySchema.optional(),
          schema: sourceIdentSchema,
          table: sourceIdentSchema,
          scope: scopeRuleSchema,
          columns: z.array(approvedColumnSchema).min(1).max(500),
          /**
           * One list that serves two purposes, as a single "parties" list holding customers and suppliers does.
           * `column` is the approved detail that says which each entry is, and `of` gives, for each kind of
           * thing, the values that mean it. A question about one kind is then asked with that detail as an
           * ordinary condition: nothing about how the list is read changes.
           *
           * Some systems say it with a yes/no detail for each kind instead ("is a customer", "is a supplier"),
           * and an entry may then be both. `columns` names the detail for each kind where they differ.
           */
          kinds: z
            .strictObject({
              column: sourceIdentSchema,
              columns: z.record(keySchema, sourceIdentSchema).optional(),
              of: z.record(keySchema, z.array(z.string().max(100)).min(1).max(50)),
            })
            .optional(),
          /**
           * Details worked out from stored ones (a due date, a balance still owed). Each was proposed from
           * what the list was understood to be and confirmed by a named person. A request names one exactly
           * as it names a stored detail.
           */
          derived: z.array(workedOutDetailSchema).max(50).optional(),
          /**
           * For a list no kind of thing in the library fits (UND-012): what its entries seem to be, in plain
           * words worked out from its details and ties ("entries, each with a date and an amount, belonging to
           * a customer"), its own plain name, and that it is not sure. Usable in questions under `name`.
           */
          about: z
            .strictObject({
              name: z.string().min(1).max(80),
              holds: z.string().min(1).max(300),
              sure: z.boolean(),
            })
            .optional(),
          /**
           * A list that looks left over or out of use (UND-014): no recent entries, nothing points at it, named
           * like a copy or a staging area. Not used for answers unless the question asks for it by name.
           */
          standing: z.enum(["current", "legacy", "unused", "staging"]).optional(),
          /** Another list on this map that seems to hold the same thing (UND-014), said to whoever reads either. */
          sameAs: z.array(keySchema).max(5).optional(),
        }),
      )
      .min(1)
      .max(500),
    /** Child to parent only, so a join can never multiply the rows being counted. */
    joins: z
      .array(
        z.strictObject({
          from: keySchema,
          to: keySchema,
          on: z.array(z.tuple([sourceIdentSchema, sourceIdentSchema])).min(1),
          confirmedBy: z.uuid(),
        }),
      )
      .max(2000)
      .default([]),
    metrics: z
      .array(
        z.strictObject({
          key: keySchema,
          labels: localeMapSchema,
          definition: typedQuerySchema,
          confirmedBy: z.uuid(),
        }),
      )
      .max(500)
      .default([]),
  })
  .superRefine((map, ctx) => {
    const entities = new Map(map.entities.map((entity) => [entity.key, entity]));
    if (entities.size !== map.entities.length)
      ctx.addIssue({ code: "custom", path: ["entities"], message: "duplicate entity key" });

    map.entities.forEach((entity, i) => {
      // A list read beside the system's own entries carries its key, group, code, symbol and name, and nothing else.
      if ("column" in entity.scope && entity.scope.shared) {
        entity.columns.forEach((column, j) => {
          if (!systemRowsReadable(column))
            ctx.addIssue({
              code: "custom",
              path: ["entities", i, "columns", j],
              message: "a list read with the system's own entries may carry only its key, group, code, symbol and name",
            });
        });
        if (entity.derived?.length)
          ctx.addIssue({ code: "custom", path: ["entities", i, "derived"], message: "a list read with the system's own entries has nothing worked out" });
      }
      const keys = new Set<string>();
      entity.columns.forEach((column, j) => {
        const key = column.key ?? column.column;
        if (!keySchema.safeParse(key).success)
          ctx.addIssue({
            code: "custom",
            path: ["entities", i, "columns", j, "key"],
            message: "give this column a lowercase key",
          });
        if (keys.has(key))
          ctx.addIssue({ code: "custom", path: ["entities", i, "columns", j, "key"], message: "duplicate key" });
        keys.add(key);
        if (column.freeText && !column.freeTextApprovedBy)
          ctx.addIssue({
            code: "custom",
            path: ["entities", i, "columns", j, "freeTextApprovedBy"],
            message: "a free-text column needs its own named approval",
          });
        // The tenant column is applied by code from a mapping no request can see or name (GRD-006).
        if ("column" in entity.scope && entity.scope.column === column.column)
          ctx.addIssue({
            code: "custom",
            path: ["entities", i, "columns", j, "column"],
            message: "the scope column cannot be an approved column",
          });
      });

      // A worked-out detail names only what exists and is of the right kind, and never itself.
      const typeOf = new Map<string, string>(entity.columns.map((column) => [column.key ?? column.column, column.type]));
      (entity.derived ?? []).forEach((detail, j) => {
        const path = ["entities", i, "derived", j];
        const bad = (message: string) => ctx.addIssue({ code: "custom", path, message });
        if (typeOf.has(detail.key)) bad("a worked-out detail cannot take the name of another detail");
        const isDate = (key: string) => typeOf.get(key) === "date" || typeOf.get(key) === "datetime";
        const expr = detail.expr;
        if (expr.op === "date_plus_days") {
          if (detail.type !== "date" || !isDate(expr.date)) bad("a date plus days needs a date of this list");
          const [first, second] = expr.days.split(".") as [string, string | undefined];
          const holder = second === undefined ? entity : entities.get(first);
          const days = holder?.columns.find((column) => (column.key ?? column.column) === (second ?? first));
          const joined = second === undefined || map.joins.some((join) => join.from === entity.key && join.to === first);
          if (!days || days.type !== "number" || !joined) bad("the days must be a number of this list or of a list it points at");
        } else if (expr.op === "days_since") {
          if (detail.type !== "number" || !isDate(expr.date)) bad("days since needs a date of this list");
        } else if (expr.op === "latest") {
          const child = entities.get(expr.of);
          const joined = map.joins.some((join) => join.from === expr.of && join.to === entity.key);
          const date = child?.columns.find((column) => (column.key ?? column.column) === expr.field);
          if (detail.type !== "date" || !child || !joined || !date || (date.type !== "date" && date.type !== "datetime"))
            bad("the latest date needs a date of a list that points at this one");
        } else {
          if (detail.type !== "number") bad("a difference is a number");
          for (const operand of [expr.left, expr.right]) {
            if ("field" in operand) {
              if (typeOf.get(operand.field) !== "number") bad("a difference needs numbers of this list");
              continue;
            }
            const child = entities.get(operand.sum.of);
            const joined = map.joins.some((join) => join.from === operand.sum.of && join.to === entity.key);
            const numbers = operand.sum.fields.every((name) =>
              child?.columns.some((column) => (column.key ?? column.column) === name && column.type === "number"),
            );
            if (!child || !joined || !numbers) bad("a sum needs numbers of a list that points at this one");
          }
        }
        // Later worked-out details may build on earlier ones (days overdue on a worked-out due date).
        typeOf.set(detail.key, detail.type);
      });

      // Every table declares how it reaches the tenant boundary, or it cannot be connected (GRD-004).
      const visited = new Set<string>([entity.key]);
      let current = entity;
      while ("through" in current.scope) {
        const parentKey: string = current.scope.through;
        const parent = entities.get(parentKey);
        const joined = map.joins.some((join) => join.from === current.key && join.to === parentKey);
        if (!parent || !joined || visited.has(parentKey)) {
          ctx.addIssue({
            code: "custom",
            path: ["entities", i, "scope"],
            message: "scope must lead, through confirmed joins, to an entity with a scope column",
          });
          break;
        }
        visited.add(parentKey);
        current = parent;
      }
    });

    map.joins.forEach((join, i) => {
      const from = entities.get(join.from);
      const to = entities.get(join.to);
      if (!from || !to) {
        ctx.addIssue({ code: "custom", path: ["joins", i], message: "a join names an unknown entity" });
        return;
      }
      if (join.from === join.to)
        ctx.addIssue({ code: "custom", path: ["joins", i], message: "an entity cannot join to itself" });
    });
  });
export type ReadMapDef = z.infer<typeof readMapDefSchema>;
export type ReadMapEntity = ReadMapDef["entities"][number];

/** A yes/no kept as text: what this system writes for yes and for no, held the way a status's values are. */
export const isYesNo = (column: ApprovedColumn) =>
  column.states !== undefined && Object.keys(column.states).every((name) => name === "yes" || name === "no");

/** The detail that says what state an entry is in. A yes/no is not one. */
export const statusColumn = (entity: ReadMapEntity) =>
  // The detail understood to be the status comes first: other coded details (how it is paid, how it is
  // delivered) carry the meanings of their values too, and none of them says where the entry stands.
  entity.columns.find((column) => column.states && !isYesNo(column) && column.conceptField === "status") ??
  entity.columns.find((column) => column.states && !isYesNo(column) && /(^|_)(status|state|stage)(_|$)|status$/i.test(column.column)) ??
  entity.columns.find((column) => column.states && !isYesNo(column) && !column.labels);

/** The ordinary condition that picks out one kind of thing in a list that holds two, or nothing if it holds one. */
export function kindCondition(entity: ReadMapEntity, kind: string): Condition | undefined {
  const values = entity.kinds?.of[kind];
  if (!values) return undefined;
  const name = entity.kinds!.columns?.[kind] ?? entity.kinds!.column;
  const by = entity.columns.find((column) => column.column === name);
  if (!by) return undefined;
  const field = by.key ?? by.column;
  return by.type === "boolean" ? { field, op: "eq", value: values[0] === "true" } : { field, op: "in", values };
}
