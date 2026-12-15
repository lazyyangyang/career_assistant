CREATE TABLE interview_snapshots (
 id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
 user_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 session_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,
 client_request_id VARCHAR(128) NOT NULL,
 request_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 payload JSON NOT NULL,
 created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
 UNIQUE KEY uq_preparation_request (user_id,client_request_id),
 FOREIGN KEY (session_id) REFERENCES chat_sessions(id) ON DELETE CASCADE,
 FOREIGN KEY (user_id) REFERENCES users(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE interview_materials (
 snapshot_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 attachment_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 result_version INT UNSIGNED NOT NULL,
 PRIMARY KEY (snapshot_id,attachment_id),
 FOREIGN KEY (snapshot_id) REFERENCES interview_snapshots(id) ON DELETE CASCADE,
 FOREIGN KEY (attachment_id) REFERENCES attachments(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
