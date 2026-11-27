# REF-03 exchange rates - general-ledger-svc notes

REF-03 (tenant-entity-registry-svc, `/v1/fx/...`) owns exchange-rate
observations and approved rate sets ("FX value owned by REF-03", Organization &
Reference Data spec §4.13). general-ledger-svc still keeps its own rate store
(`POST /v1/fx-rates`, `fx_rates`) and every kernel conversion reads it. The
cutover moves GL onto REF-03 in four steps:

| Step | What | State |
|---|---|---|
| 3a | Shadow: compare every rate GL resolves with REF-03 | **this change** |
| 3b | Rate-type mapping for the GL types REF-03 has no type of that name for | open |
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
2. **Rate types.** Compared only where the name and meaning match:
   SPOT, CLOSING, AVERAGE, CONTRACTUAL. GL's TRANSACTION, HISTORICAL and
   APPROVED_EXTENSION have no REF-03 type of that name, and REF-03 forbids
   conflating types. Their mapping is step 3b's explicit decision, so the shadow
   counts them as `rate_type_unmapped` rather than guess.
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

## Reading the shadow (input to 3b-3d)

- `agree="false"` with `gl="found*", registry="found"`: the two stores hold
  different values for the same rate. Each one must be resolved before 3d.
- `gl="found*", registry="missing"`: rates GL has that REF-03 lacks. 3c migrates
  them, or the source feeding GL must feed REF-03.
- `gl="missing|stale", registry="found"`: REF-03 already has rates GL lacks.
- `gl="found_aged"`: conversions relying on an aged rate (decision 1).
- `skipped{reason="rate_type_unmapped"}`: volume waiting on 3b.
