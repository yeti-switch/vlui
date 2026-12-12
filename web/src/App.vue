<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, shallowRef } from 'vue'
import { ApiError, fetchConfig, fetchFacets, fetchHits, openTail, streamQuery } from './api'
import { parseLogTime, resolveRange, type RangeSelection } from './time'
import type { AppConfig, Facet, HitsResponse, LogRow, TimeRange, Tool, ValueStyle } from './types'
import Facets from './components/Facets.vue'
import HitsChart from './components/HitsChart.vue'
import QueryBar from './components/QueryBar.vue'
import ResultsTable from './components/ResultsTable.vue'
import RowDetail from './components/RowDetail.vue'
import LoginGate from './components/LoginGate.vue'
import IconsPage from './components/IconsPage.vue'
import StatusPage from './components/StatusPage.vue'
import SideRail from './components/SideRail.vue'
import { markSignedOut, signedOut } from './session'

const cfg = ref<AppConfig | null>(null)
const bootError = ref('')

const query = ref('*')

/* The selected tool. Its filter is applied by the SERVER, from this id, on
   every request — the browser only says which tool, never what it filters on.
   That is the whole point: /api/query is reachable with curl by anyone holding
   a session, so a filter composed here would be a suggestion. */
const activeTool = ref('')
const tool = computed<Tool | null>(() => toolById(activeTool.value))

function toolById(id: string): Tool | null {
  const tools = cfg.value?.tools ?? []
  return tools.find((t) => t.id === id) ?? tools[0] ?? null
}

// The columns a tool shows, when neither the reader nor the config has said
// otherwise. _msg is the log line; _time is what orders it.
const DEFAULT_COLUMNS = ['_time', '_msg']

/* Which columns each tool shows, remembered across sessions.
 *
 * Kept in localStorage rather than only in memory, because unlike the query
 * this is a preference rather than a train of thought: the fields worth seeing
 * for a slice of the logs are the same fields next week, and rebuilding the
 * column set on every visit is the sort of small tax that makes people stop
 * using the columns at all.
 *
 * Two sources: what this browser remembers for the tool, then the tool's
 * `fields` from the config. Deliberately not the URL — the columns are a
 * property of the person reading, not of what is being read, and a shared link
 * that changed the recipient's layout would be a surprise every time. */
const COLUMNS_KEY = 'vlui.columns'

function storedColumns(): Record<string, string[]> {
  try {
    const raw = window.localStorage.getItem(COLUMNS_KEY)
    const parsed = raw ? JSON.parse(raw) : {}
    // Anything could be in storage — an older format, or a hand-edited value.
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return {}
    const out: Record<string, string[]> = {}
    for (const [tool, cols] of Object.entries(parsed)) {
      if (Array.isArray(cols) && cols.every((c) => typeof c === 'string' && c)) {
        out[tool] = cols as string[]
      }
    }
    return out
  } catch {
    return {}
  }
}

const columnsByTool = ref<Record<string, string[]>>(storedColumns())

function rememberColumns() {
  // Only what differs from the tool's own default is stored. Storing the
  // default too would mean every tool ever visited has an entry, and "reset"
  // would have nothing to tell apart from "never touched".
  if (columns.value.join(',') === defaultColumnsFor(activeTool.value).join(',')) {
    delete columnsByTool.value[activeTool.value]
  } else {
    columnsByTool.value[activeTool.value] = columns.value
  }
  persistColumns()
}

function persistColumns() {
  try {
    window.localStorage.setItem(COLUMNS_KEY, JSON.stringify(columnsByTool.value))
  } catch {
    // Private window with storage blocked: the columns still work, they just
    // will not be there next time.
  }
}

// Whether this tool's columns have been changed from what the config says.
const columnsChanged = computed(() => Boolean(columnsByTool.value[activeTool.value]))

// Forget them, and go back to the configured set.
function resetColumns() {
  delete columnsByTool.value[activeTool.value]
  persistColumns()
  columns.value = defaultColumnsFor(activeTool.value)
}

// What a tool's columns should be when it is selected: this browser's memory
// first, then the config's defaults, then _time and _msg.
function columnsFor(id: string): string[] {
  const remembered = columnsByTool.value[id]
  if (remembered?.length) return withMsgLast(remembered)
  // The config's order is the config's business: an operator who writes _msg in
  // the middle of `fields` gets it there.
  return defaultColumnsFor(id)
}

// _msg at the end of a remembered set, wherever it was stored.
//
// It is where toggleColumn puts every column it adds, and where the table wants
// it — _msg is the log line, it is the widest thing on the row, and it is the
// column that takes any width the window has spare. A set remembered before
// that was true has _msg somewhere in the middle with a column or two stranded
// behind it, which is a layout nobody chose and cannot fix from the UI.
function withMsgLast(cols: string[]): string[] {
  if (!cols.includes('_msg') || cols[cols.length - 1] === '_msg') return [...cols]
  return [...cols.filter((c) => c !== '_msg'), '_msg']
}

