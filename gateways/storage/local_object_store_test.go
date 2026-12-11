package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"registry-backend/config"
)

type testNodeArtifactStore struct {
	mu        sync.Mutex
	artifacts map[string]storedNodeArtifact
	data      []byte
	putErr    error
	headErr   error
	openErr   error
	putCalls  int
	headCalls int
	openCalls int
}

func (s *testNodeArtifactStore) Put(_ context.Context, object, archivePath, digest string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.putCalls++
	if s.putErr != nil {
		return s.putErr
	}
	if artifact, exists := s.artifacts[object]; exists {
		if artifact.Digest == digest {
			return nil
		}
		return fs.ErrExist
	}
	data, err := os.ReadFile(archivePath)
	if err != nil {
		return err
	}
	s.data = data
	s.artifacts[object] = storedNodeArtifact{
		Size:         int64(len(data)),
		Digest:       digest,
		LastModified: time.Date(2026, time.December, 10, 9, 0, 0, 0, time.UTC),
	}
	return nil
}

func (s *testNodeArtifactStore) Head(_ context.Context, object string) (storedNodeArtifact, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.headCalls++
	if s.headErr != nil {
		return storedNodeArtifact{}, s.headErr
	}
	if artifact, ok := s.artifacts[object]; ok {
		return artifact, nil
	}
	return storedNodeArtifact{}, fs.ErrNotExist
}

func (s *testNodeArtifactStore) Open(_ context.Context, _ string) (io.ReadCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.openCalls++
	if s.openErr != nil {
		return nil, s.openErr
	}
	return io.NopCloser(bytes.NewReader(s.data)), nil
}

func newLocalMirrorTestStorage(t *testing.T, store *testNodeArtifactStore) *localStorage {
	t.Helper()
	base, err := url.Parse("https://registry.example.test/artifacts")
	if err != nil {
		t.Fatal(err)
	}
	files, err := newLocalStorage(&config.Config{
		NodePackBaseURL:        base,
		NodePackStorageDir:     t.TempDir(),
		NodePackMirrorDir:      t.TempDir(),
		CloudStorageBucketName: "registry",
		JWTSecret:              strings.Repeat("test", 8),
	})
	if err != nil {
		t.Fatal(err)
	}
	files.objectStore = store
	return files
}

func (*testNodeArtifactStore) DownloadURL(_ context.Context, object string) (string, error) {
	return "https://private-bucket.example.test/" + object + "?signature=synthetic", nil
}

