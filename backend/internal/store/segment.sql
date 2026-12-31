-- One segment database, segments/NNNNNNNN.duckdb. %[1]s is its catalog name.
-- All timestamps are UTC.
--
-- There are deliberately no indexes. Rows arrive in roughly chronological
-- order, so DuckDB's min/max statistics let a time filter skip whole segments
-- and most of the rest, and compressed columns make the remaining scan cheap.
-- Indexes would slow ingestion and use memory.

CREATE TABLE %[1]s.logs (
    timestamp    TIMESTAMP NOT NULL,
    service_name VARCHAR   NOT NULL,
    level        VARCHAR   NOT NULL, -- DEBUG | INFO | WARN | ERROR
    message      VARCHAR   NOT NULL,
    trace_id     VARCHAR,
    span_id      VARCHAR,
    duration_ms  DOUBLE,
    metadata     JSON
);

CREATE TABLE %[1]s.spans (
    timestamp      TIMESTAMP NOT NULL, -- start time
    service_name   VARCHAR   NOT NULL,
    name           VARCHAR   NOT NULL, -- operation, e.g. "POST /checkout"
    kind           VARCHAR   NOT NULL, -- SERVER | CLIENT | INTERNAL | PRODUCER | CONSUMER
    is_error       BOOLEAN   NOT NULL,
    trace_id       VARCHAR   NOT NULL,
    span_id        VARCHAR,
    parent_span_id VARCHAR,
    duration_ms    DOUBLE    NOT NULL,
    metadata       JSON
);

CREATE TABLE %[1]s.segment_info (created_at TIMESTAMP NOT NULL);
INSERT INTO %[1]s.segment_info VALUES (?::TIMESTAMP);
