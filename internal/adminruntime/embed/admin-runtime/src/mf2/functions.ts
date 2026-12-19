// The built-in functions — go/lib/mf2/functions.go, mirrored.
import {
  addInt,
  isInteger,
  parseDecimal,
  roundAt,
  stripTrailingZeros,
  intFrac,
} from "./decimal";
import { defaultNumberOptions } from "./numfmt";
import {
  type MF2Error,
  type Value,
  FallbackValue,
  NumberValue,
  StringValue,
  bad,
} from "./values";
import { dateTimeFunction } from "./datetime";
import { currencyFunction, percentFunction } from "./money";

export interface Call {
  locale: string;
  operand?: Value;
  fallback: boolean;
  options: Map<string, Value>;
  literalOption: Set<string>;
}

/** A function: its resolved value (undefined: a fallback) and its errors. */
export type Handler = (c: Call) => [Value | undefined, MF2Error[]];

export type Functions = Map<string, Handler>;

export function builtins(): Functions {
  return new Map<string, Handler>([
    ["string", stringFunction],
    ["number", (c) => numberFunction(c, false)],
    ["integer", (c) => numberFunction(c, true)],
    ["offset", offsetFunction],
    // Draft in the specification; formatted with w17's format table.
    ["percent", percentFunction],
    ["currency", currencyFunction],
    ["date", dateTimeFunction("date")],
    ["time", dateTimeFunction("time")],
    ["datetime", dateTimeFunction("datetime")],
  ]);
}

export function optionString(v: Value): string | undefined {
  return v.optionString?.();
}

function stringFunction(c: Call): [Value | undefined, MF2Error[]] {
  if (c.fallback) {
    const fb = c.operand as FallbackValue;
    return [new StringValue("", true, fb.source), []];
  }
  if (!c.operand) return [undefined, [bad("bad-operand", ":string requires an operand")]];
  let s: string;
  if (c.operand instanceof StringValue) s = c.operand.s;
  else if (c.operand.optionString) s = c.operand.optionString() ?? "";
  else {
    const f = c.operand.formatString(c.locale);
    s = typeof f === "string" ? f : "";
  }
  return [new StringValue(s, true), []];
}

export function numericOperand(c: Call): NumberValue | MF2Error {
  if (!c.operand || c.fallback) return bad("bad-operand", "a numeric operand is required");
  if (c.operand instanceof NumberValue) return c.operand.clone();
  if (c.operand instanceof StringValue) {
    const d = parseDecimal(c.operand.s);
    return d ? new NumberValue(d) : bad("bad-operand", c.operand.s + " is not a number");
  }
  const s = c.operand.optionString?.();
  if (s !== undefined) {
    const d = parseDecimal(s);
    if (d) return new NumberValue(d);
  }
  return bad("bad-operand", "not a number");
}

/** A digit size option (0..100). */
export function digitOption(v: Value): number | undefined {
  let s: string | undefined;
  if (v instanceof NumberValue) {
    if (!isInteger(v.value) || v.value.neg) return undefined;
    const d = parseDecimal(v.optionString());
    if (!d) return undefined;
    s = intFrac(stripTrailingZeros(d), 0)[0];
  } else {
    s = v.optionString?.();
  }
  if (s === undefined || !/^[0-9]+$/.test(s) || (s.length > 1 && s[0] === "0")) return undefined;
  const n = Number.parseInt(s, 10);
  return n > 100 ? undefined : n;
}

export const enumOptions: Record<string, string[]> = {
  signDisplay: ["auto", "always", "exceptZero", "negative", "never"],
  useGrouping: ["auto", "always", "never", "min2"],
  trailingZeroDisplay: ["auto", "stripIfInteger"],
  roundingPriority: ["auto", "morePrecision", "lessPrecision"],
  roundingMode: [
    "ceil",
    "floor",
    "expand",
    "trunc",
    "halfCeil",
    "halfFloor",
    "halfExpand",
    "halfTrunc",
    "halfEven",
  ],
};

const roundingIncrements = new Set([
  1, 2, 5, 10, 20, 25, 50, 100, 200, 250, 500, 1000, 2000, 2500, 5000,
]);

