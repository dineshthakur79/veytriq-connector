/**
 * The reading company's time zone, as each engine can be told it (ANS-029). Days, months, hours and "today" are
 * worked out by the database; told nothing, it uses its own server's zone, and a payment at 23:30 on 31 December
 * in the company's zone lands on 1 January for a server five hours ahead.
 */

/** The company's time zone, when it is a real IANA zone name and safe to hand to a database; else undefined. */
export function zoneForSession(timeZone: string | undefined): string | undefined {
  if (!timeZone || timeZone.length > 64 || !/^[A-Za-z0-9_+\-/]+$/.test(timeZone)) return undefined;
  try {
    new Intl.DateTimeFormat("en", { timeZone });
    return timeZone;
  } catch {
    return undefined;
  }
}

/**
 * The zone's distance from UTC at a moment, as "+05:30" or "-05:00": for a database that knows no zone names
 * (MySQL without its zone lists loaded). Right for that moment; a read spanning a change of summer time is then
 * an hour out on one side of it, which is said nowhere because the named zone is always tried first.
 */
export function offsetOf(timeZone: string, at: Date): string {
  const name = new Intl.DateTimeFormat("en-US", { timeZone, timeZoneName: "longOffset" })
    .formatToParts(at)
    .find((part) => part.type === "timeZoneName")?.value;
  const match = /GMT([+-])(\d{1,2})(?::(\d{2}))?/.exec(name ?? "");
  if (!match) return "+00:00";
  return `${match[1]}${match[2]!.padStart(2, "0")}:${match[3] ?? "00"}`;
}

/**
 * SQL Server names zones the Windows way ("Eastern Standard Time"). The zones of the markets served (North
 * America, Europe, Japan, the Middle East) and their neighbours; anything else is read in UTC, which the
 * company sees said as UTC rather than silently in the server's own zone.
 */
const WINDOWS: Record<string, string> = {
  UTC: "UTC",
  "Etc/UTC": "UTC",
  "America/New_York": "Eastern Standard Time",
  "America/Toronto": "Eastern Standard Time",
  "America/Detroit": "Eastern Standard Time",
  "America/Chicago": "Central Standard Time",
  "America/Winnipeg": "Central Standard Time",
  "America/Mexico_City": "Central Standard Time (Mexico)",
  "America/Denver": "Mountain Standard Time",
  "America/Edmonton": "Mountain Standard Time",
  "America/Phoenix": "US Mountain Standard Time",
  "America/Los_Angeles": "Pacific Standard Time",
  "America/Vancouver": "Pacific Standard Time",
  "America/Anchorage": "Alaskan Standard Time",
  "Pacific/Honolulu": "Hawaiian Standard Time",
  "America/Halifax": "Atlantic Standard Time",
  "America/St_Johns": "Newfoundland Standard Time",
  "America/Regina": "Canada Central Standard Time",
  "Europe/London": "GMT Standard Time",
  "Europe/Dublin": "GMT Standard Time",
  "Europe/Lisbon": "GMT Standard Time",
  "Europe/Paris": "Romance Standard Time",
  "Europe/Brussels": "Romance Standard Time",
  "Europe/Madrid": "Romance Standard Time",
  "Europe/Copenhagen": "Romance Standard Time",
  "Europe/Berlin": "W. Europe Standard Time",
  "Europe/Amsterdam": "W. Europe Standard Time",
  "Europe/Rome": "W. Europe Standard Time",
  "Europe/Vienna": "W. Europe Standard Time",
  "Europe/Zurich": "W. Europe Standard Time",
  "Europe/Stockholm": "W. Europe Standard Time",
  "Europe/Oslo": "W. Europe Standard Time",
  "Europe/Luxembourg": "W. Europe Standard Time",
  "Europe/Warsaw": "Central European Standard Time",
  "Europe/Prague": "Central Europe Standard Time",
  "Europe/Budapest": "Central Europe Standard Time",
  "Europe/Athens": "GTB Standard Time",
  "Europe/Bucharest": "GTB Standard Time",
  "Europe/Helsinki": "FLE Standard Time",
  "Europe/Kiev": "FLE Standard Time",
  "Europe/Kyiv": "FLE Standard Time",
  "Europe/Istanbul": "Turkey Standard Time",
  "Europe/Moscow": "Russian Standard Time",
  "Asia/Tokyo": "Tokyo Standard Time",
  "Asia/Seoul": "Korea Standard Time",
  "Asia/Shanghai": "China Standard Time",
  "Asia/Hong_Kong": "China Standard Time",
  "Asia/Singapore": "Singapore Standard Time",
  "Asia/Kolkata": "India Standard Time",
  "Asia/Dubai": "Arabian Standard Time",
  "Asia/Muscat": "Arabian Standard Time",
  "Asia/Riyadh": "Arab Standard Time",
  "Asia/Kuwait": "Arab Standard Time",
  "Asia/Qatar": "Arab Standard Time",
  "Asia/Bahrain": "Arab Standard Time",
  "Asia/Baghdad": "Arabic Standard Time",
  "Asia/Amman": "Jordan Standard Time",
  "Asia/Beirut": "Middle East Standard Time",
  "Asia/Jerusalem": "Israel Standard Time",
  "Asia/Tehran": "Iran Standard Time",
  "Africa/Cairo": "Egypt Standard Time",
  "Africa/Casablanca": "Morocco Standard Time",
  "Australia/Sydney": "AUS Eastern Standard Time",
};

/** The Windows name SQL Server knows a zone by, else "UTC". */
export function windowsZone(timeZone: string | undefined): string {
  const zone = zoneForSession(timeZone);
  return (zone && WINDOWS[zone]) ?? "UTC";
}
