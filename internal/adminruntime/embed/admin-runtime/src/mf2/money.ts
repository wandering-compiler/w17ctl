// :percent, :currency and MONEY values — go/lib/mf2/money.go, mirrored.
import { type Decimal, isZero, parseDecimalLoose, roundAt, withFraction } from "./decimal";
import {
  type Call,
  digitOption,
  enumOptions,
  numberFunction,
  numericOperand,
  optionString,
} from "./functions";
import { type NumberOptions, defaultNumberOptions, formatNumber, roundNumber } from "./numfmt";
import {
  type Direction,
  type MF2Error,
  type Value,
  NumberValue,
  bad,
  localeDirection,
} from "./values";
import {
  lookupCurrency,
  normalizeCurrencyCode,
  resolveFormats,
  spaceWordSymbol,
} from "./w17format";

function replaceShape(shape: string, value: string, symbol: string): string {
  return shape.replace(/\{value\}|\{symbol\}/g, (tok) => (tok === "{value}" ? value : symbol));
}

/** A w17 MONEY value: minor units at a scale, in a currency. */
export class Money implements Value {
  readonly units: string;
  readonly scale: number;
  readonly currency: string;
  constructor(units: string, scale: number, currency: string) {
    this.units = units;
    this.scale = scale;
    this.currency = currency;
  }
  decimal(): Decimal | undefined {
    const d = parseDecimalLoose(this.units);
    return d ? { ...d, exp: d.exp - this.scale } : undefined;
  }
  /** The MONEY preset (i18n.FormatMoney). */
  formatString(locale: string): string {
    const d = this.decimal();
    if (!d) return this.units;
    const f = resolveFormats(locale);
    const scale = Math.max(0, this.scale);
    const plain = (r: Decimal) =>
      formatNumber(locale, r, { ...defaultNumberOptions(), signDisplay: "never" }, false);
    const code = normalizeCurrencyCode(this.currency);
    if (code === "") {
      const r = withFraction(roundAt(d, -scale, 1, "halfExpand"), scale);
      return (r.neg && !isZero(r) ? "-" : "") + plain({ ...r, neg: false });
    }
    let places = scale;
    let symbol = code;
    const cur = lookupCurrency(code);
    if (cur) {
      places = cur.decimals;
      if (cur.symbol) symbol = cur.symbol;
    }
    const own = f.currency_symbols?.[code];
    if (own) symbol = own;
    const r = withFraction(roundAt(d, -places, 1, "halfExpand"), places);
    const neg = r.neg && !isZero(r);
    const out = replaceShape(
      spaceWordSymbol(f.currency_format || "{value} {symbol}", symbol),
      plain({ ...r, neg: false }),
      symbol,
    );
    return neg ? "-" + out : out;
  }
  direction(locale: string): Direction {
    return localeDirection(locale);
  }
  optionString(): string | undefined {
    const d = this.decimal();
    if (!d) return undefined;
    return new NumberValue(d).optionString();
  }
}

function signFor(display: string, neg: boolean, zero: boolean): string {
  switch (display) {
    case "always":
      return neg ? "-" : "+";
    case "exceptZero":
      return zero ? "" : neg ? "-" : "+";
    case "never":
      return "";
  }
  return neg && !zero ? "-" : "";
}

export class CurrencyValue implements Value {
  value: Decimal;
  currency: string;
  opts: NumberOptions;
  display: string;
  fraction: number;
  constructor(
    value: Decimal,
    currency: string,
    opts: NumberOptions = defaultNumberOptions(),
    display = "symbol",
    fraction = -1,
  ) {
    this.value = value;
    this.currency = currency;
    this.opts = opts;
    this.display = display;
    this.fraction = fraction;
  }
  formatString(locale: string): string {
    const f = resolveFormats(locale);
    const code = normalizeCurrencyCode(this.currency);
    let places = 2;
    let symbol = code;
    const cur = lookupCurrency(code);
    if (cur) {
      places = cur.decimals;
      if (cur.symbol) symbol = cur.symbol;
    }
    const own = f.currency_symbols?.[code];
    if (own) symbol = own;
    if (this.display === "code" || this.display === "name") symbol = code;
    if (this.fraction >= 0) places = this.fraction;
    const o: NumberOptions = {
      ...this.opts,
      minimumFractionDigits: places,
      maximumFractionDigits: places,
      minimumSignificantDigits: -1,
      maximumSignificantDigits: -1,
    };
    const r = roundNumber(this.value, o);
    const num = formatNumber(
      locale,
      { ...r, neg: false },
      {
        ...defaultNumberOptions(),
        useGrouping: o.useGrouping,
        minimumIntegerDigits: o.minimumIntegerDigits,
        signDisplay: "never",
      },
      false,
    );
    const out = replaceShape(
      spaceWordSymbol(f.currency_format || "{value} {symbol}", symbol),
      num,
      symbol,
    );
    return signFor(o.signDisplay, this.value.neg, isZero(r)) + out;
  }
  direction(locale: string): Direction {
    return localeDirection(locale);
  }
  optionString(): string {
    return new NumberValue(this.value).optionString();
  }
}

