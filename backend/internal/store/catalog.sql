-- The catalog database, logwren.duckdb. It holds what must outlive the raw
-- data, plus the views "logs" and "spans" over all segments, which the store
-- recreates whenever a segment is added or dropped.

-- What was received per day, before sampling and eviction, so that cost
-- comparisons stay correct after old logs are deleted.
CREATE TABLE IF NOT EXISTS usage_daily (
    day                DATE    NOT NULL,
    signal             VARCHAR NOT NULL, -- logs | traces
    service_name       VARCHAR NOT NULL,
    level              VARCHAR NOT NULL,
    received_events    BIGINT  NOT NULL,
    received_bytes     BIGINT  NOT NULL,
    sampled_out_events BIGINT  NOT NULL,
    PRIMARY KEY (day, signal, service_name, level)
);
