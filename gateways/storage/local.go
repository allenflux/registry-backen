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
	"time"

	"registry-backend/config"
)

const (
	LocalArtifactPath = "/artifacts"
	uploadLifetime    = 15 * time.Minute
	maxArtifactBytes  = 512 << 20
)

type localStorage struct {
	dir, bucket string
	baseURL     *url.URL
	key         []byte
}

var _ StorageService = (*localStorage)(nil)
var _ http.Handler = (*localStorage)(nil)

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
	if err := writeArtifact(target, file); err != nil {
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
	if err := writeArtifact(path, body); err != nil {
		var tooLarge *http.MaxBytesError
		switch {
		case errors.As(err, &tooLarge):
			http.Error(w, "node archive exceeds the size limit", http.StatusRequestEntityTooLarge)
		case errors.Is(err, fs.ErrExist):
			http.Error(w, "node archive already exists", http.StatusConflict)
		default:
			http.Error(w, "could not store node archive", http.StatusInternalServerError)
		}
		return
	}
	w.WriteHeader(http.StatusOK)
}

func writeArtifact(path string, source io.Reader) error {
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".upload-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if _, err := io.Copy(tmp, source); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// Link publishes a complete archive and fails if the version already exists.
	return os.Link(tmp.Name(), path)
}
