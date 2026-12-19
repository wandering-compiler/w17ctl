import type { FormatTemplate } from "./cellFormat";
import type { AdminCatalogs } from "./i18n";
import type { WireCodecs } from "./wire";
import type { FormatOverrides } from "./valueFormat";

// Spec types — mirror the JSON shape emitted by the Go-side
// admin codegen. Bump
// SPEC_SCHEMA_VERSION in lockstep with the Go-side SchemaVersion
// constant whenever the shape changes in a backwards-incompatible
// way.

export const SPEC_SCHEMA_VERSION = "3";

export interface AdminSpec {
  schema_version: string;
  name: string;
  prefix: string;
  // The admin's name as people see it (AdminApi.title): the tab's title and,
  // without `heading`, the header's. Absent = `name`.
  title?: string;
  heading?: string;
  // Other domains' admins to switch to (AdminApi.links), and the endpoint
  // that answers their addresses from the server's environment.
  links?: AdminLinkSpec[];
  links_endpoint?: string;
  default_language?: string;
  auth: AdminAuthSpec;
  // A model's (w17.admin_title), the detail page's row heading, keyed by the
  // model ref — the page's `model`, not its name.
  title_templates?: Record<string, string>;
  pages: Record<string, AdminPageSpec>;
  nav?: AdminNavGroup[];
  overview?: AdminOverviewSpec;
  // The project's per-(language, kind) remap of the built-in format
  // table, from the lock's `formats`. Rides the spec because it is
  // build-time config — it changes when the lock changes, which
  // regenerates the spec anyway. Absent = the identity map.
  format_overrides?: FormatOverrides;
  // The admin's OWN gettext catalogs, baked at codegen time from
  // `<languages_dir>/<admin-bundle>/<lang>.po`. Separate from the
  // app's per-domain catalogs on purpose: the two surfaces are
  // translated by different people for different audiences and need
  // not cover the same languages. Absent = every msgid renders as
  // itself, which is the English source text.
  catalogs?: AdminCatalogs;
  // The HTTP wire this console was generated for — "pb" (default) or
  // "json", from the lock's `admin_wire`. The SERVER negotiates both
  // either way; this is what the SPA asks for, and a browser can
  // override it per session with `?w17wire=json`. See wire.ts.
  wire?: "pb" | "json";
}

export interface AdminOverviewSpec {
  widgets: AdminWidgetSpec[];
}

export interface AdminWidgetSpec {
  /**
   * Perm IDs the widget's data route enforces. The SPA hides a widget whose
   * perms the caller lacks, the same way it hides pages and actions — without
   * it the overview shows cards that can only ever answer 403.
   */
  required_permissions?: number[];
  slot: string;
  size: "SMALL" | "MEDIUM" | "LARGE";
  // Widget kind. Absent / "CUSTOM" = a JS slot dispatched at
  // `overview:widget:<slot>`. The other two are DECLARATIVE — the
  // runtime fetches `endpoint` and renders them from the spec, no
  // project JS involved. "STAT" = an aggregated-values panel read
  // from `values`. "CHART" = a plot read from `chart_kind` /
  // `rows_field` / `x_field` / `series`.
  kind?: "CUSTOM" | "STAT" | "CHART";
  // Card heading for a declarative widget (STAT / CHART). Absent for
  // CUSTOM — a custom renderer owns its own chrome.
  title?: string;
  // Data route for a declarative widget: GET <endpoint> returns the
  // source method's response, off which `values` (STAT) / `rows_field`
  // (CHART) are read. Absent for CUSTOM.
  endpoint?: string;
  // STAT: the scalar cells to render, in order.
  values?: AdminWidgetValueSpec[];
  // CHART: which plot to draw. LINE / AREA / BAR are category-vs-
  // series grids driven by `x_field` + `series`; DONUT is a
  // part-of-whole over the FIRST declared series. Codegen always
  // emits one (an unset chart_kind is refused at parse); the LINE
  // fallback below only covers a hand-edited spec.
  chart_kind?: "LINE" | "BAR" | "AREA" | "DONUT";
  // CHART: key on the response OBJECT holding the row array — the
  // response is `{ "<rows_field>": [ {…}, {…} ] }`, one entry per
  // point/slice.
  rows_field?: string;
  // CHART: row key carrying the category / time axis value.
  x_field?: string;
  // CHART: the enum catalogue behind the axis, the axis twin of a list's
  // `column_choices`. The JSON wire carries an enum's NUMBER, so without
  // it a donut split by reason draws a legend reading "1 / 2 / 3".
  // Absent when the axis is not enum-bound.
  x_choices?: AdminChoicesSpec;
  // CHART: the axis's locale-aware value format, lowered by the compiler
  // to a msgid plus one slot — what turns a time axis from
  // "2026-07-26T00:00:00Z" into the reader's own date. Absent when the
  // axis type implies no format; an enum axis uses `x_choices` instead.
  x_format?: FormatTemplate;
  // CHART: the row keys plotted as series, in order. The order is
  // load-bearing — it IS the color assignment (see chartData.ts).
  // DONUT reads only the first entry (a part-of-whole has one
  // measure).
  series?: AdminWidgetValueSpec[];
  // The lowered value format of each MEASURE this widget renders — STAT
  // cells and CHART series alike — keyed by field name. One map for both
  // kinds because within a widget a field name means one thing. A
  // measure with no entry renders as a plain grouped number, which is
  // right for a count and wrong for money.
  value_formats?: Record<string, FormatTemplate>;
}

