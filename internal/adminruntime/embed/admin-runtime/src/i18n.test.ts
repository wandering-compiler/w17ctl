import { afterEach, describe, expect, it } from "vitest";

import { adminUiLanguage, makeTranslator, translatorFor } from "./i18n";
import type { AdminCatalogs } from "./i18n";
import { Money } from "./mf2";

// The admin's gettext runtime.
//
// The lookup chain mirrors i18n.T on the server and `t` in the generated
// client, so a string resolves the same way on every surface. What is
// admin-specific is which LANGUAGE is asked for, and that the whole thing
// degrades to English rather than to nothing.

const catalogs: AdminCatalogs = {
  cs: { Save: "Uložit", "Add {name}": "Přidat {name}" },
  de: { Save: "Speichern" },
};

// navigator is ONE object per worker, so pinning a language here and not putting it
// back leaves every later test in the same worker formatting in that language. See
// the note in detailpage.test.tsx: this is what made four OverviewPage tests fail
// about 37% of the time under a single worker.
// DELETE the override rather than restoring a captured descriptor. In a shared
// worker the descriptor read at module load may already BE another file's
// override, so "restoring" it would put that language back. navigator.language
// lives on Navigator.prototype, so removing the own property un-shadows the real
// getter — which is the only value that is correct no matter who ran first.
function clearNavigatorLanguage() {
  delete (window.navigator as { language?: string }).language;
  delete (window.navigator as { languages?: readonly string[] }).languages;
}

afterEach(() => {
  clearNavigatorLanguage();
});

function withNavigatorLanguage(lang: string, ...more: string[]) {
  Object.defineProperty(window.navigator, "language", { value: lang, configurable: true });
  Object.defineProperty(window.navigator, "languages", {
    value: [lang, ...more],
    configurable: true,
  });
}

describe("adminUiLanguage", () => {
  it("takes the browser's exact tag when a catalog exists for it", () => {
    withNavigatorLanguage("cs");
    expect(adminUiLanguage(catalogs, "en")).toBe("cs");
  });

  // A catalog is shipped per LANGUAGE (`cs`) while a browser announces a
  // LOCALE (`cs-CZ`). Without the base-language step, a Czech browser would
  // read an English admin next to Czech-formatted dates.
  it("falls back to the base language", () => {
    withNavigatorLanguage("cs-CZ");
    expect(adminUiLanguage(catalogs, "en")).toBe("cs");
  });

  // The browser's whole preference list, in order, as the server walks
  // Accept-Language: a Slovak reader who also reads Czech gets Czech.
  it("walks every preferred language before the default", () => {
    withNavigatorLanguage("sk-SK", "cs", "en");
    expect(adminUiLanguage(catalogs, "de")).toBe("cs");
  });

  it("falls back to the surface default, then to en", () => {
    withNavigatorLanguage("fr");
    expect(adminUiLanguage(catalogs, "de")).toBe("de");
    expect(adminUiLanguage(catalogs, undefined)).toBe("en");
    expect(adminUiLanguage({}, undefined)).toBe("en");
  });
});

describe("browser languages", () => {
  it("reads navigator.language when the browser lists no languages", () => {
    Object.defineProperty(window.navigator, "language", { value: "de-AT", configurable: true });
    Object.defineProperty(window.navigator, "languages", { value: [], configurable: true });
    expect(adminUiLanguage(catalogs, "en")).toBe("de");
  });
  it("falls to the default when the browser announces nothing", () => {
    Object.defineProperty(window.navigator, "language", { value: "", configurable: true });
    Object.defineProperty(window.navigator, "languages", { value: [], configurable: true });
    expect(adminUiLanguage(catalogs, "cs")).toBe("cs");
  });
});

describe("makeTranslator", () => {
  it("translates a known msgid and substitutes params", () => {
    const t = makeTranslator(catalogs, "cs");
    expect(t("Save")).toBe("Uložit");
    expect(t("Add {name}", { name: "Faktura" })).toBe("Přidat Faktura");
  });

  // The bare msgid IS the English source text, so an untranslated admin
  // renders exactly what it rendered before catalogs existed.
  it("falls through to the msgid, params and all", () => {
    const t = makeTranslator(catalogs, "cs");
    expect(t("Search")).toBe("Search");
    expect(t("Add {name}", { name: "Note" })).toBe("Přidat Note");
    expect(makeTranslator(undefined, "cs")("Save")).toBe("Save");
  });

  // Per message, the rule the server's i18n.T follows: a key a partial
  // language lacks takes the default language's translation of it.
  it("falls back to the default language per message", () => {
    const t = makeTranslator(catalogs, "de", "cs");
    expect(t("Save")).toBe("Speichern");
    expect(t("Add {name}", { name: "x" })).toBe("Přidat x");
    expect(t("Search")).toBe("Search");
  });

  it("uses the default language's catalog when the requested one is absent", () => {
    expect(makeTranslator(catalogs, "fr", "cs")("Save")).toBe("Uložit");
  });

  // A placeholder the caller does not supply survives verbatim — a translator
  // who typed {foo} should see it, not break the page.
  it("leaves an unsupplied placeholder alone", () => {
    expect(makeTranslator({}, "en")("Hi {who}", { other: 1 })).toBe("Hi {who}");
  });
});

