package main

import (
	"bytes"
	"context"
	"errors"
	"image"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const maxVKCoverBytes = 768 << 10

var vkCoverCache = struct {
	sync.Mutex
	entries map[string]vkCoverEntry
}{entries: make(map[string]vkCoverEntry)}

type vkCoverEntry struct {
	data []byte
	at   time.Time
}

func allowedVKCoverURL(u *url.URL) bool {
	if u == nil || u.Scheme != "https" || u.User != nil || u.Port() != "" {
		return false
	}
	for _, host := range []string{"userapi.com", "vkuserphoto.ru", "vkuserphoto.net"} {
		if hostWithin(strings.ToLower(u.Hostname()), host) {
			return true
		}
	}
	return false
}

var vkCoverClient = &http.Client{Timeout: 2 * time.Second, Transport: resolverTransport,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 2 || !allowedVKCoverURL(req.URL) {
			return errors.New("invalid VK cover redirect")
		}
		return nil
	},
}

func fetchVKCoverAsync(ctx context.Context, rawURL string) <-chan []byte {
	u, err := url.Parse(rawURL)
	if err != nil || !allowedVKCoverURL(u) || len(rawURL) > 4096 {
		return nil
	}
	result := make(chan []byte, 1)
	go func() {
		defer close(result)
		vkCoverCache.Lock()
		cached := vkCoverCache.entries[rawURL]
		vkCoverCache.Unlock()
		if len(cached.data) > 0 && time.Since(cached.at) < 15*time.Minute {
			result <- cached.data
			return
		}
		started := time.Now()
		ok := false
		defer func() { logMediaStageContext(ctx, "vk_cover_fetch", "vk.ru", started, 0, ok) }()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return
		}
		resp, err := vkCoverClient.Do(req)
		if err != nil {
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxVKCoverBytes+1))
		if err != nil || len(data) > maxVKCoverBytes {
			return
		}
		info, format, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil || (format != "jpeg" && format != "png") || info.Width < 1 || info.Height < 1 || info.Width > 1600 || info.Height > 1600 {
			return
		}
		ok = true
		vkCoverCache.Lock()
		if len(vkCoverCache.entries) >= 24 {
			var oldest string
			for k, v := range vkCoverCache.entries {
				if oldest == "" || v.at.Before(vkCoverCache.entries[oldest].at) {
					oldest = k
				}
			}
			delete(vkCoverCache.entries, oldest)
		}
		vkCoverCache.entries[rawURL] = vkCoverEntry{data, time.Now()}
		vkCoverCache.Unlock()
		result <- data
	}()
	return result
}

// Attachment copies the audio stream; network and tag failures leave the original intact.
func (d *downloader) attachReadyVKCover(ctx context.Context, path string, result <-chan []byte) {
	if !strings.EqualFold(filepath.Ext(path), ".mp3") || d.ffmpegBin == "" {
		return
	}
	var data []byte
	select {
	case data = <-result:
	default:
		return
	}
	if len(data) == 0 {
		return
	}
	// Artwork is optional. Its rewrite must not cancel the verified audio's writer.
	root := filepath.Dir(path)
	if scope := diskScopeFrom(ctx); scope.dir != "" {
		root = filepath.Dir(scope.dir)
	}
	session, err := randomID()
	if err != nil {
		return
	}
	dir := filepath.Join(root, session)
	if ctx.Err() != nil || os.Mkdir(dir, 0700) != nil {
		return
	}
	work, finish, err := monitorDiskWrite(ctx, dir, regularFileSize(path)+int64(len(data))+4096)
	defer func() {
		_ = os.RemoveAll(dir)
		if finish != nil {
			_ = finish()
		}
	}()
	if err != nil {
		return
	}
	cover, out := filepath.Join(dir, "cover.img"), filepath.Join(dir, "audio.mp3")
	if err = os.WriteFile(cover, data, 0600); err != nil {
		return
	}
	started := time.Now()
	coverCtx, cancel := context.WithTimeout(work, 1500*time.Millisecond)
	defer cancel()
	cmd := mediaCommand(coverCtx, d.ffmpegBin, "-nostdin", "-loglevel", "error", "-i", path, "-i", cover, "-map", "0:a:0", "-map", "1:v:0", "-map_metadata", "0", "-c", "copy", "-disposition:v:0", "attached_pic", "-id3v2_version", "3", out)
	ok := false
	defer func() { logMediaStageContext(ctx, "vk_cover_attach", "vk.ru", started, 0, ok) }()
	stderr := &limitedBuffer{limit: 16 << 10}
	cmd.Stderr = stderr
	err = runMediaCommand(coverCtx, cmd)
	if errors.Is(err, errGroupUnresolved) || diskCommandError(work, err, stderr.String()) != nil || err != nil {
		return
	}
	info, err := os.Stat(out)
	if err != nil || info.Size() == 0 || (d.maxFileSize > 0 && info.Size() > d.maxFileSize) {
		return
	}
	resumeDiskWrite(ctx)
	ok = os.Rename(out, path) == nil
}