// AdminWidgetValueSpec is one measure read off the source response —
// a cell of a STAT widget or a series of a CHART widget: the field to
// read plus an optional display label (humanized from the field name
// when absent).
export interface AdminWidgetValueSpec {
  field: string;
  label?: string;
}

// SlotRegistry maps a slot key to a React component. The admin
// runtime ships a closed set of slot points (mostly forward-
// declared in the architecture ADR — overview widgets are the
// first one wired up). Custom JS provides implementations via
// the registry passed to bootstrap(); missing slots render as
// inert placeholders so the SPA never crashes on undeclared
// extensions.
//
// Slot key convention:
//   overview:widget:<id>               — overview widget
//   <page>:list:column:<field>         — column cell renderer
//   <page>:list:row-action             — per-row action
//   <page>:detail:tab:<id>             — extra tab next to "Detail"
//   <page>:detail:field:<field>        — field renderer override
//   global:nav:item                    — extra nav entry
export type SlotKey = string;
export type SlotRegistry = Record<SlotKey, SlotComponent>;

// SlotComponent is the React component shape slot implementations
// adhere to. Props vary per slot — overview widgets get
// { widget }, list column slots get { row, value, page }, etc.
// The runtime threads the right props per slot point; here we
// use a permissive `any` because TS can't narrow without per-
// slot generics.
// eslint-disable-next-line @typescript-eslint/no-explicit-any -- intentional permissive prop type until per-slot typed contracts; narrowing needs generics we don't have yet
export type SlotComponent = (props: any) => React.ReactNode;

// Slot key helpers — admin runtime + custom JS use these to
// build / look up slot keys consistently. Keeps the wire string
// in one place so the schema can be renamed later.
export function overviewWidgetSlotKey(slotId: string): string {
  return "overview:widget:" + slotId;
}

// listColumnSlotKey identifies a column-cell-renderer slot for
// a specific page+field. Consumer registers via:
//
//   bootstrap({
//     spec, root,
//     slots: {
//       [listColumnSlotKey("UserAdmin", "status")]: StatusBadge,
//     },
//   })
//
// When registered, ListPage renders the slot component instead
// of the default string formatter. Props the slot receives:
// `{ row, field, value, page }`.
export function listColumnSlotKey(pageName: string, field: string): string {
  return pageName + ":list:column:" + field;
}

