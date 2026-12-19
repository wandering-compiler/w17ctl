// CLDR plural rules, compiled by the Go runtime's generator
// (go/lib/mf2/internal/genplurals) from the CLDR release w17 pins; the
// file is that package's own copy (a Go test fails when they differ).
import data from "./plurals.gen.json" with { type: "json" };
import { type Decimal, fracCount, intFrac } from "./decimal";

interface Relation {
  o: string;
  m?: number;
  x?: boolean;
  r: [number, number][];
}

interface Rule {
  c: string;
  w: Relation[][];
}

interface Plurals {
  cldr: string;
  cardinal: Record<string, Rule[]>;
  ordinal: Record<string, Rule[]>;
}

const raw = data as unknown as Plurals;
// Keyed by lowercase tag: lookup lowercases (as the Go runtime does).
const lowerKeys = (t: Record<string, Rule[]>): Record<string, Rule[]> =>
  Object.fromEntries(Object.entries(t).map(([k, v]) => [k.toLowerCase(), v]));
const plurals = { ...raw, cardinal: lowerKeys(raw.cardinal), ordinal: lowerKeys(raw.ordinal) };

export function cldrVersion(): string {
  return plurals.cldr;
}

function lookup(table: Record<string, Rule[]>, locale: string): Rule[] {
  let tag = locale.replaceAll("_", "-").toLowerCase();
  while (tag !== "") {
    const r = table[tag];
    if (r) return r;
    const i = tag.lastIndexOf("-");
    if (i < 0) break;
    tag = tag.slice(0, i);
  }
  return [];
}

function toInt(s: string): bigint {
  const t = s.replace(/^0+/, "");
  return t === "" ? 0n : BigInt(t);
}

function operand(op: string, ip: string, fp: string): [bigint, boolean] {
  const trimmed = fp.replace(/0+$/, "");
  switch (op) {
    case "n":
      return [toInt(ip), trimmed !== ""];
    case "i":
      return [toInt(ip), false];
    case "v":
      return [BigInt(fp.length), false];
    case "w":
      return [BigInt(trimmed.length), false];
    case "f":
      return [toInt(fp), false];
    case "t":
      return [toInt(trimmed), false];
  }
  return [0n, false];
}

function matchRelation(r: Relation, ip: string, fp: string): boolean {
  const [raw, frac] = operand(r.o, ip, fp);
  let val = raw;
  if (r.m) val = val % BigInt(r.m);
  let inside = false;
  if (!frac) {
    for (const [lo, hi] of r.r) {
      if (val >= BigInt(lo) && val <= BigInt(hi)) {
        inside = true;
        break;
      }
    }
  }
  return r.x ? !inside : inside;
}

/** The CLDR plural category of a number as formatted. */
export function pluralCategory(locale: string, ordinal: boolean, d: Decimal): string {
  const rules = lookup(ordinal ? plurals.ordinal : plurals.cardinal, locale);
  const [ip, fp] = intFrac(d, fracCount(d));
  for (const rule of rules) {
    for (const and of rule.w) {
      if (and.every((rel) => matchRelation(rel, ip, fp))) return rule.c;
    }
  }
  return "other";
}
