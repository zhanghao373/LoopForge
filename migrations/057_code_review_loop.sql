-- Manual MySQL migration: interactive PR-style code review & modification loop
-- tables plus consolidated SOP blueprint upgrade to single interactive code-review node.
SET NAMES utf8mb4;

CREATE TABLE IF NOT EXISTS code_review_sessions (
  id VARCHAR(96) NOT NULL,
  run_id VARCHAR(64) NOT NULL,
  node_id VARCHAR(64) NOT NULL,
  attempt INT NOT NULL DEFAULT 1,
  phase VARCHAR(32) NOT NULL DEFAULT 'deliberating',
  payload JSON NOT NULL,
  created_at DATETIME(3) NULL,
  updated_at DATETIME(3) NULL,
  PRIMARY KEY (id),
  KEY idx_code_review_sessions_run_node (run_id, node_id, attempt)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS code_review_rounds (
  id VARCHAR(96) NOT NULL,
  session_id VARCHAR(96) NOT NULL,
  run_id VARCHAR(64) NOT NULL,
  node_id VARCHAR(64) NOT NULL,
  number INT NOT NULL,
  status VARCHAR(32) NOT NULL,
  payload JSON NOT NULL,
  started_at DATETIME(3) NULL,
  finished_at DATETIME(3) NULL,
  PRIMARY KEY (id),
  KEY idx_code_review_rounds_session (session_id, number),
  KEY idx_code_review_rounds_run (run_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS code_review_threads (
  id VARCHAR(96) NOT NULL,
  session_id VARCHAR(96) NOT NULL,
  run_id VARCHAR(64) NOT NULL,
  node_id VARCHAR(64) NOT NULL,
  status VARCHAR(32) NOT NULL,
  payload JSON NOT NULL,
  created_at DATETIME(3) NULL,
  updated_at DATETIME(3) NULL,
  PRIMARY KEY (id),
  KEY idx_code_review_threads_session (session_id),
  KEY idx_code_review_threads_run (run_id),
  KEY idx_code_review_threads_status (status)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS code_review_comments (
  id VARCHAR(96) NOT NULL,
  thread_id VARCHAR(96) NOT NULL,
  session_id VARCHAR(96) NOT NULL,
  payload JSON NOT NULL,
  created_at DATETIME(3) NULL,
  PRIMARY KEY (id),
  KEY idx_code_review_comments_thread (thread_id, created_at),
  KEY idx_code_review_comments_session (session_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
