import { z } from "zod";

export const locales = ["en", "es", "fr", "ar", "ja"] as const;
export type Locale = (typeof locales)[number];

/** Text per locale. English is the required fallback (DOC-014). */
/** Languages the product once shipped in and no longer does. Words kept in one are passed over, not refused. */
const retiredLocales = ["hi"];
export const localeMapSchema = z.preprocess(
  // Something written while a language was offered must still open after that language is withdrawn.
  (value) =>
    value !== null && typeof value === "object" && !Array.isArray(value)
      ? Object.fromEntries(Object.entries(value).filter(([locale]) => !retiredLocales.includes(locale)))
      : value,
  z
    .partialRecord(z.enum(locales), z.string().min(1))
    .refine((map) => map.en !== undefined, "an English (en) label is required"),
);
export type LocaleMap = z.infer<typeof localeMapSchema>;

/** Immutable identifier for definitions, columns and other configured items. */
export const keySchema = z
  .string()
  .regex(/^[a-z][a-z0-9_]{0,62}$/, "lowercase letters, digits and underscores; must start with a letter");

/** 0 public · 1 internal · 2 personal · 3 field-encrypted, never aggregated by name. */
export const sensitivitySchema = z.union([z.literal(0), z.literal(1), z.literal(2), z.literal(3)]);
export type Sensitivity = z.infer<typeof sensitivitySchema>;

export const fieldTypes = [
  "text",
  "longtext",
  "number",
  "quantity",
  "currency",
  "date",
  "time",
  "datetime",
  "boolean",
  "code",
  "codes",
  "phone",
  "email",
  "url",
  "address",
  "ref",
  "person",
  "signature",
  "attachment",
  "scale",
] as const;
export const fieldTypeSchema = z.enum(fieldTypes);
export type FieldType = z.infer<typeof fieldTypeSchema>;

export const editions = ["managed", "professional", "enterprise"] as const;
export type Edition = (typeof editions)[number];

/** The seven human-task kinds (spec §11.1; TSK-001). */
export const taskKinds = [
  "review",
  "approval",
  "acknowledgement",
  "signature",
  "information",
  "decision",
  "todo",
] as const;
export type TaskKind = (typeof taskKinds)[number];
