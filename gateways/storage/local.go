package storage

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"registry-backend/config"

	"github.com/rs/zerolog/log"
)

const (
	LocalArtifactPath = "/artifacts"
	uploadLifetime    = 15 * time.Minute
	maxArtifactBytes  = 512 << 20
	checksumHeader    = "X-Checksum-Sha256"
)

type localStorage struct {
	dir, bucket string
	baseURL     *url.URL
	key         []byte
	objectStore nodeArtifactObjectStore
	onPublish   func(context.Context, string) error
}

type invalidNodeZIP struct{ error }

var errArtifactTooLarge = errors.New("node archive exceeds the size limit")

var _ StorageService = (*localStorage)(nil)
var _ http.Handler = (*localStorage)(nil)

// LocalArtifactHandler receives and serves self-hosted ZIPs, finalizing the release after validation.
func LocalArtifactHandler(files StorageService, onPublish func(context.Context, string) error) http.Handler {
	local, ok := files.(*localStorage)
	if !ok {
		return nil
	}
	configured := *local
	configured.onPublish = onPublish
	return &configured
}

func newLocalStorage(cfg *config.Config) (*localStorage, error) {
	base := cfg.NodePackBaseURL
	if base == nil || strings.TrimSuffix(base.Path, "/") != LocalArtifactPath {
		return nil, fmt.Errorf("NODE_PACK_BASE_URL must end in %s for local storage", LocalArtifactPath)
	}
	if cfg.CloudStorageBucketName == "" {
		return nil, errors.New("CLOUD_STORAGE_BUCKET_NAME is required for local storage")
	}
	if len(cfg.JWTSecret) < 32 {
		return nil, errors.New("JWT_SECRET must be at least 32 characters for local storage")
	}
	if err := os.MkdirAll(cfg.NodePackStorageDir, 0750); err != nil {
		return nil, fmt.Errorf("create local artifact directory: %w", err)
	}
	// Give signing a distinct key from the existing admin token use of JWT_SECRET.
	key := hmac.New(sha256.New, []byte(cfg.JWTSecret))
	key.Write([]byte("registry-local-artifact-v1"))
	return &localStorage{dir: cfg.NodePackStorageDir, bucket: cfg.CloudStorageBucketName, baseURL: base, key: key.Sum(nil)}, nil
}

func (s *localStorage) path(bucket, object string) (string, error) {
	if bucket != s.bucket {
		return "", errors.New("invalid artifact bucket")
	}
	parts := strings.Split(object, "/")
	if len(parts) != 4 || parts[3] != "node.zip" || !fs.ValidPath(object) || strings.ContainsAny(object, "\\\x00") {
		return "", errors.New("invalid artifact path")
	}
	return filepath.Join(s.dir, filepath.FromSlash(object)), nil
}

func (s *localStorage) objectURL(object string) *url.URL {
	u := url.URL{Path: object}
	return s.baseURL.JoinPath(u.EscapedPath())
}

func (s *localStorage) sign(object, expires string) []byte {
	mac := hmac.New(sha256.New, s.key)
	fmt.Fprintf(mac, "%s\n%s\n%s", http.MethodPut, expires, object)
	return mac.Sum(nil)
}

func (s *localStorage) GenerateSignedURL(bucket, object string) (string, error) {
	if _, err := s.path(bucket, object); err != nil {
		return "", err
	}
	expires := strconv.FormatInt(time.Now().Add(uploadLifetime).Unix(), 10)
	u := s.objectURL(object)
	u.RawQuery = url.Values{"expires": {expires}, "signature": {hex.EncodeToString(s.sign(object, expires))}}.Encode()
	return u.String(), nil
}

func (s *localStorage) UploadFile(ctx context.Context, bucket, object, source string) (string, error) {
	target, err := s.path(bucket, object)
	if err != nil {
		return "", err
	}
	file, err := os.Open(source)
	if err != nil {
		return "", err
	}
	defer file.Close()
	if _, err := s.writeArtifact(ctx, target, object, file, false); err != nil {
		return "", err
	}
	return s.objectURL(object).String(), nil
}