func TestSelfHostedArtifactObjectStorage(t *testing.T) {
	base, err := url.Parse("https://registry.example.test/artifacts")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		NodePackBaseURL:        base,
		NodePackStorageDir:     t.TempDir(),
		NodePackMirrorDir:      t.TempDir(),
		CloudStorageBucketName: "registry",
		JWTSecret:              strings.Repeat("test", 8),
	}
	files, err := newLocalStorage(cfg)
	if err != nil {
		t.Fatal(err)
	}
	request := func(handler http.Handler, method, address string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, address, bytes.NewReader(body))
		if method == http.MethodPut {
			req.Header.Set("Content-Type", "application/zip")
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	signedURL := func(object string) string {
		t.Helper()
		address, err := files.GenerateSignedURL(cfg.CloudStorageBucketName, object)
		if err != nil {
			t.Fatal(err)
		}
		return address
	}

	const legacyObject = "team/node/1.0.0/node.zip"
	legacyZIP := validLocalNodeZIP(t, "team", "node", "1.0.0")
	if rec := request(files, http.MethodPut, signedURL(legacyObject), legacyZIP); rec.Code != http.StatusOK {
		t.Fatalf("publish local fixture: HTTP %d, %s", rec.Code, rec.Body)
	}

	store := &testNodeArtifactStore{artifacts: make(map[string]storedNodeArtifact)}
	files.objectStore = store
	const object = "team/node/2.0.0/node.zip"
	archive := validLocalNodeZIP(t, "team", "node", "2.0.0")
	sum := sha256.Sum256(archive)
	digest := hex.EncodeToString(sum[:])
	mirrorPath := filepath.Join(cfg.NodePackMirrorDir, filepath.FromSlash(object))
	finalizations := 0
	handler := LocalArtifactHandler(files, func(_ context.Context, publishedObject string) error {
		finalizations++
		cached, err := os.ReadFile(mirrorPath)
		if publishedObject != object || !bytes.Equal(store.data, archive) || err != nil || !bytes.Equal(cached, archive) {
			t.Fatalf("finalization happened before storing both copies of %q: %v", object, err)
		}
		if finalizations == 1 {
			return errors.New("database unavailable")
		}
		return nil
	}, nil, nil)
	downloadURL := files.objectURL(object).String()
	uploadURL := signedURL(object)
	if rec := request(handler, http.MethodGet, downloadURL, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("missing download: HTTP %d", rec.Code)
	}
	if rec := request(handler, http.MethodPut, uploadURL, []byte("invalid ZIP")); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid upload: HTTP %d, %s", rec.Code, rec.Body)
	}
	if store.putCalls != 0 || finalizations != 0 {
		t.Fatal("invalid archive was stored or finalized")
	}
	store.putErr = errors.New("S3 unavailable")
	if rec := request(handler, http.MethodPut, uploadURL, archive); rec.Code != http.StatusInternalServerError {
		t.Fatalf("failed storage upload: HTTP %d, %s", rec.Code, rec.Body)
	}
	if finalizations != 0 {
		t.Fatal("finalized an archive after its upload failed")
	}
	if _, err := os.Stat(mirrorPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("exposed the local archive after its S3 upload failed: %v", err)
	}
	store.putErr = nil
	if rec := request(handler, http.MethodPut, uploadURL, archive); rec.Code != http.StatusInternalServerError {
		t.Fatalf("failed database finalization: HTTP %d, %s", rec.Code, rec.Body)
	}
	if rec := request(handler, http.MethodPut, uploadURL, archive); rec.Code != http.StatusOK || rec.Header().Get(checksumHeader) != digest {
		t.Fatalf("identical retry: HTTP %d, checksum %q, %s", rec.Code, rec.Header().Get(checksumHeader), rec.Body)
	}
	conflict := request(handler, http.MethodPut, uploadURL, []byte("replacement"))
	if conflict.Code != http.StatusConflict || store.putCalls != 2 || finalizations != 2 {
		t.Fatalf("replacement: HTTP %d, %d upload attempts, %d finalizations", conflict.Code, store.putCalls, finalizations)
	}

	store.headErr = errors.New("S3 unavailable")
	headsBefore := store.headCalls
	head := request(handler, http.MethodHead, downloadURL, nil)
	if head.Code != http.StatusOK || head.Header().Get(checksumHeader) != digest ||
		head.Header().Get("Content-Type") != "application/zip" ||
		head.Header().Get("Content-Length") != strconv.Itoa(len(archive)) ||
		head.Header().Get("Last-Modified") == "" ||
		head.Body.Len() != 0 {
		t.Fatalf("download metadata: HTTP %d, headers %v, body %q", head.Code, head.Header(), head.Body)
	}
	get := request(handler, http.MethodGet, downloadURL, nil)
	if get.Code != http.StatusOK || get.Header().Get(checksumHeader) != digest || !bytes.Equal(get.Body.Bytes(), archive) {
		t.Fatalf("mirror download during outage: HTTP %d, headers %v", get.Code, get.Header())
	}
	resolved, err := files.GetFileUrl(context.Background(), cfg.CloudStorageBucketName, object)
	if err != nil || resolved != downloadURL {
		t.Fatalf("stable download URL: got %q, error %v", resolved, err)
	}
	if store.headCalls != headsBefore || store.openCalls != 0 {
		t.Fatal("the mirrored artifact accessed S3")
	}
	files.objectStore = nil
	if rec := request(files, http.MethodGet, downloadURL, nil); rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), archive) {
		t.Fatalf("mirror download after disabling S3: HTTP %d", rec.Code)
	}

	legacy := request(handler, http.MethodGet, files.objectURL(legacyObject).String(), nil)
	if legacy.Code != http.StatusOK || !bytes.Equal(legacy.Body.Bytes(), legacyZIP) || legacy.Header().Get(checksumHeader) == "" {
		t.Fatalf("legacy download: HTTP %d, headers %v", legacy.Code, legacy.Header())
	}
	path, err := files.path(cfg.CloudStorageBucketName, object)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected cloud archive to use the separate mirror, stat returned %v", err)
	}
	entries, err := os.ReadDir(cfg.NodePackStorageDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "team" {
		t.Fatalf("staged files were left on disk: %v", entries)
	}
	entries, err = os.ReadDir(cfg.NodePackMirrorDir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "team" {
		t.Fatalf("unexpected mirror entries: %v, error %v", entries, err)
	}
}

func TestS3OnlyArtifactWarmupAndSignedFallback(t *testing.T) {
	const object = "team/node/2.0.0/node.zip"
	archive := validLocalNodeZIP(t, "team", "node", "2.0.0")
	sum := sha256.Sum256(archive)
	digest := hex.EncodeToString(sum[:])
	modified := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	store := &testNodeArtifactStore{
		artifacts: map[string]storedNodeArtifact{object: {Size: int64(len(archive)), Digest: digest, LastModified: modified}},
		data:      bytes.Clone(archive),
	}
	files := newLocalMirrorTestStorage(t, store)
	mirror := filepath.Join(files.mirrorDir, filepath.FromSlash(object))
	request := func(method string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		files.ServeHTTP(rec, httptest.NewRequest(method, files.objectURL(object).String(), nil))
		return rec
	}
	if rec := request(http.MethodHead); rec.Code != http.StatusOK || rec.Header().Get(checksumHeader) != digest || store.openCalls != 0 {
		t.Fatalf("HEAD for S3-only artifact: got HTTP %d, headers %v, archive reads %d", rec.Code, rec.Header(), store.openCalls)
	}
	store.openErr = errors.New("could not stream S3 object")
	if rec := request(http.MethodGet); rec.Code != http.StatusTemporaryRedirect || rec.Header().Get("Location") == "" {
		t.Fatalf("S3 redirect after unsuccessful warming: got HTTP %d, headers %v", rec.Code, rec.Header())
	}
	store.openErr = nil
	store.data[0] ^= 1
	if rec := request(http.MethodGet); rec.Code != http.StatusBadGateway || rec.Header().Get("Location") != "" {
		t.Fatalf("bad checksum was delivered or redirected: got HTTP %d, headers %v", rec.Code, rec.Header())
	}
	if _, err := os.Stat(mirror); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("bad archive reached mirror: %v", err)
	}
	store.data = archive
	if rec := request(http.MethodGet); rec.Code != http.StatusOK || !bytes.Equal(archive, rec.Body.Bytes()) ||
		rec.Header().Get(checksumHeader) != digest || rec.Header().Get("Last-Modified") != modified.Format(http.TimeFormat) {
		t.Fatalf("GET from verified mirror: got HTTP %d, headers %v", rec.Code, rec.Header())
	}
	if mirrored, err := os.ReadFile(mirror); err != nil || !bytes.Equal(archive, mirrored) {
		t.Fatalf("warming did not retain the original archive: %v", err)
	}
	store.headErr = errors.New("S3 unavailable")
	if rec := request(http.MethodGet); rec.Code != http.StatusOK || !bytes.Equal(archive, rec.Body.Bytes()) || store.openCalls != 3 {
		t.Fatalf("mirror unavailable after S3 outage: HTTP %d, archive reads %d", rec.Code, store.openCalls)
	}
}

