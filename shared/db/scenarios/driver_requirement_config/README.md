# Driver requirement config: SQL scenarios

Checks for migration `139_driver_requirement_config.sql` (the `requirement_enforced`
and `reviewed_vehicle_ready` functions, and the reminder query).

They run against a **stand-in schema** (`standin.sql`) holding only the tables
those functions read, because the full migration chain needs PostGIS. Run, in
order, against an empty database:

    psql -v ON_ERROR_STOP=1 -f standin.sql
    psql -v ON_ERROR_STOP=1 -f ../../migrations/139_driver_requirement_config.sql
    psql -v ON_ERROR_STOP=1 -f eligibility.sql
    psql -v ON_ERROR_STOP=1 -f reminders.sql

Each step prints `ok ...` notices and aborts on the first failure.
