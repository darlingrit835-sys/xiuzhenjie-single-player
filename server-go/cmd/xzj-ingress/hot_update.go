package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const hotUpdateAndroidPath = "/_xzj/hot/android/"
const fullHotUpdateAndroidPath = hotUpdateAndroidPath + "full/"

// ReleaseRuntime downloads one object at a time in ranges of at most 8 MiB.
const hotUpdateChunkBytes = 8 << 20

type hotUpdateChannel struct {
	dir        string
	slots      chan struct{}
	chunkSlots chan struct{}
	chunkQueue chan struct{}
	full       bool
}

func newHotUpdateChannel(dir string) (*hotUpdateChannel, error) {
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("hot-update-dir must be an absolute path")
	}
	state, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("open hot-update-dir: %w", err)
	}
	if !state.IsDir() {
		return nil, fmt.Errorf("hot-update-dir must be a directory")
	}
	return &hotUpdateChannel{dir: dir, slots: make(chan struct{}, 8)}, nil
}

func newFullHotUpdateChannel(dir string) (*hotUpdateChannel, error) {
	channel, err := newHotUpdateChannel(dir)
	if err != nil {
		return nil, err
	}
	channel.full = true
	channel.slots = make(chan struct{}, 2)
	channel.chunkSlots = make(chan struct{}, 8)
	channel.chunkQueue = make(chan struct{}, 16)
	return channel, nil
}

func (s *hotUpdateChannel) serve(w http.ResponseWriter, r *http.Request) bool {
	base := hotUpdateAndroidPath
	if s.full {
		base = fullHotUpdateAndroidPath
	}
	path, found := strings.CutPrefix(r.URL.Path, base)
	if !found {
		return false
	}
	root := s.dir
	if channelPath, named := strings.CutPrefix(path, "channels/"); s.full && named {
		channel, resource, ok := strings.Cut(channelPath, "/")
		if !ok || !validChannelName(channel) {
			return false
		}
		root = filepath.Join(root, "channels", channel)
		path = resource
	}
	var name, contentType string
	var maxSize int64
	var payload, chunk bool
	switch path {
	case "manifest.json":
		name, contentType, maxSize = "manifest.json", "application/json; charset=utf-8", 16<<10
		if s.full {
			maxSize = 320 << 10
		}
	case "manifest.sig":
		name, contentType, maxSize = "manifest.sig", "application/octet-stream", 1<<10
	case "XZJ.HotUpdate.dll.bytes":
		if s.full {
			return false
		}
		name, contentType, maxSize = "XZJ.HotUpdate.dll.bytes", "application/octet-stream", 8<<20
	default:
		if !s.full {
			return false
		}
		if digest, found := strings.CutPrefix(path, "objects/"); found && validReleaseDigest(digest) {
			name, contentType = filepath.Join("objects", digest), "application/octet-stream"
			chunk = isHotUpdateChunk(r)
		} else {
			directory, found := strings.CutPrefix(path, "releases/")
			digest, file, ok := strings.Cut(directory, "/")
			if !found || !ok || file != "client-release.zip" || !validReleaseDigest(digest) {
				return false
			}
			name, contentType = filepath.Join("releases", digest, file), "application/zip"
		}
		maxSize, payload = 1<<30, true
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return true
	}
	if r.Method == http.MethodGet && (!s.full || payload) {
		slots := s.slots
		var queue chan struct{}
		if payload {
			timeout := 6 * time.Minute
			if chunk {
				slots, queue = s.chunkSlots, s.chunkQueue
				timeout = 120 * time.Second // Includes queue time, matching the client request deadline.
			}
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(timeout))
		}
		if !takeDownloadSlot(r.Context(), slots, queue, 20*time.Second) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "update channel busy", http.StatusServiceUnavailable)
			return true
		}
		defer func() { <-slots }()
	}
	file, err := os.Open(filepath.Join(root, name))
	if err != nil {
		http.NotFound(w, r)
		return true
	}
	defer file.Close()
	status, err := file.Stat()
	if err != nil || !status.Mode().IsRegular() || status.Size() == 0 || status.Size() > maxSize {
		http.NotFound(w, r)
		return true
	}
	w.Header().Set("Content-Type", contentType)
	if payload {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	http.ServeContent(w, r, filepath.Base(name), status.ModTime(), file)
	return true
}

func isHotUpdateChunk(r *http.Request) bool {
	// ServeContent may send the whole object if an If-Range validator is stale.
	ranges := r.Header.Values("Range")
	if len(ranges) != 1 || len(r.Header.Values("If-Range")) != 0 {
		return false
	}
	spec, ok := strings.CutPrefix(ranges[0], "bytes=")
	if !ok {
		return false
	}
	first, last, ok := strings.Cut(spec, "-")
	if !ok {
		return false
	}
	start, startErr := strconv.ParseUint(first, 10, 63)
	end, endErr := strconv.ParseUint(last, 10, 63)
	return startErr == nil && endErr == nil && end >= start && end-start < hotUpdateChunkBytes
}

func takeDownloadSlot(ctx context.Context, slots, queue chan struct{}, maxWait time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	select {
	case slots <- struct{}{}:
		return true
	default:
	}
	select {
	case queue <- struct{}{}:
		defer func() { <-queue }()
	default:
		return false
	}
	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	select {
	case slots <- struct{}{}:
		if ctx.Err() == nil {
			return true
		}
		<-slots
	case <-ctx.Done():
	case <-timer.C:
	}
	return false
}

func validChannelName(channel string) bool {
	return len(channel) > 0 && len(channel) <= 10 && channel[0] != '0' &&
		strings.IndexFunc(channel, func(c rune) bool { return c < '0' || c > '9' }) == -1
}

func validReleaseDigest(digest string) bool {
	return len(digest) == 64 && strings.IndexFunc(digest, func(c rune) bool {
		return !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f')
	}) == -1
}
