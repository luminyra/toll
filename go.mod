module github.com/luminyra/toll

go 1.27

// v0.4.2: its PostgreSQL Sweep deleted hourly series older than 90 days, which Report needs; use v0.4.3 or later.
retract v0.4.2

require github.com/luminyra/errs v0.2.0