describe("translatorFor", () => {
  it("derives the translator a spec implies", () => {
    withNavigatorLanguage("cs");
    expect(translatorFor({ default_language: "en", catalogs })("Save")).toBe("Uložit");
  });

  it("degrades to identity for a spec with no catalogs", () => {
    withNavigatorLanguage("cs");
    expect(translatorFor({ default_language: "en" })("Save")).toBe("Save");
  });
});

describe("MF2 catalogs", () => {
  // As the build compiles them: `{n} rows` and its Czech plural, and the
  // msgid compiled as a source message under "".
  const v = (name: string) => ({
    type: "expression" as const,
    arg: { type: "variable" as const, name },
  });
  const mf2: AdminCatalogs = {
    "": { "{n} rows": { type: "message", declarations: [], pattern: [v("n"), " rows"] } },
    cs: {
      "{n} rows": {
        type: "select",
        declarations: [
          {
            type: "input",
            name: "n",
            value: { ...v("n"), function: { type: "function", name: "number" } },
          },
        ],
        selectors: [{ type: "variable", name: "n" }],
        variants: [
          { keys: [{ type: "literal", value: "one" }], value: [v("n"), " řádek"] },
          { keys: [{ type: "literal", value: "few" }], value: [v("n"), " řádky"] },
          { keys: [{ type: "*" }], value: [v("n"), " řádků"] },
        ],
      },
      Save: "Uložit",
    },
  };
  it("formats a compiled message in the catalog's language", () => {
    const t = makeTranslator(mf2, "cs", "en");
    expect(t("{n} rows", { n: 1 })).toBe("1 řádek");
    expect(t("{n} rows", { n: 3 })).toBe("3 řádky");
    expect(t("{n} rows", { n: 1234 })).toBe("1 234 řádků");
    expect(t("Save")).toBe("Uložit");
  });
  it("falls back to the source message, then the msgid", () => {
    const t = makeTranslator(mf2, "de", "en");
    expect(t("{n} rows", { n: 1234 })).toBe("1,234 rows");
    expect(t("Plain")).toBe("Plain");
  });
  it("formats the default language's compiled message for a gap in the viewer's", () => {
    const t = makeTranslator(mf2, "de", "cs");
    expect(t("{n} rows", { n: 3 })).toBe("3 řádky");
  });
  it("formats a source message in en when the surface names no default", () => {
    const t = makeTranslator(mf2, "de");
    expect(t("{n} rows", { n: 1234 })).toBe("1,234 rows");
  });
  it("reads a gettext string under the sources key as no source", () => {
    const t = makeTranslator({ "": { "{n} rows": "{n} rows!" } }, "en");
    expect(t("{n} rows", { n: 2 })).toBe("2 rows");
  });
  it("passes each kind of row value to MF2 as what it is", () => {
    const echo: AdminCatalogs = {
      "": { "{x}": { type: "message", declarations: [], pattern: [v("x")] } },
    };
    const t = makeTranslator(echo, "en", "en");
    // en is left to right: no isolating controls around a value (bidiFor).
    const fsi = (s: string) => s;
    expect(t("{x}", { x: 1234 })).toBe("1,234");
    expect(t("{x}", { x: 12n })).toBe("12");
    expect(t("{x}", { x: "text" })).toBe(fsi("text"));
    expect(t("{x}", { x: new Money("1250", 2, "") })).toBe("12.50");
    expect(t("{x}", { x: true })).toBe(fsi("true"));
    expect(t("{x}", { x: null })).toBe(fsi("null"));
    expect(t("{x}", { x: new Date(Date.UTC(2026, 11, 14, 9, 30)) })).not.toBe("{x}");
    expect(t("{x}")).not.toBe("");
  });
});

describe("bidi isolation by the language's direction", () => {
  const echo: AdminCatalogs = {
    "": {
      "{x}": {
        type: "message",
        declarations: [],
        pattern: [{ type: "expression", arg: { type: "variable", name: "x" } }],
      },
    },
  };
  it("keeps the isolating controls in a right-to-left language only", () => {
    expect(makeTranslator(echo, "ar", "ar")("{x}", { x: "a" })).toBe("\u2068a\u2069");
    expect(makeTranslator(echo, "cs", "cs")("{x}", { x: "a" })).toBe("a");
  });
});
