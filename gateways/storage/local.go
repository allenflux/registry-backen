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
	"sync"
	"syscall"
	"time"

	"registry-backend/config"

	"github.com/rs/zerolog/log"
)

const (
	LocalArtifactPath = "/artifacts"
	uploadLifetime    = 15 * time.Minute
	artifactWarmupTTL = 45 * time.Second
	maxArtifactBytes  = 512 << 20
	checksumHeader    = "X-Checksum-Sha256"
)

type localStorage struct {
	dir, bucket     string
	mirrorDir       string
	baseURL         *url.URL
	key             []byte
	objectStore     nodeArtifactObjectStore
	cache           *artifactCache
	onPublish       func(context.Context, string) error
	onRestore       func(context.Context, string, time.Time) error
	onCreateRestore func(context.Context, string, time.Time) error
	warming         *sync.Map
}

type invalidNodeZIP struct{ error }

var (
	errArtifactTooLarge = errors.New("node archive exceeds the size limit")
	errArtifactChecksum = errors.New("S3 node archive does not match its recorded length or SHA-256")
	// ErrRestoreConflict indicates that a signed restore can no longer change the package.
	ErrRestoreConflict = errors.New("package changed after this restore was requested; register the upload again")
	// ErrRestoreOriginalMissing indicates that previously published bytes cannot be recovered.
	ErrRestoreOriginalMissing = errors.New("original ZIP is unavailable; publish a new version")
)

var _ StorageService = (*localStorage)(nil)
var _ http.Handler = (*localStorage)(nil)

// LocalArtifactHandler receives and serves self-hosted ZIPs, finalizing the release after validation.
func LocalArtifactHandler(files StorageService, onPublish func(context.Context, string) error,
	onRestore, onCreateRestore func(context.Context, string, time.Time) error,
) http.Handler {
	local, ok := files.(*localStorage)
	if !ok {
		return nil
	}
	configured := *local
	configured.onPublish = onPublish
	configured.onRestore = onRestore
	configured.onCreateRestore = onCreateRestore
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
	dir := filepath.Clean(cfg.NodePackStorageDir)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return nil, fmt.Errorf("create local artifact directory: %w", err)
	}
	mirrorDir := cfg.NodePackMirrorDir
	if mirrorDir == "" || filepath.Clean(mirrorDir) == dir {
		mirrorDir = filepath.Join(dir, ".s3-cache")
	} else {
		mirrorDir = filepath.Clean(mirrorDir)
	}
	cacheLimit := cfg.NodePackCacheMaxBytes
	if cacheLimit == 0 {
		cacheLimit = config.DefaultNodePackCacheMaxBytes
	}
	var cache *artifactCache
	if err := os.MkdirAll(mirrorDir, 0750); err != nil {
		log.Warn().Err(err).Msg("Could not create local node artifact cache")
	} else {
		primary, primaryErr := os.Stat(dir)
		mirror, mirrorErr := os.Stat(mirrorDir)
		if primaryErr == nil && mirrorErr == nil && !os.SameFile(primary, mirror) {
			var err error
			cache, err = newArtifactCache(mirrorDir, cacheLimit)
			if err != nil {
				log.Warn().Err(err).Msg("Could not prepare local node artifact cache")
			}
		}
	}
	// Give signing a distinct key from the existing admin token use of JWT_SECRET.
	key := hmac.New(sha256.New, []byte(cfg.JWTSecret))
	key.Write([]byte("registry-local-artifact-v1"))
	return &localStorage{
		dir: dir, mirrorDir: mirrorDir, bucket: cfg.CloudStorageBucketName,
		baseURL: base, key: key.Sum(nil), warming: &sync.Map{}, cache: cache,
	}, nil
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

func (s *localStorage) sign(object, expires, restore string) []byte {
	mac := hmac.New(sha256.New, s.key)
	fmt.Fprintf(mac, "%s\n%s\n%s", http.MethodPut, expires, object)
	if restore != "" {
		fmt.Fprintf(mac, "\nrestore:%s", restore)
	}
	return mac.Sum(nil)
}

