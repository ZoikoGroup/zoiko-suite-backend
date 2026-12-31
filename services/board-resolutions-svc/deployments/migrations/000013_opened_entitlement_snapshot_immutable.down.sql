BEGIN;
DROP TRIGGER IF EXISTS trg_board_resolutions_frozen_population ON board_resolutions;
DROP FUNCTION IF EXISTS board_resolution_frozen_population_guard();
COMMIT;
