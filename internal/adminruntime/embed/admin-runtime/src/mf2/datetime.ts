// :date, :time and :datetime — go/lib/mf2/datetime.go, mirrored.
import type { Call } from "./functions";
import { optionString } from "./functions";
import {
  type Direction,
  type MF2Error,
  type Value,
  StringValue,
  bad,
  localeDirection,
} from "./values";
import { type CivilTime, parseTemporal, renderTimePattern, resolveFormats } from "./w17format";

const dateLiteral =
  /^([0-9]{4}-(0[1-9]|1[0-2])-(0[1-9]|[12][0-9]|3[01])(T([01][0-9]|2[0-3]):[0-5][0-9](:[0-5][0-9](\.[0-9]{1,9})?)?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])?)?|([01][0-9]|2[0-3]):[0-5][0-9](:[0-5][0-9](\.[0-9]{1,9})?)?)$/;

function pad(v: number, n: number): string {
  const s = String(v);
  return s.length < n ? "0".repeat(n - s.length) + s : s;
}

export class DateTimeValue implements Value {
  kind = "datetime";
  length = "";
  precision = "";
  hour12 = "";
  at: CivilTime;
  hasDate: boolean;
  hasTime: boolean;
  constructor(at: CivilTime, hasDate: boolean, hasTime: boolean) {
    this.at = at;
    this.hasDate = hasDate;
    this.hasTime = hasTime;
  }
  clone(): DateTimeValue {
    const d = new DateTimeValue({ ...this.at }, this.hasDate, this.hasTime);
    d.kind = this.kind;
    d.length = this.length;
    d.precision = this.precision;
    d.hour12 = this.hour12;
    return d;
  }
  formatString(locale: string): string {
    const f = resolveFormats(locale);
    const date = this.length === "short" ? f.short_date_format : f.date_format;
    const tm = timePattern(f.time_format, this.precision, this.hour12);
    if (this.kind === "date") return renderTimePattern(date, this.at);
    if (this.kind === "time") return renderTimePattern(tm, this.at);
    const shape = f.datetime_format || "{date} {time}";
    return shape
      .split("{date}")
      .join(renderTimePattern(date, this.at))
      .split("{time}")
      .join(renderTimePattern(tm, this.at));
  }
  direction(locale: string): Direction {
    return localeDirection(locale);
  }
  optionString(): string {
    const c = this.at;
    const date = pad(c.year, 4) + "-" + pad(c.month, 2) + "-" + pad(c.day, 2);
    const tm = pad(c.hour, 2) + ":" + pad(c.minute, 2) + ":" + pad(c.second, 2);
    if (this.hasDate && this.hasTime) return date + "T" + tm;
    if (this.hasTime) return tm;
    return date;
  }
}

/** A Date argument: an instant, rendered in UTC. */
export function dateArg(d: Date): DateTimeValue {
  return new DateTimeValue(
    {
      year: d.getUTCFullYear(),
      month: d.getUTCMonth() + 1,
      day: d.getUTCDate(),
      hour: d.getUTCHours(),
      minute: d.getUTCMinutes(),
      second: d.getUTCSeconds(),
    },
    true,
    true,
  );
}

function temporalOperand(op: Value): DateTimeValue | undefined {
  if (op instanceof DateTimeValue) return op.clone();
  if (op instanceof StringValue) {
    if (!dateLiteral.test(op.s)) return undefined;
    const c = parseTemporal(op.s);
    if (!c) return undefined;
    return new DateTimeValue(c, op.s.includes("-"), op.s.includes(":"));
  }
  return undefined;
}

export function timePattern(p0: string, precision: string, hour12: string): string {
  let p = p0;
  if (hour12 === "true") {
    if (!p.includes("h")) {
      p = p.replace(/HH|H/g, (m) => (m === "HH" ? "hh" : "h"));
      if (!p.includes("A")) p += " A";
    }
  } else if (hour12 === "false") {
    if (p.includes("h"))
      p = p.replace(/hh| A|h|A/g, (m) => (m === "hh" ? "HH" : m === "h" ? "H" : ""));
  }
  if (precision === "second") {
    if (!p.includes("ss")) p = p.replace("mm", "mm:ss");
  } else if (precision === "hour") {
    p = p.replace(/:mm|\.mm|:ss/g, "");
  }
  return p;
}

export function dateTimeFunction(kind: string) {
  return (c: Call): [Value | undefined, MF2Error[]] => {
    if (!c.operand || c.fallback)
      return [undefined, [bad("bad-operand", "a date/time operand is required")]];
    const v = temporalOperand(c.operand);
    if (!v) return [undefined, [bad("bad-operand", "not a date/time")]];
    v.kind = kind;
    const errs: MF2Error[] = [];
    const pick = (name: string, ...allowed: string[]): string => {
      const o = c.options.get(name);
      if (!o) return "";
      const s = optionString(o) ?? "";
      if (allowed.includes(s)) return s;
      errs.push(bad("bad-option", name + "=" + s));
      return "";
    };
    const lengthOpt = kind === "datetime" ? "dateLength" : "length";
    const precisionOpt = kind === "datetime" ? "timePrecision" : "precision";
    if (kind !== "time") {
      const s = pick(lengthOpt, "long", "medium", "short");
      if (s) v.length = s;
      pick(
        kind === "date" ? "fields" : "dateFields",
        "weekday",
        "day-weekday",
        "month-day",
        "month-day-weekday",
        "year-month-day",
        "year-month-day-weekday",
      );
    }
    if (kind !== "date") {
      const s = pick(precisionOpt, "hour", "minute", "second");
      if (s) v.precision = s;
      pick("timeZoneStyle", "long", "short");
    }
    const h = pick("hour12", "true", "false");
    if (h) v.hour12 = h;
    pick("timeZone", "input", "UTC");
    return [v, errs];
  };
}
