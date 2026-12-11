package storage

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func putS3TestArchive(t *testing.T, files *localStorage, object string, archive []byte) {
	t.Helper()
	path, err := files.path(files.bucket, object)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := files.writeArtifact(context.Background(), path, object, bytes.NewReader(archive), true, nil); err != nil {
		t.Fatal(err)
	}
}

func readS3TestArchive(t *testing.T, files *localStorage, method, object string) *httptest.ResponseRecorder {
	t.Helper()
	response := httptest.NewRecorder()
	files.ServeHTTP(response, httptest.NewRequest(method, files.objectURL(object).String(), nil))
	return response
}

func TestArtifactCacheEvictsLeastRecentlyServed(t *testing.T) {
	const first = "team/node/1.0.0/node.zip"
	const second = "team/node/2.0.0/node.zip"
	const third = "team/node/3.0.0/node.zip"
	const legacy = "team/node/0.0.1/node.zip"
	firstZIP := validLocalNodeZIP(t, "team", "node", "1.0.0")
	secondZIP := validLocalNodeZIP(t, "team", "node", "2.0.0")
	thirdZIP := validLocalNodeZIP(t, "team", "node", "3.0.0")
	legacyZIP := validLocalNodeZIP(t, "team", "node", "0.0.1")
	store := &testNodeArtifactStore{artifacts: make(map[string]storedNodeArtifact)}
	files := newLocalMirrorTestStorage(t, store)
	files.cache.maxBytes = 2 * int64(max(len(firstZIP), len(secondZIP), len(thirdZIP))+artifactChecksumSize)

	legacyPath, err := files.path(files.bucket, legacy)
	if err != nil {
		t.Fatal(err)
	}
	stage, err := stageNodeArchive(files.dir, legacy, bytes.NewReader(legacyZIP), maxArtifactBytes, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(stage.dir)
	if err := stage.publish(legacyPath, false); err != nil {
		t.Fatal(err)
	}
	putS3TestArchive(t, files, first, firstZIP)
	putS3TestArchive(t, files, second, secondZIP)
	if response := readS3TestArchive(t, files, http.MethodHead, first); response.Code != http.StatusOK {
		t.Fatalf("cache HEAD returned %d", response.Code)
	}
	putS3TestArchive(t, files, third, thirdZIP)

	secondPath := filepath.Join(files.mirrorDir, filepath.FromSlash(second))
	for _, path := range []string{secondPath, secondPath + ".sha256"} {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("old cache pair still present: %s: %v", path, err)
		}
	}
	if _, err := store.Head(context.Background(), second); err != nil {
		t.Fatalf("eviction lost the S3 object: %v", err)
	}
	if files.cache.bytes > files.cache.maxBytes {
		t.Fatalf("cache contains %d bytes with %d bytes allowed", files.cache.bytes, files.cache.maxBytes)
	}

	// Reopening the cache must use persisted access order.
	reopened, err := newArtifactCache(files.mirrorDir, int64(max(len(firstZIP), len(thirdZIP))+artifactChecksumSize))
	if err != nil {
		t.Fatal(err)
	}
	if err := reopened.trim(0); err != nil {
		t.Fatal(err)
	}
	files.cache = reopened
	firstPath := filepath.Join(files.mirrorDir, filepath.FromSlash(first))
	if _, err := os.Stat(firstPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("lower limit did not evict the oldest ZIP on restart: %v", err)
	}

	headsBefore := store.headCalls
	store.headErr = errors.New("S3 disconnected")
	for object, expected := range map[string][]byte{third: thirdZIP, legacy: legacyZIP} {
		for _, method := range []string{http.MethodHead, http.MethodGet} {
			response := readS3TestArchive(t, files, method, object)
			if response.Code != http.StatusOK || response.Header().Get(checksumHeader) == "" ||
				(method == http.MethodGet && !bytes.Equal(response.Body.Bytes(), expected)) {
				t.Fatalf("%s %s could not be served from disk: HTTP %d, headers %v", method, object, response.Code, response.Header())
			}
		}
	}
	if store.headCalls != headsBefore || store.openCalls != 0 {
		t.Fatal("GET or HEAD accessed S3 despite a local hit")
	}
}

func TestS3ArtifactsCanSkipCache(t *testing.T) {
	const object = "team/node/1.0.0/node.zip"
	archive := validLocalNodeZIP(t, "team", "node", "1.0.0")
	for _, name := range []string{"over capacity", "cache unavailable"} {
		t.Run(name, func(t *testing.T) {
			store := &testNodeArtifactStore{artifacts: make(map[string]storedNodeArtifact)}
			files := newLocalMirrorTestStorage(t, store)
			if name == "over capacity" {
				files.cache.maxBytes = int64(len(archive) + artifactChecksumSize - 1)
			} else if err := os.Remove(files.mirrorDir); err != nil {
				t.Fatal(err)
			}

			putS3TestArchive(t, files, object, archive)
			if _, err := os.Stat(filepath.Join(files.mirrorDir, filepath.FromSlash(object))); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("unexpected local copy: %v", err)
			}
			response := readS3TestArchive(t, files, http.MethodGet, object)
			if response.Code != http.StatusTemporaryRedirect || response.Header().Get("Location") == "" {
				t.Fatalf("expected presigned S3 download, got HTTP %d, headers %v", response.Code, response.Header())
			}
			if name == "over capacity" && store.openCalls != 0 {
				t.Fatal("GET opened an S3 archive known to exceed the local capacity")
			}
		})
	}
}

func TestCachedDigestPinsMissingS3Artifact(t *testing.T) {
	const object = "team/node/1.0.0/node.zip"
	archive := validLocalNodeZIP(t, "team", "node", "1.0.0")
	store := &testNodeArtifactStore{artifacts: make(map[string]storedNodeArtifact)}
	files := newLocalMirrorTestStorage(t, store)
	putS3TestArchive(t, files, object, archive)
	delete(store.artifacts, object)

	path, err := files.path(files.bucket, object)
	if err != nil {
		t.Fatal(err)
	}
	modified := makeLocalZIP(t, append(localNodeZIPEntries("team", "node", "1.0.0"), localZIPEntry{name: "extra.txt", body: "modified"}))
	if _, err := files.writeArtifact(context.Background(), path, object, bytes.NewReader(modified), true, nil); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("expected immutable archive conflict, got %v", err)
	}
	putS3TestArchive(t, files, object, archive)
	if !bytes.Equal(store.data, archive) {
		t.Fatal("retry without a remote object changed the archive")
	}
}
