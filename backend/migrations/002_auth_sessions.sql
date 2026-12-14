CREATE TABLE auth_sessions (
    id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
    user_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    refresh_hash BINARY(32) NOT NULL,
    expires_at BIGINT NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    CONSTRAINT fk_auth_user FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE,
    INDEX ix_auth_user_expiry (user_id, expires_at),
    INDEX ix_auth_expiry (expires_at)
) ENGINE=InnoDB;
