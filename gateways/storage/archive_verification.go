package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
)

// ErrNodeArchiveDigestMismatch means that the served ZIP bytes do not match
// the archive checksum expected by the caller.
var ErrNodeArchiveDigestMismatch = errors.New("node archive SHA-256 does not match")

// VerifyLocalArtifactSHA256 hashes the bytes selected by the self-hosted
// artifact route without modifying storage or making an HTTP request to a URL.
func VerifyLocalArtifactSHA256(ctx context.Context, files StorageService, bucket, object, wantHex string) error {
	want, err := hex.DecodeString(wantHex)
	if err != nil || len(want) != sha256.Size {
		return errors.New("invalid expected node archive SHA-256")
	}
	local, ok := files.(*localStorage)
	if !ok || local == nil {
		return errors.New("node archive verification requires self-hosted artifact storage")
	}
	path, err := local.path(bucket, object)
	if err != nil {
		return err
	}
	var archive io.ReadCloser
	var diskErr error
	for _, candidate := range local.localArtifactPaths(path, object) {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Match the file-selection rules used when serving an artifact, but
		// neither refresh the cache lifetime nor trust the returned sidecar digest.
		file, _, _, err := openDiskArtifact(candidate, nil)
		if err != nil {
			diskErr = err
		}
		if file != nil {
			archive = file
			break
		}
	}
	if archive == nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		if local.objectStore == nil {
			if diskErr != nil {
				return fmt.Errorf("open local node archive: %w", diskErr)
			}
			return fs.ErrNotExist
		}
		archive, err = local.objectStore.Open(ctx, object)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || s3ErrorCode(err) == "NoSuchKey" || s3ErrorCode(err) == "NotFound" {
				return fs.ErrNotExist
			}
			return fmt.Errorf("open stored node archive: %w", err)
		}
	}
	defer archive.Close()

	actual, err := archiveChecksum(verificationArchiveReader{ctx: ctx, reader: archive})
	if err != nil {
		return fmt.Errorf("hash served node archive: %w", err)
	}
	if actual != hex.EncodeToString(want) {
		return ErrNodeArchiveDigestMismatch
	}
	return nil
}

type verificationArchiveReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r verificationArchiveReader) Read(data []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.reader.Read(data)
	if canceled := r.ctx.Err(); canceled != nil {
		return n, canceled
	}
	return n, err
}