func (s *localStorage) GetFileUrl(ctx context.Context, bucket, object string) (string, error) {
	path, err := s.path(bucket, object)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err == nil && info.Mode().IsRegular() {
		return s.objectURL(object).String(), nil
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if s.objectStore == nil {
		return "", fs.ErrNotExist
	}
	if _, err := s.objectStore.Head(ctx, object); err != nil {
		return "", err
	}
	return s.objectURL(object).String(), nil
}

func (s *localStorage) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	object, ok := strings.CutPrefix(r.URL.Path, LocalArtifactPath+"/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	path, err := s.path(s.bucket, object)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.serveArtifact(w, r, object, path)
	case http.MethodPut:
		s.put(w, r, object, path)
	default:
		w.Header().Set("Allow", "GET, HEAD, PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *localStorage) serveArtifact(w http.ResponseWriter, r *http.Request, object, path string) {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		s.serveStoredArtifact(w, r, object)
		return
	}
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if !info.Mode().IsRegular() {
		s.serveStoredArtifact(w, r, object)
		return
	}
	digest, err := readArtifactChecksum(path)
	if err != nil {
		http.Error(w, "could not read node archive checksum", http.StatusInternalServerError)
		return
	}
	if digest != "" {
		w.Header().Set(checksumHeader, digest)
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, "node.zip", info.ModTime(), file)
}

func (s *localStorage) serveStoredArtifact(w http.ResponseWriter, r *http.Request, object string) {
	if s.objectStore == nil {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()
	artifact, err := s.objectStore.Head(ctx, object)
	if errors.Is(err, fs.ErrNotExist) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		log.Ctx(ctx).Error().Err(err).Str("artifact", object).Msg("Could not read node archive metadata")
		http.Error(w, "could not read node archive metadata", http.StatusBadGateway)
		return
	}

	if r.Method == http.MethodGet {
		location, err := s.objectStore.DownloadURL(ctx, object)
		if err != nil {
			log.Ctx(ctx).Error().Err(err).Str("artifact", object).Msg("Could not sign node archive download")
			http.Error(w, "could not prepare node archive download", http.StatusBadGateway)
			return
		}
		w.Header().Set(checksumHeader, artifact.Digest)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Location", location)
		w.WriteHeader(http.StatusTemporaryRedirect)
		return
	}

	w.Header().Set(checksumHeader, artifact.Digest)
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Length", strconv.FormatInt(artifact.Size, 10))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if !artifact.LastModified.IsZero() {
		w.Header().Set("Last-Modified", artifact.LastModified.UTC().Format(http.TimeFormat))
	}
	w.WriteHeader(http.StatusOK)
}

func (s *localStorage) put(w http.ResponseWriter, r *http.Request, object, path string) {
	query := r.URL.Query()
	expires := query.Get("expires")
	expiry, err := strconv.ParseInt(expires, 10, 64)
	sig, sigErr := hex.DecodeString(query.Get("signature"))
	if err != nil || expiry <= time.Now().Unix() || sigErr != nil || !hmac.Equal(sig, s.sign(object, expires)) {
		http.Error(w, "invalid upload signature", http.StatusForbidden)
		return
	}
	if r.Header.Get("Content-Type") != "application/zip" {
		http.Error(w, "expected application/zip", http.StatusUnsupportedMediaType)
		return
	}
	if r.ContentLength > maxArtifactBytes {
		http.Error(w, "node archive exceeds the size limit", http.StatusRequestEntityTooLarge)
		return
	}
	body := http.MaxBytesReader(w, r.Body, maxArtifactBytes)
	defer body.Close()
	digest, err := s.writeArtifact(r.Context(), path, object, body, true)
	if err != nil {
		var tooLarge *http.MaxBytesError
		var invalid invalidNodeZIP
		switch {
		case errors.As(err, &tooLarge) || errors.Is(err, errArtifactTooLarge):
			http.Error(w, errArtifactTooLarge.Error(), http.StatusRequestEntityTooLarge)
		case errors.Is(err, fs.ErrExist):
			http.Error(w, "node archive already exists", http.StatusConflict)
		case errors.As(err, &invalid):
			http.Error(w, invalid.Error(), http.StatusBadRequest)
		default:
			log.Ctx(r.Context()).Error().Err(err).Str("artifact", object).Msg("Could not store node archive")
			http.Error(w, "could not store node archive", http.StatusInternalServerError)
		}
		return
	}
	if s.onPublish != nil {
		if err := s.onPublish(r.Context(), object); err != nil {
			http.Error(w, "could not finalize node version", http.StatusInternalServerError)
			return
		}
	}
	w.Header().Set(checksumHeader, digest)
	w.WriteHeader(http.StatusOK)
}

