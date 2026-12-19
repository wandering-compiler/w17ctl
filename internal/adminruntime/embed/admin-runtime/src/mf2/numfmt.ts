// Number rounding and formatting — go/lib/mf2/numfmt.go, mirrored.
import {
  type Decimal,
  type RoundingMode,
  fracCount,
  intFrac,
  isInteger,
  isZero,
  magnitude,
  roundAt,
  stripTrailingZeros,
  withFraction,
} from "./decimal";
import { resolveFormats } from "./w17format";

/** Resolved number options; a digit option of -1 is unset. */
export interface NumberOptions {
  select: string;
  signDisplay: string;
  useGrouping: string;
  minimumIntegerDigits: number;
  minimumFractionDigits: number;
  maximumFractionDigits: number;
  minimumSignificantDigits: number;
  maximumSignificantDigits: number;
  trailingZeroDisplay: string;
  roundingPriority: string;
  roundingIncrement: number;
  roundingMode: RoundingMode;
}

export function defaultNumberOptions(): NumberOptions {
  return {
    select: "plural",
    signDisplay: "auto",
    useGrouping: "auto",
    minimumIntegerDigits: -1,
    minimumFractionDigits: -1,
    maximumFractionDigits: -1,
    minimumSignificantDigits: -1,
    maximumSignificantDigits: -1,
    trailingZeroDisplay: "auto",
    roundingPriority: "auto",
    roundingIncrement: 1,
    roundingMode: "halfExpand",
  };
}

interface NumberSymbols {
  decimal: string;
  group: string;
  minus: string;
  plus: string;
  grouping: number;
  secondary: number;
  minGrouping: number;
}

// A locale's symbols: its row of w17's format table (w17format.ts), as
// the Go runtime reads it.
function symbolsFor(locale: string): NumberSymbols {
  const f = resolveFormats(locale);
  return {
    decimal: f.decimal_separator,
    group: f.thousand_separator,
    minus: "-",
    plus: "+",
    grouping: f.grouping,
    secondary: f.grouping,
    minGrouping: 1,
  };
}

function fractionBounds(o: NumberOptions): [number, number] {
  let minF = o.minimumFractionDigits;
  let maxF = o.maximumFractionDigits;
  const defMax = 3;
  if (minF < 0) {
    minF = 0;
    if (maxF >= 0 && maxF < minF) minF = maxF;
  }
  if (maxF < 0) {
    maxF = defMax;
    if (maxF < minF) maxF = minF;
  }
  if (maxF < minF) maxF = minF;
  return [minF, maxF];
}

function applyTrailing(r: Decimal, o: NumberOptions): Decimal {
  if (o.trailingZeroDisplay === "stripIfInteger" && isInteger(r)) return stripTrailingZeros(r);
  return r;
}

export function roundNumber(d: Decimal, o: NumberOptions): Decimal {
  const mode = o.roundingMode;
  const useSig = o.minimumSignificantDigits >= 0 || o.maximumSignificantDigits >= 0;
  if (useSig) {
    const maxS = o.maximumSignificantDigits < 0 ? 21 : o.maximumSignificantDigits;
    const minS = o.minimumSignificantDigits < 0 ? 1 : o.minimumSignificantDigits;
    let r = roundAt(d, magnitude(d) - maxS + 1, 1, mode);
    r = stripTrailingZeros(r);
    const need = magnitude(r) - minS + 1;
    if (need < 0 && -need > fracCount(r)) r = withFraction(r, -need);
    return applyTrailing(r, o);
  }
  const [minF, maxF] = fractionBounds(o);
  let r = roundAt(d, -maxF, o.roundingIncrement, mode);
  r = withFraction(stripTrailingZeros(r), minF);
  return applyTrailing(r, o);
}

function group(ip: string, sym: NumberSymbols, mode: string): string {
  if (mode === "never" || sym.grouping <= 0 || sym.group === "") return ip;
  let minG = sym.minGrouping;
  if (mode === "always") minG = 1;
  else if (mode === "min2" && minG < 2) minG = 2;
  if (ip.length < sym.grouping + minG) return ip;
  const parts: string[] = [];
  let rest = ip;
  let size = sym.grouping;
  while (rest.length > size) {
    parts.unshift(rest.slice(rest.length - size));
    rest = rest.slice(0, rest.length - size);
    size = sym.secondary;
  }
  parts.unshift(rest);
  return parts.join(sym.group);
}

export function formatNumber(locale: string, r: Decimal, o: NumberOptions, neg: boolean): string {
  const sym = symbolsFor(locale);
  const [ipRaw, fp] = intFrac(r, fracCount(r));
  let ip = ipRaw;
  if (o.minimumIntegerDigits > 0 && ip.length < o.minimumIntegerDigits) {
    ip = "0".repeat(o.minimumIntegerDigits - ip.length) + ip;
  }
  ip = group(ip, sym, o.useGrouping);
  let s = ip;
  if (fp !== "") s += sym.decimal + fp;
  const zero = isZero(r);
  let sign = "";
  switch (o.signDisplay) {
    case "always":
      sign = neg ? sym.minus : sym.plus;
      break;
    case "exceptZero":
      if (!zero) sign = neg ? sym.minus : sym.plus;
      break;
    case "negative":
      if (neg && !zero) sign = sym.minus;
      break;
    case "never":
      break;
    default:
      if (neg && !zero) sign = sym.minus;
  }
  return sign + s;
}