// What the deployment says this tool should show, before anyone changed it.
function defaultColumnsFor(id: string): string[] {
  const configured = toolById(id)?.fields
  if (configured?.length) return configured.map((f) => f.name)
  return [...DEFAULT_COLUMNS]
}

/* What a column is called in the table header, when the config gives it a
   short name. Keyed by field name and taken from the ACTIVE tool: the same
   field can be worth different labels under different tools, and a label from
   the tool you are not looking at would be a lie.
   
   Only the header uses it. The field panel and the log entry show the real
   name — that is where somebody goes to find out what a column actually is,
   and a short label there would hide the one thing they came for. */
const labels = computed<Record<string, string>>(() => {
  const out: Record<string, string> = {}
  for (const f of tool.value?.fields ?? []) {
    if (f.label) out[f.name] = f.label
  }
  return out
})

/* The value style in force for each field, resolved from the style names the
   active tool's fields refer to.
   
   Resolved here rather than in the table so the lookup happens once per tool
   instead of once per cell, and so a style that is named but not defined —
   which the server refuses, but a client should not depend on — simply leaves
   the field plain. Keyed by field name and taken from the ACTIVE tool, the same
   way labels are: what a value MEANS is a property of the slice of logs it came
   from, and a colour carried over from the tool you are not looking at would be
   a lie in the same way a label would. */
const columnStyles = computed<Record<string, ValueStyle>>(() => {
  const styles = cfg.value?.value_styles ?? {}
  const out: Record<string, ValueStyle> = {}
  for (const f of tool.value?.fields ?? []) {
    const style = f.style ? styles[f.style] : undefined
    if (style?.rules?.length) out[f.name] = style
  }
  return out
})

/* One query box per tool, remembered as you switch between them.
   
   The tools select different slices of the logs, so a query written for one is
   usually meaningless against another — carrying "call_id:abc" from the SIP
   tool over to the billing tool produces an empty table and a moment of
   confusion. Each keeps its own, and switching back returns you to what you
   were looking at.
   
   Session-scoped on purpose: the URL still carries the ACTIVE tool's query, so
   links and reloads work, but a query typed on Tuesday does not reappear
   unannounced on Friday. */
const queriesByTool = ref<Record<string, string>>({})

// What a tool's box starts with, before anything is typed into it. A tool that
// carries a filter needs nothing: its filter is the query, and an empty box
// means "everything this tool covers". One without a filter has to say
// something, and LogsQL spells "everything" as *.
function defaultQueryFor(t: Tool | null): string {
  return t?.query ? '' : '*'
}
const range = ref<RangeSelection>({ kind: 'relative', seconds: 3600 })
const limit = ref(500)

// shallowRef: the rows are replaced wholesale and never mutated field by field,
// so deep reactivity would cost a proxy per row for nothing.
const rows = shallowRef<LogRow[]>([])
const columns = ref<string[]>(DEFAULT_COLUMNS)
const selectedIndex = ref(-1)

const running = ref(false)
const error = ref('')
const elapsedMs = ref(0)
// The window the displayed rows actually came from, which is not the picker's
// value once someone changes it without re-running.
const shownRange = ref<TimeRange | null>(null)

const hits = ref<HitsResponse | null>(null)
const hitsLoading = ref(false)
const facets = ref<Facet[]>([])
const facetsLoading = ref(false)

// The field panel starts closed. It is the third thing on the screen after the
// query line and the table, and every open panel is also an extra facets query
// against VictoriaLogs on every run — so it is opt-in, and the choice is
// remembered for whoever opts in.
const FACETS_KEY = 'vlui.fields-open'
const facetsOpen = ref(readFacetsOpen())

function readFacetsOpen(): boolean {
  try {
    return window.localStorage.getItem(FACETS_KEY) === '1'
  } catch {
    // Storage is unavailable in a private window with cookies blocked, which
    // is a reason to forget the preference, not to fail to start.
    return false
  }
}

function toggleFacets() {
  facetsOpen.value = !facetsOpen.value
  try {
    window.localStorage.setItem(FACETS_KEY, facetsOpen.value ? '1' : '0')
  } catch {
    // As above: the panel still opens, it just will not be remembered.
  }

  // Opened after a query has already run, so the facets it should be showing
  // were never fetched.
  if (facetsOpen.value && !tailing.value && shownRange.value && !facets.value.length) {
    loadFacets(shownRange.value)
  }
}

const tailing = ref(false)

