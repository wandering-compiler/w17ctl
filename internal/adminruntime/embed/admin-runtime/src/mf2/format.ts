// The formatter — go/lib/mf2/format.go, mirrored. It formats a message in
// its compiled form (the specification's data model, written by the w17
// build); nothing is parsed here.
import { dateArg } from "./datetime";
import { type Call, type Functions, builtins, optionString } from "./functions";
import type { Expression, Key, Message, Option, Pattern } from "./model";
import {
  type Arg,
  type Direction,
  type MF2Error,
  type Value,
  FallbackValue,
  StringValue,
  bad,
  isError,
  localeDirection,
  valueFromArg,
} from "./values";

export type BidiStrategy = "default" | "none";

export interface FormatOptions {
  locale: string;
  args?: Record<string, Arg>;
  bidi?: BidiStrategy;
  functions?: Functions;
}

interface Resolved {
  v: Value;
  fb: boolean;
  dir: string;
  source: string;
}

function escapeLiteral(s: string): string {
  return s.replaceAll("\\", "\\\\").replaceAll("|", "\\|");
}

function expressionSource(e: Expression): string {
  if (e.arg?.type === "variable") return "$" + e.arg.name;
  if (e.arg?.type === "literal") return "|" + escapeLiteral(e.arg.value ?? "") + "|";
  if (e.function) return ":" + e.function.name;
  return "�";
}

function options(e: { options?: Record<string, Option> }): [string, Option][] {
  return Object.entries(e.options ?? {});
}

class Formatter {
  readonly errs: MF2Error[] = [];
  private readonly decl = new Map<string, { local: boolean; value: Expression }>();
  private readonly cache = new Map<string, Resolved>();
  private readonly visiting = new Set<string>();
  private readonly args: Map<string, Arg>;

  private readonly m: Message;
  private readonly locale: string;
  private readonly functions: Functions;
  private readonly bidi: BidiStrategy;
  constructor(
    m: Message,
    locale: string,
    args: Record<string, Arg>,
    functions: Functions,
    bidi: BidiStrategy,
  ) {
    this.m = m;
    this.locale = locale;
    this.functions = functions;
    this.bidi = bidi;
    this.args = new Map(Object.entries(args).map(([k, v]) => [k.normalize("NFC"), v]));
    for (const d of m.declarations)
      this.decl.set(d.name, { local: d.type === "local", value: d.value });
  }

  run(): string {
    for (const d of this.m.declarations) this.variable(d.name);
    const pattern = this.m.type === "select" ? this.selectPattern() : this.m.pattern;
    return this.formatPattern(pattern);
  }

  private emit(e: MF2Error | undefined): void {
    if (e) this.errs.push(e);
  }

  private variable(name: string): Resolved {
    const cached = this.cache.get(name);
    if (cached) return cached;
    let r: Resolved;
    const d = this.decl.get(name);
    if (d && !this.visiting.has(name)) {
      this.visiting.add(name);
      r = this.expression(d.value, !d.local);
      this.visiting.delete(name);
      if (r.fb) r = { v: new FallbackValue("$" + name), fb: true, dir: "", source: "$" + name };
    } else {
      r = this.argument(name);
    }
    this.cache.set(name, r);
    return r;
  }

  private argument(name: string): Resolved {
    if (!this.args.has(name)) {
      this.emit(bad("unresolved-variable", "$" + name));
      return { v: new FallbackValue("$" + name), fb: true, dir: "", source: "$" + name };
    }
    const a = this.args.get(name) as Arg;
    const v = a instanceof Date ? dateArg(a) : valueFromArg(a);
    return { v, fb: false, dir: "", source: "$" + name };
  }

  private expression(e: Expression, input: boolean): Resolved {
    const source = expressionSource(e);
    let operand: Resolved | undefined;
    if (e.arg) {
      if (e.arg.type === "literal") {
        operand = { v: new StringValue(e.arg.value ?? ""), fb: false, dir: "", source };
      } else if (input) {
        operand = this.argument(e.arg.name ?? "");
      } else {
        operand = this.variable(e.arg.name ?? "");
      }
    }
    if (!e.function) return operand as Resolved;
    const [opts, literal, dir0, locale] = this.options(options(e.function), false);
    const handler = this.functions.get(e.function.name);
    if (!handler) {
      this.emit(bad("unknown-function", ":" + e.function.name));
      return { v: new FallbackValue(source), fb: true, dir: "", source };
    }
    const c: Call = { locale, options: opts, literalOption: literal, fallback: false };
    if (operand) {
      c.operand = operand.v;
      c.fallback = operand.fb;
    }
    const [v, errs] = handler(c);
    for (const err of errs) this.emit(err);
    if (!v) return { v: new FallbackValue(source), fb: true, dir: "", source };
    let dir = dir0;
    if (dir === "" && operand && !operand.fb) dir = operand.dir;
    return { v, fb: false, dir, source };
  }