func (s *localStorage) GenerateSignedURL(bucket, object string) (string, error) {
	return s.signedUploadURL(bucket, object, "")
}

func (s *localStorage) GenerateRestoreSignedURL(bucket, object string, deletedAt time.Time) (string, error) {
	return s.signedUploadURL(bucket, object, strconv.FormatInt(deletedAt.UnixNano(), 10))
}

func (s *localStorage) signedUploadURL(bucket, object, restore string) (string, error) {
	if _, err := s.path(bucket, object); err != nil {
		return "", err
	}
	expires := strconv.FormatInt(time.Now().Add(uploadLifetime).Unix(), 10)
	u := s.objectURL(object)
	query := url.Values{"expires": {expires}, "signature": {hex.EncodeToString(s.sign(object, expires, restore))}}
	if restore != "" {
		query.Set("restore", restore)
	}
	u.RawQuery = query.Encode()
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
	if _, err := s.writeArtifact(ctx, target, object, file, false, nil); err != nil {
		return "", err
	}
	return s.objectURL(object).String(), nil
}

func (s *localStorage) GetFileUrl(ctx context.Context, bucket, object string) (string, error) {
	path, err := s.path(bucket, object)
	if err != nil {
		return "", err
	}
	found, err := s.findLocalArtifact(path, object)
	if found != "" {
		return s.objectURL(object).String(), nil
	}
	if s.objectStore == nil {
		if err != nil {
			return "", err
		}
		return "", fs.ErrNotExist
	}
	if _, err := s.objectStore.Head(ctx, object); err != nil {
		return "", err
	}
	return s.objectURL(object).String(), nil
}

func (s *localStorage) localArtifactPaths(path, object string) []string {
	mirrorPath := filepath.Join(s.mirrorDir, filepath.FromSlash(object))
	if mirrorPath == path {
		return []string{path}
	}
	return []string{path, mirrorPath}
}

func (s *localStorage) findLocalArtifact(path, object string) (string, error) {
	return findLocalArtifact(s.localArtifactPaths(path, object)...)
}

func findLocalArtifact(paths ...string) (string, error) {
	var diskErr error
	for _, candidate := range paths {
		info, err := os.Stat(candidate)
		if err == nil && info.Mode().IsRegular() {
			return candidate, nil
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			diskErr = err
		}
	}
	return "", diskErr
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
	var diskErr error
	for _, candidate := range s.localArtifactPaths(path, object) {
		var cache *artifactCache
		if candidate != path {
			cache = s.cache
		}
		served, err := serveDiskArtifact(w, r, candidate, cache)
		if served {
			return
		}
		if err != nil {
			diskErr = err
		}
	}
	if diskErr != nil {
		log.Ctx(r.Context()).Warn().Err(diskErr).Str("artifact", object).Msg("Could not read local node archive")
		if s.objectStore == nil {
			http.Error(w, "could not read local node archive", http.StatusInternalServerError)
			return
		}
	}
	s.serveStoredArtifact(w, r, object)
}

func openDiskArtifact(path string, cache *artifactCache) (*os.File, fs.FileInfo, string, error) {
	if cache != nil {
		cache.mu.Lock()
		defer cache.mu.Unlock()
	}
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, "", nil
	}
	if err != nil {
		return nil, nil, "", err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		return nil, nil, "", err
	}
	digest, err := readArtifactChecksum(path)
	if err != nil {
		file.Close()
		return nil, nil, "", err
	}
	if cache != nil {
		cache.touch(path)
	}
	return file, info, digest, nil
}