func readArtifactChecksum(path string) (string, error) {
	raw, err := os.ReadFile(path + ".sha256")
	if errors.Is(err, fs.ErrNotExist) {
		// Artifacts published before validation do not have a stored checksum.
		return "", nil
	}
	if err != nil {
		return "", err
	}
	digest := strings.TrimSpace(string(raw))
	if decoded, err := hex.DecodeString(digest); err != nil || len(decoded) != sha256.Size {
		return "", errors.New("invalid stored SHA-256")
	}
	return digest, nil
}

func matchExistingLocalArchive(path, digest string, source io.Reader, allowRetry bool) (string, error) {
	if !allowRetry {
		return "", fs.ErrExist
	}
	existing, err := readArtifactChecksum(path)
	if err != nil {
		return "", err
	}
	return matchArchiveChecksum(existing, digest, source)
}

func matchArchiveChecksum(existing, digest string, source io.Reader) (string, error) {
	if existing == "" {
		return "", fs.ErrExist
	}
	if digest == "" {
		hash := sha256.New()
		if _, err := io.Copy(hash, source); err != nil {
			return "", err
		}
		digest = hex.EncodeToString(hash.Sum(nil))
	}
	if digest != existing {
		return "", fs.ErrExist
	}
	return digest, nil
}

func (s *localStorage) writeArtifact(ctx context.Context, path, object string, source io.Reader, allowRetry bool) (string, error) {
	if _, err := os.Stat(path); err == nil {
		return matchExistingLocalArchive(path, "", source, allowRetry)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if s.objectStore != nil {
		existing, err := s.objectStore.Head(ctx, object)
		if err == nil {
			if !allowRetry {
				return "", fs.ErrExist
			}
			return matchArchiveChecksum(existing.Digest, "", source)
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}

	// Stage outside the served path hierarchy, on the same filesystem as the final version.
	stage, err := os.MkdirTemp(s.dir, ".upload-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	stagedPath := filepath.Join(stage, "node.zip")
	archive, err := os.OpenFile(stagedPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return "", err
	}
	defer archive.Close()
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(archive, hash), io.LimitReader(source, maxArtifactBytes+1))
	if err != nil {
		return "", err
	}
	if size > maxArtifactBytes {
		return "", errArtifactTooLarge
	}
	if err := validateNodeZIP(archive, size, object); err != nil {
		return "", invalidNodeZIP{err}
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	if s.objectStore != nil {
		if err := archive.Close(); err != nil {
			return "", err
		}
		if err := s.objectStore.Put(ctx, object, stagedPath, digest); err != nil {
			return "", err
		}
		return digest, nil
	}

	if err := archive.Sync(); err != nil {
		return "", err
	}
	if err := archive.Close(); err != nil {
		return "", err
	}
	if err := writeArtifactChecksum(stagedPath+".sha256", digest); err != nil {
		return "", err
	}

	versionDir := filepath.Dir(path)
	if err := os.MkdirAll(filepath.Dir(versionDir), 0750); err != nil {
		return "", err
	}
	// Publish both files together. Rename cannot replace a non-empty version directory.
	if err := os.Rename(stage, versionDir); err != nil {
		if errors.Is(err, fs.ErrExist) || errors.Is(err, syscall.ENOTEMPTY) {
			return matchExistingLocalArchive(path, digest, source, allowRetry)
		}
		return "", err
	}
	return digest, nil
}

func writeArtifactChecksum(path, digest string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err := io.WriteString(file, digest+"\n"); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	return file.Close()
}