/* Following, but nothing has arrived down the stream yet.
 *
 * The status line says "connecting" while this holds and "following" after, so
 * the one place that reports the state of the tail reports all of it — the
 * table underneath stays empty and says nothing, because an empty table with a
 * spinner in it was two things saying the same thing in different words.
 *
 * Cleared by the first row, or by a few seconds passing: a stream with nothing
 * to say is still connected, and claiming otherwise for as long as a quiet
 * system stays quiet would be the same lie in the other direction. */
const tailConnecting = ref(false)
let connectTimer: number | undefined

const CONNECT_GRACE = 3000

// The word the status line blinks, one letter per span.
const tailWord = computed(() => [...(tailConnecting.value ? 'connecting' : 'following')])

// How far apart the letters start, in seconds. The same wave in both states;
// what differs is how often it runs (see .live.connecting).
const LETTER_DELAY = 0.108

let queryAbort: AbortController | undefined
let hitsAbort: AbortController | undefined
let facetsAbort: AbortController | undefined
let tailSource: EventSource | undefined

const truncated = computed(() => !tailing.value && rows.value.length >= limit.value)
const selectedRow = computed(() => rows.value[selectedIndex.value] ?? null)

/* --- running a query ------------------------------------------------------ */

async function run() {
  if (tailing.value) stopTail()

  queryAbort?.abort()
  queryAbort = new AbortController()
  const signal = queryAbort.signal

  const window_ = resolveRange(range.value)
  shownRange.value = window_
  writeURL()

  running.value = true
  error.value = ''
  rows.value = []
  selectedIndex.value = -1
  const started = performance.now()

  loadSidecars(window_)

  const collected: LogRow[] = []
  try {
    for await (const batch of streamQuery({ query: query.value, range: window_, limit: limit.value, tool: activeTool.value }, signal)) {
      collected.push(...batch)
      // A new array each time, because shallowRef only notices identity.
      rows.value = collected.slice()
      elapsedMs.value = performance.now() - started
    }

    // Sorted once, at the end. VictoriaLogs streams rows as it finds them, and
    // re-sorting on every batch would make the table jump under the reader.
    collected.sort((a, b) => (parseLogTime(b['_time']) || 0) - (parseLogTime(a['_time']) || 0))
    rows.value = collected
  } catch (e) {
    if (!signal.aborted) error.value = message(e)
    // Whatever arrived before the failure is still worth showing.
    rows.value = collected.slice()
  } finally {
    elapsedMs.value = performance.now() - started
    running.value = false
  }
}

function cancel() {
  queryAbort?.abort()
  hitsAbort?.abort()
  facetsAbort?.abort()
  running.value = false
}

// The histogram and the facets are separate queries against the same window.
// They are fired alongside the rows rather than after them, and a failure in
// either is silent: neither is the answer the user asked for, and an error
// banner over a working result table would be noise.
//
// The facets are only asked for when their panel is open. A closed panel would
// otherwise cost an extra VictoriaLogs query per run to fill something nobody
// is looking at.
function loadSidecars(window_: TimeRange) {
  loadHits(window_)
  if (facetsOpen.value) loadFacets(window_)
}

function loadHits(window_: TimeRange) {
  hitsAbort?.abort()
  hitsAbort = new AbortController()
  const signal = hitsAbort.signal

  hitsLoading.value = true
  fetchHits(query.value, window_, activeTool.value, signal)
    .then((h) => (hits.value = h))
    .catch(() => {
      if (!signal.aborted) hits.value = null
    })
    .finally(() => {
      if (!signal.aborted) hitsLoading.value = false
    })
}

function loadFacets(window_: TimeRange) {
  facetsAbort?.abort()
  facetsAbort = new AbortController()
  const signal = facetsAbort.signal

  facetsLoading.value = true
  fetchFacets(query.value, window_, 10, activeTool.value, signal)
    .then((f) => (facets.value = f.facets ?? []))
    .catch(() => {
      if (!signal.aborted) facets.value = []
    })
    .finally(() => {
      if (!signal.aborted) facetsLoading.value = false
    })
}

/* --- live tail ------------------------------------------------------------ */

// Incoming lines are buffered and flushed on a timer. A busy tail can deliver
// hundreds of lines a second, and one render per line would spend the whole
// frame budget on Vue rather than on drawing.
let tailBuffer: LogRow[] = []
let tailTimer: number | undefined

function toggleTail() {
  if (tailing.value) {
    stopTail()
    return
  }

  cancel()
  error.value = ''
  rows.value = []
  selectedIndex.value = -1
  hits.value = null
  facets.value = []
  shownRange.value = null
  tailing.value = true
  tailConnecting.value = true
  connectTimer = window.setTimeout(() => (tailConnecting.value = false), CONNECT_GRACE)
  writeURL()

  /* The window the picker is showing, as how much history to open with.
     
     Only a relative one: "the last hour" means something to a stream that has
     no end, and "yesterday 10:00 to 11:00" does not — a tail follows now, so an
     absolute window falls back to the server's own default backfill rather than
     pretending to honour something it cannot. */
  const backfillSeconds = range.value.kind === 'relative' ? range.value.seconds : undefined

  tailSource = openTail(query.value, activeTool.value, { limit: limit.value, backfillSeconds }, {
    onRow: (row) => {
      tailConnecting.value = false
      tailBuffer.push(row)
    },
    onError: (m) => {
      error.value = m
      stopTail()
    },
  })

  tailTimer = window.setInterval(flushTail, 250)
}

