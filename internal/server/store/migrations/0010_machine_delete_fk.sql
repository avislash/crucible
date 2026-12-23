-- 0010_machine_delete_fk.sql: keep past events when a machine row is removed.
--
-- A revoked machine can be removed from the hub. Events it sent stay in the
-- history: paired_machine_id is cleared instead of blocking the delete.
ALTER TABLE events DROP CONSTRAINT IF EXISTS events_paired_machine_id_fkey;
ALTER TABLE events ADD CONSTRAINT events_paired_machine_id_fkey
    FOREIGN KEY (paired_machine_id) REFERENCES machines(id) ON DELETE SET NULL;
