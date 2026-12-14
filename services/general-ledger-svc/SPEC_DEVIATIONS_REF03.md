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
| 3c | Data migration of GL's own rates into REF-03 | done (`cmd/fx-rate-migration`, below) |
| 3d | GL reads REF-03 (`FX_RATE_SOURCE_MODE=registry`, below); GL's rate store takes no new rates. Treasury likewise (treasury-svc SPEC_DEVIATIONS.md A37) | done |

## Flags

| Variable | Default | Meaning |
|---|---|---|
| `FX_RATE_SOURCE_MODE` | `off` | `off`: kernel rate store only. `shadow`: also compare with REF-03. `registry`: REF-03 is the only rate source. Any other value fails startup. |
| `FX_RATE_REGISTRY_TIMEOUT` | `2s` | Budget of one REF-03 read in `registry` mode; running out refuses the conversion. |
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

## Step 3c: migrating GL's rates into REF-03

`cmd/fx-rate-migration` (built from this module, so it reads the 3b table
itself rather than a copy). It talks to GL and the registry only over their
HTTP APIs, is a dry run unless `--apply`, and never forces.

```sh
go run ./cmd/fx-rate-migration --tenant <uuid> --entity <uuid>   --maker <uuid> --checker <different-uuid>   --source ECB=CENTRAL_BANK --source BANK=PROVIDER --from 2020-01-01   [--gl-url ...] [--registry-url ...] [--apply --evidence-ref CHG-1234]   [--supersede SPOT:2026-09-15=<set-id>] [--report report.json] [--strict]
```

What it does:

1. Reads every GL rate with `effective_at` in `[--from, --to]`. GL's list has
   no cursor and caps a page at 1,000, so a window that comes back full is
   split until none is: a full page is never taken as "everything".
2. Keeps, per pair, GL rate type and rate date, the row GL resolves to (latest
   `effective_at`, then `ingested_at`); earlier rows are reported
   (`gl_superseded_version`).
3. Maps the type through `internal/ref03` and applies the 3b collision rule:
   GL types that land on one REF-03 rate with different values are
   `conflict_gl_types` and none of them is migrated.