  private options(
    opts: [string, Option][],
    markup: boolean,
  ): [Map<string, Value>, Set<string>, string, string] {
    const out = new Map<string, Value>();
    const literal = new Set<string>();
    let dir = "";
    let locale = this.locale;
    for (const [name, o] of opts) {
      let v: Value;
      if (o.type === "variable") {
        const r = this.variable(o.name ?? "");
        if (r.fb) continue;
        v = r.v;
      } else {
        v = new StringValue(o.value ?? "");
        literal.add(name);
      }
      if (name === "u:dir") {
        const s = optionString(v) ?? "";
        if (markup) {
          this.emit(bad("bad-option", "u:dir on markup"));
          continue;
        }
        if (s === "ltr" || s === "rtl" || s === "auto" || s === "inherit") dir = s;
        else this.emit(bad("bad-option", "u:dir=" + s));
        continue;
      }
      if (name === "u:id") {
        if (optionString(v) === undefined) this.emit(bad("bad-option", "u:id"));
        continue;
      }
      if (name === "u:locale") {
        const s = optionString(v);
        if (s) locale = s;
        else this.emit(bad("bad-option", "u:locale"));
        continue;
      }
      out.set(name, v);
    }
    return [out, literal, dir, locale];
  }

  private selectPattern(): Pattern {
    if (this.m.type !== "select") return [];
    const m = this.m;
    const res: (Value | undefined)[] = m.selectors.map((s) => {
      const name = s.name ?? "";
      const r = this.variable(name);
      if (r.fb || !r.v.match) {
        this.emit(bad("bad-selector", "$" + name));
        return undefined;
      }
      if (r.v.selectError?.()) {
        this.emit(bad("bad-selector", "$" + name));
        return undefined;
      }
      return r.v;
    });
    const badKeys = new Set<string>();
    const match = (i: number, key: string): boolean => {
      const v = res[i];
      if (!v?.match) return false;
      const r = v.match(this.locale, key);
      if (isError(r)) {
        const d = r.detail ?? "";
        if (!badKeys.has(d)) {
          badKeys.add(d);
          this.emit(r);
        }
        return false;
      }
      return r;
    };
    const keyValue = (k: Key): string => (k.value ?? "").normalize("NFC");
    const selectorsMatch = (keys: Key[]): boolean =>
      keys.every((k, i) => k.type === "*" || match(i, keyValue(k)));
    const selectorsCompare = (k1: Key[], k2: Key[]): boolean => {
      for (let i = 0; i < k1.length; i++) {
        const a = k1[i];
        const b = k2[i];
        if (a === undefined || b === undefined) break;
        const aStar = a.type === "*";
        const bStar = b.type === "*";
        if (aStar && !bStar) return false;
        if (!aStar && bStar) return true;
        if (aStar && bStar) continue;
        const na = keyValue(a);
        const nb = keyValue(b);
        if (na === nb) continue;
        const v = res[i];
        return v?.betterThan ? v.betterThan(this.locale, na, nb) : false;
      }
      return false;
    };
    let best: { keys: Key[]; value: Pattern } | undefined;
    for (const v of m.variants) {
      if (!selectorsMatch(v.keys)) continue;
      if (!best || selectorsCompare(v.keys, best.keys)) best = v;
    }
    return best ? best.value : ["�"];
  }

  private formatPattern(p: Pattern): string {
    let out = "";
    const msgDir = localeDirection(this.locale);
    for (const part of p) {
      if (typeof part === "string") {
        out += part;
        continue;
      }
      if (part.type === "markup") {
        this.options(options(part), true);
        continue;
      }
      let r = this.expression(part, false);
      let s: string;
      if (r.fb) {
        s = "{" + r.source + "}";
      } else {
        const f = r.v.formatString(this.locale);
        if (isError(f)) {
          this.emit(f);
          s = "{" + r.source + "}";
          r = { ...r, fb: true };
        } else {
          s = f;
        }
      }
      if (this.bidi === "none") {
        out += s;
        continue;
      }
      let dir: Direction = "unknown";
      if (r.dir === "ltr") dir = "ltr";
      else if (r.dir === "rtl") dir = "rtl";
      else if (r.dir !== "auto" && !r.fb) dir = r.v.direction(this.locale);
      const isolate = r.dir !== "" && r.dir !== "inherit";
      if (dir === "ltr" && msgDir === "ltr" && !isolate) out += s;
      else if (dir === "ltr") out += "\u2066" + s + "\u2069";
      else if (dir === "rtl") out += "\u2067" + s + "\u2069";
      else out += "\u2068" + s + "\u2069";
    }
    return out;
  }
}

/**
 * Formats a compiled message. Resolution errors are returned with the
 * string, which then carries fallbacks in their place.
 */
export function format(m: Message, o: FormatOptions): { text: string; errors: MF2Error[] } {
  const f = new Formatter(
    m,
    o.locale,
    o.args ?? {},
    o.functions ?? builtins(),
    o.bidi ?? "default",
  );
  const text = f.run();
  return { text, errors: f.errs };
}

const rtlScripts = new Set(["arab", "hebr", "nkoo", "syrc", "thaa"]);

/**
 * The isolation a translation in `locale` needs: the Default Bidi Strategy
 * for a right-to-left language (localeDirection) or script, where a
 * placeholder's value can reorder the text around it; "none" for a
 * left-to-right one, where the isolating controls (U+2066–U+2069) are only
 * invisible characters in a message a client may compare, log or show as is.
 */
export function bidiFor(locale: string): BidiStrategy {
  if (localeDirection(locale) === "rtl") return "default";
  const parts = locale.replace(/_/g, "-").toLowerCase().split("-").slice(1);
  return parts.some((p) => rtlScripts.has(p)) ? "default" : "none";
}
