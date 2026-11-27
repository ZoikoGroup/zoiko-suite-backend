# REF-03 exchange rates - general-ledger-svc notes

REF-03 (tenant-entity-registry-svc, `/v1/fx/...`) owns exchange-rate
observations and approved rate sets ("FX value owned by REF-03", Organization &
Reference Data spec §4.13). general-ledger-svc still keeps its own rate store
(`POST /v1/fx-rates`, `fx_rates`) and every kernel conversion reads it. The
cutover moves GL onto REF-03 in four steps:

| Step | What | State |
|---|---|---|
| 3a | Shadow: compare every rate GL resolves with REF-03 | done |
| 3b | Rate-type mapping for the GL types REF-03 has no type of that name for | done (`internal/ref03`, below) |
| 3c | Data migration of GL's own rates into REF-03 | open |
| 3d | GL (and treasury) read REF-03; GL's `POST /v1/fx-rates` retired | open |

## Flags

| Variable | Default | Meaning |
|---|---|---|
| `FX_RATE_SOURCE_MODE` | `off` | `off`: kernel rate store only. `shadow`: also compare with REF-03. Any other value fails startup. |
| `TENANT_REGISTRY_URL` | `http://tenant-entity-registry-svc:8081` | Registry base URL. |
| `TENANT_REGISTRY_MTLS_URL` | unset | Registry mTLS listener. Used with GL's mTLS identity (`AUTHZ_MTLS_ENABLED`) when both are set. |
| `FX_RATE_SHADOW_TIMEOUT` | `300ms` | Budget of one comparison (direct and inverse lookups together). |

## What `shadow` does

`internal/fxshadow`. Every rate source the kernel uses (posting, dry-run
evaluation, allocation, consolidation, revaluation, migration, `GET
/v1/fx-rate-resolutions`) goes through `KernelHandler.fxSource`, which wraps it:

1. The kernel resolves the rate exactly as before, and that answer (or error)
   is returned unchanged.
2. Without the caller waiting, `GET /v1/fx/rates?base=&quote=&rate_type=&market_date=`
   is asked for the same pair. If REF-03 has no direct rate, the opposite pair is
   asked and inverted, the same two places the kernel looks. Both are rounded
   to 12 decimals exactly as the kernel rounds, so the comparison is on the
   value a posting would use.
3. The result is counted in
   `gl_fx_rate_shadow_comparisons_total{gl, registry, agree}` and every
   disagreement is logged (`fx rate shadow disagreement`: pair, policy, dates,
   both rates, GL rate id; no amounts).

Bounded like the period-gate shadow: 64 comparisons in flight (excess skipped,
`overload`), a 5-failure / 10s breaker (`circuit_open`), panics recovered.

### Labels

- `gl`: `found` (a rate dated the conversion day), `found_aged` (an older
  rate the policy still accepts, e.g. SPOT up to 3 days), `missing`
  (RATE_MISSING), `stale` (RATE_STALE).
- `registry`: `found`, `missing` (404 `FX_RATE_MISSING` only; any other 404 is
  a misroute), `error`.
- `agree`: `true`, `false`, `shadow_error` (registry failed; never counted as
  agreement or disagreement).
- `mapping`: how the GL rate type was found in REF-03 (step 3b): `identity`,
  `spot_on_date`, `governed_extension`.
- `gl_fx_rate_shadow_skipped_total{reason}`: `rate_type_unmapped`, `gl_error`
  (the kernel failed for a reason that is not about a rate), `overload`,
  `circuit_open`.

## Decisions and deviations