func TestS3OnlyArtifactRetryRepairsMirror(t *testing.T) {
	const object = "team/node/2.0.0/node.zip"
	archive := validLocalNodeZIP(t, "team", "node", "2.0.0")
	sum := sha256.Sum256(archive)
	digest := hex.EncodeToString(sum[:])
	store := &testNodeArtifactStore{
		artifacts: map[string]storedNodeArtifact{object: {Size: int64(len(archive)), Digest: digest}},
		data:      archive,
	}
	files := newLocalMirrorTestStorage(t, store)
	path, err := files.path(files.bucket, object)
	if err != nil {
		t.Fatal(err)
	}
	replacement := makeLocalZIP(t, append(localNodeZIPEntries("team", "node", "2.0.0"), localZIPEntry{name: "changed.txt", body: "different"}))
	if _, err := files.writeArtifact(context.Background(), path, object, bytes.NewReader(replacement), true, nil); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("replacement must not overwrite S3-only archive: %v", err)
	}
	if got, err := files.writeArtifact(context.Background(), path, object, bytes.NewReader(archive), true, nil); err != nil || got != digest || store.putCalls != 0 {
		t.Fatalf("retry did not restore the local copy of the same S3 object: digest %q, S3 PUTs %d, error %v", got, store.putCalls, err)
	}
	if actual, err := os.ReadFile(filepath.Join(files.mirrorDir, filepath.FromSlash(object))); err != nil || !bytes.Equal(actual, archive) {
		t.Fatalf("same-content retry did not restore the local mirror: %v", err)
	}
}

func TestS3MirrorConcurrentUploads(t *testing.T) {
	const object = "team/node/2.0.0/node.zip"
	original := validLocalNodeZIP(t, "team", "node", "2.0.0")
	replacement := makeLocalZIP(t, append(localNodeZIPEntries("team", "node", "2.0.0"), localZIPEntry{name: "changed.txt", body: "different"}))
	for _, test := range []struct {
		name          string
		second        []byte
		wantConflicts int
	}{
		{name: "same bytes", second: original},
		{name: "conflicting bytes", second: replacement, wantConflicts: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &testNodeArtifactStore{artifacts: make(map[string]storedNodeArtifact)}
			files := newLocalMirrorTestStorage(t, store)
			path, err := files.path(files.bucket, object)
			if err != nil {
				t.Fatal(err)
			}
			start := make(chan struct{})
			results := make(chan error, 2)
			for _, data := range [][]byte{original, test.second} {
				go func(data []byte) {
					<-start
					_, err := files.writeArtifact(context.Background(), path, object, bytes.NewReader(data), true, nil)
					results <- err
				}(data)
			}
			close(start)
			conflicts := 0
			for range 2 {
				err := <-results
				if errors.Is(err, fs.ErrExist) {
					conflicts++
				} else if err != nil {
					t.Fatalf("unexpected concurrent upload error: %v", err)
				}
			}
			if conflicts != test.wantConflicts {
				t.Fatalf("got %d upload conflicts, want %d", conflicts, test.wantConflicts)
			}
			cached, err := os.ReadFile(filepath.Join(files.mirrorDir, filepath.FromSlash(object)))
			if err != nil || !bytes.Equal(cached, store.data) {
				t.Fatalf("local and S3 archive diverged: %v", err)
			}
		})
	}
}