function flushTail() {
  if (!tailBuffer.length) return

  // The reader's own row cap, not the deployment's ceiling: the box says how
  // many rows they want on screen, and a tail is no more entitled to ignore it
  // than a query is. The ceiling still applies, in case the box says more.
  const cap = Math.min(limit.value, cfg.value?.max_rows ?? 5000)
  // Newest first, matching a finished query, and bounded the same way: a tail
  // left running for a day must not grow the tab until it dies.
  const next = [...tailBuffer.reverse(), ...rows.value].slice(0, cap)
  tailBuffer = []

  // Keep whatever the reader had open selected, by identity rather than index.
  const keep = selectedRow.value
  rows.value = next
  if (keep) {
    const at = next.indexOf(keep)
    selectedIndex.value = at
  }
}

function stopTail() {
  tailing.value = false
  tailConnecting.value = false
  window.clearTimeout(connectTimer)
  connectTimer = undefined
  tailSource?.close()
  tailSource = undefined
  window.clearInterval(tailTimer)
  tailTimer = undefined
  flushTail()
}

/* --- query manipulation --------------------------------------------------- */

function addFilter(f: { field: string; value: string; negate: boolean }) {
  const term = `${f.negate ? '-' : ''}${f.field}:${quote(f.value)}`
  query.value = query.value.trim() === '*' || query.value.trim() === ''
    ? term
    : `${query.value.trim()} ${term}`
  run()
}

function quote(v: string): string {
  return /^[A-Za-z0-9_.\-/]+$/.test(v) && v !== '' ? v : JSON.stringify(v)
}

function toggleColumn(field: string) {
  const at = columns.value.indexOf(field)
  if (at >= 0) {
    // _time is the spine of the table; removing it would leave rows with no
    // way to tell which came first.
    if (field === '_time') return
    columns.value = columns.value.filter((c) => c !== field)
  } else {
    // Before _msg, not after it. _msg is the log line: it is the widest column
    // and the one that takes any spare width in the window, so a column added
    // beyond it sits across a band of empty grid that grows with the window.
    // Everything worth reading alongside a line goes to the left of it.
    const msg = columns.value.indexOf('_msg')
    columns.value =
      msg >= 0
        ? [...columns.value.slice(0, msg), field, ...columns.value.slice(msg)]
        : [...columns.value, field]
  }
  rememberColumns()
}

// Switching tool changes what every panel is looking at, so it re-runs rather
// than leaving the previous tool's rows on screen under the new icon.
function selectTool(id: string) {
  // Leaving a page of the app for the logs. A new history entry, so Back
  // returns to the page; writeURL below then fills it in.
  if (page.value) {
    page.value = ''
    history.pushState(null, '', `${basePath()}${id}`)
    if (!workspaceStarted) {
      startWorkspace()
      return
    }
    if (id === activeTool.value) {
      writeURL()
      return
    }
  }
  if (id === activeTool.value) return

  // Whatever is in the box belongs to the tool being left, including an empty
  // box — that is a deliberate state for a filtered tool, not an absence.
  if (activeTool.value) queriesByTool.value[activeTool.value] = query.value

  // Columns belong to the tool being left in the same way the query does.
  rememberColumns()

  activeTool.value = id
  const remembered = queriesByTool.value[id]
  query.value = remembered ?? defaultQueryFor(toolById(id))
  columns.value = columnsFor(id)

  writeURL()
  run()
}

function zoom(to: TimeRange) {
  range.value = { kind: 'absolute', startMs: to.startMs, endMs: to.endMs }
  run()
}

function download() {
  const body = rows.value.map((r) => JSON.stringify(r)).join('\n')
  const url = URL.createObjectURL(new Blob([body], { type: 'application/x-ndjson' }))
  const a = document.createElement('a')
  a.href = url
  a.download = `logs-${new Date().toISOString().replace(/[:.]/g, '-')}.ndjson`
  a.click()
  URL.revokeObjectURL(url)
}

/* --- keyboard -------------------------------------------------------------- */

/* What the keyboard does, in one place.
 *
 * Escape backs out of one layer at a time, innermost first: the log entry, then
 * the field panel.
 *
 * One layer per press rather than everything at once, because a reader who
 * opened a row from the panel wants the panel back when they close the row —
 * and because a key that clears the whole screen is a key people stop trusting.
 *
 * Anything that has already dealt with the press is left alone: the query box
 * closes its autocomplete on Escape and then clears itself, the field search
 * and the timezone list close themselves, and all of them call preventDefault
 * when they do. So the panels are what Escape reaches only once nothing nearer
 * to the cursor wanted it. */
