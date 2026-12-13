package main

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"
)

// createZIP stores the results' files in a new archive at path. With consume, each file is
// removed once it is in the archive to limit the overlap of audio and ZIP output.
func createZIP(path string, results []downloadResult, consume bool) error {
	return createZIPContext(context.Background(), path, results, consume)
}

func createZIPContext(ctx context.Context, path string, results []downloadResult, consume bool) (returnErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err := file.Close(); returnErr == nil && err != nil {
			returnErr = err
		}
	}()
	writer := zip.NewWriter(file)
	defer func() {
		if returnErr == nil {
			if returnErr = startDiskWrite(ctx); returnErr == nil {
				returnErr = writer.Close()
			}
		}
	}()

	used := make(map[string]bool)
	remaining := make(map[string]int)
	for _, result := range results {
		remaining[result.FilePath]++
	}
	for i, result := range results {
		if err := startDiskWrite(ctx); err != nil {
			return err
		}
		name := downloadFileName(result)
		baseName := name
		for duplicate := 1; used[name]; duplicate++ {
			name = fmt.Sprintf("%02d-%02d - %s", i+1, duplicate, baseName)
		}
		used[name] = true
		header := &zip.FileHeader{Name: name, Method: zip.Store}
		entry, err := writer.CreateHeader(header)
		if err != nil {
			return err
		}
		source, err := os.Open(result.FilePath)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(entry, archiveReader{ctx: ctx, Reader: source})
		closeErr := source.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		remaining[result.FilePath]--
		if consume && remaining[result.FilePath] == 0 {
			// Check the peak before unlinking the input can hide it.
			if err := diskCheckpoint(ctx, false); err != nil {
				return err
			}
			_ = os.Remove(result.FilePath)
		}
	}
	return nil
}

func sanitizeArchiveName(name string) string {
	name = unsafeName.ReplaceAllString(name, "_")
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '_'
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	if name == "" {
		return "track"
	}
	return shortenRunes(name, 180)
}

type archiveReader struct {
	ctx context.Context
	io.Reader
}

func (r archiveReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}
