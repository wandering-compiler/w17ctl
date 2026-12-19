// Resolved values — go/lib/mf2/values.go, mirrored.
import {
  type Decimal,
  decimalFromNumber,
  intFrac,
  isInteger,
  numberLiteral,
  stripTrailingZeros,
  toPlainString,
} from "./decimal";
import { type NumberOptions, defaultNumberOptions, formatNumber, roundNumber } from "./numfmt";
import { pluralCategory } from "./plural";

export type ErrorType =
  | "syntax-error"
  | "variant-key-mismatch"
  | "missing-fallback-variant"
  | "missing-selector-annotation"
  | "duplicate-declaration"
  | "duplicate-option-name"
  | "duplicate-variant"
  | "unresolved-variable"
  | "unknown-function"
  | "bad-operand"
  | "bad-option"
  | "bad-selector"
  | "bad-variant-key";

export interface MF2Error {
  type: ErrorType;
  detail?: string;
}

export type Direction = "ltr" | "rtl" | "unknown";

export interface Value {
  formatString(locale: string): string | MF2Error;
  direction(locale: string): Direction;
  /** How the value reads as an option value. */
  optionString?(): string | undefined;
  /** Selection support. */
  selectError?(): MF2Error | undefined;
  match?(locale: string, key: string): boolean | MF2Error;
  betterThan?(locale: string, k1: string, k2: string): boolean;
}

export function isError(x: unknown): x is MF2Error {
  return typeof x === "object" && x !== null && "type" in x;
}

export function bad(type: ErrorType, detail?: string): MF2Error {
  return detail === undefined ? { type } : { type, detail };
}

export class StringValue implements Value {
  readonly s: string;
  readonly selector: boolean;
  readonly unresolved: string;
  constructor(s: string, selector = false, unresolved = "") {
    this.s = s;
    this.selector = selector;
    this.unresolved = unresolved;
  }
  formatString(): string {
    return this.unresolved !== "" ? "{" + this.unresolved + "}" : this.s;
  }
  direction(): Direction {
    return "unknown";
  }
  optionString(): string | undefined {
    return this.unresolved === "" ? this.s : undefined;
  }
  selectError(): MF2Error | undefined {
    return this.selector ? undefined : bad("bad-selector");
  }
  match(_locale: string, key: string): boolean {
    if (this.unresolved !== "") return false;
    return this.s.normalize("NFC") === key;
  }
  betterThan(): boolean {
    return false;
  }
}

export class NumberValue implements Value {
  value: Decimal;
  opts: NumberOptions;
  integer: boolean;
  annotated: boolean;
  selectSet: boolean;
  selectBad: boolean;
  constructor(
    value: Decimal,
    opts: NumberOptions = defaultNumberOptions(),
    integer = false,
    annotated = false,
    selectSet = false,
    selectBad = false,
  ) {
    this.value = value;
    this.opts = opts;
    this.integer = integer;
    this.annotated = annotated;
    this.selectSet = selectSet;
    this.selectBad = selectBad;
  }
  clone(): NumberValue {
    return new NumberValue(
      { ...this.value },
      { ...this.opts },
      this.integer,
      this.annotated,
      this.selectSet,
      this.selectBad,
    );
  }
  rounded(): Decimal {
    return roundNumber(this.value, this.opts);
  }
  formatString(locale: string): string {
    return formatNumber(locale, this.rounded(), this.opts, this.value.neg);
  }
  direction(locale: string): Direction {
    return localeDirection(locale);
  }
  optionString(): string {
    return toPlainString(this.value);
  }
  selectError(): MF2Error | undefined {
    return !this.annotated || this.selectBad ? bad("bad-selector") : undefined;
  }
  exactKey(): string {
    let r = this.rounded();
    const o = this.opts;
    if (
      isInteger(r) &&
      o.minimumFractionDigits < 0 &&
      o.minimumIntegerDigits < 0 &&
      o.minimumSignificantDigits < 0 &&
      o.maximumSignificantDigits < 0
    ) {
      r = stripTrailingZeros(r);
      const [ip] = intFrac(r, 0);
      return r.neg && ip !== "0" ? "-" + ip : ip;
    }
    return toPlainString(r);
  }
  match(locale: string, key: string): boolean | MF2Error {
    if (numberLiteral.test(key)) return key === this.exactKey();
    switch (key) {
      case "zero":
      case "one":
      case "two":
      case "few":
      case "many":
      case "other": {
        if (this.opts.select === "exact") return false;
        const abs = { ...this.rounded(), neg: false };
        return pluralCategory(locale, this.opts.select === "ordinal", abs) === key;
      }
    }
    return bad("bad-variant-key", key);
  }
  betterThan(_locale: string, k1: string, k2: string): boolean {
    return numberLiteral.test(k1) && !numberLiteral.test(k2);
  }
}

/** A value that failed to resolve. */
export class FallbackValue implements Value {
  readonly source: string;
  constructor(source: string) {
    this.source = source;
  }
  formatString(): string {
    return "{" + this.source + "}";
  }
  direction(): Direction {
    return "unknown";
  }
}

/** An argument: a string, a number, a bigint, a boolean, a Date or a Value. */
export type Arg = string | number | bigint | boolean | Date | Value;

export function valueFromArg(a: Exclude<Arg, Date>): Value {
  switch (typeof a) {
    case "string":
      return new StringValue(a);
    case "number":
      return new NumberValue(decimalFromNumber(a));
    case "bigint":
      return new NumberValue({ neg: a < 0n, digits: (a < 0n ? -a : a).toString(), exp: 0 });
    case "boolean":
      return new StringValue(a ? "true" : "false");
    default:
      return a;
  }
}

const rtlLanguages = new Set([
  "ar",
  "arc",
  "ckb",
  "dv",
  "fa",
  "he",
  "iw",
  "ks",
  "lrc",
  "mzn",
  "nqo",
  "ps",
  "sd",
  "syr",
  "ug",
  "ur",
  "yi",
]);

export function localeDirection(locale: string): Direction {
  const lang = (locale.replaceAll("_", "-").split("-")[0] ?? "").toLowerCase();
  if (lang === "" || lang === "und") return "unknown";
  return rtlLanguages.has(lang) ? "rtl" : "ltr";
}
