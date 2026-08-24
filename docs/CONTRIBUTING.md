# Contributing a new recipe

This doc is the concrete checklist. Read
[ARCHITECTURE.md](./ARCHITECTURE.md) for _why_, and
[CONVENTIONS.md](./CONVENTIONS.md) for the hard rules you must follow.

---

## Required files

Given a new recipe `foo`:

```
recipes/foo/
├── RECIPE.md                                # the lesson: problem + demo
├── cmd/server/main.go                       # entrypoint
├── internal/…                               # your code
├── migrations/000001_init.{up,down}.sql     # schema for 'foo' namespace
├── grafana/foo.json                         # dashboard with uid:"foo"
└── loadtest/*.js                            # k6 script(s)

deployments/docker-compose/recipes/
└── foo.stack.yaml                           # include: the infra atoms foo needs
```

If `foo` needs an infra service the repo doesn't yet ship (e.g., etcd):

```
deployments/docker-compose/etcd.yaml         # new atomic infra file
```

Then `foo.stack.yaml` `include:`s it. Nothing else changes.

---

## Where does new code live?

This is the single most important decision you make when adding a recipe.
Follow this tree; it prevents `pkg/` from becoming a "utils" dumping
ground as the number of recipes grows.

```
          Is this code used by 2+ recipes?
                    │
            ┌───────┴───────┐
            NO              YES
            │               │
            ▼        Would it be byte-for-byte identical
  recipes/<name>/     when imported from each recipe?
  internal/...              │
  (default home)    ┌───────┴───────┐
                    NO              YES
                    │               │
                    ▼       Is it infrastructure/primitive
       recipes/<name>/         (not domain logic)?
       internal/... or             │
       a helper repo       ┌───────┴───────┐
                           NO              YES
                           │               │
                           ▼               ▼
                 recipes/<name>/     Is it stable — won't
                 internal/...          change per recipe?
                                          │
                                   ┌──────┴──────┐
                                   NO            YES
                                   │             │
                                   ▼             ▼
                          recipes/<name>/     pkg/<thing>/
                          internal/...       (shared package)
```

**All three gates must pass for `pkg/`.** If any fails, the code stays
recipe-local.

### Examples

| Scenario                                | Destination                                                                                                                                | Why                                                        |
| --------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------ | ---------------------------------------------------------- |
| A pgx pool builder used by every recipe | `pkg/pgconn`                                                                                                                               | identical + infra + stable ✅                              |
| An OTel tracer setup                    | `pkg/telemetry`                                                                                                                            | identical + infra + stable ✅                              |
| The `Decrementer` interface             | `recipes/flashsale/internal/stock`                                                                                                         | domain-specific — will differ per recipe ❌ (wrong gate 2) |
| A `Stock` struct with fields            | `recipes/flashsale/internal/domain`                                                                                                        | domain type ❌                                             |
| A shared idempotency-key middleware     | `recipes/idempotency/internal/...` until a _second_ recipe genuinely needs it                                                              | speculative sharing wastes the abstraction budget          |
| Error-response JSON helper              | either recipe-local or `pkg/httperror` — borderline. Keep recipe-local first, promote only if the second recipe needs the exact same shape |

**Rule of thumb:** when uncertain, keep it recipe-local. Promoting to
`pkg/` later costs ~15 minutes. Demoting a leaky shared abstraction
later costs hours.

---

## Naming

All naming rules live in **[CONVENTIONS.md](./CONVENTIONS.md)** — ports,
env vars, Postgres schemas, metric namespaces, Go packages, dashboard
UIDs. Consult that file before you name anything.

Short version: recipe name is lowercase kebab-case (`service-mesh-cilium`);
everything derived from it swaps hyphens for underscores where the target
language/system requires (`service_mesh_cilium`).

## Internal layout — full DDD call path

The cookbook uses the **full DDD call path** `handler → service →
repository → DB/Redis` so every recipe reads the same way:

```
recipes/foo/internal/
├── config/           # env var loading
├── dto/              # HTTP wire shapes (one file per endpoint pair)
│   ├── checkout.go
│   ├── seed.go
│   ├── stock.go
│   └── error.go
├── entity/           # persistence-mapped types (one file per entity)
│   ├── product.go
│   └── order.go
├── domain/           # typed sentinel errors & cross-cutting rules
│   └── errors.go
├── repository/       # Inventory interface + implementations in ONE pkg
│   ├── inventory.go  # interface, Kind type, constants, Result
│   ├── naive.go      # concrete impl 1
│   ├── pg_cond.go    # concrete impl 2
│   ├── redis_lua.go  # concrete impl 3
│   └── factory.go    # New(kind, ...) → Inventory
├── service/          # application service: orchestration + invariants
│   └── checkout_service.go
├── handler/          # thin HTTP binding (bind DTO → call service → render DTO)
│   └── checkout.go
├── routes/           # single Register(e, handler) — the API surface
│   └── routes.go
└── metrics/          # Prometheus metrics (no globals)
```

