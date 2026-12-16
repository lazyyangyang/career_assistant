CREATE TABLE interview_turns (
    id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
    snapshot_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    run_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    attempt INT UNSIGNED NOT NULL,
    request_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    status VARCHAR(24) NOT NULL,
    error_code VARCHAR(64),
    payload JSON NOT NULL,
    completed_number INT UNSIGNED GENERATED ALWAYS AS
        (CASE WHEN status='completed' THEN CAST(JSON_UNQUOTE(JSON_EXTRACT(payload,'$.turn_number')) AS UNSIGNED) END) STORED,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    UNIQUE KEY uq_interview_turn_attempt (run_id,attempt),
    UNIQUE KEY uq_interview_completed_number (snapshot_id,completed_number),
    FOREIGN KEY (snapshot_id) REFERENCES interview_snapshots(id) ON DELETE CASCADE,
    FOREIGN KEY (run_id) REFERENCES chat_runs(id) ON DELETE CASCADE,
    CHECK (status <> 'completed' OR (completed_number IS NOT NULL AND completed_number > 0))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
