-- Migration 053: model_rates rows for the house runner model.
-- 11/12: the guest image and the host-bound pi runner both run
-- deepseek/deepseek-v4.1-flash-1017 (scripts/mkrootfs.sh, .env
-- MAQUINISTA_PI_MODEL). Without a row here monitor.CaptureTurn fails
-- with "no rate for model" on every turn and agent_turn_costs stays
-- empty — i.e. no cost capture at all for the model we actually run.
--
-- Rates are USD per million tokens in cents (same unit as 025):
--   OpenRouter list price for deepseek/deepseek-v4.1-flash-1017
--   input  $0.045/Mtok -> 4.5c  (stored 5, rounded up)
--   output $0.250/Mtok -> 25c
--   cache_read $0.0025/Mtok -> 0.25c (stored 0 — sub-cent, immaterial)
--   cache write: not offered by the provider -> 0
-- Seeded under the three spellings a transcript may carry, so the
-- lookup hits whichever way the runner qualifies the model.
INSERT INTO model_rates
  (model, input_per_mtok_cents, output_per_mtok_cents,
   cache_read_per_mtok_cents, cache_write_per_mtok_cents,
   effective_from)
VALUES
  ('deepseek/deepseek-v4.1-flash-1017',           5, 25, 0, 0, '2026-12-11'),
  ('openrouter/deepseek/deepseek-v4.1-flash-1017', 5, 25, 0, 0, '2026-12-11'),
  ('deepseek-v4.1-flash-1017',                    5, 25, 0, 0, '2026-12-11')
ON CONFLICT (model, effective_from) DO NOTHING;
