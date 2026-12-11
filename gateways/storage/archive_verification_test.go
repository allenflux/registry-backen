package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestVerifyLocalArtifactSHA256HashesServedBytes(t *testing.T) {
	const object = "team/node/1.0.0/node.zip"
	ctx := context.Background()
	localBytes := []byte("served legacy archive")
	storedBytes := []byte("durable store archive")
	digest := func(data []byte) string {
		hash := sha256.Sum256(data)
		return hex.EncodeToString(hash[:])
	}

	store := &testNodeArtifactStore{
		data:    storedBytes,
		headErr: errors.New("HEAD must not be used for archive verification"),
	}
	local := newLocalMirrorTestStorage(t, store)
	check := func(want string) error {
		t.Helper()
		return VerifyLocalArtifactSHA256(ctx, local, "registry", object, want)
	}
	write := func(root string, data []byte) string {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(object))
		if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	primary := write(local.dir, localBytes)
	mirror := write(local.mirrorDir, storedBytes)
	if err := check(strings.ToUpper(digest(localBytes))); err != nil {
		t.Fatalf("verify legacy archive without checksum sidecar: %v", err)
	}
	if err := writeArtifactChecksum(primary+".sha256", digest(storedBytes)); err != nil {
		t.Fatal(err)
	}
	if err := check(digest(storedBytes)); !errors.Is(err, ErrNodeArchiveDigestMismatch) {
		t.Fatalf("checksum sidecar or later candidate was trusted instead of primary bytes: %v", err)
	}
	if err := check(digest(localBytes)); err != nil {
		t.Fatalf("verify primary archive bytes: %v", err)
	}
	if store.openCalls != 0 {
		t.Fatalf("opened object store despite an earlier served file: %d calls", store.openCalls)
	}

	if err := os.Remove(primary); err != nil {
		t.Fatal(err)
	}
	if err := check(digest(storedBytes)); err != nil {
		t.Fatalf("verify existing cache bytes: %v", err)
	}
	if store.openCalls != 0 {
		t.Fatalf("opened object store despite a served cache entry: %d calls", store.openCalls)
	}

	if err := os.Remove(mirror); err != nil {
		t.Fatal(err)
	}
	if err := check(digest(storedBytes)); err != nil {
		t.Fatalf("verify object-store bytes: %v", err)
	}
	if err := check(digest(localBytes)); !errors.Is(err, ErrNodeArchiveDigestMismatch) {
		t.Fatalf("object-store body checksum mismatch: %v", err)
	}
	if store.openCalls != 2 || store.headCalls != 0 || store.putCalls != 0 {
		t.Fatalf("expected two byte reads and no metadata or write calls, got open=%d head=%d put=%d",
			store.openCalls, store.headCalls, store.putCalls)
	}

	store.openErr = fs.ErrNotExist
	if err := check(digest(storedBytes)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected missing archive, got %v", err)
	}
}

func TestVerifyLocalArtifactSHA256StopsOnCanceledContext(t *testing.T) {
	const object = "team/node/1.0.0/node.zip"
	const archiveBytes = "archive bytes"
	hash := sha256.Sum256([]byte(archiveBytes))
	digest := hex.EncodeToString(hash[:])

	store := &verificationArchiveStore{testNodeArtifactStore: &testNodeArtifactStore{}}
	local := newLocalMirrorTestStorage(t, store.testNodeArtifactStore)
	local.objectStore = store
	check := func(ctx context.Context) error {
		return VerifyLocalArtifactSHA256(ctx, local, "registry", object, digest)
	}

	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	if err := check(expired); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded before opening archive, got %v", err)
	}
	if store.openedWith != nil {
		t.Fatal("opened object store after the deadline")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	archive := &cancelingVerificationArchive{cancel: cancel, data: archiveBytes}
	store.archive = archive
	if err := check(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation when hashing archive, got %v", err)
	}
	if store.openedWith != ctx {
		t.Fatal("object-store read did not receive the verification context")
	}
	if archive.reads != 1 || !archive.closed {
		t.Fatalf("expected one read and a closed archive, got reads=%d closed=%t", archive.reads, archive.closed)
	}
}

type verificationArchiveStore struct {
	*testNodeArtifactStore
	openedWith context.Context
	archive    io.ReadCloser
}

func (s *verificationArchiveStore) Open(ctx context.Context, _ string) (io.ReadCloser, error) {
	s.openedWith = ctx
	return s.archive, nil
}

type cancelingVerificationArchive struct {
	cancel context.CancelFunc
	data   string
	reads  int
	closed bool
}

func (a *cancelingVerificationArchive) Read(data []byte) (int, error) {
	a.reads++
	n := copy(data, a.data)
	a.cancel()
	return n, io.EOF
}

func (a *cancelingVerificationArchive) Close() error {
	a.closed = true
	return nil
}
