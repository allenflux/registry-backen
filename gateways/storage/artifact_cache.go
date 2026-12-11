package storage

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const artifactChecksumSize = 65 // SHA-256 in hexadecimal followed by a newline

type cachedArtifact struct {
	path     string
	bytes    int64
	accessed time.Time
}

// artifactCache owns only S3-backed copies in its separate directory.
type artifactCache struct {
	dir      string
	maxBytes int64
	mu       sync.Mutex
	bytes    int64
	entries  map[string]cachedArtifact
}

func newArtifactCache(dir string, maxBytes int64) (*artifactCache, error) {
	c := &artifactCache{dir: dir, maxBytes: maxBytes, entries: make(map[string]cachedArtifact)}
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && path != dir && strings.HasPrefix(entry.Name(), ".") {
			return filepath.SkipDir
		}
		if entry.Name() != "node.zip" || !entry.Type().IsRegular() {
			return nil
		}
		relative, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if strings.Count(filepath.ToSlash(relative), "/") != 3 {
			return nil
		}
		archive, err := entry.Info()
		if err != nil {
			return err
		}
		checksum, err := os.Lstat(path + ".sha256")
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if checksum.Mode().IsRegular() {
			c.remember(path, archive.Size()+checksum.Size(), checksum.ModTime())
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return c, nil
}

func (c *artifactCache) fits(archiveBytes int64) bool {
	return c != nil && archiveBytes <= c.maxBytes-artifactChecksumSize
}

func (c *artifactCache) remember(path string, size int64, accessed time.Time) {
	c.bytes -= c.entries[path].bytes
	c.entries[path] = cachedArtifact{path: path, bytes: size, accessed: accessed}
	c.bytes += size
}

// touch is called while opening the cached ZIP and checksum under the cache lock.
// The checksum's mtime persists recency without changing the ZIP's Last-Modified.
func (c *artifactCache) touch(path string) {
	if entry, ok := c.entries[path]; ok {
		now := time.Now()
		_ = os.Chtimes(path+".sha256", now, now)
		entry.accessed = now
		c.entries[path] = entry
	}
}

// trim removes least recently accessed pairs until room is available. Callers
// hold mu and never use this method on the primary artifact directory.
func (c *artifactCache) trim(room int64) error {
	if c.bytes <= c.maxBytes-room {
		return nil
	}
	entries := make([]cachedArtifact, 0, len(c.entries))
	for _, entry := range c.entries {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].accessed.Equal(entries[j].accessed) {
			return entries[i].path < entries[j].path
		}
		return entries[i].accessed.Before(entries[j].accessed)
	})

	for _, entry := range entries {
		if err := c.remove(entry.path); err != nil {
			return err
		}
		delete(c.entries, entry.path)
		c.bytes -= entry.bytes
		if c.bytes <= c.maxBytes-room {
			break
		}
	}
	return nil
}

func (c *artifactCache) remove(path string) error {
	versionDir := filepath.Dir(path)
	entries, err := os.ReadDir(versionDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || (entry.Name() != "node.zip" && entry.Name() != "node.zip.sha256") {
			return errors.New("cache directory contains files outside its ZIP and checksum pair")
		}
	}
	// Move both paths out of the served namespace together. In-flight readers
	// still hold an open file descriptor.
	discard, err := os.MkdirTemp(c.dir, ".evict-*")
	if err != nil {
		return err
	}
	if err := os.Rename(versionDir, filepath.Join(discard, "archive")); err != nil {
		_ = os.Remove(discard)
		return err
	}
	return os.RemoveAll(discard)
}

func (c *artifactCache) publish(staged stagedNodeArchive, path string, archiveBytes int64) error {
	if !c.fits(archiveBytes) {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if existing, ok := c.entries[path]; ok {
		if _, err := os.Stat(path); err == nil {
			return staged.publish(path, true)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		delete(c.entries, path)
		c.bytes -= existing.bytes
	}
	size := archiveBytes + artifactChecksumSize
	if err := c.trim(size); err != nil {
		return err
	}
	if err := staged.publish(path, true); err != nil {
		return err
	}
	c.remember(path, size, time.Now())
	return nil
}

// copyArchive stages an already verified ZIP on the cache filesystem. Uploads
// stage in the primary directory so an unavailable cache cannot block S3 writes.
func (c *artifactCache) copyArchive(source stagedNodeArchive, path string) error {
	archive, err := os.Open(source.path())
	if err != nil {
		return err
	}
	defer archive.Close()
	info, err := archive.Stat()
	if err != nil {
		return err
	}
	if !c.fits(info.Size()) {
		return nil
	}
	dir, err := os.MkdirTemp(c.dir, ".upload-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	staged := stagedNodeArchive{dir: dir, digest: source.digest}
	destination, err := os.OpenFile(staged.path(), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(destination, archive)
	if copyErr == nil {
		copyErr = destination.Sync()
	}
	closeErr := destination.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return err
	}
	if err := writeArtifactChecksum(staged.path()+".sha256", staged.digest); err != nil {
		return err
	}
	return c.publish(staged, path, info.Size())
}