export class PercentValue extends NumberValue {
  override formatString(locale: string): string {
    const num = super.formatString(locale);
    const shape = resolveFormats(locale).percent_format;
    return shape ? shape.split("{value}").join(num) : num;
  }
}

export function currencyFunction(c: Call): [Value | undefined, MF2Error[]] {
  if (!c.operand || c.fallback)
    return [undefined, [bad("bad-operand", "a numeric operand is required")]];
  let out = new CurrencyValue({ neg: false, digits: "0", exp: 0 }, "");
  const op = c.operand;
  if (op instanceof Money) {
    const d = op.decimal();
    if (!d) return [undefined, [bad("bad-operand", "money amount")]];
    out.value = d;
    out.currency = op.currency;
  } else if (op instanceof CurrencyValue) {
    out = new CurrencyValue({ ...op.value }, op.currency, { ...op.opts }, op.display, op.fraction);
  } else {
    const nv = numericOperand(c);
    if (!(nv instanceof NumberValue)) return [undefined, [nv]];
    out.value = nv.value;
    out.opts = nv.opts;
  }
  const errs: MF2Error[] = [];
  const cur = c.options.get("currency");
  if (cur) {
    const s = optionString(cur) ?? "";
    const code = normalizeCurrencyCode(s);
    if (code !== "") out.currency = code;
    else errs.push(bad("bad-option", "currency=" + s));
  }
  if (out.currency === "")
    return [undefined, [...errs, bad("bad-operand", ":currency needs a currency")]];
  const disp = c.options.get("currencyDisplay");
  if (disp) {
    const s = optionString(disp) ?? "";
    if (s === "symbol" || s === "narrowSymbol") out.display = "symbol";
    else if (s === "code" || s === "name") out.display = s;
    else errs.push(bad("bad-option", "currencyDisplay=" + s));
  }
  const fd = c.options.get("fractionDigits");
  if (fd) {
    if (optionString(fd) === "auto") out.fraction = -1;
    else {
      const n = digitOption(fd);
      if (n !== undefined) out.fraction = n;
      else errs.push(bad("bad-option", "fractionDigits"));
    }
  }
  for (const name of ["signDisplay", "useGrouping", "roundingMode"]) {
    const v = c.options.get(name);
    if (!v) continue;
    const s = optionString(v) ?? "";
    if (!(enumOptions[name] ?? []).includes(s)) {
      errs.push(bad("bad-option", name + "=" + s));
      continue;
    }
    if (name === "signDisplay") out.opts.signDisplay = s;
    else if (name === "useGrouping") out.opts.useGrouping = s;
    else out.opts.roundingMode = s as NumberOptions["roundingMode"];
  }
  return [out, errs];
}

export function percentFunction(c: Call): [Value | undefined, MF2Error[]] {
  let base: NumberValue;
  if (c.operand instanceof PercentValue && !c.fallback) {
    base = c.operand.clone();
    base.value = { ...base.value, exp: base.value.exp - 2 };
  } else {
    const nv = numericOperand(c);
    if (!(nv instanceof NumberValue)) return [undefined, [nv]];
    base = nv;
  }
  if (base.opts.maximumFractionDigits < 0 && base.opts.maximumSignificantDigits < 0)
    base.opts.maximumFractionDigits = 0;
  const [v, errs] = numberFunction({ ...c, operand: base }, false);
  if (!(v instanceof NumberValue)) return [undefined, errs];
  let value = { ...v.value, exp: v.value.exp + 2 };
  value = normalizeExp(value);
  return [new PercentValue(value, v.opts, v.integer, v.annotated, v.selectSet, v.selectBad), errs];
}

function normalizeExp(d: Decimal): Decimal {
  const t = d.digits.replace(/^0+/, "");
  if (t === "") return { neg: d.neg, digits: "0", exp: 0 };
  if (d.exp > 0) return { neg: d.neg, digits: t + "0".repeat(d.exp), exp: 0 };
  return { ...d, digits: t };
}
