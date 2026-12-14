CREATE TABLE attachment_admission (
    id TINYINT PRIMARY KEY
) ENGINE=InnoDB;
INSERT INTO attachment_admission(id) VALUES(1);

CREATE TABLE attachments (
    id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    user_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    filename VARCHAR(255) NOT NULL,
    detected_media_type VARCHAR(128),
    size_bytes BIGINT UNSIGNED NOT NULL,
    sha256 CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    storage_key VARCHAR(255) UNIQUE,
    upload_status ENUM('uploading','verifying','uploaded','failed','canceled','expired') NOT NULL DEFAULT 'uploading',
    parse_status ENUM('pending','queued','processing','ready','partial','needs_ocr','failed','unsupported') NOT NULL DEFAULT 'pending',
    result_version INT UNSIGNED NOT NULL DEFAULT 0,
    warnings JSON NOT NULL,
    coverage JSON NOT NULL,
    deleted_at BIGINT,
    UNIQUE KEY uq_attachment_owner (id,user_id),
    INDEX ix_attachment_usage (user_id,upload_status,deleted_at),
    FOREIGN KEY (user_id) REFERENCES users(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE attachment_uploads (
    id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    attachment_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,
    user_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    client_upload_id VARCHAR(128) NOT NULL,
    declared_media_type VARCHAR(128),
    chunk_size BIGINT UNSIGNED NOT NULL,
    chunk_count INT UNSIGNED NOT NULL,
    expires_at BIGINT NOT NULL,
    reserved_bytes BIGINT UNSIGNED NOT NULL,
    state ENUM('uploading','verifying','uploaded','failed','canceled','expired') NOT NULL DEFAULT 'uploading',
    version INT UNSIGNED NOT NULL DEFAULT 1,
    UNIQUE KEY uq_upload_request (user_id,client_upload_id),
    INDEX ix_upload_active (state,expires_at,user_id),
    FOREIGN KEY (attachment_id,user_id) REFERENCES attachments(id,user_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE attachment_chunks (
    id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    upload_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    ordinal INT UNSIGNED NOT NULL,
    size_bytes BIGINT UNSIGNED NOT NULL,
    sha256 CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    storage_key VARCHAR(255) NOT NULL UNIQUE,
    UNIQUE KEY uq_chunk_position (upload_id,ordinal),
    FOREIGN KEY (upload_id) REFERENCES attachment_uploads(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE attachment_jobs (
    id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    attachment_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    kind ENUM('finalize','parse') NOT NULL,
    generation INT UNSIGNED NOT NULL,
    status ENUM('queued','running','succeeded','failed','canceled') NOT NULL DEFAULT 'queued',
    attempt INT UNSIGNED NOT NULL DEFAULT 0,
    lease_owner VARCHAR(128),
    lease_token VARCHAR(128),
    lease_until BIGINT,
    heartbeat BIGINT,
    error TEXT,
    UNIQUE KEY uq_job_generation (attachment_id,kind,generation),
    INDEX ix_job_lease (status,lease_until),
    FOREIGN KEY (attachment_id) REFERENCES attachments(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE attachment_segments (
    id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    attachment_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    result_version INT UNSIGNED NOT NULL,
    ordinal INT UNSIGNED NOT NULL,
    page INT,
    section TEXT,
    text MEDIUMTEXT NOT NULL,
    token_estimate INT UNSIGNED NOT NULL,
    warnings JSON NOT NULL,
    UNIQUE KEY uq_segment_position (attachment_id,result_version,ordinal),
    FOREIGN KEY (attachment_id) REFERENCES attachments(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE chat_message_attachments (
    id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    message_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    attachment_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    result_version INT UNSIGNED NOT NULL,
    ordinal INT UNSIGNED NOT NULL,
    snapshot JSON NOT NULL,
    UNIQUE KEY uq_message_attachment (message_id,attachment_id),
    UNIQUE KEY uq_message_position (message_id,ordinal),
    FOREIGN KEY (message_id) REFERENCES chat_messages(id) ON DELETE CASCADE,
    FOREIGN KEY (attachment_id) REFERENCES attachments(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE attachment_chat_requests (
    id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    user_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    client_request_id VARCHAR(128) NOT NULL,
    request_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    message_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,
    generation_status VARCHAR(32) NOT NULL,
    context_usage JSON NOT NULL,
    UNIQUE KEY uq_attachment_request (user_id,client_request_id),
    FOREIGN KEY (user_id) REFERENCES users(id),
    FOREIGN KEY (message_id) REFERENCES chat_messages(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;
