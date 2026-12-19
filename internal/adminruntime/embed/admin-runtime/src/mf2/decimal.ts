// An exact decimal: digits × 10^exp, digits without leading zeros ("0"
// for zero). Numbers are formatted and selected on it, never on a float,
// so this runtime rounds as the Go runtime does (go/lib/mf2/decimal.go,
// which this mirrors): a JS number enters through its shortest
// round-trip spelling, Number#toString, which is Go's
// strconv.FormatFloat(f, 'g', -1, 64) in another notation.

export interface Decimal {
  neg: boolean;
  digits: string;
  exp: number;
}

/** The specification's number-literal production. */
export const numberLiteral = /^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][-+]?[0-9]+)?$/;

export function parseDecimal(s: string): Decimal | undefined {
  if (!numberLiteral.test(s)) return undefined;
  return parseDecimalLoose(s);
}

export function parseDecimalLoose(input: string): Decimal | undefined {
  let s = input;
  let neg = false;
  if (s.startsWith("-")) {
    neg = true;
    s = s.slice(1);
  } else if (s.startsWith("+")) {
    s = s.slice(1);
  }
  let exp = 0;
  const e = s.search(/[eE]/);
  if (e >= 0) {
    // The exponent is a whole integer, as Go's strconv.Atoi reads it
    // (parseInt alone would take "5x" as 5).
    if (!/^[+-]?[0-9]+$/.test(s.slice(e + 1))) return undefined;
    const n = Number.parseInt(s.slice(e + 1), 10);
    exp = n;
    s = s.slice(0, e);
  }
  const dot = s.indexOf(".");
  if (dot >= 0) {
    exp -= s.length - dot - 1;
    s = s.slice(0, dot) + s.slice(dot + 1);
  }
  if (s === "" || !/^[0-9]+$/.test(s)) return undefined;
  s = s.replace(/^0+/, "");
  if (s === "") {
    s = "0";
    exp = 0;
  }
  return { neg, digits: s, exp };
}

export function decimalFromNumber(n: number): Decimal {
  // -0 keeps its sign, as the Go runtime's shortest float spelling does
  // (String(-0) is "0").
  if (Object.is(n, -0)) return { neg: true, digits: "0", exp: 0 };
  return parseDecimalLoose(String(n)) ?? { neg: false, digits: "0", exp: 0 };
}

export function isZero(d: Decimal): boolean {
  return d.digits === "0";
}

export function fracCount(d: Decimal): number {
  return d.exp < 0 ? -d.exp : 0;
}

/** The integer digits and the fraction digits at `fracDigits` digits. */
export function intFrac(d: Decimal, fracDigits: number): [string, string] {
  let digits = d.digits;
  let exp = d.exp;
  if (-exp < fracDigits) {
    digits += "0".repeat(fracDigits + exp);
    exp = -fracDigits;
  }
  if (exp >= 0) return [digits + "0".repeat(exp), ""];
  const n = -exp;
  if (digits.length <= n) digits = "0".repeat(n - digits.length + 1) + digits;
  let ip = digits.slice(0, digits.length - n).replace(/^0+/, "");
  if (ip === "") ip = "0";
  return [ip, digits.slice(digits.length - n)];
}

export function toPlainString(d: Decimal): string {
  const [ip, fp] = intFrac(d, fracCount(d));
  let s = ip;
  if (fp !== "") s += "." + fp;
  if (d.neg && !isZero(d)) s = "-" + s;
  return s;
}

function toBig(d: Decimal): bigint {
  const b = BigInt(d.digits);
  return d.neg ? -b : b;
}

function fromBig(b: bigint, exp: number): Decimal {
  const neg = b < 0n;
  const s = (neg ? -b : b).toString();
  return normalize({ neg, digits: s, exp });
}

function normalize(d: Decimal): Decimal {
  const t = d.digits.replace(/^0+/, "");
  if (t === "") return { neg: d.neg, digits: "0", exp: 0 };
  return { ...d, digits: t };
}

function rescale(d: Decimal, exp: number): Decimal {
  if (exp >= d.exp) return d;
  return { ...d, digits: d.digits + "0".repeat(d.exp - exp), exp };
}

export function addInt(d0: Decimal, n: number): Decimal {
  let d = d0;
  let exp = d.exp;
  if (exp > 0) {
    d = rescale(d, 0);
    exp = 0;
  }
  const add = BigInt(n) * 10n ** BigInt(-exp);
  return fromBig(toBig(d) + add, exp);
}

export type RoundingMode =
  | "ceil"
  | "floor"
  | "expand"
  | "trunc"
  | "halfCeil"
  | "halfFloor"
  | "halfExpand"
  | "halfTrunc"
  | "halfEven";

/** Rounds to a multiple of inc × 10^exp. */
export function roundAt(d: Decimal, exp: number, inc0: number, mode: RoundingMode): Decimal {
  const inc = inc0 <= 0 ? 1 : inc0;
  if (d.exp >= exp && inc === 1) return d;
  const work = rescale(d, Math.min(d.exp, exp));
  let v = toBig(work);
  if (v < 0n) v = -v;
  const unit = BigInt(inc) * 10n ** BigInt(exp - work.exp);
  let q = v / unit;
  const r = v % unit;
  if (r !== 0n) {
    const twice = r * 2n;
    const half = twice < unit ? -1 : twice === unit ? 0 : 1;
    const neg = d.neg;
    let up: boolean;
    switch (mode) {
      case "ceil":
        up = !neg;
        break;
      case "floor":
        up = neg;
        break;
      case "expand":
        up = true;
        break;
      case "trunc":
        up = false;
        break;
      case "halfCeil":
        up = half > 0 || (half === 0 && !neg);
        break;
      case "halfFloor":
        up = half > 0 || (half === 0 && neg);
        break;
      case "halfTrunc":
        up = half > 0;
        break;
      case "halfEven":
        up = half > 0 || (half === 0 && (q & 1n) === 1n);
        break;
      default:
        up = half >= 0;
    }
    if (up) q += 1n;
  }
  const res = fromBig(q * BigInt(inc), exp);
  res.neg = d.neg;
  if (isZero(res)) res.exp = exp > 0 ? 0 : exp;
  return res;
}

export function magnitude(d: Decimal): number {
  if (isZero(d)) return 0;
  return d.digits.length - 1 + d.exp;
}

export function withFraction(d: Decimal, n: number): Decimal {
  if (fracCount(d) >= n) return d;
  return rescale(d, -n);
}

export function stripTrailingZeros(d0: Decimal): Decimal {
  const d = { ...d0 };
  while (d.exp < 0 && d.digits.endsWith("0") && d.digits.length > 1) {
    d.digits = d.digits.slice(0, -1);
    d.exp++;
  }
  if (d.digits === "0") d.exp = 0;
  return d;
}

export function isInteger(d: Decimal): boolean {
  return stripTrailingZeros(d).exp >= 0;
}
