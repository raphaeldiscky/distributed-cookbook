// k6 load test for the flashsale recipe.
//
// All eleven adapters are live on one server. Choose which one to test via
// ADAPTER=<name>; unset it to hit the default (/checkout).
//
// ─── Two load models, and why it matters ────────────────────────────────────
//
// CLOSED-LOOP (default, no ARRIVAL_RATE): CONCURRENT_USERS virtual users each
// send their next checkout only after the previous one returns. Arrival rate is
// therefore an OUTPUT of server speed — a slow adapter is simply sent less
// work, so it is never asked to be overloaded. Under a fixed VU count,
// throughput and mean latency are one measurement, not two (Little's law:
// rps = vus / mean_latency). Useful for "latency at concurrency N". Not a sale.
//
// OPEN-LOOP (ARRIVAL_RATE=N): buyers arrive at N/sec regardless of how the
// server is doing, which is what a flash sale actually is. constant-arrival-rate
// starts at full rate at t=0, so this is already an instant spike; RAMP_TO
// switches to a linear ramp instead, for locating a latency knee.
//
// ─── The one number you must not misread ────────────────────────────────────
//
// A DROPPED ITERATION IS THIS PROCESS FAILING TO OFFER LOAD. k6 had no free VU,
// so the server never saw that buyer. It is NOT a server-side rejection and must
// never be added to one. Offered load is (ARRIVAL_RATE x DURATION) - dropped.
//
// Once MAX_VUS binds, k6 has become the admission controller and the run has
// quietly re-entered closed-loop — which is why dropped_iterations carries a
// threshold here: a non-zero count fails the run loudly instead of leaving a
// footnote. MAX_VUS / ARRIVAL_RATE is a LATENCY BUDGET: the longest response
// time this run can simulate before the generator starves itself.
//
// Prove the box can offer the rate before trusting any adapter number:
//   ADAPTER=go_chan INITIAL_STOCK=0 ARRIVAL_RATE=20000 DURATION=30s \
//     task load_test RECIPE=flashsale
// Every request is then a pure in-memory rejection over the full HTTP path. If
// that shows dropped_iterations == 0 and http_reqs within 1% of nominal, the
// generator can offer the rate and every later shortfall belongs to the server.
//
// ─── Examples ───────────────────────────────────────────────────────────────
//
// Open-loop, the sale sized to the window (no rejection tail, honest percentiles):
//   ADAPTER=pg_cond ARRIVAL_RATE=20000 DURATION=30s INITIAL_STOCK=600000 \
//     MAX_VUS=20000 task load_test RECIPE=flashsale
//
// Burst sale (fixed inventory, mostly refusals — measures absorption, not rate):
//   ADAPTER=pg_cond ARRIVAL_RATE=20000 DURATION=30s INITIAL_STOCK=50000 \
//     task load_test RECIPE=flashsale
//
// Four replicas (see SPLIT_STOCK below — it is not optional):
//   BASE_URLS=http://localhost:8081,http://localhost:8082,http://localhost:8083,http://localhost:8084 \
//     ADAPTER=pg_cond ARRIVAL_RATE=20000 task load_test RECIPE=flashsale
//
// Closed-loop, reproducing the originally published runs:
//   ADAPTER=pg_cond CONCURRENT_USERS=500 DURATION=60s INITIAL_STOCK=50000 \
//     task load_test RECIPE=flashsale

import http from "k6/http";
import { check, sleep } from "k6";

// BASE_URLS (comma-separated) spreads load across replicas. A single BASE_URL
// stays the default.
const BASE_URLS         = (__ENV.BASE_URLS || __ENV.BASE_URL || "http://localhost:8081")
                            .split(",").map((s) => s.trim()).filter(Boolean);
const ADAPTER           = __ENV.ADAPTER           || "";    // "" → server default
const PRODUCT_COUNT     = parseInt(__ENV.PRODUCT_COUNT     || "1");
const INITIAL_STOCK     = parseInt(__ENV.INITIAL_STOCK     || "200");
const CONCURRENT_USERS  = parseInt(__ENV.CONCURRENT_USERS  || "200");
const DURATION          = __ENV.DURATION          || "15s";
const THINK_TIME_MS     = parseInt(__ENV.THINK_TIME_MS     || "0");
// ARRIVAL_RATE is the open-loop switch. RPS_CAP is the old name for it, kept
// readable for one release: "cap" describes a ceiling on a closed-loop run,
// which is the opposite of what this does, and the misnomer is part of why the
// open-loop branch sat unused for the first 22 published runs.
const ARRIVAL_RATE      = parseInt(__ENV.ARRIVAL_RATE || __ENV.RPS_CAP || "0");
// RAMP_TO turns the open-loop run into a linear ramp from 0 to RAMP_TO over
// DURATION — for finding the arrival rate at which latency breaks.
const RAMP_TO           = parseInt(__ENV.RAMP_TO           || "0");
// maxVUs, separate from preAllocatedVUs: equal values leave the executor no
// headroom to grow concurrency when latency rises, so it drops iterations
// instead. See the latency-budget note in the header.
const MAX_VUS           = parseInt(__ENV.MAX_VUS || String(CONCURRENT_USERS * 10));
// A stuck request must not pin a VU for the whole run — that starves the
// generator. A real buyer (or the proxy in front of them) gives up too.
const REQ_TIMEOUT       = __ENV.REQ_TIMEOUT       || "1s";
// SPLIT_STOCK divides INITIAL_STOCK across replicas instead of seeding the full
// amount to each. Correct ONLY for the two adapters holding stock in process
// memory (go_chan, token_queue) — that fragmentation is the point of their
// multi-replica runs. The other nine share one Postgres row or Redis key, so
// splitting would leave total stock at INITIAL_STOCK / replicas and silently
// understate every result by that factor. Hence: default off.
const SPLIT_STOCK       = (__ENV.SPLIT_STOCK || "false") === "true";

