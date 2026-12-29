-- TR-17 follow-up: BNK-10 failure semantics, "no silent netting across
-- entities/currencies without approved basis"; negative path "Cross-entity
-- exposure netted without policy". No netting policy is approved, so a
-- snapshot's netting scope must be its own legal entity:
-- 'SINGLE_ENTITY:<legal_entity_id>'. The handler already builds only this
-- scope; this makes the database refuse any other, whatever path writes it.
--
-- The id part is compared as a UUID, so a scope written with an upper-case
-- or unhyphenated id (the API takes the id as the caller sent it) still
-- matches. CASE fixes the evaluation order: a scope that is not
-- 'SINGLE_ENTITY:' followed by a UUID is refused without attempting the cast.
--
-- Every snapshot written before this was built by the handler with this
-- scope, so the constraint validates. If it does not, the rows it names
-- were not written by this service's code: investigate them, do not delete.
-- Approving cross-entity netting means replacing this constraint together
-- with the netting policy (treasury-svc SPEC_DEVIATIONS A31, TR-17b).
ALTER TABLE fx_exposure_snapshots
    ADD CONSTRAINT fx_exposure_snapshots_single_entity_scope CHECK (
        CASE
            WHEN left(netting_scope, 14) = 'SINGLE_ENTITY:'
                AND substr(netting_scope, 15) ~* '^\{?[0-9a-f]{8}-?([0-9a-f]{4}-?){3}[0-9a-f]{12}\}?$'
            THEN substr(netting_scope, 15)::uuid = legal_entity_id
            ELSE FALSE
        END
    );
