-- 000019 down: drops the nonce table. Rolling back re-opens replay of any callback still inside its timestamp window;
-- do it only together with rolling the service back to a version that does not require signed callbacks.
BEGIN;
DROP TABLE IF EXISTS registry_callback_nonces;
COMMIT;