function onKeydown(e: KeyboardEvent) {
  if (e.defaultPrevented) return

  if (e.key === 'Escape') {
    if (selectedIndex.value >= 0) {
      selectedIndex.value = -1
      return
    }
    if (facetsOpen.value) toggleFacets()
    return
  }

  /* The single-letter shortcuts: r runs, f shows the fields, l follows.
   *
   * Plain letters, so the first question is whether the reader meant to type
   * one. Anything with a modifier belongs to the browser or the window manager,
   * and anything typed into a box belongs to the box — a query with an r in it
   * is not a request to re-run.
   *
   * preventDefault on the ones we take, because Firefox starts a find-as-you-
   * type on a stray letter, and a search bar opening under the query line is a
   * worse surprise than the shortcut is a convenience. */
  if (e.ctrlKey || e.metaKey || e.altKey || isTyping(e.target)) return

  // Nothing to run, follow or show until the app itself is up: the login gate
  // and the app's own pages have no query to run.
  if (!cfg.value || signedOut.value || page.value) return

  switch (e.key.toLowerCase()) {
    case 'r':
      e.preventDefault()
      run()
      break
    case 'f':
      e.preventDefault()
      toggleFacets()
      break
    case 'l':
      e.preventDefault()
      toggleTail()
      break
  }
}

// Whether the press belongs to something the reader is typing into. Covers the
// query box, the row cap, the field search — and anything contenteditable, in
// case one appears later.
function isTyping(target: EventTarget | null): boolean {
  const el = target as HTMLElement | null
  if (!el || !el.tagName) return false
  return (
    el.tagName === 'INPUT' ||
    el.tagName === 'TEXTAREA' ||
    el.tagName === 'SELECT' ||
    el.isContentEditable
  )
}

/* --- shareable state ------------------------------------------------------ */

/* The tool is the PATH; the query, the window and the row cap are the fragment.
 * /http#q=… rather than /#tool=http&q=…
 *
 * A tool is the nearest thing this app has to a page: it is the slice of the
 * logs everything else is read against, it is chosen once and then lived in,
 * and it is the part somebody says out loud — "it's on /http". That belongs in
 * the path, where it can be typed from memory, bookmarked and linked to from a
 * runbook. The rest stays in the fragment, because it is the state of one look
 * at that slice rather than a place: it changes with every keystroke of a
 * query, and keeping it out of the path means the server is never asked about
 * it.
 *
 * Nothing has to be routed for this. The server answers any path it does not
 * recognise with the SPA and injects a <base href>, so a deep link survives a
 * cold browser and the app still works mounted under /logs. Tool ids that would
 * be shadowed by a real route — api, healthz, assets — are refused at startup,
 * where the operator can see the reason. */

// The mount point every path here is relative to: "/" or "/logs/".
//
// From the <base href> the server injects. In `npm run dev` there is no <base>
// and baseURI is the document's own URL, so on /yl it would read as a mount
// point of "/yl" — hence the trim to the last slash, which leaves "/" there and
// the real base untouched in production.
function basePath(): string {
  const p = new URL(document.baseURI).pathname
  return p.endsWith('/') ? p : p.slice(0, p.lastIndexOf('/') + 1)
}

// The tool the address bar names, which is not yet known to be a tool that
// exists. Anything after it — a trailing slash, a path someone appended — is
// not ours and is dropped.
function toolFromPath(): string {
  const path = window.location.pathname
  const base = basePath()
  const rest = path.startsWith(base) ? path.slice(base.length) : path.replace(/^\/+/, '')
  return rest.split('/')[0] ?? ''
}

/* The paths that are pages of this app rather than tools:
 *
 *   icons   the reference sheet of every name `icon:` accepts, drawn as a page
 *           of its own;
 *   status  VictoriaLogs' disk use and compression, drawn in the workspace's
 *           place beside the rail.
 *
 * Behind the same session as everything else — the boot fetches the config
 * first and a 401 raises the login gate over these too — but not behind a
 * query: neither runs one, and the workspace is not started for them.
 *
 * Each is refused as a tool id at startup (config.reservedIDs), so none can
 * shadow a real tool. A new one is a name here and a branch in the template.
 */
const APP_PAGES = ['icons', 'status'] as const
type AppPage = (typeof APP_PAGES)[number]

function pageFromPath(): AppPage | '' {
  const p = toolFromPath()
  return (APP_PAGES as readonly string[]).includes(p) ? (p as AppPage) : ''
}

// '' is the logs. A ref rather than a reading of location, because the status
// page is entered and left without a page load.
const page = ref<AppPage | ''>(pageFromPath())

