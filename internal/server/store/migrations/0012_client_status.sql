-- 0012_client_status.sql: the latest client status report per machine.
--
-- A client reports its routing mode, relay health, recording switches and CA
-- details to the hub so the UI can show a Client chip for each machine. The
-- table keeps one row per machine: the validated JSON and the hub's own
-- received_at. Removing a machine removes its status with it.
CREATE TABLE machine_client_status (
    machine_id  bigint PRIMARY KEY REFERENCES machines(id) ON DELETE CASCADE,
    status      jsonb NOT NULL,
    received_at timestamptz NOT NULL
);
