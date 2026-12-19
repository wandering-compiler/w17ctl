/**
 * The admin's gettext runtime — msgid → msgstr lookup plus `{name}`
 * substitution.
 *
 * The catalogs are baked into the spec at codegen time, from the admin's OWN
 * `.po` tree. That tree is separate from the app's per-domain one on purpose:
 * the two surfaces are translated by different people for different audiences
 * and need not even cover the same languages — a single-language internal
 * admin over a five-language public app is the ordinary case. A msgid that
 * appears on both is translated twice, which is the right answer when the
 * register differs.
 *
 * The lookup chain mirrors `i18n.T` on the server and `t` in the generated
 * client, so a string resolves the same way on every surface, PER MESSAGE:
 * the viewer's catalog, else the surface default's entry for that msgid, then
 * the bare msgid — which IS the English source text, so an untranslated admin
 * renders exactly what it rendered before catalogs existed.
 *
 * In the MF2 translations mode the spec carries each translation compiled — a
 * MessageFormat 2 message (the data model) instead of a string — and the ""
 * key the msgids that format as MF2 sources. The translator formats those
 * with the MF2 runtime (src/mf2, a copy of @w17/mf2), in the language of the
 * catalog that answered; a string entry is gettext, as before.
 */
import { createContext, useContext } from "react";
import { bidiFor, format as formatMF2, type Arg, type Message } from "./mf2";

/** One catalog entry: a gettext msgstr, or a compiled MF2 message. */
export type AdminCatalogEntry = string | Message;

/** Per-language msgid → entry, as the spec carries it ("" = MF2 sources). */
export type AdminCatalogs = Record<string, Record<string, AdminCatalogEntry>>;

/** Looks up a msgid and substitutes `{name}` params. */
export type Translate = (msgid: string, params?: Record<string, unknown>) => string;

/**
 * The UI language the admin renders in.
 *
 * The browser's language is the only per-viewer signal an admin has — there is
 * no per-user preference to read — so it is the request, and the surface's
 * `default_language` is the fallback. Note this is the same SIGNAL the format
 * locale uses but a different QUESTION: §3 of the spec keeps them apart, and
 * they resolve independently, so a `cs-CZ` browser can get Czech dates from
 * the format table while its UI falls back to English because no `cs` catalog
 * was shipped.
 *
 * Matching walks the browser's languages in its order of preference
 * (`navigator.languages`, as the server walks Accept-Language), each by exact
 * tag then base language, then the default — a catalog is shipped per
 * language (`cs`) while a browser announces locales (`sk-SK`, `cs`, `en`).
 */
export function adminUiLanguage(
  catalogs: AdminCatalogs,
  defaultLanguage?: string,
  preferred: readonly string[] = browserLanguages(),
): string {
  for (const tag of preferred) {
    for (const candidate of [tag, tag.split("-")[0]]) {
      // "" holds MF2 source messages, not a language.
      if (candidate && catalogs[candidate]) return candidate;
    }
  }
  if (defaultLanguage && catalogs[defaultLanguage]) return defaultLanguage;
  return defaultLanguage || "en";
}

function browserLanguages(): readonly string[] {
  if (typeof navigator === "undefined") return [];
  if (navigator.languages && navigator.languages.length > 0) return navigator.languages;
  return navigator.language ? [navigator.language] : [];
}

/**
 * Builds the translator for one language.
 *
 * Per message, as the server's `i18n.T` resolves: a msgid the viewer's
 * catalog lacks takes the default language's translation of it, then the
 * bare msgid. A partially translated language thus reads like the default
 * language where it has gaps — the same sentence the server's refusals
 * render in the same situation, so one screen never mixes the two rules.
 */
export function makeTranslator(
  catalogs: AdminCatalogs | undefined,
  lang: string,
  defaultLanguage?: string,
): Translate {
  const own = catalogs?.[lang];
  const fallbackLang = defaultLanguage && defaultLanguage !== lang ? defaultLanguage : undefined;
  const fallback = fallbackLang ? catalogs?.[fallbackLang] : undefined;
  const sources = catalogs?.[""];
  return (msgid, params) => {
    for (const [cat, tag] of [
      [own, lang],
      [fallback, fallbackLang],
    ] as const) {
      const hit = cat?.[msgid];
      if (hit == null || hit === "" || tag === undefined) continue;
      if (typeof hit !== "string")
        return formatMF2(hit, { locale: tag, args: mf2Args(params), bidi: bidiFor(tag) }).text;
      return params ? substitute(hit, params) : hit;
    }
    const source = sources?.[msgid];
    if (source !== undefined && typeof source !== "string") {
      return formatMF2(source, {
        locale: defaultLanguage || "en",
        args: mf2Args(params),
        bidi: bidiFor(defaultLanguage || "en"),
      }).text;
    }
    return params ? substitute(msgid, params) : msgid;
  };
}

// The admin passes params as unknowns (row values); MF2 reads strings,
// numbers, bigints, Dates and its own values, and anything else as its
// string form.
function mf2Args(params: Record<string, unknown> | undefined): Record<string, Arg> {
  const out: Record<string, Arg> = {};
  for (const [k, v] of Object.entries(params ?? {})) {
    out[k] =
      typeof v === "string" || typeof v === "number" || typeof v === "bigint" || v instanceof Date
        ? v
        : typeof v === "object" && v !== null && "formatString" in v
          ? (v as Arg)
          : String(v);
  }
  return out;
}

/**
 * `{name}` substitution by plain replacement — the same mechanism `i18n.T` and
 * the client's `t` use, and the reason format templates lower to a msgid at
 * all. A placeholder the caller does not supply survives verbatim: a
 * translator who typed `{foo}` should see it in the output, not break the page.
 */
function substitute(text: string, params: Record<string, unknown>): string {
  let out = text;
  for (const [key, value] of Object.entries(params)) {
    out = out.split("{" + key + "}").join(String(value));
  }
  return out;
}

/**
 * The identity translator: every msgid renders as itself. It is the default
 * for a component rendered outside a provider, and it is exactly what the
 * admin did before catalogs existed.
 */
export const identityTranslate: Translate = (msgid, params) =>
  params ? substitute(msgid, params) : msgid;

const Ctx = createContext<Translate>(identityTranslate);

export const TranslateProvider = Ctx.Provider;

/** Reads the translator. See [TranslateProvider]. */
export function useT(): Translate {
  return useContext(Ctx);
}

/**
 * The translator a spec implies. Kept here so every surface derives it the
 * same way, the way `formatContextFor` does for the format context.
 */
export function translatorFor(spec: {
  default_language?: string;
  catalogs?: AdminCatalogs;
}): Translate {
  const catalogs = spec.catalogs ?? {};
  return makeTranslator(
    catalogs,
    adminUiLanguage(catalogs, spec.default_language),
    spec.default_language,
  );
}
