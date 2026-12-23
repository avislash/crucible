-- 0005_machine_internal.sql: mark internal service machines.
--
-- The gateway authenticates with a machine token created by
-- `crucible server machine add-internal`, but it is not a user's work machine.
-- `server status` counts work machines only, so internal rows need a stable
-- marker. Rows created by add-internal before this column existed are named
-- "gateway" with machine "hub"; mark those as internal too.
ALTER TABLE machines ADD COLUMN internal boolean NOT NULL DEFAULT false;

UPDATE machines SET internal = true WHERE name = 'gateway' AND machine = 'hub';
