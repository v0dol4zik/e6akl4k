package main

import (
	"context"
	"database/sql"
	"fmt"
)

// Append new steps only: the index plus one is the on-disk PRAGMA user_version.
// Zero means an empty database or a pre-versioning installation.
var schemaMigrations = [...]func(context.Context, *sql.Tx) error{
	migrateLegacySchema, // v1
	indexUsernameExpiry, // v2
	addMediaTrace,       // v3
}

func (s *store) migrate(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version < 0 || version > len(schemaMigrations) {
		return fmt.Errorf("неподдерживаемая версия схемы SQLite: %d (поддерживается 0..%d)", version, len(schemaMigrations))
	}
	for version < len(schemaMigrations) {
		if err := schemaMigrations[version](ctx, tx); err != nil {
			return fmt.Errorf("миграция SQLite до версии %d: %w", version+1, err)
		}
		version++
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", version)); err != nil {
			return err
		}
	}
	// These one-time data repairs predate schema versions. Keep their markers
	// independent so a completed repair is never repeated on a legacy database.
	if err := invalidateLegacyVKBitrateCache(ctx, tx); err != nil {
		return err
	}
	if err := rebuildAudioFingerprints(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func migrateLegacySchema(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS users (
  user_id INTEGER PRIMARY KEY,
  language TEXT NOT NULL,
  language_auto INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS telegram_users (
  user_id INTEGER PRIMARY KEY,
  username TEXT NOT NULL DEFAULT '',
  updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS user_notices (
  user_id INTEGER NOT NULL,
  notice TEXT NOT NULL,
  dismissed INTEGER NOT NULL DEFAULT 0,
  last_shown_at INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (user_id, notice)
);
CREATE TABLE IF NOT EXISTS audio_cache (
  cache_key TEXT PRIMARY KEY,
  file_id TEXT NOT NULL,
  title TEXT NOT NULL DEFAULT '',
  artist TEXT NOT NULL DEFAULT '',
  duration TEXT NOT NULL DEFAULT '',
  format TEXT NOT NULL DEFAULT '',
  quality TEXT NOT NULL DEFAULT '',
  size INTEGER NOT NULL DEFAULT 0,
  media_type TEXT NOT NULL DEFAULT 'audio',
  source TEXT NOT NULL DEFAULT '',
  updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS counters (
  name TEXT PRIMARY KEY,
  value INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS metadata (
  name TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS download_history (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  user_id INTEGER NOT NULL,
  source TEXT NOT NULL,
  format TEXT NOT NULL,
  status TEXT NOT NULL,
  elapsed_ms INTEGER NOT NULL,
  error TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS telegram_updates (
  update_id INTEGER PRIMARY KEY,
  payload BLOB NOT NULL,
  status TEXT NOT NULL DEFAULT 'pending',
  priority INTEGER NOT NULL DEFAULT 0,
  dispatched INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS delivery_receipts (
 update_id INTEGER PRIMARY KEY REFERENCES telegram_updates(update_id) ON DELETE CASCADE,
 receipt BLOB NOT NULL
);
CREATE TRIGGER IF NOT EXISTS clear_finished_receipts AFTER UPDATE OF status ON telegram_updates
WHEN NEW.status='done' BEGIN DELETE FROM delivery_receipts WHERE update_id=NEW.update_id; END;
CREATE TABLE IF NOT EXISTS admins (
  user_id INTEGER PRIMARY KEY,
  added_by INTEGER NOT NULL,
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS admin_audit (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  actor_id INTEGER NOT NULL,
  action TEXT NOT NULL,
  target_id INTEGER NOT NULL DEFAULT 0,
  details TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS media_stage_samples (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  stage TEXT NOT NULL,
  source TEXT NOT NULL,
  elapsed_ms INTEGER NOT NULL,
  size_bytes INTEGER NOT NULL DEFAULT 0,
  ok INTEGER NOT NULL,
  mode TEXT NOT NULL DEFAULT '',
  format TEXT NOT NULL DEFAULT '',
  quality TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS error_reports (
  id TEXT PRIMARY KEY,
  stage TEXT NOT NULL,
  class TEXT NOT NULL,
  fingerprint TEXT NOT NULL,
  chat_id INTEGER NOT NULL DEFAULT 0,
  user_id INTEGER NOT NULL DEFAULT 0,
  url TEXT NOT NULL DEFAULT '',
  query TEXT NOT NULL DEFAULT '',
  format TEXT NOT NULL DEFAULT '',
  error TEXT NOT NULL DEFAULT '',
  version TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  resolved_at INTEGER NOT NULL DEFAULT 0,
  resolved_by INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS error_reports_created_at ON error_reports(created_at);
CREATE INDEX IF NOT EXISTS telegram_updates_status_id ON telegram_updates(status, update_id);
CREATE INDEX IF NOT EXISTS download_history_created_at ON download_history(created_at);
CREATE INDEX IF NOT EXISTS admin_audit_created_at ON admin_audit(created_at);
CREATE INDEX IF NOT EXISTS media_stage_samples_created_at ON media_stage_samples(created_at);
CREATE INDEX IF NOT EXISTS media_stage_samples_stage_source ON media_stage_samples(stage,source,created_at);
CREATE INDEX IF NOT EXISTS telegram_users_username ON telegram_users(username);
INSERT OR IGNORE INTO metadata(name, value) VALUES ('started_at', CAST(unixepoch() AS TEXT));
CREATE TABLE IF NOT EXISTS audio_fingerprints (
  fingerprint TEXT NOT NULL,
  cache_key TEXT NOT NULL,
  duration_seconds INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL,
  PRIMARY KEY(fingerprint, cache_key)
);
CREATE INDEX IF NOT EXISTS audio_fingerprints_cache ON audio_fingerprints(cache_key);
CREATE TRIGGER IF NOT EXISTS audio_cache_drop_aliases AFTER DELETE ON audio_cache
BEGIN DELETE FROM audio_fingerprints WHERE cache_key=old.cache_key; END;
CREATE INDEX IF NOT EXISTS audio_fingerprints_fingerprint ON audio_fingerprints(fingerprint);
CREATE INDEX IF NOT EXISTS audio_cache_updated_at ON audio_cache(updated_at);
`)
	if err != nil {
		return err
	}
	// Earlier releases added columns one statement at a time. A legacy DB can
	// have any subset of them. Only compile-time constants enter ALTER TABLE.
	for _, column := range []struct{ table, name, definition string }{
		{"telegram_updates", "priority", "INTEGER NOT NULL DEFAULT 0"},
		{"telegram_updates", "dispatched", "INTEGER NOT NULL DEFAULT 0"},
		{"audio_cache", "media_type", "TEXT NOT NULL DEFAULT 'audio'"},
		{"audio_cache", "source", "TEXT NOT NULL DEFAULT ''"},
		{"users", "language_auto", "INTEGER NOT NULL DEFAULT 0"},
		{"users", "default_format", "TEXT NOT NULL DEFAULT ''"},
		{"users", "default_quality", "TEXT NOT NULL DEFAULT ''"},
		{"download_history", "cache_key", "TEXT NOT NULL DEFAULT ''"},
		{"download_history", "title", "TEXT NOT NULL DEFAULT ''"},
		{"download_history", "artist", "TEXT NOT NULL DEFAULT ''"},
		{"users", "lastfm_user", "TEXT NOT NULL DEFAULT ''"},
		{"users", "notifications_off", "INTEGER NOT NULL DEFAULT 0"},
	} {
		var present bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name=? COLLATE NOCASE)`, column.table, column.name).Scan(&present); err != nil {
			return err
		}
		if !present {
			query := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", column.table, column.name, column.definition)
			if _, err := tx.ExecContext(ctx, query); err != nil {
				return fmt.Errorf("%s.%s: %w", column.table, column.name, err)
			}
		}
	}
	_, err = tx.ExecContext(ctx, `
CREATE INDEX IF NOT EXISTS download_history_user_id ON download_history(user_id,id);
CREATE INDEX IF NOT EXISTS telegram_updates_dispatch ON telegram_updates(status,priority,dispatched,update_id);`)
	return err
}

// The previous binary can keep writing rows using defaults. Deploy this
// schema step before enabling traced writes so the rollback image knows v3.
func addMediaTrace(ctx context.Context, tx *sql.Tx) error {
	for _, c := range []struct{ table, name, decl string }{
		{"telegram_updates", "received_at_ms", "INTEGER NOT NULL DEFAULT 0"},
		{"media_stage_samples", "trace_id", "TEXT NOT NULL DEFAULT ''"},
		{"media_stage_samples", "entry_point", "TEXT NOT NULL DEFAULT ''"},
		{"media_stage_samples", "cache_hit", "INTEGER"},
		{"media_stage_samples", "track_count", "INTEGER NOT NULL DEFAULT 0"},
		{"media_stage_samples", "duration_group", "TEXT NOT NULL DEFAULT ''"},
	} {
		var present bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name=? COLLATE NOCASE)`, c.table, c.name).Scan(&present); err != nil {
			return err
		}
		if !present {
			if _, err := tx.ExecContext(ctx, "ALTER TABLE "+c.table+" ADD COLUMN "+c.name+" "+c.decl); err != nil {
				return err
			}
		}
	}
	_, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS media_stage_trace ON media_stage_samples(trace_id,id) WHERE trace_id<>''`)
	return err
}

func indexUsernameExpiry(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS telegram_users_updated_at ON telegram_users(updated_at)`)
	return err
}

func invalidateLegacyVKBitrateCache(ctx context.Context, tx *sql.Tx) error {
	const marker = "vk_fixed_mp3_cache_v1"
	result, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO metadata(name,value) VALUES (?, '1')`, marker)
	if err != nil {
		return err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if inserted > 0 {
		// These cached files may contain the original source bitrate rather than the label.
		if _, err := tx.ExecContext(ctx, `DELETE FROM audio_cache WHERE format='mp3' AND quality IN ('128','320')
AND (source IN ('vk.ru','www.vk.ru','m.vk.ru','music.vk.ru','vk.com','www.vk.com','m.vk.com','music.vk.com')
OR cache_key GLOB 'vk_music:*')`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM audio_fingerprints WHERE cache_key NOT IN (SELECT cache_key FROM audio_cache)`); err != nil {
			return err
		}
	}
	return nil
}

// A pre-upgrade key may have several obsolete aliases. Rebuild only the derived
// index once; never rewrite or expire a cached Telegram file during repair.
func rebuildAudioFingerprints(ctx context.Context, tx *sql.Tx) error {
	res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO metadata(name,value) VALUES ('audio_fingerprint_repair_v1','1')`)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM audio_fingerprints`); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT cache_key,artist,title,duration,updated_at FROM audio_cache`)
	if err != nil {
		return err
	}
	defer rows.Close()
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO audio_fingerprints(fingerprint,cache_key,duration_seconds,updated_at) VALUES(?,?,?,?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for rows.Next() {
		var key, artist, title, duration string
		var updated int64
		if err := rows.Scan(&key, &artist, &title, &duration, &updated); err != nil {
			return err
		}
		if fp := trackFingerprint(artist, title); fp != "" {
			if _, err := stmt.ExecContext(ctx, fp, key, parseDurationSeconds(duration), updated); err != nil {
				return err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return nil
}