export function numberFunction(c: Call, integer: boolean): [Value | undefined, MF2Error[]] {
  const nv = numericOperand(c);
  if (!(nv instanceof NumberValue)) return [undefined, [nv]];
  const errs: MF2Error[] = [];
  const out = new NumberValue(
    nv.value,
    { ...nv.opts },
    integer || nv.integer,
    true,
    nv.selectSet,
    nv.selectBad,
  );
  if (nv.selectSet && !c.options.has("select")) {
    out.selectBad = true;
    errs.push(bad("bad-option", "select is set by the operand"));
  }
  const allowed = new Set([
    "select",
    "signDisplay",
    "useGrouping",
    "minimumIntegerDigits",
    "maximumSignificantDigits",
  ]);
  if (!integer) {
    for (const k of [
      "minimumFractionDigits",
      "maximumFractionDigits",
      "minimumSignificantDigits",
      "trailingZeroDisplay",
      "roundingPriority",
      "roundingIncrement",
      "roundingMode",
    ])
      allowed.add(k);
  }
  for (const name of [...c.options.keys()].sort()) {
    const v = c.options.get(name) as Value;
    if (!allowed.has(name)) continue;
    switch (name) {
      case "select": {
        const s = optionString(v) ?? "";
        if (!c.literalOption.has(name)) {
          errs.push(bad("bad-option", "select must be a literal"));
          out.selectBad = true;
          continue;
        }
        if (s !== "plural" && s !== "ordinal" && s !== "exact") {
          errs.push(bad("bad-option", "select=" + s));
          continue;
        }
        out.opts.select = s;
        out.selectSet = true;
        out.selectBad = false;
        break;
      }
      case "minimumIntegerDigits":
      case "minimumFractionDigits":
      case "maximumFractionDigits":
      case "minimumSignificantDigits":
      case "maximumSignificantDigits": {
        const n = digitOption(v);
        if (
          n === undefined ||
          ((name === "minimumSignificantDigits" || name === "maximumSignificantDigits") && n < 1)
        ) {
          errs.push(bad("bad-option", name));
          continue;
        }
        out.opts[name] = n;
        break;
      }
      case "roundingIncrement": {
        const n = digitOption(v);
        if (n === undefined || !roundingIncrements.has(n)) {
          errs.push(bad("bad-option", name));
          continue;
        }
        out.opts.roundingIncrement = n;
        break;
      }
      default: {
        const s = optionString(v);
        if (s === undefined || !(enumOptions[name] ?? []).includes(s)) {
          errs.push(bad("bad-option", name + "=" + (s ?? "")));
          continue;
        }
        switch (name) {
          case "signDisplay":
            out.opts.signDisplay = s;
            break;
          case "useGrouping":
            out.opts.useGrouping = s;
            break;
          case "trailingZeroDisplay":
            out.opts.trailingZeroDisplay = s;
            break;
          case "roundingPriority":
            out.opts.roundingPriority = s;
            break;
          case "roundingMode":
            out.opts.roundingMode = s as typeof out.opts.roundingMode;
            break;
        }
      }
    }
  }
  if (integer) {
    out.value = stripTrailingZeros(roundAt(out.value, 0, 1, "halfExpand"));
    out.opts.minimumFractionDigits = -1;
    out.opts.maximumFractionDigits = 0;
    out.opts.minimumSignificantDigits = -1;
  }
  return [out, errs];
}

function offsetFunction(c: Call): [Value | undefined, MF2Error[]] {
  const nv = numericOperand(c);
  if (!(nv instanceof NumberValue)) return [undefined, [nv]];
  const add = c.options.get("add");
  const sub = c.options.get("subtract");
  if ((add === undefined) === (sub === undefined)) {
    return [undefined, [bad("bad-option", ":offset takes exactly one of add, subtract")]];
  }
  const v = (add ?? sub) as Value;
  const sign = add !== undefined ? 1 : -1;
  const d = digitOption(v);
  if (d === undefined) return [undefined, [bad("bad-option", "the offset is a digit size option")]];
  const out = nv.clone();
  out.value = addInt(nv.value, sign * d);
  out.annotated = true;
  return [out, []];
}

export { defaultNumberOptions };