// detailFieldSlotKey identifies a per-field input override on
// the detail page. When registered, DetailPage renders the slot
// component instead of the runtime's default (PasswordInput /
// type-aware TextInput / disabled readonly). Props:
//
//   { field, value, mode, disabled, page, register }
//
// - `mode`     — "editable" | "readonly"
// - `register` — react-hook-form register fn; slot may wire it
//   into a custom input via `{...register(field)}` if it
//   integrates with the runtime's form, or ignore it for
//   uncontrolled UIs that POST separately.
//
// Useful for JSON editors, markdown, file uploads, foreign-key
// pickers — anywhere the spec-driven default is too coarse.
export function detailFieldSlotKey(pageName: string, field: string): string {
  return pageName + ":detail:field:" + field;
}

// listRowActionSlotKey identifies a per-row action area on the
// list page. When registered, ListPage adds a trailing column
// rendering the slot's component for every row. Slot receives:
//
//   { row, rowId, page, onSelectRow }
//
// `onSelectRow` is the same handler the link column uses — slot
// authors can replicate it (e.g. via a button) or invoke other
// flows. Use this for quick "duplicate" / "open in new tab" /
// inline-delete shortcuts that don't warrant a full Action.
export function listRowActionSlotKey(pageName: string): string {
  return pageName + ":list:row-action";
}

// detailTabSlotKey identifies an extra detail-page tab. When at
// least one slot key matches `<page>:detail:tab:<id>`, DetailPage
// wraps its content in Mantine `<Tabs>` — the first tab "Detail"
// carries the spec-driven form + inlines; each registered slot
// becomes an additional tab. Slot props: `{ row, rowId, page,
// spec }`. Tab label is derived from the `<id>` segment by
// replacing underscores with spaces and capitalizing the first
// letter ("audit_log" → "Audit log").
//
// Use for content that fits the detail context but isn't a
// fieldset / inline: audit log, change history, related metrics
// dashboards, full-screen file previews, debug JSON dump.
export function detailTabSlotKey(pageName: string, tabId: string): string {
  return pageName + ":detail:tab:" + tabId;
}

// globalNavItemSlotKey identifies the global nav extension
// slot. When registered, App renders the slot's component at
// the END of the left navbar (below every declared page).
// Slot receives `{ spec, whoami }`; return a React Node — pack
// multiple entries into a Fragment when the consumer wants
// more than one. Use for external links (docs / status pages),
// custom views the spec can't express, or developer tools.
export function globalNavItemSlotKey(): string {
  return "global:nav:item";
}

// WidgetRenderer alias kept for backwards compatibility with
// an earlier type export; new code uses SlotComponent.
export type WidgetRenderer = SlotComponent;

export interface AdminNavGroup {
  title: string;
  pages: string[];
}

export interface AdminAuthSpec {
  login_endpoint: string;
  whoami_endpoint: string;
  /**
   * Federated ways in, rendered as one button each. Absent on an admin
   * that declares none, which is every admin that predates the field.
   */
  sign_in_options?: AdminSignInOption[];
  /**
   * Whether to draw the username + password form. Absent is treated as
   * TRUE: a spec written before this field existed describes an admin
   * that signs in with a password, and reading the missing value as
   * false would blank its login page.
   */
  password_sign_in?: boolean;
  /**
   * Device identity (DPoP, RFC 9449): the admin binds every session to the
   * browser's device key, so the SPA signs each request with it and sends
   * `Authorization: DPoP` instead of `Bearer`. Set by the generator when the
   * admin's identity lookup binds devices. Absent or false: Bearer, as
   * before — a non-binding admin may refuse a DPoP token.
   */
  dpop?: boolean;
  /**
   * Where a federated sign-in's one-time code is redeemed (the auth plugin's
   * OAuthExchange, `POST …/auth/oauth/exchange`), as a path on the admin's
   * origin or an absolute http(s) URL. Set, the sign-in buttons start a PKCE
   * flow (`code_challenge` added to `start_url`) and the SPA redeems the
   * `#code=` the callback sends back. Absent: the buttons are plain links and
   * a `#token=` fragment is read, as before (Bearer admins only).
   */
  oauth_exchange_endpoint?: string;
  /**
   * Where a password sign-in the login method answered with a challenge
   * (`mfa_required` + `challenge_id`, the auth plugin's two_factor) is
   * completed with the second factor's code (`POST …/api/authenticate/verify`,
   * the plugin's VerifyMfa). Set, the login page asks for the code; absent,
   * the realm signs in without a second factor.
   */
  mfa_verify_endpoint?: string;
  /**
   * The login method's request fields the form posts: the identifier, the
   * password (empty when the request has none) and whether it takes
   * public_computer. The gateway's JSON input refuses any other key. Absent
   * in a spec written before the field: the form posts username / password,
   * which the admin renames onto its login method's fields.
   */
  login_fields?: { identifier: string; password: string; public_computer?: boolean };
}