func serveDiskArtifact(w http.ResponseWriter, r *http.Request, path string, cache *artifactCache) (bool, error) {
	file, info, digest, err := openDiskArtifact(path, cache)
	if file == nil {
		return false, err
	}
	defer file.Close()
	if digest != "" {
		w.Header().Set(checksumHeader, digest)
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, "node.zip", info.ModTime(), file)
	return true, nil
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
		mirrorPath := filepath.Join(s.mirrorDir, filepath.FromSlash(object))
		if err := s.warmArtifact(ctx, object, mirrorPath, artifact); errors.Is(err, errArtifactChecksum) {
			log.Ctx(ctx).Error().Err(err).Str("artifact", object).Msg("S3 node archive failed integrity verification")
			http.Error(w, "node archive failed integrity verification", http.StatusBadGateway)
			return
		} else if err != nil {
			log.Ctx(ctx).Warn().Err(err).Str("artifact", object).Msg("Could not fill the local ZIP mirror")
		} else if served, _ := serveDiskArtifact(w, r, mirrorPath, s.cache); served {
			return
		}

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
	restore := query.Get("restore")
	expiry, err := strconv.ParseInt(expires, 10, 64)
	sig, sigErr := hex.DecodeString(query.Get("signature"))
	if err != nil || expiry <= time.Now().Unix() || sigErr != nil || !hmac.Equal(sig, s.sign(object, expires, restore)) {
		http.Error(w, "invalid upload signature", http.StatusForbidden)
		return
	}
	var deletedAt time.Time
	if restore != "" {
		value, err := strconv.ParseInt(restore, 10, 64)
		if err != nil || s.onRestore == nil {
			http.Error(w, "invalid restore upload", http.StatusForbidden)
			return
		}
		deletedAt = time.Unix(0, value)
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
	var beforeCreate func() error
	if restore != "" {
		beforeCreate = func() error {
			if s.onCreateRestore == nil {
				return ErrRestoreConflict
			}
			return s.onCreateRestore(r.Context(), object, deletedAt)
		}
	}
	digest, err := s.writeArtifact(r.Context(), path, object, body, true, beforeCreate)
	if err != nil {
		var tooLarge *http.MaxBytesError
		var invalid invalidNodeZIP
		switch {
		case errors.As(err, &tooLarge) || errors.Is(err, errArtifactTooLarge):
			http.Error(w, errArtifactTooLarge.Error(), http.StatusRequestEntityTooLarge)
		case errors.Is(err, ErrRestoreOriginalMissing) || errors.Is(err, ErrRestoreConflict):
			http.Error(w, err.Error(), http.StatusGone)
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
	if restore != "" {
		if err := s.verifyRestoreArchive(r.Context(), path, object, digest); err != nil {
			var invalid invalidNodeZIP
			if errors.As(err, &invalid) {
				http.Error(w, invalid.Error(), http.StatusBadRequest)
			} else {
				log.Ctx(r.Context()).Error().Err(err).Str("artifact", object).Msg("Could not verify stored ZIP for restore")
				http.Error(w, "could not verify stored node archive", http.StatusInternalServerError)
			}
			return
		}
		err = s.onRestore(r.Context(), object, deletedAt)
	} else if s.onPublish != nil {
		err = s.onPublish(r.Context(), object)
	}
	if errors.Is(err, ErrRestoreConflict) {
		http.Error(w, ErrRestoreConflict.Error(), http.StatusGone)
		return
	}
	if err != nil {
		http.Error(w, "could not finalize node version", http.StatusInternalServerError)
		return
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
	if existing == "" {
		file, err := os.Open(path)
		if err != nil {
			return "", err
		}
		defer file.Close()
		existing, err = archiveChecksum(file)
		if err != nil {
			return "", err
		}
	}
	return matchArchiveChecksum(existing, digest, source)
}

func archiveChecksum(file io.Reader) (string, error) {
	hash := sha256.New()
	size, err := io.Copy(hash, io.LimitReader(file, maxArtifactBytes+1))
	if err != nil {
		return "", err
	}
	if size > maxArtifactBytes {
		return "", errArtifactTooLarge
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func matchArchiveChecksum(existing, digest string, source io.Reader) (string, error) {
	if existing == "" {
		return "", fs.ErrExist
	}
	if digest == "" {
		var err error
		digest, err = archiveChecksum(source)
		if err != nil {
			return "", err
		}
	}
	if digest != existing {
		return "", fs.ErrExist
	}
	return digest, nil
}

func (s *localStorage) verifyRestoreArchive(ctx context.Context, path, object, wantDigest string) error {
	stored := path
	if s.objectStore == nil {
		var err error
		stored, err = s.findLocalArtifact(path, object)
		if err != nil {
			return err
		}
		if stored == "" {
			return fs.ErrNotExist
		}
	}
	file, err := os.Open(stored)
	if errors.Is(err, fs.ErrNotExist) && s.objectStore != nil {
		// writeArtifact already validated the matching ZIP. The mirror is a
		// bounded cache, so check the durable object when it isn't on disk.
		artifact, err := s.objectStore.Head(ctx, object)
		if err != nil {
			return err
		}
		if !strings.EqualFold(artifact.Digest, wantDigest) {
			return errArtifactChecksum
		}
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	digest, err := archiveChecksum(file)
	if err != nil {
		return err
	}
	if digest != wantDigest {
		return errors.New("stored node ZIP does not match the upload")
	}
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if err := validateNodeZIP(file, info.Size(), object); err != nil {
		return invalidNodeZIP{err}
	}
	return nil
}

func (s *localStorage) writeArtifact(ctx context.Context, path, object string, source io.Reader, allowRetry bool, beforeCreate func() error) (string, error) {
	paths := []string{path}
	if s.objectStore == nil {
		paths = s.localArtifactPaths(path, object)
	}
	existing, err := findLocalArtifact(paths...)
	if err != nil {
		return "", err
	}
	if existing != "" {
		digest, err := matchExistingLocalArchive(existing, "", source, allowRetry)
		if err != nil || s.objectStore == nil {
			return digest, err
		}
		remote, err := s.objectStore.Head(ctx, object)
		if err == nil {
			info, err := os.Stat(existing)
			if err != nil {
				return "", err
			}
			if remote.Size != info.Size() || !strings.EqualFold(remote.Digest, digest) {
				return "", fs.ErrExist
			}
			return digest, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		// This archive might have been published on disk before S3 was enabled.
		if err := s.objectStore.Put(ctx, object, existing, digest); err != nil {
			return "", err
		}
		return digest, nil
	}

	var expected *storedNodeArtifact
	remoteExists := false
	if s.objectStore != nil {
		existing, err := s.objectStore.Head(ctx, object)
		switch {
		case err == nil:
			expected = &existing
			remoteExists = true
		case errors.Is(err, fs.ErrNotExist):
			// If a remote object has disappeared, an existing cached copy
			// still pins the bytes allowed at that coordinate.
			mirrorPath := filepath.Join(s.mirrorDir, filepath.FromSlash(object))
			file, info, digest, err := openDiskArtifact(mirrorPath, s.cache)
			if err != nil {
				log.Ctx(ctx).Warn().Err(err).Str("artifact", object).Msg("Could not read cache metadata during node upload")
			}
			if file != nil {
				file.Close()
				expected = &storedNodeArtifact{Size: info.Size(), Digest: digest}
			}
		default:
			return "", err
		}
		if expected != nil && (!allowRetry || expected.Digest == "") {
			return "", fs.ErrExist
		}
	}

	staged, err := stageNodeArchive(s.dir, object, source, maxArtifactBytes, expected)
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staged.dir)
	if expected == nil && beforeCreate != nil {
		if err := beforeCreate(); err != nil {
			return "", err
		}
	}
	if s.objectStore != nil {
		if !remoteExists {
			if err := s.objectStore.Put(ctx, object, staged.path(), staged.digest); err != nil {
				return "", err
			}
		}
		if s.cache != nil {
			path := filepath.Join(s.mirrorDir, filepath.FromSlash(object))
			if err := s.cache.copyArchive(staged, path); err != nil {
				log.Ctx(ctx).Warn().Err(err).Str("artifact", object).Msg("Could not cache uploaded node archive")
			}
		}
		return staged.digest, nil
	}
	if err := staged.publish(path, allowRetry); err != nil {
		return "", err
	}
	return staged.digest, nil
}

func (s *localStorage) warmArtifact(ctx context.Context, object, path string, artifact storedNodeArtifact) error {
	digestBytes, err := hex.DecodeString(artifact.Digest)
	if err != nil || len(digestBytes) != sha256.Size || artifact.Size < 1 || artifact.Size > maxArtifactBytes ||
		!s.cache.fits(artifact.Size) {
		return nil
	}
	if _, warming := s.warming.LoadOrStore(object, struct{}{}); warming {
		return nil
	}
	defer s.warming.Delete(object)
	if _, err := os.Stat(path); err == nil {
		return nil
	}

	warmCtx, cancel := context.WithTimeout(ctx, artifactWarmupTTL)
	defer cancel()
	archive, err := s.objectStore.Open(warmCtx, object)
	if err != nil {
		return err
	}
	defer archive.Close()
	staged, err := stageNodeArchive(s.mirrorDir, object, archive, artifact.Size, &artifact)
	var invalid invalidNodeZIP
	if errors.Is(err, fs.ErrExist) || errors.Is(err, errArtifactTooLarge) || errors.As(err, &invalid) {
		return errArtifactChecksum
	}
	if err != nil {
		return err
	}
	defer os.RemoveAll(staged.dir)
	if !artifact.LastModified.IsZero() {
		if err := os.Chtimes(staged.path(), artifact.LastModified, artifact.LastModified); err != nil {
			return err
		}
	}
	return s.cache.publish(staged, path, artifact.Size)
}

type stagedNodeArchive struct {
	dir, digest string
}

func (s stagedNodeArchive) path() string {
	return filepath.Join(s.dir, "node.zip")
}

func stageNodeArchive(root, object string, source io.Reader, limit int64, expected *storedNodeArtifact) (stagedNodeArchive, error) {
	// Stage outside the served path hierarchy, on the same filesystem as the final version.
	stage, err := os.MkdirTemp(root, ".upload-*")
	if err != nil {
		return stagedNodeArchive{}, err
	}
	staged := stagedNodeArchive{dir: stage}
	complete := false
	defer func() {
		if !complete {
			os.RemoveAll(stage)
		}
	}()
	archive, err := os.OpenFile(staged.path(), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return stagedNodeArchive{}, err
	}
	defer archive.Close()
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(archive, hash), io.LimitReader(source, limit+1))
	if err != nil {
		return stagedNodeArchive{}, err
	}
	if size > limit {
		return stagedNodeArchive{}, errArtifactTooLarge
	}
	staged.digest = hex.EncodeToString(hash.Sum(nil))
	if expected != nil && (size != expected.Size || !strings.EqualFold(staged.digest, expected.Digest)) {
		return stagedNodeArchive{}, fs.ErrExist
	}
	if err := validateNodeZIP(archive, size, object); err != nil {
		return stagedNodeArchive{}, invalidNodeZIP{err}
	}
	if err := archive.Sync(); err != nil {
		return stagedNodeArchive{}, err
	}
	if err := archive.Close(); err != nil {
		return stagedNodeArchive{}, err
	}
	if err := writeArtifactChecksum(staged.path()+".sha256", staged.digest); err != nil {
		return stagedNodeArchive{}, err
	}
	complete = true
	return staged, nil
}

func (s stagedNodeArchive) publish(path string, allowRetry bool) error {
	versionDir := filepath.Dir(path)
	if err := os.MkdirAll(filepath.Dir(versionDir), 0750); err != nil {
		return err
	}
	// Publish both files together. Rename cannot replace a non-empty version directory.
	if err := os.Rename(s.dir, versionDir); err != nil {
		if errors.Is(err, fs.ErrExist) || errors.Is(err, syscall.ENOTEMPTY) {
			_, err := matchExistingLocalArchive(path, s.digest, nil, allowRetry)
			return err
		}
		return err
	}
	return nil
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
