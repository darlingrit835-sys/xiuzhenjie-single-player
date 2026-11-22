package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPublicHotUpdateChannelKeepsAccountAndTunnelsPrivate(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string][]byte{
		"manifest.json": {123, 125}, "manifest.sig": make([]byte, 1025), "gateway.env": []byte("private"),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	server := newIngress(context.Background(), "test-key-for-private-ingress-testing", "127.0.0.1:1", [32]byte{}, "127.0.0.1:2", "127.0.0.1:3")
	channel, err := newHotUpdateChannel(dir)
	if err != nil {
		t.Fatal(err)
	}
	server.hotUpdate = channel
	for _, test := range []struct {
		method, url string
		code        int
		body        string
	}{
		{"GET", "https://example.test" + hotUpdateAndroidPath + "manifest.json", 200, "{}"},
		{"HEAD", "https://example.test" + hotUpdateAndroidPath + "manifest.json", 200, ""},
		{"GET", "https://example.test" + hotUpdateAndroidPath + "manifest.sig", 404, ""},
		{"GET", "https://example.test" + hotUpdateAndroidPath + "gateway.env", 403, ""},
		{"GET", "https://example.test" + ingressGamePath, 403, ""},
		{"POST", "https://example.test/login", 403, ""},
		{"POST", "https://example.test" + hotUpdateAndroidPath + "manifest.json", 405, ""},
		{"GET", "http://example.test" + hotUpdateAndroidPath + "manifest.json", 403, ""},
	} {
		w := httptest.NewRecorder()
		server.ServeHTTP(w, httptest.NewRequest(test.method, test.url, nil))
		if w.Code != test.code || (test.code == 200 && w.Body.String() != test.body) {
			t.Errorf("%s %s returned %d %q", test.method, test.url, w.Code, w.Body.String())
		}
	}
}

type pausedHotUpdateDownload struct {
	*httptest.ResponseRecorder
	started chan<- int
	resume  <-chan struct{}
}

func (w pausedHotUpdateDownload) Write(data []byte) (int, error) {
	w.started <- w.Code
	<-w.resume
	return w.ResponseRecorder.Write(data)
}

