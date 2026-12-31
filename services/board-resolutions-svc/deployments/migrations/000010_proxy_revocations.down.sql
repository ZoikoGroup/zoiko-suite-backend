-- Down: refused while any revocation exists. A revocation is a legal fact about who could vote; dropping it would make
-- a revoked proxy valid again.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM board_resolution_proxy_revocations) THEN
        RAISE EXCEPTION '000010 down refused: proxy revocations exist and must not be discarded';
    END IF;
END
$$;
DROP TABLE IF EXISTS board_resolution_proxy_revocations;