/** One federated entry point on the login page. */
export interface AdminSignInOption {
  label: string;
  start_url: string;
}

export interface AdminPageSpec {
  name: string;
  model: string;
  // The page's label: navigation, headers, "Add {name}". Plain text; the
  // compiler refuses a {field} reference here (a label has no row).
  title?: string;
  list?: AdminListSpec;
  // Nullable, and the type has to say so. The Go side emits
  // `json:"detail"` with no omitempty, so a page with no detail — a
  // model with no single-column identity, which cannot have one —
  // serialises as a literal `null`. Declaring it non-nullable made tsc
  // blind to exactly that page, and every consumer dereferenced it.
  detail: AdminDetailSpec | null;
  actions?: Record<string, AdminActionSpec>;
  inlines?: AdminInlineSpec[];
}

export interface AdminInlineSpec {
  page: string; // target page name
  endpoint: string; // "/<prefix>/api/inline/<parent>/{id}/<inline>"
  layout: "TABULAR" | "STACKED";
  label?: string;
  create_endpoint?: string;
  update_endpoint?: string;
  delete_endpoint?: string;
  // The add and the edit form's fields: the create / update request's own,
  // minus what the route stamps (the parent's id, the row's). Absent from
  // an older spec: the forms then take the inline page's detail fields.
  create_fields?: string[];
  update_fields?: string[];
  // The add / edit form's pickers, keyed by request field
  // (`AdminInline.field_refs`). A field with no entry takes the inline
  // page's own `detail.field_refs` entry.
  field_refs?: Record<string, AdminFieldRefSpec>;
}

// AdminFieldRefSpec makes a form field a picker over another admin page's
// rows (`AdminFieldRef`): the options are that page's list, an option reads
// as `title` over the row and the field gets the row's `value`.
export interface AdminFieldRefSpec {
  // The admin page whose list rows are offered (a key of `spec.pages`).
  page: string;
  // Path on the list item that the field gets ("id", "org.id"). Always set
  // by the compiler: empty in the declaration means the row's identity.
  value: string;
  // A template over the list item ("{name} ({email})"). Absent = the target
  // page model's title template, else the value itself.
  title?: string;
  // Another field of the same form this one narrows by: an option is offered
  // only while its `parent` path equals that field's value.
  depends_on?: string;
  parent?: string;
}

export interface AdminActionSpec {
  endpoint: string;
  fields: string[];
  label?: string;
  confirm?: string;
  // PAGE operates on no rows — a toolbar button for what the page
  // itself does ("check upstream", "rebuild the index") rather than
  // for what is selected in it.
  target: "LIST" | "DETAIL" | "BOTH" | "PAGE";
  // The action form's fields that pick a row of another admin page, keyed
  // by field (`AdminAction.field_refs`).
  field_refs?: Record<string, AdminFieldRefSpec>;
  // Cascade-stamped permission IDs required to invoke this
  // action. SPA hides the action button when whoami's
  // permission_ids don't include all of these. UX-only —
  // backend enforces.
  required_permissions?: number[];
  // What to show once the action succeeds. Absent = the response is
  // discarded and the operator sees success / failure only.
  result?: AdminActionResultSpec;
}