/* The workspace starts once, on the first visit to the logs: reading the URL
 * and running what it asks for. Arriving on /status does not start it, and
 * leaving /status for a tool does — after which it is only hidden and shown
 * again, so the query, the columns and the rows survive a look at the disk. */
let workspaceStarted = false

function startWorkspace() {
  workspaceStarted = true
  readURL()
  run()
}

// The rail's status link. Pushed rather than replaced, so Back returns to the
// logs as they were.
function openStatus() {
  if (page.value === 'status') return
  history.pushState(null, '', `${basePath()}status`)
  page.value = 'status'
}

// Back and Forward between the logs and the status page.
function onPopState() {
  page.value = pageFromPath()
  if (page.value) return
  if (!workspaceStarted) {
    startWorkspace()
    return
  }
  const wanted = toolFromPath()
  if (wanted && wanted !== activeTool.value) selectTool(wanted)
}

function writeURL() {
  const p = new URLSearchParams()
  p.set('q', query.value)
  p.set('limit', String(limit.value))
  if (range.value.kind === 'relative') {
    p.set('range', String(range.value.seconds))
  } else {
    p.set('start', String(range.value.startMs))
    p.set('end', String(range.value.endMs))
  }
  history.replaceState(null, '', `${basePath()}${activeTool.value}#${p.toString()}`)
}

