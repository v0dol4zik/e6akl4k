package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSessionReclamationRequiresOwnership(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"20261213", "aaaaaaaaaaaaaaaa", sessionPrefix + "other"} {
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		db := filepath.Join(dir, "musicbot.db")
		if err := os.WriteFile(db, []byte("unrelated"), 0600); err != nil {
			t.Fatal(err)
		}
		clearAbandonedSessions(root)
		if _, err := os.Stat(db); err != nil {
			t.Fatal(err)
		}
	}
	owned, err := createSessionRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owned.Close()
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(owned.Name(), alias); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{owned.Name(), alias} {
		if checkPersistentPath(filepath.Join(path, "missing", "db")) == nil {
			t.Fatal("database inside temporary root accepted")
		}
	}
	if err := checkPersistentPath(filepath.Join(root, "musicbot.db")); err != nil {
		t.Fatal(err)
	}
}
func TestStoreUsesLiteralFilename(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"test?1.db", "test#1.db", "100% space+ёж.db", "literal%3f.db"} {
		path := filepath.Join(dir, name)
		s, err := openStore(path)
		if err != nil {
			t.Fatal(name, err)
		}
		s.Close()
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 || info.Size() == 0 {
			t.Fatalf("wrong path or permissions: %s %v %v", name, info, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "test")); !os.IsNotExist(err) {
		t.Fatal("truncated path created")
	}
}
