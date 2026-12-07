package storage

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"registry-backend/config"
)

type localZIPEntry struct {
	name string
	body string
	mode fs.FileMode
}

func localNodeZIPEntries(publisher, node, version string) []localZIPEntry {
	return []localZIPEntry{
		{name: "__init__.py", body: "NODE_CLASS_MAPPINGS = {}\n"},
		{name: "pyproject.toml", body: fmt.Sprintf(
			"[project]\nname = %q\nversion = %q\n\n[tool.comfy]\nPublisherId = %q\n",
			node, version, publisher,
		)},
		{name: "native/_implementation.so", body: "\x00test native data\xff"},
	}
}

func makeLocalZIP(t *testing.T, entries []localZIPEntry) []byte {
	t.Helper()
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	for _, entry := range entries {
		header := &zip.FileHeader{Name: entry.name, Method: zip.Store}
		if entry.mode != 0 {
			header.SetMode(entry.mode)
		}
		file, err := writer.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write([]byte(entry.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()
}

func validLocalNodeZIP(t *testing.T, publisher, node, version string) []byte {
	t.Helper()
	return makeLocalZIP(t, localNodeZIPEntries(publisher, node, version))
}

func TestLocalZIPValidationAndChecksum(t *testing.T) {
	const (
		publisher = "team"
		node      = "test-node"
		version   = "1.0.0"
		object    = publisher + "/" + node + "/" + version + "/node.zip"
	)

	valid := validLocalNodeZIP(t, publisher, node, version)
	sum := sha256.Sum256(valid)
	digest := hex.EncodeToString(sum[:])
	corrupt := bytes.Clone(valid)
	corruptEntry := bytes.Index(corrupt, []byte("test native data"))
	if corruptEntry < 0 {
		t.Fatal("uncompressed ZIP fixture is missing test native data")
	}
	corrupt[corruptEntry] ^= 1

	withEntry := func(entry localZIPEntry) []byte {
		return makeLocalZIP(t, append(localNodeZIPEntries(publisher, node, version), entry))
	}
	badManifest := localNodeZIPEntries(publisher, node, version)
	badManifest[1].body = "[project"
	wrongKey := localNodeZIPEntries(publisher, node, version)
	wrongKey[1].body = strings.Replace(wrongKey[1].body, "PublisherId", "publisherid", 1)
	oversizedManifest := localNodeZIPEntries(publisher, node, version)
	oversizedManifest[1].body += "#" + strings.Repeat(" ", maxNodeManifestBytes)
	invalid := []struct {
		name string
		body []byte
	}{
		{"malformed archive", []byte("this is not a valid ZIP")},
		{"corrupt entry CRC", corrupt},
		{"relative path outside its directory", withEntry(localZIPEntry{name: "native/../alias", body: "file"})},
		{"absolute path", withEntry(localZIPEntry{name: "/alias", body: "file"})},
		{"backslash path", withEntry(localZIPEntry{name: "native\\alias", body: "file"})},
		{"symbolic link", withEntry(localZIPEntry{name: "native/alias", body: "_implementation.so", mode: fs.ModeSymlink | 0o777})},
		{"duplicate entry", withEntry(localZIPEntry{name: "native/_implementation.so", body: "duplicate"})},
		{"file and directory collision", withEntry(localZIPEntry{name: "native", body: "file"})},
		{"root install hook", withEntry(localZIPEntry{name: "install.py", body: "# hook\n"})},
		{"missing entry point", makeLocalZIP(t, localNodeZIPEntries(publisher, node, version)[1:])},
		{"missing manifest", makeLocalZIP(t, localNodeZIPEntries(publisher, node, version)[:1])},
		{"invalid manifest", makeLocalZIP(t, badManifest)},
		{"incorrect TOML key casing", makeLocalZIP(t, wrongKey)},
		{"oversized manifest", makeLocalZIP(t, oversizedManifest)},
		{"wrong publisher", validLocalNodeZIP(t, "other-team", node, version)},
		{"wrong node", validLocalNodeZIP(t, publisher, "other-node", version)},
		{"wrong version", validLocalNodeZIP(t, publisher, node, "1.0.1")},
	}
	for _, fixture := range invalid {
		t.Run(fixture.name, func(t *testing.T) {
			base, err := url.Parse("https://registry.example.test/artifacts")
			if err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{
				NodePackBaseURL:        base,
				NodePackStorageDir:     t.TempDir(),
				CloudStorageBucketName: "packs",
				JWTSecret:              strings.Repeat("test", 8),
			}
			files, err := newLocalStorage(cfg)
			if err != nil {
				t.Fatal(err)
			}
			uploadURL, err := files.GenerateSignedURL(cfg.CloudStorageBucketName, object)
			if err != nil {
				t.Fatal(err)
			}
			downloadURL := files.objectURL(object).String()
			request := func(method, address string, body []byte) *httptest.ResponseRecorder {
				req := httptest.NewRequest(method, address, bytes.NewReader(body))
				if method == http.MethodPut {
					req.Header.Set("Content-Type", "application/zip")
				}
				rec := httptest.NewRecorder()
				files.ServeHTTP(rec, req)
				return rec
			}

			if rec := request(http.MethodPut, uploadURL, fixture.body); rec.Code != http.StatusBadRequest {
				t.Fatalf("invalid ZIP accepted: got HTTP %d, body %q", rec.Code, rec.Body)
			}
			if rec := request(http.MethodGet, downloadURL, nil); rec.Code != http.StatusNotFound {
				t.Fatalf("invalid ZIP is downloadable: got HTTP %d", rec.Code)
			}
			rec := request(http.MethodPut, uploadURL, valid)
			if rec.Code != http.StatusOK || rec.Header().Get("X-Checksum-Sha256") != digest {
				t.Fatalf("retry did not publish ZIP with the expected digest: got HTTP %d, digest %q, body %q",
					rec.Code, rec.Header().Get("X-Checksum-Sha256"), rec.Body)
			}

			// A fresh storage instance must return the metadata written by the upload.
			files, err = newLocalStorage(cfg)
			if err != nil {
				t.Fatal(err)
			}
			rec = request(http.MethodHead, downloadURL, nil)
			if rec.Code != http.StatusOK || rec.Header().Get("X-Checksum-Sha256") != digest {
				t.Fatalf("HEAD did not return the stored digest: got HTTP %d, digest %q",
					rec.Code, rec.Header().Get("X-Checksum-Sha256"))
			}
			rec = request(http.MethodGet, downloadURL, nil)
			if rec.Code != http.StatusOK || rec.Header().Get("X-Checksum-Sha256") != digest || !bytes.Equal(rec.Body.Bytes(), valid) {
				t.Fatalf("GET did not return the original ZIP with its digest: got HTTP %d, digest %q",
					rec.Code, rec.Header().Get("X-Checksum-Sha256"))
			}
		})
	}
}
