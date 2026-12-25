# Walls view strings: canon (organisation)

The Walls view's organisation view strings, approved with the Walls view design and shipped byte for byte.
`ui/src/app/components/wardyn/copy/walls-citadel.test.ts` checks every row against `WALLS_CITADEL`, both ways. A
function key lists its arguments, and its string shows each one as `{name}`.

## Frozen strings

| Key | String |
|---|---|
| `KEY_INTRO` | `This map shows where runs are running and have run. Building = a machine (cluster, server, laptop), Floor = a pool on that machine, Room = one run.` |
| `KEY_CITY` | `City` |
| `KEY_CITY_WHAT` | `your organisation` |
| `KEY_BUILDING` | `Building` |
| `KEY_BUILDING_WHAT` | `a machine; its shape is its type` |
| `KEY_BUILDING_WHAT_UNIT` | `a machine` |
| `KEY_TOWER` | `Tower` |
| `KEY_TOWER_WHAT` | `the control plane's own machine` |
| `KEY_CAMPUS` | `Campus` |
| `KEY_HOUSE` | `House` |
| `KEY_HOUSE_WHAT` | `a person's computer` |
| `KEY_FLOOR` | `Floor` |
| `KEY_FLOOR_WHAT` | `a pool on that machine` |
| `KEY_ROOM` | `Room` |
| `KEY_ROOM_WHAT` | `one run` |
| `HOME_UNIT` | `Home machine` |
| `DEVICE(id)` | `Personal device · {id}` |
| `MACHINE(n)` | `A machine · Machine {n}` |
| `ONLINE` | `Online` |
| `OFFLINE` | `Offline` |
| `POOL_N(n)` | `Pool {n}` |
| `FOLDED(n)` | `+{n}` |
| `QUEUE(n)` | `Queue ×{n}` |
| `QUEUE_WAITING(pool)` | `waiting at the stair · {pool}` |
| `MARK_MORE(n, word)` | `×{n} {word}` |
| `DESCRIBE(kind, name)` | `This is {kind}: {name}` |
| `KIND_BUILDING` | `a building (a machine)` |
| `KIND_FLOOR` | `a floor (a pool)` |
| `KIND_ROOM` | `a room (one run)` |
| `KIND_GATE` | `an org gate` |
| `KIND_ORG_EXIT` | `the org exit` |
| `KIND_KEEP` | `the control plane` |
| `KEEP_NAME` | `approvals · keys · recordings · audit` |
| `WHAT_ORG` | `This is your organisation, drawn as a city inside its wall: every building, run and way out of it is here.` |
| `WHAT_ORG_UNIT` | `This is your organisation, drawn as a city inside its wall. You see your own unit only.` |
| `WHAT_BUILDING` | `This is a building: one machine that runs sandboxes. Each floor is one pool.` |
| `WHAT_FLOOR` | `This is a floor: one pool on this machine. The same pool on another machine is a floor there.` |
| `WHAT_ROOM` | `This is a room: one run, an agent working in its own sandbox with its own network rules.` |
| `WHAT_GATE` | `This is an org gate: every request that leaves through this gate follows its line.` |
| `WHAT_ORG_EXIT` | `This is the org exit: every request of yours leaves here.` |
| `WHAT_KEEP` | `This is the control plane: it holds approvals, keys, recordings and the audit ledger. No traffic passes through it.` |
| `F_BUILDINGS` | `Buildings` |
| `F_RUNS` | `Runs` |
| `F_RUNS_VALUE(live, ended)` | `{live} running · {ended} have run` |
| `F_RUNS_LIVE(live)` | `{live} live` |
| `F_IDLE_MACHINES` | `Machines with no runs` |
| `F_IDLE_DEVICES` | `Devices with no runs` |
| `F_KIND` | `Machine` |
| `F_FLOORS` | `Floors (pools)` |
| `F_RUNNER` | `Runner` |
| `F_GATE` | `Road` |
| `F_POOL` | `Pool` |
| `F_SPANS` | `Spans` |
| `F_SPANS_VALUE(n, names)` | `{n} machines: {names}` |
| `F_QUEUED` | `Queue` |
| `F_QUEUED_VALUE(n)` | `{n} waiting` |
| `F_RUNNERS` | `Runners` |
| `F_STATE` | `State` |
| `F_CONFINEMENT` | `Shape` |
| `F_CONFINEMENT_VALUE(confinement, shape, vm)` | `{confinement} · {shape} on a VM plinth ({vm})` |
| `F_MACHINE` | `Machine` |
| `F_UNIT` | `Unit` |
| `F_STARTED_BY` | `Owner` |
| `F_STARTED` | `Started` |
| `F_LAST_15` | `Last 15 min` |
| `F_ADDR` | `Address` |
| `F_CA` | `Corporate CA` |
| `F_ROUTE` | `Route` |
| `F_ROUTE_OUT(gate)` | `{gate} → outside` |
| `F_ROUTE_UNIT` | `org exit → outside (route not shown)` |
| `F_USED_BY` | `Roads in` |
| `F_USED_BY_ROAD(building, weight)` | `{building} ({weight} allowed)` |
| `F_USED_BY_NONE` | `none` |
| `F_LIVE` | `Live` |
| `F_HOLDS` | `Holds` |
| `F_TRAFFIC` | `Traffic` |
| `F_NO_TRAFFIC` | `none: no traffic passes through here` |
| `MORE_NAMES(n)` | `+{n}` |
| `VIEW_AUDIT` | `View audit` |
| `VIEW_RUNNERS` | `View runners` |
| `VIEW_POOL` | `View pool` |
| `FLY_IN` | `Fly in` |
| `OPEN_RUN` | `Open run` |
| `NOTHING_TO_DO` | `Nothing to do here for your role.` |
| `CRUMB_NAV` | `Breadcrumb` |
| `CRUMB_ORG` | `Organisation` |
| `STOPS` | `View` |
| `STOP_ORG` | `Org` |
| `STOP_BUILDING` | `Building` |
| `STOP_RUN` | `Run` |
| `SEARCH_PLACEHOLDER` | `Jump to building:, pool:, run:, runner:, unit:, person:` |
| `SEARCH_PLACEHOLDER_UNIT` | `Jump to building:, pool:, run:, unit:, person:` |
| `POOL_PICKER` | `Pool` |
| `ALL_POOLS` | `All pools` |
| `KEYS_HINT` | `Drag orbit · right-drag pan · scroll zoom; / search; H home; Esc back` |
| `KEY_TITLE` | `What you are looking at` |
| `KEY_TAB` | `Legend` |
| `KEY_OPENER` | `What am I looking at?` |
| `KEY_HIDE` | `Got it` |
| `INSPECT_WHAT` | `What this is` |
| `INSPECT_STATE` | `State` |
| `INSPECT_CAN` | `What you can do here` |
| `SHEET_GRIP` | `Collapse or expand the panel sheet` |
| `TABLE_ORG` | `Buildings and gates` |
| `COL_MACHINE` | `Building` |
| `COL_GATE` | `Road` |
| `COL_POOL` | `Pool` |
| `COL_RUNS` | `Runs` |
| `KEY_UNLISTED` | `Grey block` |
| `KEY_UNLISTED_WHAT` | `a runner not listed` |
| `UNLISTED(id)` | `Runner not listed · {id}` |
| `POOL_PERSONAL` | `Personal pool` |
| `POOL_NOT_LISTED` | `Pool not listed` |
| `POOL_NONE` | `No pool` |
| `QUEUE_UNPLACED(n)` | `Queued, no machine yet ×{n}` |
| `MORE_PROXIES(n)` | `+{n} corporate proxies` |
| `KIND_ROAD` | `a road` |
| `KIND_QUEUE` | `a queue` |
| `KIND_CHIP` | `earlier runs` |
| `WHAT_QUEUE` | `This is a queue: runs waiting for a free runner in this pool.` |
| `WHAT_CHIP` | `These are earlier runs on this floor, folded so the newest stay in view.` |
| `WHAT_ROAD` | `This is a road: where this machine's traffic goes to leave the organisation.` |
| `F_HOSTS` | `Busiest hosts` |
| `F_EARLIER` | `Earlier runs` |
| `F_NO_MACHINE` | `no machine yet` |
| `SHOW_POOL` | `Show this pool everywhere` |
| `COL_KIND` | `Kind` |
| `COL_FLOORS` | `Floors` |
| `COL_LIVE_RUNS` | `Live runs` |
| `COL_ENDED_RUNS` | `Ended runs` |
| `COL_QUEUED` | `Queued` |
