// w17's frozen format table (go/internal/i18nformat/formats.json — this is its copy,
// checked equal by a Go test) and the pieces of its formatters the
// MessageFormat 2 functions share, so a number, an amount or a date in a
// message reads as it does outside one. Mirrors go/lib/i18n.
import table from "./formats.json" with { type: "json" };

export interface Formats {
  decimal_separator: string;
  thousand_separator: string;
  grouping: number;
  date_format: string;
  short_date_format: string;
  time_format: string;
  datetime_format: string;
  percent_format: string;
  currency_format: string;
  currency_symbols?: Record<string, string>;
}

interface Table {
  locales: Record<string, Formats>;
  currencies: Record<string, { decimals: number; symbol?: string }>;
}

const t = table as unknown as Table;

// Rows by normalized tag (lowercase, "-"), as the Go table is keyed.
const rows = new Map(Object.entries(t.locales).map(([k, v]) => [normalizeLocale(k), v]));

function normalizeLocale(locale: string): string {
  return locale.trim().replaceAll("_", "-").toLowerCase();
}

export function resolveFormats(locale: string): Formats {
  const l = normalizeLocale(locale);
  const row = rows.get(l);
  if (row) return row;
  const i = l.indexOf("-");
  if (i >= 0) {
    const base = rows.get(l.slice(0, i));
    if (base) return base;
  }
  return rows.get("en") as Formats;
}

/** Trimmed, ASCII letters uppercased (as i18n.NormalizeCurrencyCode). */
export function normalizeCurrencyCode(code: string): string {
  return code.trim().replace(/[a-z]/g, (c) => c.toUpperCase());
}

export function lookupCurrency(code: string): { decimals: number; symbol?: string } | undefined {
  return t.currencies[normalizeCurrencyCode(code)];
}

const LETTER = /\p{L}/u;

/** A word symbol is never glued to the digits (i18n.SpaceWordSymbol). */
export function spaceWordSymbol(shape: string, symbol: string): string {
  if (symbol === "") return shape;
  const chars = [...symbol];
  let out = shape;
  if (LETTER.test(chars[chars.length - 1] ?? ""))
    out = out.split("{symbol}{value}").join("{symbol} {value}");
  if (LETTER.test(chars[0] ?? "")) out = out.split("{value}{symbol}").join("{value} {symbol}");
  return out;
}

export interface CivilTime {
  year: number;
  month: number;
  day: number;
  hour: number;
  minute: number;
  second: number;
}

const RE_DATETIME =
  /^(\d{4})-(\d{2})-(\d{2})[Tt ](\d{2}):(\d{2})(?::(\d{2})(?:\.\d+)?)?(Z|z|[+-]\d{2}:\d{2})?$/;
const RE_DATE = /^(\d{4})-(\d{2})-(\d{2})$/;
const RE_TIME = /^(\d{2}):(\d{2})(?::(\d{2})(?:\.\d+)?)?$/;

/** i18n.ParseTemporal: the accepted forms, converted to UTC. */
export function parseTemporal(value: string): CivilTime | undefined {
  const v = value.trim();
  if (v === "") return undefined;
  const dt = RE_DATETIME.exec(v);
  if (dt) {
    const c: CivilTime = {
      year: Number(dt[1]),
      month: Number(dt[2]),
      day: Number(dt[3]),
      hour: Number(dt[4]),
      minute: Number(dt[5]),
      second: Number(dt[6] ?? "0"),
    };
    const zone = dt[7];
    if (!zone || zone === "Z" || zone === "z") return c;
    const sign = zone.startsWith("-") ? -1 : 1;
    const offset = sign * (Number(zone.slice(1, 3)) * 60 + Number(zone.slice(4, 6)));
    return shiftMinutes(c, -offset);
  }
  const d = RE_DATE.exec(v);
  if (d)
    return {
      year: Number(d[1]),
      month: Number(d[2]),
      day: Number(d[3]),
      hour: 0,
      minute: 0,
      second: 0,
    };
  const tm = RE_TIME.exec(v);
  if (tm)
    return {
      year: 0,
      month: 1,
      day: 1,
      hour: Number(tm[1]),
      minute: Number(tm[2]),
      second: Number(tm[3] ?? "0"),
    };
  return undefined;
}

function shiftMinutes(c: CivilTime, delta: number): CivilTime {
  let total = c.hour * 60 + c.minute + delta;
  let { year, month, day } = c;
  if (total < 0) {
    total += 1440;
    [year, month, day] = addDays(year, month, day, -1);
  } else if (total >= 1440) {
    total -= 1440;
    [year, month, day] = addDays(year, month, day, 1);
  }
  return { year, month, day, hour: Math.floor(total / 60), minute: total % 60, second: c.second };
}

function addDays(
  year: number,
  month: number,
  day: number,
  delta: 1 | -1,
): [number, number, number] {
  if (delta === 1) {
    if (day < daysInMonth(year, month)) return [year, month, day + 1];
    if (month === 12) return [year + 1, 1, 1];
    return [year, month + 1, 1];
  }
  if (day > 1) return [year, month, day - 1];
  if (month === 1) return [year - 1, 12, 31];
  return [year, month - 1, daysInMonth(year, month - 1)];
}

function daysInMonth(year: number, month: number): number {
  switch (month) {
    case 2:
      return (year % 4 === 0 && year % 100 !== 0) || year % 400 === 0 ? 29 : 28;
    case 4:
    case 6:
    case 9:
    case 11:
      return 30;
    default:
      return 31;
  }
}

function pad(v: number, n: number): string {
  const s = String(v);
  return v >= 0 && s.length < n ? "0".repeat(n - s.length) + s : s;
}

function hour12(h: number): number {
  if (h === 0) return 12;
  return h > 12 ? h - 12 : h;
}

function matchToken(s: string, c: CivilTime): [number, string] | undefined {
  if (s.startsWith("YYYY")) return [4, pad(c.year, 4)];
  if (s.startsWith("MM")) return [2, pad(c.month, 2)];
  if (s.startsWith("DD")) return [2, pad(c.day, 2)];
  if (s.startsWith("HH")) return [2, pad(c.hour, 2)];
  if (s.startsWith("hh")) return [2, pad(hour12(c.hour), 2)];
  if (s.startsWith("mm")) return [2, pad(c.minute, 2)];
  if (s.startsWith("ss")) return [2, pad(c.second, 2)];
  if (s.startsWith("M")) return [1, String(c.month)];
  if (s.startsWith("D")) return [1, String(c.day)];
  if (s.startsWith("H")) return [1, String(c.hour)];
  if (s.startsWith("h")) return [1, String(hour12(c.hour))];
  if (s.startsWith("A")) return [1, c.hour < 12 ? "AM" : "PM"];
  return undefined;
}

/** i18n.RenderTimePattern: the closed token vocabulary. */
export function renderTimePattern(pattern: string, c: CivilTime): string {
  let out = "";
  for (let i = 0; i < pattern.length;) {
    const hit = matchToken(pattern.slice(i), c);
    if (!hit) {
      out += pattern.charAt(i);
      i += 1;
      continue;
    }
    out += hit[1];
    i += hit[0];
  }
  return out;
}
