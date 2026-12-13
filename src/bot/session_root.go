package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const sessionPrefix = ".musicbot-sessions-"
const ownerMarker = ".owner"
const ownerSignature = "musicbot temporary downloads v1\n"

// The runtime keeps the directory lock for the entire lifetime of its workers.
// A second bot using the same volume must never reclaim a live session.
func lockSessionRoot(dir string) (*os.File, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func createSessionRoot(root string) (*os.File, error) {
	name, err := os.MkdirTemp(root, sessionPrefix)
	if err != nil {
		return nil, err
	}
	f, err := lockSessionRoot(name)
	if err != nil {
		_ = os.Remove(name)
		return nil, err
	}
	if err = os.WriteFile(filepath.Join(name, ownerMarker), []byte(ownerSignature), 0600); err != nil {
		f.Close()
		_ = os.RemoveAll(name)
		return nil, err
	}
	return f, nil
}

func clearAbandonedSessions(root string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		log.Printf("Не удалось проверить старые сессии: %v", err)
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), sessionPrefix) {
			continue
		}
		name := filepath.Join(root, entry.Name())
		lock, err := lockSessionRoot(name)
		if err != nil {
			continue
		}
		marker := filepath.Join(name, ownerMarker)
		if info, err := os.Lstat(marker); err == nil && info.Mode().IsRegular() && info.Size() == int64(len(ownerSignature)) {
			if value, err := os.ReadFile(marker); err == nil && string(value) == ownerSignature {
				if err := os.RemoveAll(name); err != nil {
					log.Printf("Не удалось удалить старую сессию: %v", err)
				}
			}
		}
		lock.Close()
	}
}

// Resolve the existing ancestors too: DATABASE_PATH may point to a not-yet-created file.
func checkPersistentPath(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	for {
		if strings.HasPrefix(filepath.Base(abs), sessionPrefix) {
			return fmt.Errorf("DATABASE_PATH overlaps reserved temporary directory %s", abs)
		}
		if _, err := os.Lstat(abs); err == nil {
			resolved, err := filepath.EvalSymlinks(abs)
			if err != nil {
				return err
			}
			if resolved != abs {
				abs = resolved
				continue
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		if filepath.Dir(abs) == abs {
			return nil
		}
		abs = filepath.Dir(abs)
	}
}
