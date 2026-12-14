CREATE TABLE chat_admission (
    id TINYINT PRIMARY KEY
) ENGINE=InnoDB;
INSERT INTO chat_admission(id) VALUES(1);

CREATE TABLE chat_runs (
    id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
    user_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    session_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    user_message_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    assistant_message_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    client_request_id VARCHAR(128) COLLATE utf8mb4_0900_bin NOT NULL,
    request_hash BINARY(32) NOT NULL,
    input_json JSON NOT NULL,
    status ENUM('queued','running','succeeded','failed','cancelled','interrupted') NOT NULL DEFAULT 'queued',
    phase VARCHAR(24) NOT NULL DEFAULT 'analysis',
    attempt INT UNSIGNED NOT NULL DEFAULT 0,
    worker_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
    lease_until BIGINT NULL,
    cancel_requested BOOLEAN NOT NULL DEFAULT FALSE,
    error_code VARCHAR(64) NULL,
    result_text MEDIUMTEXT NOT NULL,
    structured_json MEDIUMTEXT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    UNIQUE KEY uq_run_request(user_id,client_request_id),
    INDEX ix_run_queue(status,created_at,id),
    INDEX ix_run_user(user_id,status),
    INDEX ix_run_session(session_id,created_at,id),
    CONSTRAINT fk_run_session FOREIGN KEY(session_id) REFERENCES chat_sessions(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