// AdminActionResultSpec — the response fields an action shows after it
// succeeds (proto names, in declared order). `secret` = shown once with a
// copy button and kept nowhere: not in storage, not in a log, gone on close.
export interface AdminActionResultSpec {
  fields: string[];
  secret: boolean;
}

export interface AdminListSpec {
  endpoint: string;
  item_type: string;
  // Columns to render, in order — one AdminColumnSpec per column
  // carrying the item-field `name` plus optional `label` (header
  // override) and `ref` (FK link). Unifies the former string
  // columns + refs + column_labels into a single per-column object.
  columns: AdminColumnSpec[];
  detail_link_column?: string;
  default_sort?: string;
  // Filter field names from the source request — SPA renders
  // a TextInput per entry above the table. Values land as URL
  // query params (?<field>=<value>) on every list fetch.
  filters?: string[];
  // Search field names from the source request — SPA renders
  // one search box bound to the FIRST search field; values
  // forward to that field via query params.
  search?: string[];
  // Sortable item-field names from the response item. Emitted
  // but not used yet: there is no column-header sort UI.
  sortable?: string[];
  // FilterTypes maps a filter field name to its semantic /
  // scalar type ("DATE" / "DATETIME" / "TIME" / "EMAIL" / "URL"
  // / "IP" / "NUMBER" / "INT" / "FLOAT" / "BOOL" / "ENUM" / …).
  // ListPage's filter panel dispatches typed inputs from this
  // map; fields without an entry fall through to plain TextInput.
  filter_types?: Record<string, string>;
  /**
   * Enum catalogues for filterable enum fields, keyed by field name. The
   * emitter has always produced these and the catalog harvest has always sent
   * their labels to translators; the runtime simply never read them, so an
   * enum filter was a free-text box and the operator had to guess the wire
   * token.
   */
  filter_choices?: Record<string, AdminChoicesSpec>;
  // Filters picked from another admin page's rows (`AdminList.field_refs`),
  // keyed by filter field. Empty = no filter, as for any filter.
  field_refs?: Record<string, AdminFieldRefSpec>;
  // ColumnChoices maps a rendered column name to the enum catalogue
  // behind it. The JSON wire carries an enum's NUMBER, so a cell would
  // otherwise print a bare `1`; this is what lets the runtime show the
  // same humanized label the detail form's <Select> uses. Only columns
  // that resolve to an enum appear.
  column_choices?: Record<string, AdminChoicesSpec>;
  // ColumnFormats maps a rendered column to its locale-aware value
  // format, lowered by the COMPILER to a msgid plus one slot. The
  // runtime never sees template syntax: it fills the slot through the
  // formatter and substitutes into the msgid. Only columns that
  // resolve to a format appear — text, ids and enums render raw
  // through displayString.
  column_formats?: Record<string, FormatTemplate>;
  // The message ref this endpoint's RESPONSE carries, naming its codec
  // in the generated `codecs.js`. Absent = this call stays on JSON,
  // whatever wire the console asked for. See wire.ts.
  response_ref?: string;
  // Cascade-stamped permission IDs required to invoke the list
  // method. SPA hides the page from nav when whoami's
  // permission_ids don't include all of these.
  // UX hint only — backend handler still enforces.
  required_permissions?: number[];
  // Cursor/keyset pagination descriptor. Present iff the backing
  // list method is paged — the SPA then renders a cursor pager
  // (Prev/Next + total, NO jump-to-page) and drives the list via
  // opaque cursor tokens instead of offsets. Absent = unpaged
  // (whole result set in one fetch, no pager).
  paging?: AdminListPagingSpec;
}

// AdminChoicesSpec mirrors the Go-side `specChoices` — one field's
// enum catalogue, emitted onto `field_choices` (detail form),
// `filter_choices` (filter panel) and `column_choices` (list cells).
export interface AdminChoicesSpec {
  // Fully-qualified proto enum name (no leading dot). Lets a host
  // share one catalogue across pages referencing the same enum.
  enum_fqn: string;
  // "scalar_int32" | "scalar_string" | "repeated_int32" |
  // "repeated_string" — drives widget choice and value typing.
  carrier: string;
  // The value set, ascending by enum number.
  values: AdminChoiceValue[];
}