This mirrors go-micro-commerce's production layout. The heavier pieces
still rejected by default (and documented in
[DECISIONS.md § 13](./DECISIONS.md#13-full-ddd-split-handler--service--repository--dbredis))
are `mapper/`, `validation/`, `httperror/`, `provider/`, `middleware/`,
`constant/`, `utils/` — add them per-recipe only when they genuinely
earn their keep.

**Repository rule of thumb.** One repository interface per **aggregate**,
not per table. For flashsale, `Inventory` couples stock-and-order
because they must be written atomically — splitting them into
`StockRepository` + `OrderRepository` would reintroduce the dual-write
anti-pattern the outbox recipe exists to teach. If your recipe's
aggregate really is one entity (a user, a ticket), then one-to-one
interface-to-entity is fine.

**Service rule of thumb.** If every method on your service is a
one-line pass-through to the repository, collapse the service back
into the handler — your recipe doesn't need application-layer logic
yet. Flashsale's service earns its keep by owning oversell tracking
and metric attribution, which don't belong in the handler or the
repository.

---

## Port allocation

Claim the next unused port in
**[CONVENTIONS.md → Port allocation](./CONVENTIONS.md#1-port-allocation-living-registry)**.
Update that table in the same PR that adds your recipe.

---

## Metrics + dashboard

See **[CONVENTIONS.md § 2 and § 6](./CONVENTIONS.md#2-prometheus-metric-namespace)**
for the namespace/subsystem rule and dashboard placement.

Non-negotiable: your recipe must emit **at least one metric that encodes
the correctness claim** and that metric must be the hero panel on the
dashboard. For flashsale it's `cookbook_flashsale_oversell_total`. A
recipe without a correctness metric has no way to prove its lesson
landed.

---

## k6 script

- Read knobs from `__ENV`: `CONCURRENT_USERS`, `DURATION`, `ARRIVAL_RATE`,
  `MAX_VUS`, `REQ_TIMEOUT`, plus any recipe-specific ones.
- **Offer both load models, and say which one a result came from.** Without
  `ARRIVAL_RATE` the script is closed-loop: each VU sends its next request only
  after the previous returns, so a slow server is sent less work and can never be
  overloaded — and throughput stops being an independent measurement from latency
  (`rps = vus / mean_latency`). With `ARRIVAL_RATE` set it is open-loop, which is
  the only model that can show a queue building. `RPS_CAP` is the old name for
  `ARRIVAL_RATE` and is still read, but "cap" describes a closed-loop ceiling, and
  that misnomer is why flashsale's open-loop branch went unused for 22 runs.
- **Report `dropped_iterations` with every open-loop result.** A dropped
  iteration is k6 failing to OFFER load — the server never saw that request — so
  it must never be added to server-side rejections, and offered load is
  `ARRIVAL_RATE x DURATION - dropped`. Once `MAX_VUS` binds, k6 has become the
  admission controller and the run has quietly re-entered closed-loop. Put a
  `dropped_iterations: ["count == 0"]` threshold on the open-loop branch only, so
  that failure is loud rather than a footnote.
- Provide a `setup()` that prepares the world (`POST /seed` etc).
- Document the "hero scenario" (the combination of knobs that demonstrates
  the concept most clearly) at the top of `RECIPE.md`.

---

## Taskfile

No edits needed for the common case — `task run RECIPE=foo`,
`task migrate_up RECIPE=foo`, `task start_stack RECIPE=foo`, and
`task load_test RECIPE=foo` all resolve via the `RECIPE=` variable.

If your recipe has exotic commands (e.g., leader election requires
launching 3 binaries), add recipe-specific sub-targets under
`taskfile.yml` using your recipe name as the prefix
(`leader_election_run_3`, etc.).

---

## Pull-request checklist

- [ ] `go build ./...` passes.
- [ ] `task lint` passes.
- [ ] Recipe runs locally end-to-end: `start_stack` → `migrate_up` →
      `run` + seed → `load_test` → dashboard shows the correctness
      metric changing.
- [ ] Naming follows **[CONVENTIONS.md](./CONVENTIONS.md)**.
- [ ] New `pkg/` code passes all three gates in the decision tree above.
      If not, it stays recipe-local.
- [ ] **[CONVENTIONS.md → Port allocation](./CONVENTIONS.md#1-port-allocation-living-registry)**
      table updated to claim your port.
- [ ] **[docs/README.md → Current recipes](./README.md)** table gains a row.
- [ ] **[docs/ROADMAP.md](./ROADMAP.md)** entry (if one existed) is
      marked complete.
- [ ] If you introduced a deliberate deviation from an ADR in
      **[DECISIONS.md](./DECISIONS.md)**, that file is updated with a
      "Revisit trigger" note first.
