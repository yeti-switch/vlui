# vlui

An alternative web UI for [VictoriaLogs](https://docs.victoriametrics.com/victorialogs/):
a LogsQL query line on top, the matching logs in a table below.

One Go binary with the Vue SPA embedded in it, one YAML file, and no database.

```
┌────┬─────────────────────────────────────────────────────────────────────┐
│ ▤  │ query line       [🕒 last 1h] [500] [Run] [▶ Live]      [Presets ▾] │
│    │ 400 rows · 0.19s                                        [Download] │
│    ├─────────────────────────────────────────────────────────────────────┤
│    │ ▁▂▅█▆▃▁▁▂▄▆█▅▂▁  hits histogram — drag to zoom into a window        │
│    ├───────┬─────────────────────────────────────┬───────────────────────┤
│    │Fields │ _time           _msg                │ selected entry        │
│    │ level │ 10:02:11.417    upstream timeout …  │  _time  …             │
│ TZ │  error│ 10:02:11.402    call failed …       │  _msg   …             │
│ ☾  │  info │ 10:02:10.998    …                   │  host   …             │
│ DS │       │                                     │                       │
│ver │       │                                     │                       │
└────┴───────┴─────────────────────────────────────┴───────────────────────┘
```

## What it does

- **Query line** — LogsQL, with autocomplete on field names and values.
- **Results table** — virtualised. Click a row to see every field; filter,
  exclude, or promote one to a column.
- **Hits histogram** — matches over the window. Drag to zoom.
- **Field sidebar** — the most frequent values per field, searchable by field
  name, one click to filter.
- **Live tailing** — follow new logs as they arrive, opening with the window and
  row cap already on screen.
- **Timestamps** in the timezone you pick.
- **Tools** — configurable icons in the left rail, each scoping the session to a
  slice of the logs. Applied server-side.
- **Shareable state** — the tool is the path (`/http`), and the query and time
  range live in the URL with it.
- **OIDC login** — any conformant provider.
- **Prometheus exporter** — built in, optional, with alerting rules included.

## Installing

```sh
apt install vlui                                    # Debian
docker run ghcr.io/yeti-switch/vlui:latest          # container
helm install vlui oci://ghcr.io/yeti-switch/charts/vlui   # Kubernetes
```

Each needs a config file and a little setup — nginx or a Gateway in front, and
`victorialogs.url` pointing at something. See **[INSTALL.md](INSTALL.md)**.

## Configuring

Everything lives in one file; `config.example.yml` documents every key. The
minimum is where VictoriaLogs is:

```yaml
victorialogs:
  url: http://127.0.0.1:9428
```

`listen` defaults to `127.0.0.1:8080`; everything else is off until you ask for
it. The tab's title and icon are worth setting when several of these are open at
once:

```yaml
ui:
  title: Yeti production logs
  favicon: /opt/vlui/etc/logo.svg    # a file on this host; svg, png, ico, …
```

Authentication needs an OIDC client:

```yaml
auth:
  enabled: true
  issuer: https://idp.example.com/realms/ops
  client_id: vlui
  client_secret: "…"
  redirect_url: https://logs.example.com/api/auth/callback
  cookie_secret: "…"        # openssl rand -hex 32; empty generates one per process
  allowed_groups: [noc]
  # groups_claim: groups    # dotted path; see config.example.yml for Zitadel and Keycloak
```

The session is a signed cookie, which is what lets this application have no
database. Rotating `cookie_secret` revokes every session; leaving it empty
generates one at startup, so restarts and extra replicas sign people out.

**One instance reads one tenant.** `victorialogs.tenant` is fixed for the
process. To publish two, run two instances.

## Tools

```yaml
tools:
  - id: main
    tooltip: Everything
    icon: gear

  - id: yeti
    tooltip: Yeti Logs
    icon: yeti
    query: 'named_tags.system: yeti'
    fields: [_time, level, host, _msg]

  - id: http
    letters: WEB
    query: 'system: nginx'
    # A label is what the column header shows; a long field name costs width
    # for nothing. The field panel and log entry keep the real name.
    fields:
      - _time
      - _msg
      - {name: payload.response.status_code, label: status}

  - id: apilogs
    letters: API              # up to three characters, instead of an icon
    query: 'system: api'
```

`id` is required and unique — it *is* the URL, since a tool is a path segment
(`/http` selects the http tool above), and it is what each request sends, so
renaming one breaks links to it. ASCII letters, digits, dashes and underscores
(the `tooltip` and `letters` may be in any script), and
not `api`, `healthz`, `assets`, `icons`, `status` or `mcp`: the server answers
those paths itself, and a
tool named for one is refused at startup rather than becoming a dead link.
`tooltip` defaults to the id.

Each entry is an icon in the rail, labelled on hover. Selecting one scopes
everything — rows, histogram, facets, autocomplete, live tail — to its query,
shown as a static prefix beside the input. Each tool keeps its own query and its
own columns; `fields` is the default set, and whatever the reader picks is
remembered per tool in their browser.

### Value styles

A field can carry `style:`, naming one of the ways to draw values defined once
at the top level — colour in the table and in the log entry, so a 500 among two
hundred 200s is found by eye rather than by reading the column:

```yaml
value_styles:
  http_status:                          # what yeti-web's API log has always done
    rules:
      - {range: 200-399, color: ok}
      - {range: 400-499, color: warn, description: rejected — the request was wrong}
      - {range: 500-599, color: error, description: the application failed}
  slow:
    type: text
    rules:
      - {range: 1000-, color: error}    # a threshold, with no upper bound
      - {range: 250-999, color: warn}
  pop:                                  # ids shown as names
    rules:
      - {value: "1", text: Frankfurt}
      - {value: "2", text: Amsterdam}

tools:
  - id: http
    fields:
      - {name: payload.status, label: status, style: http_status}
      - {name: duration, style: slow}
      - {name: pop_id, label: pop, style: pop}
```

`type` says how the colour lands. `tag`, the default, is a tinted pill — for a
category like a status or a method, read as a badge. `text` colours the value
itself — for a measurement that is merely alarming past some point, where a
column of pills would read as categories and the digits would stop lining up.

`rules` are tried in order, first match wins, and each carries exactly one
matcher — `value` (one or a list), `range` (inclusive, numeric values only,
either end optional), `prefix`, or `default` (last rule only) — plus a colour
named from `ok`, `warn`, `error`, `info`, `neutral`, `muted`, and optionally a
`description`, which appears under the value in the cell's tooltip: the colour
says a value is worth attention, the description says why. Names rather than
hex: each resolves to the current theme's own colour, so styles work in light and
dark. A value no rule matches is drawn as plain text.

A rule can also carry `text`, which is shown in place of the value — for ids
that mean something to the system that logged them and nothing to the reader,
like a PoP id. `color` is optional on such a rule; without it the text is drawn
plain. The logged value is still in the cell's tooltip and beside the text in
the log entry, and filtering from a cell or the log entry uses it. Rules match
the value as logged, so a multi-line value is matched whole, not by its first
line.

Matching happens in the browser; the server publishes the styles with the rest
of the config and refuses a bad one — unknown colour or type, backwards range,
`style:` naming one that does not exist — at startup.

Each tool carries either an `icon` or up to three `letters` — past a handful of
tools the abstract shapes stop being distinguishable, while `API` needs no
legend. Icons: `gear`, `yeti`, `bolt`, `bug`, `chart`, `cloud`, `database`,
`globe`, `lock`, `phone`, `server`, `tag`, `terminal`, `window`, `exchange`,
`paw`, `clock`, `cycle`, `alert`.

The UI draws every icon with its name at **`/icons`** — unlinked, behind the same
login as the rest of the app, and served whether or not VictoriaLogs is up, since
editing tool config is often what one does when it is not.

The filter is applied by the **server**, from the tool's id, as VictoriaLogs
`extra_filters` — never composed in the browser, and a request naming no tool
gets the first tool's filter. To make the rail a boundary rather than a set of
shortcuts, gate the wide tools with `allowed_groups` (needs `auth.enabled`):

```yaml
  - id: billing
    icon: lock
    query: 'system: billing'
    allowed_groups: [billing, admin]
```

Such a tool is refused with 403 and left out of `/api/config`. None of it
restricts anyone who can reach VictoriaLogs directly.

## AI agents (MCP)

vlui can serve the same logs to an AI agent — Claude Code, or anything else
that speaks the [Model Context Protocol](https://modelcontextprotocol.io) — at
`<base_path>/mcp`. Off by default, and only with `auth.enabled`.

The agent signs in **as a user**, at the same OIDC issuer, and is offered the
tools of the rail that user sees **and** that opt in with `mcp_allowed: true`.
That is off by default, per tool, so switching the endpoint on publishes nothing
by itself — and a config with no `tools:` at all offers an agent nothing either:

```yaml
tools:
  - id: apilogs
    icon: bolt
    query: 'system: api'
    mcp_allowed: true
```

| MCP tool | what it does |
| --- | --- |
| `search_<id>` | one per opted-in rail tool: fetch log entries, newest first, within that tool's `query` |
| `log_hits` | count entries over time — the histogram |
| `log_facets` | the most frequent values of every field |
| `field_names`, `field_values` | which fields exist, and what one of them holds |

The rules are the UI's, because the code is: a tool's `query` is sent as
`extra_filters` on every call, a tool with `allowed_groups` does not exist for
anyone outside them, a tool without `mcp_allowed` cannot be named even through
the shared tools, and what the config says for people — the tooltip, the
column labels, the `text` and `description` of a value style — is what the agent
reads as each tool's description. Every tool is read-only. Every answer is
capped — 500 rows, 256 KiB, at most 1,000 histogram buckets and 50 series, long
field values clipped — and says when it was cut, so a wide question costs a
narrower one, not the agent's whole context. A call the agent abandons stops its
VictoriaLogs query at once.

```yaml
auth:
  enabled: true
  # …
  mcp:
    enabled: true
    resource_url: https://logs.example.com/mcp   # public URL, base path included
    client_ids: [vlui-mcp]
    callback_port: 33418
```

vlui is only the resource server: it issues no tokens and stores none. Register
a second client for the agent at your provider — **public, PKCE, no secret**,
redirect URI `http://localhost:33418/callback`, JWT access tokens — next to
vlui's own, so both see the same groups. Tokens of any other client are refused,
as are ID tokens. `config.example.yml` has the remaining keys (`audience` for
ZITADEL, `require_at_jwt`, `server_name`).

Agents find where to sign in from the issuer's discovery document, so the
issuer has to publish one: with `auth_url`/`token_url` given by hand, vlui
warns at startup. An account outside `auth.allowed_groups` is refused with a
plain 403; the groups it has are in vlui's log, not the answer.

To connect, open the user menu at the foot of the rail → **Connect AI agent
(MCP)**, which shows this command filled in:

```sh
claude mcp add --scope user --transport http vlui https://logs.example.com/mcp \
  --client-id vlui-mcp --callback-port 33418
```

Then restart Claude Code, run `/mcp`, pick the server and choose Authenticate.

A reverse proxy only has to forward `/mcp` and `/.well-known/` under the base
path, which it already does if it forwards the app.

## Metrics

A Prometheus exporter is built in, on its own listener — optional, and off
until `metrics.listen` names an address. See **[METRICS.md](METRICS.md)** for
what is exported, why `vl_up` is probed in the background, and alerting rules.

## Developing

```sh
make dev        # the Go API on :8080, against ./config.yml
make dev-web    # Vite on :5173 with HMR, proxying /api to it
make check      # gofmt, go vet, go test, and the SPA type-check + build
```

See **[DEVELOPING.md](DEVELOPING.md)** for the layout, a VictoriaLogs to develop
against, the chart checks and how a release is cut.
