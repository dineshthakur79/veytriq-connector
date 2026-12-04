/**
 * Dates and times as the customer's system holds them, said the same way whatever the engine.
 *
 * A database holds three different things that all look like "a date":
 *
 * 1. A calendar date (`date`). It has no time and no zone: 1 July is 1 July everywhere.
 * 2. A date and time with no zone (`timestamp`, `datetime`, `datetime2`): the time on the wall where the
 *    system runs. Business systems very often keep a plain calendar date this way, as midnight. It must
 *    never be moved to another zone, or the day itself changes.
 * 3. A moment (`timestamptz`, `datetimeoffset`): one instant, the same everywhere, to be said in the
 *    time zone of the company that is reading it.
 *
 * Out of this module they are text in one of two shapes, and never a JavaScript `Date`, whose printed form
 * depends on the machine it runs on:
 *
 *   a calendar date            2021-07-01
 *   a date with a time of day  2021-07-01 14:30   (seconds only when they are not zero)
 */

const two = (n: number | string) => String(n).padStart(2, "0");

const WALL = /^(\d{4})-(\d{2})-(\d{2})(?:[ T](\d{2}):(\d{2})(?::(\d{2})(?:\.(\d+))?)?)?$/;

/**
 * A date, or a date and time with no zone, exactly as the database wrote it. Midnight is a calendar date.
 * Anything that is not a plain date (PostgreSQL's "infinity", a year before our era) is passed on untouched.
 */
export function wallClock(text: string): string {
  const m = WALL.exec(text.trim());
  if (!m) return text;
  const [, year, month, day, hour = "00", minute = "00", second = "00"] = m;
  const date = `${year}-${month}-${day}`;
  if (hour === "00" && minute === "00" && second === "00") return date;
  return `${date} ${hour}:${minute}${second === "00" ? "" : `:${second}`}`;
}

/**
 * A `Date` whose UTC parts were filled with the wall-clock time of a value that has no zone (how the
 * SQL Server client hands them over when told to). Read back through the UTC parts, so the machine's
 * own zone plays no part.
 */
export function wallClockOfUtc(value: Date): string | null {
  if (Number.isNaN(value.getTime())) return null;
  return wallClock(value.toISOString().slice(0, 19));
}

const zoneFormats = new Map<string, Intl.DateTimeFormat>();
function formatOf(timeZone: string): Intl.DateTimeFormat {
  let format = zoneFormats.get(timeZone);
  if (!format) {
    const options: Intl.DateTimeFormatOptions = {
      year: "numeric",
      month: "2-digit",
      day: "2-digit",
      hour: "2-digit",
      minute: "2-digit",
      second: "2-digit",
      hourCycle: "h23",
    };
    try {
      format = new Intl.DateTimeFormat("en-CA", { ...options, timeZone });
    } catch {
      // A zone this machine does not know is treated as none given.
      format = new Intl.DateTimeFormat("en-CA", { ...options, timeZone: "UTC" });
    }
    zoneFormats.set(timeZone, format);
  }
  return format;
}

/**
 * A moment, said as the date and time it was in the given time zone. Unlike a value with no zone, midnight
 * here keeps its time: a moment is never a calendar date.
 */
export function momentInZone(value: Date, timeZone: string): string | null {
  if (Number.isNaN(value.getTime())) return null;
  const parts: Record<string, string> = {};
  for (const part of formatOf(timeZone).formatToParts(value)) parts[part.type] = part.value;
  const year = parts.year!.padStart(4, "0");
  const time = `${two(parts.hour!)}:${two(parts.minute!)}${parts.second === "00" ? "" : `:${two(parts.second!)}`}`;
  return `${year}-${two(parts.month!)}-${two(parts.day!)} ${time}`;
}

/** How a moment looks after it has crossed from the agent on the customer's machine: the standard form, in UTC. */
const MOMENT = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z$/;

/**
 * The last step for every value read from a customer's system. Drivers hand over calendar dates and
 * zone-less times already as text; what is still a `Date` (or its standard UTC form) is a true moment,
 * and is said in the reading company's time zone.
 */
export function plainValue(value: unknown, timeZone: string): unknown {
  if (value instanceof Date) return momentInZone(value, timeZone);
  if (typeof value === "bigint") return Number(value);
  if (typeof value === "string" && value.length <= 30 && MOMENT.test(value)) {
    const moment = new Date(value);
    return Number.isNaN(moment.getTime()) ? value : momentInZone(moment, timeZone);
  }
  return value;
}
