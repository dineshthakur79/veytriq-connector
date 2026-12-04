import type { DetailType, RawValue } from "./types";

/**
 * Deciding what a detail holds from its values, and turning each value into that. A file says nothing of its own
 * types (a sheet or a .csv), so a detail is a whole number, a number, a date, a moment, yes/no or words according to
 * what every one of its values can be read as. One value that cannot be read as the rest keeps the detail as words:
 * nothing is ever dropped or guessed into shape.
 */

const YES = new Set(["yes", "y", "true", "ja", "oui", "si", "sí", "はい", "نعم"]);
const NO = new Set(["no", "n", "false", "nein", "non", "いいえ", "لا"]);

export interface NumberStyle {
  /** "1.234,56": a comma before the decimals (much of Europe). */
  decimalComma: boolean;
}

const pad = (n: number, width = 2) => String(n).padStart(width, "0");

/** A plain date or a moment, as the wall-clock text it is kept as. */
export const dateText = (date: Date) => `${date.getUTCFullYear()}-${pad(date.getUTCMonth() + 1)}-${pad(date.getUTCDate())}`;
export const momentText = (date: Date) =>
  `${dateText(date)} ${pad(date.getUTCHours())}:${pad(date.getUTCMinutes())}:${pad(date.getUTCSeconds())}.${pad(date.getUTCMilliseconds(), 3)}`;
const midnight = (date: Date) =>
  date.getUTCHours() === 0 && date.getUTCMinutes() === 0 && date.getUTCSeconds() === 0 && date.getUTCMilliseconds() === 0;

/** A number written as text, in the file's style, or undefined. Codes with leading zeros ("00123") stay words. */
export function readNumber(text: string, style: NumberStyle): number | undefined {
  const s = text.trim().replace(/\s/g, "");
  if (!s) return undefined;
  const pattern = style.decimalComma
    ? /^[-+]?(\d{1,3}(\.\d{3})+|\d+)(,\d+)?$/
    : /^[-+]?(\d{1,3}(,\d{3})+|\d+)(\.\d+)?$/;
  if (!pattern.test(s)) return undefined;
  const digits = s.replace(/^[-+]/, "");
  if (/^0\d/.test(digits)) return undefined;
  const plain = style.decimalComma ? s.replace(/\./g, "").replace(",", ".") : s.replace(/,/g, "");
  const value = Number(plain);
  return Number.isFinite(value) ? value : undefined;
}

const ISO = /^(\d{4})-(\d{2})-(\d{2})(?:[T ](\d{2}):(\d{2})(?::(\d{2})(?:\.(\d{1,3})\d*)?)?)?$/;
const SLASHED = /^(\d{1,2})[/.-](\d{1,2})[/.-](\d{4})(?: (\d{1,2}):(\d{2})(?::(\d{2}))?)?$/;

const valid = (y: number, m: number, d: number, h = 0, mi = 0, s = 0, ms = 0) => {
  const date = new Date(Date.UTC(y, m - 1, d, h, mi, s, ms));
  return date.getUTCFullYear() === y && date.getUTCMonth() === m - 1 && date.getUTCDate() === d && h < 24 && mi < 60 && s < 60
    ? date
    : undefined;
};

/** What a date written as text could be: ISO, or day and month in an order the file has to settle. */
export interface DateReading {
  iso?: Date;
  /** For "a/b/yyyy": the date read day first, and read month first. */
  dayFirst?: Date;
  monthFirst?: Date;
}

export function readDate(text: string): DateReading | undefined {
  const s = text.trim();
  const iso = ISO.exec(s);
  if (iso) {
    const [, y, m, d, h, mi, sec, ms] = iso;
    const date = valid(Number(y), Number(m), Number(d), Number(h ?? 0), Number(mi ?? 0), Number(sec ?? 0), Number((ms ?? "0").padEnd(3, "0")));
    return date ? { iso: date } : undefined;
  }
  const slashed = SLASHED.exec(s);
  if (!slashed) return undefined;
  const [, a, b, y, h, mi, sec] = slashed;
  const time = [Number(h ?? 0), Number(mi ?? 0), Number(sec ?? 0)] as const;
  const dayFirst = valid(Number(y), Number(b), Number(a), ...time);
  const monthFirst = valid(Number(y), Number(a), Number(b), ...time);
  return dayFirst || monthFirst ? { dayFirst, monthFirst } : undefined;
}