func TestFullHotUpdateRangeDuringArchiveDownloads(t *testing.T) {
	channel, err := newFullHotUpdateChannel(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("ab", 32)
	archive := "releases/" + digest + "/client-release.zip"
	object := "objects/" + digest
	started := make(chan int, 2)
	resume := make(chan struct{})
	var downloads sync.WaitGroup
	defer func() {
		close(resume)
		downloads.Wait()
	}()
	startBlockedDownload := func(url, span string) {
		req := httptest.NewRequest("GET", url, nil)
		if span != "" {
			req.Header.Set("Range", span)
		}
		downloads.Go(func() {
			channel.serve(pausedHotUpdateDownload{httptest.NewRecorder(), started, resume}, req)
		})
	}
	for _, id := range []string{"36", "38"} {
		for _, name := range []string{archive, object, "manifest.json", "manifest.sig"} {
			path := filepath.Join(channel.dir, "channels", id, name)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("0123456789"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		url := fullHotUpdateAndroidPath + "channels/" + id + "/" + archive
		startBlockedDownload(url, "")
	}
	waitStarted := func(want int) {
		t.Helper()
		select {
		case code := <-started:
			if code != want {
				t.Fatalf("download returned %d, want %d", code, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("download did not start")
		}
	}
	waitStarted(http.StatusOK)
	waitStarted(http.StatusOK)
	startBlockedDownload(fullHotUpdateAndroidPath+"channels/36/"+object, "bytes=2-4")
	waitStarted(http.StatusPartialContent)
	for _, id := range []string{"36", "38"} {
		for _, tc := range []struct {
			method, path, span, ifRange string
			want                        int
		}{
			{"GET", object, "bytes=2-4", "", 206},
			{"HEAD", archive, "", "", 200},
			{"GET", "manifest.json", "", "", 200},
			{"GET", "manifest.sig", "", "", 200},
			{"GET", archive, "bytes=1-1", "", 503},
			{"GET", object, "", "", 503},
			{"GET", object, "bytes=0-8388608", "", 503},
			{"GET", object, "bytes=0-1,4-5", "", 503},
			{"GET", object, "bytes=1-", "", 503},
			{"GET", object, "bytes=-2", "", 503},
			{"GET", object, "bytes=9-2", "", 503},
			{"GET", object, "bytes=0-1", `"stale"`, 503},
		} {
			url := fullHotUpdateAndroidPath + "channels/" + id + "/" + tc.path
			req := httptest.NewRequest(tc.method, url, nil)
			if tc.span != "" {
				req.Header.Set("Range", tc.span)
			}
			if tc.ifRange != "" {
				req.Header.Set("If-Range", tc.ifRange)
			}
			reply := httptest.NewRecorder()
			if !channel.serve(reply, req) || reply.Code != tc.want {
				t.Fatalf("%s %s %q: status %d, want %d", tc.method, url, tc.span, reply.Code, tc.want)
			}
			switch reply.Code {
			case http.StatusPartialContent:
				if reply.Header().Get("Content-Range") != "bytes 2-4/10" || reply.Body.String() != "234" {
					t.Fatalf("invalid range response: %v %q", reply.Header(), reply.Body.String())
				}
			case http.StatusServiceUnavailable:
				if reply.Header().Get("Retry-After") == "" || reply.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("invalid busy response: %v", reply.Header())
				}
			}
		}
	}
}

func TestHotUpdateChunkQueue(t *testing.T) {
	slots, queue := make(chan struct{}, 1), make(chan struct{}, 1)
	slots <- struct{}{}
	for _, cancelWaiting := range []bool{true, false} {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan bool, 1)
		go func() { done <- takeDownloadSlot(ctx, slots, queue, time.Second) }()
		deadline := time.Now().Add(time.Second)
		for len(queue) == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if len(queue) != 1 || takeDownloadSlot(context.Background(), slots, queue, time.Second) {
			cancel()
			t.Fatal("waiting requests must be bounded")
		}
		if cancelWaiting {
			cancel()
		} else {
			<-slots
		}
		got := <-done
		cancel()
		if got == cancelWaiting || len(queue) != 0 || len(slots) != 1 {
			t.Fatalf("cancel=%v acquired=%v queued=%d active=%d", cancelWaiting, got, len(queue), len(slots))
		}
	}
	if takeDownloadSlot(context.Background(), slots, queue, 10*time.Millisecond) || len(queue) != 0 {
		t.Fatal("timed-out request retained a slot")
	}
}

func TestFullHotUpdateServesByDigestAndKeepsLegacySeparate(t *testing.T) {
	root := t.TempDir()
	legacy := filepath.Join(root, "legacy")
	full := filepath.Join(root, "full")
	digest := strings.Repeat("ab", 32)
	version := filepath.Join(full, "releases", digest)
	seeded := filepath.Join(full, "channels", "30")
	seededVersion := filepath.Join(seeded, "releases", digest)
	objects := filepath.Join(seeded, "objects")
	for _, path := range []string{legacy, version, seededVersion, objects} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for path, value := range map[string]string{
		filepath.Join(legacy, "manifest.json"):             "legacy",
		filepath.Join(full, "manifest.json"):               "full",
		filepath.Join(full, "manifest.sig"):                "signature",
		filepath.Join(version, "client-release.zip"):       "abcdefgh",
		filepath.Join(seeded, "manifest.json"):             "seeded",
		filepath.Join(seededVersion, "client-release.zip"): "ijklmnop",
		filepath.Join(objects, digest):                     "download",
	} {
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	server := newIngress(context.Background(), "test-key-for-private-ingress-testing", "127.0.0.1:1", [32]byte{}, "127.0.0.1:2", "127.0.0.1:3")
	var err error
	if server.hotUpdate, err = newHotUpdateChannel(legacy); err != nil {
		t.Fatal(err)
	}
	if server.fullHotUpdate, err = newFullHotUpdateChannel(full); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		path, body, byteRange string
		code                  int
	}{
		{hotUpdateAndroidPath + "manifest.json", "legacy", "", 200},
		{fullHotUpdateAndroidPath + "manifest.json", "full", "", 200},
		{fullHotUpdateAndroidPath + "manifest.sig", "signature", "", 200},
		{fullHotUpdateAndroidPath + "channels/30/manifest.json", "seeded", "", 200},
		{fullHotUpdateAndroidPath + "channels/30/releases/" + digest + "/client-release.zip", "jk", "bytes=1-2", 206},
		{fullHotUpdateAndroidPath + "channels/30/objects/" + digest, "own", "bytes=1-3", 206},
		{fullHotUpdateAndroidPath + "channels/31/objects/" + digest, "", "", 404},
		{fullHotUpdateAndroidPath + "channels/30/objects/../manifest.sig", "", "", 403},
		{fullHotUpdateAndroidPath + "channels/31/manifest.json", "", "", 404},
		{fullHotUpdateAndroidPath + "channels/../manifest.json", "", "", 403},
		{fullHotUpdateAndroidPath + "releases/" + digest + "/client-release.zip", "bc", "bytes=1-2", 206},
		{fullHotUpdateAndroidPath + "releases/" + strings.Repeat("cd", 32) + "/client-release.zip", "", "", 404},
		{fullHotUpdateAndroidPath + "releases/../client-release.zip", "", "", 403},
		{fullHotUpdateAndroidPath + "releases/" + digest + "/manifest.json", "", "", 403},
		{fullHotUpdateAndroidPath + "client-release.zip", "", "", 403},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "https://example.test"+test.path, nil)
		if test.byteRange != "" {
			r.Header.Set("Range", test.byteRange)
		}
		server.ServeHTTP(w, r)
		if w.Code != test.code || (w.Code < 300 && w.Body.String() != test.body) {
			t.Errorf("%s returned %d %q", test.path, w.Code, w.Body.String())
		}
	}
}
