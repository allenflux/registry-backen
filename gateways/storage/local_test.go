package storage

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"registry-backend/config"
)

func TestLocalArtifactPublication(t *testing.T) {
	base, err := url.Parse("https://registry.example.test/artifacts")
	if err != nil {
		t.Fatal(err)
	}
	files, err := newLocalStorage(&config.Config{
		NodePackBaseURL:        base,
		NodePackStorageDir:     t.TempDir(),
		CloudStorageBucketName: "packs",
		JWTSecret:              strings.Repeat("test", 8),
	})
	if err != nil {
		t.Fatal(err)
	}
	const object = "team/node/1.0.0+build.1/node.zip"
	original := string(validLocalNodeZIP(t, "team", "node", "1.0.0+build.1"))
	uploadURL, err := files.GenerateSignedURL("packs", object)
	if err != nil {
		t.Fatal(err)
	}
	finalizeAttempts := 0
	handler := LocalArtifactHandler(files, func(_ context.Context, publishedObject string) error {
		if publishedObject != object {
			t.Fatalf("expected to finalize %q, got %q", object, publishedObject)
		}
		finalizeAttempts++
		if finalizeAttempts == 1 {
			return errors.New("database unavailable")
		}
		return nil
	}, nil, nil)
	downloadURL := base.String() + "/" + object
	request := func(method, uri, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, uri, strings.NewReader(body))
		if method == http.MethodPut {
			req.Header.Set("Content-Type", "application/zip")
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	for _, step := range []struct {
		method, uri, body string
		want              int
	}{
		{http.MethodGet, downloadURL, "", http.StatusNotFound},
		{http.MethodPut, downloadURL, "unsigned archive", http.StatusForbidden},
		{http.MethodPut, uploadURL, original, http.StatusInternalServerError},
		{http.MethodPut, uploadURL, original, http.StatusOK},
		{http.MethodPut, uploadURL, "replacement", http.StatusConflict},
	} {
		if response := request(step.method, step.uri, step.body); response.Code != step.want {
			t.Fatalf("%s: want %d, got %d: %s", step.method, step.want, response.Code, response.Body)
		}
	}
	response := request(http.MethodGet, downloadURL, "")
	if response.Code != http.StatusOK || response.Body.String() != original {
		t.Fatalf("download did not return the uploaded artifact: HTTP %d", response.Code)
	}
	if finalizeAttempts != 2 {
		t.Fatalf("want two finalization attempts, got %d", finalizeAttempts)
	}
}