export const readYesNo = (text: string): boolean | undefined => {
  const s = text.trim().toLowerCase();
  return YES.has(s) ? true : NO.has(s) ? false : undefined;
};

/** Watches one detail's values go by and says, at the end, what the detail holds. */
export class Typer {
  empty = 0;
  seen = 0;
  private whole = 0;
  private number = 0;
  private date = 0;
  private moment = 0;
  private yesno = 0;
  /** Of the dates written as text: whether each reading order still fits every one. */
  private dayFirstFits = true;
  private monthFirstFits = true;
  private slashed = 0;
  /** Whether the values were written as text (a .csv), so numbers and dates in them are read from text. */
  constructor(private readonly style: NumberStyle | null) {}

  add(value: RawValue): void {
    if (value === null || (typeof value === "string" && !value.trim())) {
      this.empty++;
      return;
    }
    this.seen++;
    if (typeof value === "boolean") this.yesno++;
    else if (typeof value === "number") {
      if (Number.isSafeInteger(value)) this.whole++;
      else this.number++;
    } else if (value instanceof Date) {
      if (midnight(value)) this.date++;
      else this.moment++;
    } else {
      if (readYesNo(value) !== undefined) this.yesno++;
      if (!this.style) return;
      const n = readNumber(value, this.style);
      if (n !== undefined) {
        if (Number.isSafeInteger(n) && !/[.,]\d/.test(value.replace(this.style.decimalComma ? /\./g : /,/g, ""))) this.whole++;
        else this.number++;
        return;
      }
      const d = readDate(value);
      if (!d) return;
      const at = d.iso ?? d.dayFirst ?? d.monthFirst!;
      if (!d.iso) {
        this.slashed++;
        if (!d.dayFirst) this.dayFirstFits = false;
        if (!d.monthFirst) this.monthFirstFits = false;
      }
      if (midnight(at)) this.date++;
      else this.moment++;
    }
  }

  /** What the detail holds, and, when most but not all values were of one kind, that it was kept as words. */
  decide(): { type: DetailType; mixed: boolean; dayFirst: boolean } {
    const n = this.seen;
    const dayFirst = this.dayFirstFits && (!this.monthFirstFits ? true : this.style?.decimalComma === true);
    if (!n) return { type: "text", mixed: false, dayFirst };
    // Yes/no only for words; a detail of nothing but 0 and 1 stays a number.
    if (this.yesno === n) return { type: "yesno", mixed: false, dayFirst };
    if (this.whole === n) return { type: "whole", mixed: false, dayFirst };
    if (this.whole + this.number === n) return { type: "number", mixed: false, dayFirst };
    const dates = this.date + this.moment;
    if (dates === n && (!this.slashed || this.dayFirstFits || this.monthFirstFits))
      return { type: this.moment ? "datetime" : "date", mixed: false, dayFirst };
    const most = Math.max(this.whole + this.number, dates, this.yesno);
    return { type: "text", mixed: most >= n * 0.9 && most < n, dayFirst };
  }

  /** Whether the dates written as "a/b/yyyy" could be read either way round. */
  get ambiguousOrder(): boolean {
    return this.slashed > 0 && this.dayFirstFits && this.monthFirstFits;
  }
  get usedSlashes(): boolean {
    return this.slashed > 0;
  }
}

/**
 * One value in the detail's type, ready to be written: a number, a date or moment as text, yes/no, or words.
 * Only called once the detail's type was decided from every value, so each value fits it.
 */
export function convert(value: RawValue, type: DetailType, style: NumberStyle | null, dayFirst: boolean): string | number | boolean | null {
  if (value === null) return null;
  if (typeof value === "string" && !value.trim()) return type === "text" ? value : null;
  switch (type) {
    case "text":
      return value instanceof Date ? (midnight(value) ? dateText(value) : momentText(value)) : String(value);
    case "yesno":
      return typeof value === "boolean" ? value : (readYesNo(String(value)) ?? null);
    case "whole":
    case "number":
      return typeof value === "number" ? value : style ? (readNumber(String(value), style) ?? null) : Number(value);
    case "date":
    case "datetime": {
      let date: Date | undefined;
      if (value instanceof Date) date = value;
      else {
        const d = readDate(String(value));
        date = d?.iso ?? (dayFirst ? (d?.dayFirst ?? d?.monthFirst) : (d?.monthFirst ?? d?.dayFirst));
      }
      if (!date) return null;
      return type === "date" ? dateText(date) : momentText(date);
    }
  }
}