1. **Which date is compared.** REF-03 answers for an exact market date, with no
   fallback. The kernel takes the latest rate on or before the conversion date
   within the policy's maximum age. When the kernel found a rate, REF-03 is asked
   for the date of *that* rate, so the values are compared like for like. When
   the kernel found none (missing or stale), REF-03 is asked for the conversion
   date. `found_aged` shows how often conversions rely on an aged rate. Under
   REF-03 ("missing approved rate blocks authoritative calculation ... no silent
   fallback") that needs an explicit, approved policy before 3d.
2. **Rate types.** Every GL rate type is compared under the mapping decided in
   step 3b (next section). `rate_type_unmapped` remains only as a guard for a
   type added to the kernel without a decided mapping, which a unit test also
   refuses.
3. **Rate set.** The registry's default set (`DEFAULT`) is asked; GL has no
   notion of named sets yet.
4. **Identity.** Rates are tenant data in the registry (row-level security), so
   `X-Tenant-Id` is sent, with `X-Workload-Id: general-ledger-svc` and no
   principal. Where the registry's identity gate requires verified callers (the
   default outside local), GL must reach it over mTLS
   (`AUTHZ_MTLS_ENABLED` + `TENANT_REGISTRY_MTLS_URL`, and GL in the registry's
   allowed mTLS clients). Otherwise every comparison is `shadow_error`, and GL
   logs a warning at startup saying so.
5. **No writes, no effect.** The shadow never writes anywhere and cannot change
   a conversion, a posting or its recorded `fx_basis`.

## Step 3b: rate-type mapping

`internal/ref03` is the single table; the shadow, the migration (3c) and the
switch (3d) all read it. Changing it is an accounting decision, and
`TestDecidedMappings` pins it.

The kernel standard (§23.1) has seven rate types: spot, transaction, closing,
average, historical, contractual, approved extension. REF-03 has six: SPOT,
AVERAGE, CLOSING, TAX, CONTRACTUAL, OTHER_GOVERNED, and "cannot be conflated".

| GL type | REF-03 type | Equivalence | Grounds |
|---|---|---|---|
| SPOT, CLOSING, AVERAGE, CONTRACTUAL | same name | `identity` | Same rate type. |
| TRANSACTION | SPOT | `spot_on_date` | IAS 21.21: a foreign-currency transaction is recorded at "the spot exchange rate ... at the date of the transaction". A transaction rate is a spot rate on a particular date, not a different kind of rate. The date rule stays in the kernel policy (`TRANSACTION_ON_DATE`: exactly that date, no aged rate). |
| HISTORICAL | SPOT | `spot_on_date` | The historical rate is the spot rate of the original date (IAS 21.23(b)). The kernel already resolves it this way: consolidation translates equity at "the spot rate of that date" (`SPOT_ON_DATE`). No kernel policy reads HISTORICAL-typed rates. |
| APPROVED_EXTENSION | OTHER_GOVERNED | `governed_extension` | Both are a governed rate type outside the standard list. |
| (none) | TAX | — | GL never converts at a tax rate; tax services read REF-03 directly. |

Why this is not conflation. REF-03's rule is that rates of different kinds
must not be confused. TRANSACTION and HISTORICAL are not different kinds of
rate but the spot rate on a chosen date, so the *date* is what distinguishes
them, and the kernel policy keeps the date. What could go wrong is a GL
TRANSACTION (or HISTORICAL) rate and a GL SPOT rate for the same pair and day
with different values. One is then not a spot rate at all (e.g. a dealt bank
rate, which REF-03 calls CONTRACTUAL). So:

- the shadow reports these under `mapping="spot_on_date"`, and each
  disagreement there needs its source checked before 3d;
- the 3c migration must refuse, never merge, a pair and date whose GL SPOT,
  TRANSACTION and HISTORICAL values differ (`ref03.Sharing()` lists the types
  that can collide), and route such a rate to CONTRACTUAL or OTHER_GOVERNED by
  an explicit, approved decision.

Deviation: neither GL's APPROVED_EXTENSION nor REF-03's OTHER_GOVERNED names
*which* extension a rate is. Two different approved extensions for the same
pair and date would collide in both stores alike.

## Reading the shadow (input to 3c-3d)

- `agree="false"` with `gl="found*", registry="found"`: the two stores hold
  different values for the same rate. Each one must be resolved before 3d.
- `gl="found*", registry="missing"`: rates GL has that REF-03 lacks. 3c migrates
  them, or the source feeding GL must feed REF-03.
- `gl="missing|stale", registry="found"`: REF-03 already has rates GL lacks.
- `gl="found_aged"`: conversions relying on an aged rate (decision 1).
- `agree="false", mapping="spot_on_date"`: a GL TRANSACTION or HISTORICAL rate
  that is not REF-03's SPOT rate for that date (see step 3b). Check its source.
