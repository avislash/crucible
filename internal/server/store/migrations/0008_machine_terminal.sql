-- 0008_machine_terminal.sql: per-machine terminal access.
--
-- A browser may attach to a machine's hosted sessions only when the hub owner
-- has allowed it. Terminal access is off by default, so a newly paired machine
-- cannot be typed into until `crucible server machine allow-terminal` (or the
-- admin API) turns it on.
ALTER TABLE machines ADD COLUMN allowed_terminal boolean NOT NULL DEFAULT false;