4. Asks REF-03 for each rate: the same value is `already_present`; a different
   one is `conflict_registry` (REF-03's value stands); a registry error stops
   the run before any write.
5. With `--apply`: finds or registers one REF-03 source per GL source, by name,
   with the class declared in `--source` (an existing source of another class,
   or withdrawn, stops the run); the **maker** ingests each rate
   (`provider_observation_id = gl:<fx_rate_id>`,
   `payload_ref = general-ledger-svc:fx_rates/<id>`, `payload_hash` = SHA-256
   of the GL row); the **checker** approves them into the live set of their type
   and date, superseding a live set with its members kept. The tool refuses
   `--checker` equal to `--maker`.

Every command has a deterministic `Idempotency-Key`; a re-run after success
writes nothing. Not migrated, and reported for a person to decide:
`conflict_gl_types`, `conflict_registry`, `gl_override_excluded` (a hand-keyed GL
override: re-ingest it in REF-03 as a MANUAL_EXCEPTION with its evidence),
`gl_source_unmapped`, `registry_flagged` (REF-03 flagged it as manual or an
outlier: an approver adds it with an override reason), `live_set_unknown` (a
live set for that type and date holds none of the migrated pairs: re-run with
`--supersede`). `--strict` exits 2 while any of these remain.

Grants: the maker needs `GL_FX_RATE_READ`, `FX_SOURCE_MANAGE`,
`FX_OBSERVATION_INGEST`; the checker `FX_RATE_SET_APPROVE`.

Run order per environment: shadow on (3a) -> dry run -> resolve the reported
conflicts -> `--apply` -> shadow shows no `registry="missing"` for rates GL
holds -> 3d.

## Step 3d: `FX_RATE_SOURCE_MODE=registry`

REF-03 is the only exchange-rate source. `internal/ref03.Source` answers every
kernel rate question (posting, dry-run, allocation, consolidation,
revaluation, migration, `GET /v1/fx-rate-resolutions`) the way the kernel's own
resolver did:

- the policy names the GL rate type and its age limit; the 3b table gives the
  REF-03 type (TRANSACTION -> SPOT on that date, max age 0);
- one read, `GET /v1/fx/rates:latest?base=&quote=&rate_type=&market_date=&max_age_days=`
  (added to tenant-entity-registry-svc for this step): the approved direct rate
  whose market date is the latest in the policy's window;
- the direct pair first, the opposite pair inverted only when there is no direct
  rate; 12-decimal rounding as before;
- the posting records `rate_ref = ref03:<observation>@<set>.v<version>[:inverse]`
  (`journal_lines.rate_ref`), so the exact approved rate stays reproducible after
  any later correction, and `source = REF-03`.

Fail closed: no approved rate in the window is `RATE_MISSING`; REF-03
unreachable, slow, 5xx or a breaker-open state is `RATE_SOURCE_UNAVAILABLE`. GL's
own table is never consulted again in this mode (REF-03: "no silent fallback").

GL's own store is retired for writes: `POST /v1/fx-rates`, `POST
/v1/fx-rate-overrides` and their approve/reject answer 409
`fx_rates_owned_by_ref03`, pointing to REF-03 (`POST /v1/fx/observations`; a
hand-keyed rate is a MANUAL_EXCEPTION observation with reason and evidence and
an independent approver). `GET /v1/fx-rates` and the override list stay
readable: past postings reference those rows.

Deviations:

1. **The latest-rate read is new in REF-03.** The spec's read surfaces are
   GetRate (exact date), GetHistoricalRate and ExplainDerivedCrossRate. A policy
   that accepts a rate up to N days old would otherwise need up to 2 x (N+1)
   reads per conversion (64 for AVERAGE). `:latest` is GetRate over the caller's
   *stated* window: required, never defaulted, direct only, live sets only.
2. **Treasury** (BNK-10) has the same switch in its own service:
   `FX_RATE_SOURCE_MODE=registry` translates exposure at REF-03's approved SPOT
   rate through the same `:latest` read and refuses its own `POST /fx/rates`
   (treasury-svc SPEC_DEVIATIONS.md A37).
3. **No caching.** Every conversion reads REF-03, so a corrected rate set is
   used from the moment it is approved. A slow REF-03 is bounded by the timeout
   and the breaker, never by serving stale rates.

Switch per environment: shadow clean (`agree="false"` resolved,
`registry="missing"` zero for rates GL uses) -> 3c migration applied ->
`FX_RATE_SOURCE_MODE=registry`. Rollback is `shadow` (or `off`): GL's table was
never changed, but rates approved in REF-03 since the switch are not in it.

## Reading the shadow (input to 3d)

- `agree="false"` with `gl="found*", registry="found"`: the two stores hold
  different values for the same rate. Each one must be resolved before 3d.
- `gl="found*", registry="missing"`: rates GL has that REF-03 lacks. 3c migrates
  them, or the source feeding GL must feed REF-03.
- `gl="missing|stale", registry="found"`: REF-03 already has rates GL lacks.
- `gl="found_aged"`: conversions relying on an aged rate (decision 1).
- `agree="false", mapping="spot_on_date"`: a GL TRANSACTION or HISTORICAL rate
  that is not REF-03's SPOT rate for that date (see step 3b). Check its source.

## mTLS to tenant-entity-registry-svc (2026-11-28)

REF-03 rate reads can go to the registry's mTLS listener with this service's own
client identity. The identity is provisioned from mtls-management-svc with the
service's bootstrap token (`MTLS_BOOTSTRAP_TOKEN_PATH`, header
`X-Mtls-Bootstrap-Token`, register M-01): the earlier client sent no token and
would have been refused. It is provisioned when `AUTHZ_MTLS_ENABLED` is on, or
when `TENANT_REGISTRY_MTLS_URL` is set and `FX_RATE_SOURCE_MODE` is not `off`;
failing to provision then stops the service. docker-compose sets the mTLS URL,
the token volume (`mtls-bootstrap-keygen` issues the token) and adds the
service to the registry's `MTLS_ALLOWED_CLIENTS`; with rates `off` nothing
changes at boot. Test: `internal/mtls/bootstrap_test.go`.