// AdminChoiceValue is one entry of an AdminChoicesSpec. `value` is the
// WIRE shape: a number for an int32 carrier (a real proto enum — what
// the JSON wire now sends), the upper-snake value name for a string
// carrier (`(w17.field).choices` on a string column).
export interface AdminChoiceValue {
  value: number | string;
  label: string;
  description?: string;
  deprecated?: boolean;
}

// AdminListPagingSpec mirrors the Go-side paging block emitted onto
// a paged list's AdminListSpec. It carries the wire names the SPA
// needs to (a) build requests — the cursor + limit query-param
// names and default page size — and (b) read the response — the
// snake_case field holding the repeated items and the sibling
// w17.Paging envelope. The cursor token opaquely encodes the
// original filters+sort, so cursor navigation sends ONLY the cursor
// param (never filters/search/sort/limit alongside it).
export interface AdminListPagingSpec {
  // Query-param name carrying the opaque cursor token, e.g. "cursor".
  cursor_param: string;
  // Query-param name carrying the page-size limit, e.g. "limit".
  limit_param: string;
  // Page size the SPA requests for page 1 (typically 50).
  default_limit: number;
  // Server-enforced ceiling on default_limit (informational for the SPA).
  max_limit: number;
  // Ascending page-size menu offered in the pager's "per page" select
  // (typically [25, 50, 75, 100], clamped to max_limit with
  // default_limit always included). Its FIRST entry is also the row
  // count above which the pager becomes visible — a list can't be
  // shorter than the smallest page size and still need paging.
  // Optional: a spec emitted before page-size selection shipped has no
  // such key, and the SPA then falls back to [default_limit].
  page_sizes?: number[];
  // snake_case name of the response's repeated items field.
  items_field: string;
  // snake_case name of the response's sibling w17.Paging object —
  // shaped { total, limit, next_cursor, previous_cursor }. The
  // backend marshals with EmitDefaultValues:false, so empty
  // next_cursor/previous_cursor and a zero total may be OMITTED
  // entirely; the SPA treats an absent key as empty/none.
  paging_field: string;
}

// AdminColumnSpec mirrors one AdminColumn in admin.json — a single
// list column. `name` is the response-item field; `label` overrides
// the humanized header (Django verbose_name) when set; `ref`
// promotes the column to a foreign-key link. A bare `{ name }`
// renders a humanized header + raw scalar cell.
export interface AdminColumnSpec {
  name: string;
  // Header text used verbatim (no humanization). Absent = header
  // humanized from `name` (`org_id` -> "Org ID").
  label?: string;
  // Foreign-key reference (ADMIN-FK): ListPage renders the
  // referenced row's human title (read row-locally via `ref.title`)
  // in place of the raw id held by `name`, and links the cell to
  // `ref.page`'s detail view. Resolution is row-local — the list
  // method must project the title; the runtime never fetches the
  // referenced row. Absent = the column renders its raw scalar.
  ref?: AdminColumnRefSpec;
}

// AdminColumnRefSpec mirrors one AdminColumnRef in admin.json — the
// FK annotation on a column. The id comes from the owning column's
// `name` field; this carries only the display title + link target.
export interface AdminColumnRefSpec {
  // Row-local display path for the referenced title (bare, no
  // braces) — e.g. "organization_name" or "organization.name".
  // Resolved against the list row via formatTitle. Absent = show
  // the raw id value of the owning column's `name` field.
  title?: string;
  // Target page name to link the cell to (its detail, via the
  // same onSelectRow the detail-link column uses). Absent = no
  // link — title / id renders as plain text.
  page?: string;
}

