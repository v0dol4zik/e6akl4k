package main

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func migrationFixture(t *testing.T, path, setup string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(setup); err != nil {
		t.Fatal(err)
	}
}

func checkMigrationValue(t *testing.T, db *sql.DB, query string, want any) {
	t.Helper()
	var got string
	if err := db.QueryRow(query).Scan(&got); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	if got != fmt.Sprint(want) {
		t.Fatalf("%s: got %q; want %v", query, got, want)
	}
}

func TestSchemaNewAndRepeatedOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new.db")
	s, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	checkMigrationValue(t, s.db, "PRAGMA user_version", len(schemaMigrations))
	checkMigrationValue(t, s.db, `SELECT count(*) FROM sqlite_schema WHERE type='index' AND name='telegram_users_updated_at'`, 1)
	// An already migrated database must not execute DDL even in a fresh process.
	var schemaCookie int
	if err := s.db.QueryRow("PRAGMA schema_version").Scan(&schemaCookie); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	checkMigrationValue(t, s.db, "PRAGMA schema_version", schemaCookie)
	checkMigrationValue(t, s.db, "PRAGMA user_version", len(schemaMigrations))
	checkMigrationValue(t, s.db, "PRAGMA integrity_check", "ok")
}

const legacyPartialSchema = `
CREATE TABLE users(user_id INTEGER PRIMARY KEY,language TEXT NOT NULL,updated_at INTEGER NOT NULL, default_format TEXT NOT NULL DEFAULT '',lastfm_user TEXT NOT NULL DEFAULT '');
INSERT INTO users VALUES (100,'ru',42,'flac','listener');
CREATE TABLE telegram_updates(update_id INTEGER PRIMARY KEY,payload BLOB NOT NULL,status TEXT NOT NULL,priority INTEGER NOT NULL DEFAULT 0,created_at INTEGER NOT NULL,updated_at INTEGER NOT NULL);
INSERT INTO telegram_updates VALUES (17,x'7b7d','pending',1,1,1);
CREATE TABLE audio_cache(cache_key TEXT PRIMARY KEY,file_id TEXT NOT NULL,title TEXT NOT NULL,artist TEXT NOT NULL,duration TEXT NOT NULL,format TEXT NOT NULL,quality TEXT NOT NULL,size INTEGER NOT NULL,updated_at INTEGER NOT NULL,media_type TEXT NOT NULL DEFAULT 'audio');
INSERT INTO audio_cache VALUES ('youtube:abc','existing','Song','Artist','2:00','mp3','320',42,1,'audio');`

