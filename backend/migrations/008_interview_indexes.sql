CREATE TABLE interview_indexes (
    id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
    user_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    attachment_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    result_version INT UNSIGNED NOT NULL,
    config_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    config JSON NOT NULL,
    status ENUM('queued','building','ready','failed','stale') NOT NULL DEFAULT 'queued',
    attempt INT UNSIGNED NOT NULL DEFAULT 0,
    generation BIGINT UNSIGNED NOT NULL DEFAULT 0,
    lease_token CHAR(32) CHARACTER SET ascii COLLATE ascii_bin,
    lease_until BIGINT,
    error_code VARCHAR(64),
    content_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin,
    manifest_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin,
    chunk_count INT UNSIGNED NOT NULL DEFAULT 0,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    UNIQUE KEY uq_interview_index (user_id,attachment_id,result_version,config_hash),
    INDEX ix_interview_work (status,lease_until,created_at,id),
    FOREIGN KEY (attachment_id,user_id) REFERENCES attachments(id,user_id) ON DELETE CASCADE,
    CHECK (status <> 'ready' OR (chunk_count BETWEEN 1 AND 2048 AND manifest_hash IS NOT NULL AND content_hash IS NOT NULL))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE interview_index_chunks (
    index_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    ordinal INT UNSIGNED NOT NULL,
    text MEDIUMTEXT NOT NULL,
    text_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    sources JSON NOT NULL,
    vector_data BLOB NOT NULL,
    PRIMARY KEY (index_id,ordinal),
    FOREIGN KEY (index_id) REFERENCES interview_indexes(id) ON DELETE CASCADE,
    CHECK (ordinal < 2048),
    CHECK (OCTET_LENGTH(vector_data) BETWEEN 8 AND 32768 AND MOD(OCTET_LENGTH(vector_data),8)=0)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
