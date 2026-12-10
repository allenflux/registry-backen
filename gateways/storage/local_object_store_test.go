package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"registry-backend/config"
)

type testNodeArtifactStore struct {
	artifacts map[string]storedNodeArtifact
	data      []byte
	putErr    error
	putCalls  int
}

func (s *testNodeArtifactStore) Put(_ context.Context, object, archivePath, digest string) error {
	s.putCalls++
	if s.putErr != nil {
		return s.putErr
	}
	if _, exists := s.artifacts[object]; exists {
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
	if artifact, ok := s.artifacts[object]; ok {
		return artifact, nil
	}
	return storedNodeArtifact{}, fs.ErrNotExist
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
	finalizations := 0
	handler := LocalArtifactHandler(files, func(_ context.Context, publishedObject string) error {
		finalizations++
		if publishedObject != object || !bytes.Equal(store.data, archive) {
			t.Fatalf("finalization happened before storing the original ZIP for %q", object)
		}
		if finalizations == 1 {
			return errors.New("database unavailable")
		}
		return nil
	})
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

	head := request(handler, http.MethodHead, downloadURL, nil)
	if head.Code != http.StatusOK || head.Header().Get(checksumHeader) != digest ||
		head.Header().Get("Content-Type") != "application/zip" ||
		head.Header().Get("Content-Length") != strconv.Itoa(len(archive)) ||
		head.Header().Get("Last-Modified") != "Thu, 10 Dec 2026 09:00:00 GMT" ||
		head.Body.Len() != 0 {
		t.Fatalf("download metadata: HTTP %d, headers %v, body %q", head.Code, head.Header(), head.Body)
	}
	get := request(handler, http.MethodGet, downloadURL, nil)
	wantRedirect, err := store.DownloadURL(context.Background(), object)
	if err != nil {
		t.Fatal(err)
	}
	if get.Code != http.StatusTemporaryRedirect || get.Header().Get("Location") != wantRedirect ||
		get.Header().Get("Cache-Control") != "no-store" || get.Header().Get(checksumHeader) != digest {
		t.Fatalf("signed download redirect: HTTP %d, headers %v", get.Code, get.Header())
	}
	resolved, err := files.GetFileUrl(context.Background(), cfg.CloudStorageBucketName, object)
	if err != nil || resolved != downloadURL {
		t.Fatalf("stable download URL: got %q, error %v", resolved, err)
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
		t.Fatalf("expected cloud archive to be absent from disk, stat returned %v", err)
	}
	entries, err := os.ReadDir(cfg.NodePackStorageDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "team" {
		t.Fatalf("staged files were left on disk: %v", entries)
	}
}
