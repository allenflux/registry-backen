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
	onPublish   func(context.Context, string) error
}

type invalidNodeZIP struct{ error }

var errArtifactTooLarge = errors.New("node archive exceeds the size limit")

var _ StorageService = (*localStorage)(nil)
var _ http.Handler = (*localStorage)(nil)

// LocalArtifactHandler receives and serves local ZIPs, finalizing the release after validation.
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
	if _, err := s.writeArtifact(target, object, file); err != nil {
		return "", err
	}
	return s.objectURL(object).String(), nil
}

func (s *localStorage) GetFileUrl(ctx context.Context, bucket, object string) (string, error) {
	path, err := s.path(bucket, object)
	if err != nil {
		return "", err
	}
	if _, err = os.Stat(path); err != nil {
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
		file, err := os.Open(path)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			http.NotFound(w, r)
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
	case http.MethodPut:
		s.put(w, r, object, path)
	default:
		w.Header().Set("Allow", "GET, HEAD, PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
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
	digest, err := s.writeArtifact(path, object, body)
	if errors.Is(err, fs.ErrExist) {
		digest, err = matchExistingArchive(path, digest, body)
	}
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

func matchExistingArchive(path, digest string, source io.Reader) (string, error) {
	existing, err := readArtifactChecksum(path)
	if err != nil {
		return "", err
	}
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

func (s *localStorage) writeArtifact(path, object string, source io.Reader) (string, error) {
	if _, err := os.Stat(path); err == nil {
		return "", fs.ErrExist
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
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
	if err := archive.Sync(); err != nil {
		return "", err
	}
	if err := archive.Close(); err != nil {
		return "", err
	}
	digest := hex.EncodeToString(hash.Sum(nil))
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
			return digest, fs.ErrExist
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