func TestSchemaInterruptedImportRollsBackAndRetries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "partial.db")
	// The conflicting object is first touched in v2, after v1 installed columns and set user_version.
	migrationFixture(t, path, legacyPartialSchema+`CREATE TABLE telegram_users_updated_at(value INTEGER);`)
	s, err := openStore(path)
	if err == nil {
		s.Close()
		t.Fatal("expected second migration to fail")
	}
	if !strings.Contains(err.Error(), "версии 2") {
		t.Fatalf("wrong failing step: %v", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	checkMigrationValue(t, db, "PRAGMA user_version", 0)
	checkMigrationValue(t, db, `SELECT count(*) FROM pragma_table_info('users') WHERE name='default_quality'`, 0)
	checkMigrationValue(t, db, `SELECT count(*) FROM sqlite_schema WHERE name='delivery_receipts'`, 0)
	checkMigrationValue(t, db, `SELECT lastfm_user FROM users WHERE user_id=100`, "listener")
	if _, err := db.Exec(`DROP TABLE telegram_users_updated_at`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	checkMigrationValue(t, s.db, "PRAGMA user_version", len(schemaMigrations))
	checkMigrationValue(t, s.db, `SELECT language || ':' || default_format || ':' || default_quality || ':' || lastfm_user || ':' || notifications_off FROM users WHERE user_id=100`, "ru:flac::listener:0")
	checkMigrationValue(t, s.db, `SELECT status || ':' || priority || ':' || dispatched || ':' || hex(payload) FROM telegram_updates WHERE update_id=17`, "pending:1:0:7B7D")
	checkMigrationValue(t, s.db, `SELECT file_id || ':' || media_type || ':' || source FROM audio_cache WHERE cache_key='youtube:abc'`, "existing:audio:")
	checkMigrationValue(t, s.db, `SELECT count(*) FROM audio_fingerprints WHERE cache_key='youtube:abc'`, 1)
	checkMigrationValue(t, s.db, "PRAGMA integrity_check", "ok")
}

func TestSchemaContinueFromV1(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v1.db")
	s, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.db.Exec(`DROP INDEX telegram_users_updated_at; PRAGMA user_version=1;
 CREATE TRIGGER detect_bootstrap BEFORE INSERT ON metadata WHEN NEW.name='started_at' BEGIN SELECT RAISE(ABORT,'v1 replayed'); END;`); err != nil {
		t.Fatal(err)
	}
	if err := s.migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkMigrationValue(t, s.db, "PRAGMA user_version", len(schemaMigrations))
	checkMigrationValue(t, s.db, `SELECT count(*) FROM sqlite_schema WHERE type='index' AND name='telegram_users_updated_at'`, 1)
}

func TestSchemaRejectsFutureVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "future.db")
	migrationFixture(t, path, `PRAGMA user_version=9999; CREATE TABLE future(id INTEGER); INSERT INTO future VALUES(23)`)
	if s, err := openStore(path); err == nil {
		s.Close()
		t.Fatal("unsupported version was accepted")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	checkMigrationValue(t, db, "PRAGMA user_version", 9999)
	checkMigrationValue(t, db, `SELECT id FROM future`, 23)
	checkMigrationValue(t, db, `SELECT count(*) FROM sqlite_schema WHERE name='users'`, 0)
}

func TestSchemaRepairFailureRestoresRowsAndMarkers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "repair.db")
	migrationFixture(t, path, legacyPartialSchema+`
INSERT INTO audio_cache VALUES ('vk_music:old','legacy-file','VK','Artist','1:00','mp3','128',42,1,'audio');
CREATE TABLE metadata(name TEXT PRIMARY KEY,value TEXT NOT NULL);
CREATE TRIGGER stop_repair BEFORE INSERT ON metadata WHEN NEW.name='audio_fingerprint_repair_v1'
BEGIN SELECT RAISE(ABORT,'repair interrupted'); END;`)
	if s, err := openStore(path); err == nil {
		s.Close()
		t.Fatal("repair failure ignored")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	checkMigrationValue(t, db, "PRAGMA user_version", 0)
	checkMigrationValue(t, db, `SELECT count(*) FROM metadata`, 0)
	checkMigrationValue(t, db, `SELECT file_id FROM audio_cache WHERE cache_key='vk_music:old'`, "legacy-file")
	checkMigrationValue(t, db, `SELECT count(*) FROM audio_cache`, 2)
}

func TestSchemaTraceUpgradeFromV2(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	s, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Recreate the metrics table as it was before trace support.
	_, err = s.db.Exec(`DROP TABLE media_stage_samples;
 CREATE TABLE media_stage_samples(id INTEGER PRIMARY KEY,stage TEXT NOT NULL,source TEXT NOT NULL,elapsed_ms INTEGER NOT NULL,size_bytes INTEGER NOT NULL,ok INTEGER NOT NULL,mode TEXT NOT NULL,format TEXT NOT NULL,quality TEXT NOT NULL,created_at INTEGER NOT NULL);
 INSERT INTO media_stage_samples VALUES(1,'source_probe','youtube',1100,0,1,'single','mp3','best',123);
 PRAGMA user_version=2;`)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkMigrationValue(t, s.db, "SELECT elapsed_ms FROM media_stage_samples WHERE trace_id='' AND entry_point='' AND cache_hit IS NULL", 1100)
	checkMigrationValue(t, s.db, "PRAGMA integrity_check", "ok")
}