const CHECKOUT_PATH = ADAPTER ? `/checkout/${ADAPTER}` : "/checkout";

// Without this, http_req_failed counts every sold-out 409 and is useless. With
// it, http_req_failed means THE SERVER NEVER ANSWERED — a timeout or a reset,
// the queueing collapse — while each real answer stays separately countable:
// 200 sold, 409 sold out, 429 shed by admission control, 503 retries exhausted.
http.setResponseCallback(http.expectedStatuses(200, 409, 429, 503));

const openLoop = ARRIVAL_RATE > 0 || RAMP_TO > 0;

const arrivalScenario = RAMP_TO > 0
  ? {
      executor: "ramping-arrival-rate",
      startRate: 0,
      timeUnit: "1s",
      stages: [{ target: RAMP_TO, duration: DURATION }],
      preAllocatedVUs: CONCURRENT_USERS,
      maxVUs: MAX_VUS,
      gracefulStop: "30s",
    }
  : {
      executor: "constant-arrival-rate",
      rate: ARRIVAL_RATE,
      timeUnit: "1s",
      duration: DURATION,
      preAllocatedVUs: CONCURRENT_USERS,
      maxVUs: MAX_VUS,
      gracefulStop: "30s",
    };

export const options = openLoop
  ? {
      discardResponseBodies: true,
      scenarios: { checkout: arrivalScenario },
      // Only meaningful open-loop: a closed-loop run cannot drop iterations, and
      // a threshold on an unsampled metric is a needless failure mode.
      thresholds: { dropped_iterations: ["count == 0"] },
    }
  : {
      discardResponseBodies: true,
      vus: CONCURRENT_USERS,
      duration: DURATION,
    };

export function setup() {
  // POST /seed primes ALL adapters' state (PG row for the pg_* kinds, Redis key
  // for the redis_* ones, in-memory counters for go_chan and token_queue) and
  // clears that product's prior orders. One call per product per replica covers
  // every adapter on that replica.
  const share = SPLIT_STOCK
    ? Math.floor(INITIAL_STOCK / BASE_URLS.length)
    : INITIAL_STOCK;

  for (const base of BASE_URLS) {
    for (let i = 1; i <= PRODUCT_COUNT; i++) {
      const r = http.post(
        `${base}/seed`,
        JSON.stringify({ product_id: i, name: `item-${i}`, stock: share }),
        { headers: { "Content-Type": "application/json" } }
      );
      check(r, { "seed 200": (res) => res.status === 200 });
    }
  }

  const model = openLoop
    ? `${RAMP_TO > 0 ? `ramp 0→${RAMP_TO}` : `${ARRIVAL_RATE}/s`} open-loop, ` +
      `${CONCURRENT_USERS}→${MAX_VUS} VUs, ${REQ_TIMEOUT} timeout`
    : `${CONCURRENT_USERS} VUs closed-loop`;

  console.log(
    `load target: ${BASE_URLS.length} replica(s) ${CHECKOUT_PATH} | ${model} | ` +
      `${DURATION} | ${share}/replica x ${PRODUCT_COUNT} products ` +
      `(split=${SPLIT_STOCK})`
  );
}

export default function () {
  const productID = (Math.floor(Math.random() * PRODUCT_COUNT)) + 1;
  // Round-robin by VU id so load spreads evenly rather than by luck of the draw.
  const base = BASE_URLS[(__VU - 1) % BASE_URLS.length];
  const res = http.post(
    `${base}${CHECKOUT_PATH}`,
    JSON.stringify({ product_id: productID, qty: 1 }),
    { headers: { "Content-Type": "application/json" }, timeout: REQ_TIMEOUT }
  );
  // Every status the server can legitimately answer with. 503 is retry_exhausted
  // (the optimistic adapters losing too many races) and 429 is admission control
  // shedding — both are answers, so counting them as check failures would flag
  // adapters for behaving exactly as designed.
  check(res, {
    "server answered": (r) =>
      r.status === 200 || r.status === 409 || r.status === 429 || r.status === 503,
  });
  if (THINK_TIME_MS > 0) sleep(THINK_TIME_MS / 1000);
}
