// The compiled form of a message: the Unicode MessageFormat 2 data model
// (spec/data-model/message.json), as the w17 build writes it.

export interface Literal {
  type: "literal";
  value?: string;
  name?: undefined;
}

export interface Variable {
  type: "variable";
  name?: string;
  value?: undefined;
}

export type Option = Literal | Variable;

export interface FunctionRef {
  type: "function";
  name: string;
  options?: Record<string, Option>;
}

export interface Expression {
  type: "expression";
  arg?: Option;
  function?: FunctionRef;
  attributes?: Record<string, Literal | true>;
}

export interface Markup {
  type: "markup";
  kind: "open" | "standalone" | "close";
  name: string;
  options?: Record<string, Option>;
  attributes?: Record<string, Literal | true>;
}

export type Pattern = (string | Expression | Markup)[];

export interface Declaration {
  type: "input" | "local";
  name: string;
  value: Expression;
}

export interface Key {
  type: "literal" | "*";
  value?: string;
}

export interface PatternMessage {
  type: "message";
  declarations: Declaration[];
  pattern: Pattern;
}

export interface SelectMessage {
  type: "select";
  declarations: Declaration[];
  selectors: Variable[];
  variants: { keys: Key[]; value: Pattern }[];
}

export type Message = PatternMessage | SelectMessage;