export interface AdminDetailSpec {
  read_endpoint: string;
  update_endpoint?: string;
  delete_endpoint?: string;
  // POSTed to for a root-level create. Absent = no "Add" button
  // on the list. Note it targets the COLLECTION root (no /{id}) —
  // there is no row id until the mutation returns one.
  create_endpoint?: string;
  fields: string[];
  // The create form's own field list — every client-settable field
  // of the CREATE request. Deliberately separate from `fields`,
  // which describes the update form and is derived from a
  // different message (no id, possibly missing create-only
  // fields). Absent when no create endpoint.
  create_fields?: string[];
  readonly_fields?: string[];
  fieldsets?: AdminFieldsetSpec[];
  // FieldTypes maps a field name to its semantic type
  // (PASSWORD / EMAIL / DATE / DATETIME / ...). DetailPage
  // dispatches type-aware inputs from this map — PasswordInput
  // for PASSWORD, plain TextInput as fallback. Only fields with
  // a non-default semantic type appear here.
  field_types?: Record<string, string>;
  // Per-field enum catalogue for the detail + create forms — the
  // twin of AdminListSpec.column_choices (list cells) and
  // filter_choices (filter panel). The JSON wire carries an enum
  // as its NUMBER, so without this a form renders `1` where the
  // operator needs "Refund", and EDITING one means typing the
  // number. Keyed by field name; absent when the form has no
  // enum-bound field.
  field_choices?: Record<string, AdminChoicesSpec>;
  // Form fields that pick a row of another admin page, keyed by field
  // (`AdminDetail.field_refs`). Applies to the create and the update form.
  field_refs?: Record<string, AdminFieldRefSpec>;
  // Cascade-stamped perms required per endpoint. SPA hides the
  // edit form when read perms missing (no point editing what
  // you can't see), the submit button when update perms
  // missing, and the Delete button when delete perms missing
  // Backend still enforces.
  required_permissions_read?: number[];
  required_permissions_update?: number[];
  required_permissions_delete?: number[];
  required_permissions_create?: number[];
  // FieldFormats maps a field to its locale-aware value format,
  // lowered by the COMPILER to a msgid plus one slot — the
  // detail-side twin of AdminListSpec.column_formats, so a
  // timestamp reads the same on a row and on the page that row
  // opens.
  //
  // Applied where the value is DISPLAY-ONLY and nowhere else: an
  // editable field's value round-trips through the form, and a
  // grouped "1 234,50" would be PATCHed back as garbage.
  field_formats?: Record<string, FormatTemplate>;
  // Codec refs per operation. See AdminListSpec.response_ref.
  read_response_ref?: string;
  update_request_ref?: string;
  update_response_ref?: string;
  create_request_ref?: string;
  create_response_ref?: string;
  delete_response_ref?: string;
}

export interface AdminFieldsetSpec {
  title?: string;
  fields: string[];
  collapsed?: boolean;
}

// WhoAmIResp — the admin SPA expects the user_lookup method to
// return a body shaped roughly like this. Codegen doesn't pin
// the wire shape; the runtime is defensive (reads
// `permission_ids` + `id` when present, falls back to
// "anonymous" when absent). `permission_ids` are the numeric
// lock-allocated IDs the backend enforces on — the SPA compares
// them against each page/action's `required_permissions[]`
// (also numeric IDs), never against perm-name strings.
export interface WhoAmIResp {
  id?: string;
  permission_ids?: number[];
  // Free-form extras the storage method may add (display name,
  // organization, …). Runtime passes them through to slot props.
  [key: string]: unknown;
}

// BootstrapOptions — the inputs `bootstrap()` accepts. The
// generated `spa/src/main.tsx` calls bootstrap with these.
export interface BootstrapOptions {
  spec: AdminSpec;
  root: HTMLElement;
  // Optional slot registry — developer-provided React components
  // keyed by slot id. Only the overview:widget:<id> slot point
  // is wired; list / detail slot points are not yet.
  slots?: SlotRegistry;
  // Per-project binary-protobuf codecs, from the generated
  // `spa/src/codecs.js`. The runtime ships no per-message code, so
  // the console can only speak protobuf with these in hand; absent
  // (or empty) means it stays on JSON whatever the spec asked for.
  // See wire.ts.
  codecs?: WireCodecs;
}

export interface AdminLinkSpec {
  domain: string;
  label: string;
}