// What the URL asks for, applied to the state the config has just defaulted.
//
// Nothing is returned: the caller runs whatever this leaves behind, so there is
// no question left for it to answer.
function readURL() {
  // The tool first: it decides which defaults everything after it falls back to.
  //
  // Only a tool this deployment actually offers, and only one this account was
  // offered: a stale id from a renamed tool, an invented one, or a path that
  // was never ours falls back to the default rather than erroring on every
  // request.
  const wanted = toolFromPath()
  if (wanted && (cfg.value?.tools ?? []).some((t) => t.id === wanted)) {
    activeTool.value = wanted
    // A path naming a tool but carrying no query means that tool's default, not
    // the previous tool's default that was set a moment ago in onMounted. A q
    // in the fragment overrides it just below.
    query.value = defaultQueryFor(toolById(wanted))
  }

  const p = new URLSearchParams(window.location.hash.replace(/^#/, ''))
  const q = p.get('q')
  if (q) query.value = q
  if (q && activeTool.value) queriesByTool.value[activeTool.value] = q

  const l = Number(p.get('limit'))
  if (Number.isFinite(l) && l > 0) limit.value = l

  // Columns come last, once the tool is known. They are NOT in the URL: they
  // are a preference of the person reading, not a property of what is being
  // read, and a link that carried them would impose the sender's column set on
  // whoever opened it — including columns their tool does not have.
  columns.value = columnsFor(activeTool.value)

  const start = Number(p.get('start'))
  const end = Number(p.get('end'))
  if (Number.isFinite(start) && Number.isFinite(end) && start > 0 && end > start) {
    range.value = { kind: 'absolute', startMs: start, endMs: end }
    return
  }

  const seconds = Number(p.get('range'))
  if (Number.isFinite(seconds) && seconds > 0) range.value = { kind: 'relative', seconds }
}

/* --- session -------------------------------------------------------------- */

async function signOut() {
  // Stop everything first: a live tail or a running query would otherwise keep
  // streaming against a session that is about to end, and its 401 would arrive
  // after the gate is already up.
  cancel()
  stopTail()

  try {
    const res = await fetch(new URL('api/auth/logout', document.baseURI), {
      method: 'POST',
      credentials: 'same-origin',
    })
    const body = await res.json().catch(() => ({}))

    // Only with logout: provider. The IdP ends its own session and sends the
    // browser back, which then arrives here signed out.
    if (typeof body?.provider_logout_url === 'string') {
      window.location.assign(body.provider_logout_url)
      return
    }
  } catch {
    // The cookie is dropped by the response we did not get to read, or it was
    // never valid. Either way there is no session left to use.
  }

  // The gate, not a reload. Reloading would ask the server who we are, get a
  // 401, and — before this changed — bounce to a provider that still has a
  // session, signing the browser straight back in.
  clearSession()
  markSignedOut()
}

// Everything on screen belonged to the session that just ended.
function clearSession() {
  rows.value = []
  selectedIndex.value = -1
  hits.value = null
  facets.value = []
  shownRange.value = null
  error.value = ''
  elapsedMs.value = 0
  if (cfg.value) cfg.value = { ...cfg.value, user: null }
}

function message(e: unknown): string {
  if (e instanceof ApiError) return e.message
  if (e instanceof Error) return e.message
  return String(e)
}

onMounted(async () => {
  // On the window rather than on a container: the reader may have focus on the
  // rail, the table, a button, or nothing at all, and Escape means the same
  // thing wherever they are.
  window.addEventListener('keydown', onKeydown)
  window.addEventListener('popstate', onPopState)

  try {
    const c = await fetchConfig()
    cfg.value = c
    limit.value = c.default_limit
    range.value = { kind: 'relative', seconds: c.default_range_seconds }
    // The first tool is the default, matching the server: a request that names
    // no tool gets the first one's filter, so the rail must agree.
    activeTool.value = c.tools[0]?.id ?? ''
    // …and the box starts on that tool's default rather than a blanket *,
    // which for a filtered tool would ask for everything twice over.
    query.value = defaultQueryFor(toolById(activeTool.value))
    columns.value = columnsFor(activeTool.value)
  } catch (e) {
    // A 401 has raised the gate; anything else means the app cannot start, and
    // saying so beats an empty screen.
    if (!(e instanceof ApiError && e.status === 401)) bootError.value = message(e)
    return
  }

  // The app's own pages need the same session everything else does — which the
  // fetch above has just proved — and nothing after this point, since there is
  // no query on them to run.
  if (page.value) return

  /* And then it runs, whether or not the URL carried a query.
   *
   * There is always something to run by this point: the tool's own filter, or
   * the * that a tool without one defaults to, over the config's default range
   * and row cap. Arriving at an empty table with a Run button is asking for a
   * click that carries no decision — nobody opens /http to look at nothing, and
   * the reader who wanted a different window changes it and runs again.
   *
   * It also settles the address bar: run() writes the whole URL, so a bare
   * /http becomes /http#q=…&limit=…&range=… — what is actually on screen, ready
   * to be copied to somebody else. */
  startWorkspace()
})

onUnmounted(() => {
  window.removeEventListener('keydown', onKeydown)
  window.removeEventListener('popstate', onPopState)
  queryAbort?.abort()
  hitsAbort?.abort()
  facetsAbort?.abort()
  stopTail()
})
</script>

<template>
  <!-- The gate comes first, and the sheet waits on cfg: both mean the same
       thing, that the server has said who this is. A page listing what a
       deployment can be configured with is not for whoever finds the URL. -->
  <LoginGate v-if="signedOut" />

  <IconsPage v-else-if="page === 'icons' && cfg" />

  <div v-else class="app">
    <SideRail
      :version="cfg?.version ?? ''"
      :commit="cfg?.commit ?? ''"
      :auth-enabled="cfg?.auth_enabled ?? false"
      :user="cfg?.user ?? null"
      :mcp="cfg?.mcp"
      :tools="cfg?.tools ?? []"
      :active-tool="page ? '' : (tool?.id ?? '')"
      :status-allowed="cfg?.status_allowed ?? false"
      :status-active="page === 'status'"
      @sign-out="signOut"
      @select-tool="selectTool"
      @open-status="openStatus"
    />

    <!-- The status page keeps the rail, so the way back to the logs is where it
         always is. It waits on cfg like the icons sheet: the server has to have
         said who this is first. -->
    <StatusPage v-if="page === 'status' && cfg" />

    <!-- Hidden rather than unmounted while the status page is up: what the
         reader had on screen is still there when they come back. -->
    <div v-show="!(page === 'status' && cfg)" class="workspace">
      <p v-if="bootError" class="banner">{{ bootError }}</p>

      <template v-if="cfg">
        <QueryBar
          :query="query"
          :prefix="tool?.query ?? ''"
          :tool-id="tool?.id ?? ''"
          :range="range"
          :limit="limit"
          :max-rows="cfg.max_rows"
          :running="running"
          :tailing="tailing"
          :presets="cfg.queries"
          @update:query="query = $event"
          @update:range="range = $event"
          @update:limit="limit = $event"
          @run="run"
          @cancel="cancel"
          @toggle-tail="toggleTail"
        />

        <!-- What came back, directly under what was asked: how many rows, how
             long it took, whether the cap cut it short, and a way to take it
             away with you. Attached to the query line rather than parked in a
             footer, because every word of it is about the query on the line
             above — and a truncation warning at the far bottom of the window is
             a warning nobody reads. -->
        <div class="status muted mono">
          <span>{{ rows.length.toLocaleString() }} rows</span>
          <span v-if="running">· running…</span>
          <span v-else-if="elapsedMs && !tailing">· {{ (elapsedMs / 1000).toFixed(2) }}s</span>
          <!-- One letter at a time. The word is split so the dim can travel
               along it: the same blink on every letter, started a fraction
               later on each. Read as a whole by anything that is not looking at
               it, hence the label. -->
          <span
            v-if="tailing"
            class="live"
            role="status"
            :aria-label="tailConnecting ? 'connecting' : 'following'"
          >
            ·
            <span
              v-for="(ch, i) in tailWord"
              :key="i"
              aria-hidden="true"
              :style="{ animationDelay: `${(i * LETTER_DELAY).toFixed(3)}s` }"
              >{{ ch }}</span
            >
          </span>
          <span v-if="truncated" class="warn">
            · limited to {{ limit.toLocaleString() }} rows — narrow the query or raise the limit
          </span>

          <span class="spacer"></span>

          <button type="button" class="ghost small" :disabled="!rows.length" @click="download">
            Download
          </button>
        </div>

        <p v-if="error" class="banner">{{ error }}</p>

        <HitsChart
          v-if="!tailing"
          :hits="hits"
          :range="shownRange"
          :loading="hitsLoading"
          @zoom="zoom"
        />

        <div class="body">
          <Facets
            :facets="facets"
            :loading="facetsLoading"
            :columns="columns"
            :labels="labels"
            :tailing="tailing"
            :open="facetsOpen"
            :columns-changed="columnsChanged"
            @filter="addFilter"
            @toggle-column="toggleColumn"
            @toggle-panel="toggleFacets"
            @reset-columns="resetColumns"
          />

          <div class="main">
            <ResultsTable
              :rows="rows"
              :columns="columns"
              :labels="labels"
              :styles="columnStyles"
              :selected-index="selectedIndex"
              :running="running"
              :tailing="tailing"
              @select="selectedIndex = $event === selectedIndex ? -1 : $event"
              @remove-column="toggleColumn"
            />

          </div>

          <RowDetail
            v-if="selectedRow"
            :row="selectedRow"
            :labels="labels"
            :styles="columnStyles"
            @close="selectedIndex = -1"
            @filter="addFilter"
            @toggle-column="toggleColumn"
          />
        </div>
      </template>
    </div>
  </div>
</template>

<style scoped>
/* Reads as the foot of the query bar, not as a band of its own: same sunken
   background, no rule between them, and the border underneath closes the pair
   off from the chart below. */
.status {
  display: flex;
  align-items: center;
  gap: 6px;
  /* 4px above and below the text. The query bar has no bottom padding of its
     own, so this is the whole gap between the input and this line — otherwise
     the two would add up and the space above would be double the space below. */
  padding: 4px 8px;
  border-bottom: 1px solid var(--border);
  background: var(--bg-sunken);
  font-size: 11px;
  line-height: 1.3;
}

/* Sized to the status line rather than to the query line: it is an occasional
   control and should not set the height of the row it sits in. */
/* Borderless and short enough to fit inside the text's own line box: a taller
   button would set the row height, and the 4px above and below would silently
   become 5. Ghost buttons have a transparent border rather than none, so those
   two pixels have to be taken off explicitly. */
.status button.small {
  padding: 0 5px;
  border: 0;
  font-size: 11px;
  line-height: 1.3;
}

/* .ghost hovers to --bg-sunken, which is this bar's own background and so
   invisible here. */
.status button.small:hover:not(:disabled) {
  background: var(--hover);
}



/* Following: blinking, because it is the one state of this table that changes
   under the reader without them asking. Everything else on the status line is a
   fact about a query that has finished; this is a note that what is on screen
   is moving.
   
   The accent rather than a warning colour: following is a mode, not a problem,
   and it is already the colour the Stop button turns while it is on.
   
   A hard on/off rather than a fade. A pulse between full and a quarter opacity
   reads as a glow at this size — 11px of dim monospace — and the point of this
   indicator is to be noticed from the corner of an eye.
   
   NOT disabled under prefers-reduced-motion, unlike the decoration elsewhere in
   this app. This is a status, not an ornament: a desktop with animations turned
   off is common — GNOME does it by default on some setups — and honouring it
   here means the one thing that says "the table is moving" is the one thing
   that does not move. Stopping it is the Stop button, one control away, which
   is the mechanism that makes an indefinite blink fair. */
.live {
  color: var(--accent);
}

/* The animation is on the LETTERS, each started a fraction after the one
   before, so what travels along the word is a single dim rather than the whole
   word going out at once. Nine letters at 108ms is a wave that crosses in under
   a second, then a second and a half of nothing before the next one.
   
   One cycle for both words: connecting and following differ in what they say,
   not in how they say it. */
.live span {
  animation: blink 2.4s step-end infinite;
}

/* The dim comes FIRST, and this matters more than it looks: with it at the end
   of the cycle every letter sat lit for over two seconds before its first
   blink, so clicking Live bought a long wait before anything moved. Starting
   dim, the first letter is already blinking on the frame the word appears, and
   the wave runs from there.
   
   Mostly on, by a long way: the dim phase is a tenth of the cycle, and a word
   that spends as long absent as present is a word you end up waiting to read. */
@keyframes blink {
  0%,
  9% {
    opacity: 0.15;
  }
  10%,
  100% {
    opacity: 1;
  }
}

.warn { color: var(--warn); }
</style>
