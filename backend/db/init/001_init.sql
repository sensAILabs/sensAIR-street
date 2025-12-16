CREATE TABLE IF NOT EXISTS sensor_log (
                                          id      BIGSERIAL PRIMARY KEY,
                                          ts      timestamptz NOT NULL,
                                          payload jsonb       NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_sensor_log_ts ON sensor_log (ts);
CREATE INDEX IF NOT EXISTS idx_sensor_log_payload_gin ON sensor_log USING gin (payload);
