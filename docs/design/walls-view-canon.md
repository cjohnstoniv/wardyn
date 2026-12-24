# Walls view strings: canon (run and list)

The Walls view's run scene, run tables and list strings, approved with the Walls view design and shipped byte for
byte. `ui/src/app/components/wardyn/copy/walls-view.test.ts` checks every row against `WALLS_VIEW`, both ways. A
function key lists its arguments, and its string shows each one as `{name}`.

## Frozen strings

| Key | String |
|---|---|
| `PLINTH_VM(vm)` | `VM plinth · {vm}` |
| `PLINTH_MACOS` | `macOS VM` |
| `EXIT_DOOR.gate` | `Exit door · a gate` |
| `EXIT_DOOR.arch` | `Exit door · open arch` |
| `EXIT_DOOR.closed` | `Exit door · closed` |
| `EXIT_DOOR.none` | `No door · sealed` |
| `IMPACT_TIMES(n)` | `×{n}` |
| `IMPACT_UNKNOWN` | `?` |
| `HOLD_MARK(mmss, extra)` | `held · {mmss}` |
| `LAYER.BOUNDARY` | `Wardyn boundary` |
| `LAYER.UNIT` | `Unit` |
| `LAYER.WALL_PRESET` | `Wall preset` |
| `NARROWED_BY_POLICY` | `narrowed by policy` |
| `REMOVED_BY(layer)` | `removed by {layer} · verified` |
| `MAY_GO_HERE` | `may go here · a wildcard rule` |
| `MAY_GO_HERE_ALLOW_ALL` | `may go here · an allow-all rule` |
| `PATH_REASON(layer, reason)` | `Reason ({layer}): {reason}` |
| `PATH_NO_REASON` | `No reason recorded` |
| `ROUTE_NOT_REPORTED` | `route not reported` |
| `HAIRPIN` | `Hairpin` |
| `DISCOVERED(how)` | `discovered · {how}` |
| `DISCOVERED_BY.APPROVAL` | `approval` |
| `DISCOVERED_BY.WILDCARD` | `wildcard` |
| `DIRECT` | `Direct` |
| `CORPORATE_PROXY(n)` | `Corporate proxy {n}` |
| `CA_TRUSTED` | `trusted` |
| `ORG_EXIT` | `Org exit` |
| `BADGE(known, discovered)` | `{known} known · {discovered} discovered` |
| `ADDED_AT_DOOR` | `added at the door; the agent holds none` |
| `COPIED_IN` | `copied in at dispatch` |
| `DOOR_APP` | `App` |
| `ALLOWED` | `Allowed` |
| `REFUSED` | `Refused` |
| `FAILED` | `Failed` |
| `HELD` | `Held` |
| `NOT_RECORDED` | `Not recorded` |
| `UNCLASSIFIED` | `Unclassified` |
| `DECISIONS_NOT_RECORDED(n)` | `{n} decisions not recorded` |
| `COL_RUN` | `Run` |
| `COL_UNIT` | `Unit` |
| `COL_RUNNER` | `Runner` |
| `NO_VALUE` | `—` |
| `SOURCE_RUN(field)` | `GET /api/v1/runs/{id}/walls · {field}` |
| `TABLE_RUNS` | `Runs` |
| `BREADCRUMB_ROOT` | `Organisation` |
| `LAST_15_MIN` | `Last 15 min` |
| `COUNTERS` | `Counters` |
| `INSPECTOR` | `Inspector` |
| `REDUCED_MOTION` | `Reduced motion` |
| `QUALITY` | `Quality` |
| `QUALITY_HIGH` | `High` |
| `QUALITY_LOW` | `Low` |
| `LIST_VIEW` | `List view` |
| `SCENE_REGION` | `Run scene` |
| `SCENE_REGION_ORG` | `3D city view of your organisation` |
| `NEEDS_WEBGL2` | `WebGL is not available here. The list view carries the same data.` |
| `MAP_ROOM` | `Agent room` |
| `TABLE_STRUCK` | `Struck` |
| `TABLE_HOLDS` | `Holds` |
| `TABLE_DOORS` | `Doors in` |
| `COL_KIND` | `Kind` |
| `COL_ROUTE` | `Route` |
| `COL_DETAIL` | `Detail` |
| `COL_WHERE` | `Where` |
| `KIND.HOST` | `Host` |
| `KIND.INTERNAL_HOST` | `Internal host` |
| `INNER_LINE(kind)` | `inner node · {kind}` |
| `KIND.CONTROL_PLANE` | `Wardyn control plane` |
| `KIND.SECRET_STORE` | `Secret store` |
| `LEGEND_TITLE` | `Legend` |
| `LEGEND.STRUCK` | `Grey mark · a struck entry, removed by a wall layer` |
| `LEGEND.PATH` | `Egress · room → exit door → one line per proxy path` |
| `LEGEND.PATH_UNIT` | `Egress · a host the run reached, out through the org exit` |
| `LEGEND.FAN` | `Faint fan · may go here (wildcard or allow-all)` |
| `LEGEND.EXIT` | `Path end · where one line stops: Direct, a corporate proxy, or an inner node` |
| `LEGEND.HAIRPIN` | `Hairpin · a path via a proxy that comes back in to an inner node, drawn on the proxy's line` |
| `LEGEND.ORG_EXIT` | `Org exit · one exit; the route past it is not shown to unit admins` |
| `LEGEND.CREDENTIAL` | `Credential · added at the door; the agent holds none` |
| `LEGEND.COPIED_IN` | `Copied in · a secret placed at dispatch` |
| `LEGEND.DOOR_IN` | `Doors in · an app the run serves, through the floor, never the exit door` |
| `LEGEND.ALLOWED` | `Comet · sampled allowed traffic` |
| `LEGEND.REFUSED` | `Red spark on the exit door · refused by Wardyn` |
| `LEGEND.HELD` | `Amber spark on the exit door · held for approval` |
| `LEGEND.FAULT` | `Broken ring · failed, drawn where the line ends` |
| `LEGEND.UNCLASSIFIED` | `Grey spark on the exit door · unclassified` |
| `LEGEND.UNIT_REFUSED` | `Grey spark on the exit door · refused` |
| `LEGEND.UNIT_HELD` | `Grey at the door · held for approval` |
| `LAYER.MEMBER` | `Member` |
| `LAYER.OPERATOR` | `Operator` |
| `LAYER.DEPLOYMENT` | `Deployment` |
| `LAYER.RESTRICTION` | `Restriction` |
| `LAYER.PERSONAL` | `Personal walls` |
| `LAYER.AGENT_RULES` | `Agent rules` |
| `LAYER.POLICY` | `Policy` |
| `KNOBS(list)` | `sets {list}` |
| `LOCKED(list)` | `locked: {list}` |
| `DISCOVERED_BY.ALLOW_ALL` | `allow-all` |
| `CORPORATE_PROXIES(n)` | `Corporate proxies · {n}` |
| `CANNOT_BE_SAID` | `cannot be said` |
| `HELD_FOR_APPROVAL` | `Held for approval` |
| `HELD_SINCE(ago)` | `held since {ago}` |
| `PORT(port)` | `port {port}` |
| `INBOUND` | `inbound` |
| `TOOL` | `Tool` |
| `GUEST_OS(n)` | `of which guest OS: {n}` |
| `LIVE_UNAVAILABLE` | `Live traffic unavailable` |
| `PARTIAL` | `Partial: some rows were not read` |
| `MORE_STRUCK` | `More struck entries not shown` |
| `COUNTS_STALE` | `Counts may be out of date` |
| `LIVE_RECONNECTING` | `Live traffic reconnecting` |
| `LOADING` | `Loading the walls` |
| `NOT_FOUND` | `This run is not there, or its walls are not yours to see` |
| `VIEW_UNAVAILABLE` | `This server cannot show the Walls view` |
| `SNAPSHOT_GONE` | `The list changed while it was read; reading it again` |
| `RUN_LIST_CUT` | `Too many runs to read them all, and this run is not among those read. It may still be there; the list is read again on its own` |
| `QUERY_INVALID` | `The Walls view refused this request` |
| `READ_FAILED` | `The walls could not be read` |
| `COL_STATE` | `State` |
| `REMOTE_HOSTED` | `remote-hosted` |
| `ELSEWHERE` | `Outside your units` |
| `ELSEWHERE_RUNS(n)` | `{n} runs` |
| `ELSEWHERE_LIVE(n)` | `{n} live` |
| `ELSEWHERE_HELD_RUNS(n)` | `{n} runs held` |
| `ELSEWHERE_NOT_ALLOWED(n)` | `{n} denied, kinds not told apart` |
| `ELSEWHERE_ALLOWED(n)` | `{n} allowed, not comparable with your runs` |
| `SOURCE_TOPOLOGY(field)` | `GET /api/v1/walls/topology · {field}` |
| `SOURCE_STREAM(field)` | `GET /api/v1/runs/{id}/walls/stream · {field}` |
| `LIST_EMPTY` | `No runs in this window` |
| `NOT_SHOWN_ELSEWHERE(n)` | `Not shown: {n} runs elsewhere` |
| `INSPECTOR_EMPTY` | `Pick a node, or focus the scene and press Tab` |
| `SOURCE(source)` | `Source: {source}` |
| `IDN_NOTE` | `Name not verified: it holds punycode, non-ASCII or stripped characters` |
| `APPROVALS_LINK` | `Open approvals` |
| `QUALITY_2D` | `2D` |
| `MAP` | `Map` |
| `TABLE_PATHS` | `Paths` |
| `TABLE_GATES` | `Gates and inner hosts` |
| `TABLE_CREDENTIALS` | `Credentials` |
| `TABLE_STRATA` | `Wall layers` |
| `COL_HOST` | `Host or entry` |
| `COL_GATE` | `Gate or inner` |
| `COL_DISCOVERED` | `Discovered` |
| `COL_NAME` | `Name` |
| `COL_STRUCK_AT` | `Struck at` |
| `COL_COUNT` | `Count` |
| `COL_COUNTER` | `Counter` |
| `KIND.WILDCARD` | `Wildcard` |
| `KIND.ALLOW_ALL` | `Allow all` |
| `KIND.EXIT` | `Exit` |
| `KIND.GATE` | `Gate` |
| `KIND.GATE_CLUSTER` | `Proxy cluster` |
| `KIND.REDIRECT` | `Redirect` |
| `LEGEND.STRATUM` | `Wall layer · a policy layer that set this run's walls` |
| `LEGEND.RESTRICTION` | `Restriction · a layer that narrows the walls` |
| `LEGEND.STRATUM_UNIT` | `Unit · the run's unit, up to the units you administer` |
| `LEGEND.SEAM` | `Seam · narrowed by policy, by a layer not shown` |
| `LEGEND.GATE` | `Gate · Direct, or one corporate proxy` |
| `LEGEND.GATE_CLUSTER` | `Proxy cluster · the corporate proxies, folded; G unfolds them` |
| `LEGEND.INNER` | `Inner node · a host inside the organisation` |
| `LEGEND.GRANT_UNKNOWN` | `Credential · where it is held cannot be said` |
| `LEGEND.HOLD` | `Held for approval · at the door, with the oldest wait` |
