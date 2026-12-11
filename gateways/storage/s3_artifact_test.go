package storage

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/require"
)

func TestS3NodeArtifactStoreConditionalPutAndDownload(t *testing.T) {
	const object = "publisher/node/1.0.0+build/node.zip"
	const contents = "synthetic staged archive"
	const modified = "Thu, 01 Jan 2026 00:00:00 GMT"
	ctx := context.Background()
	hash := sha256.Sum256([]byte(contents))
	digest := hex.EncodeToString(hash[:])

	var storedDigest string
	putAttempts := 0
	store := newTestS3NodeArtifactStore(s3ArtifactHTTPClient(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, "/test-bucket/"+object, req.URL.Path)
		switch req.Method {
		case http.MethodPut:
			putAttempts++
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			bodyHash := sha256.Sum256(body)
			require.Equal(t, int64(len(body)), req.ContentLength)
			require.Equal(t, "application/zip", req.Header.Get("Content-Type"))
			require.Equal(t, "*", req.Header.Get("If-None-Match"))
			require.Empty(t, req.Header.Get("X-Amz-Acl"))
			require.Equal(t, hex.EncodeToString(bodyHash[:]), req.Header.Get("X-Amz-Meta-Sha256"))
			require.Equal(t, base64.StdEncoding.EncodeToString(bodyHash[:]), req.Header.Get("X-Amz-Checksum-Sha256"))
			if putAttempts == 1 {
				return s3ArtifactResponse(http.StatusConflict, nil, "<Error><Code>ConditionalRequestConflict</Code></Error>"), nil
			}
			if storedDigest != "" {
				return s3ArtifactResponse(http.StatusPreconditionFailed, nil, "<Error><Code>PreconditionFailed</Code></Error>"), nil
			}
			storedDigest = req.Header.Get("X-Amz-Meta-Sha256")
			return s3ArtifactResponse(http.StatusOK, nil, ""), nil
		case http.MethodHead:
			headers := make(http.Header)
			headers.Set("Content-Length", strconv.Itoa(len(contents)))
			headers.Set("Last-Modified", modified)
			headers.Set("X-Amz-Meta-Sha256", storedDigest)
			return s3ArtifactResponse(http.StatusOK, headers, ""), nil
		case http.MethodGet:
			require.Contains(t, req.Header.Get("Authorization"), "Credential=test-key/")
			return s3ArtifactResponse(http.StatusOK, nil, contents), nil
		default:
			t.Fatalf("unexpected method: %s", req.Method)
			return nil, nil
		}
	}))

	archive := filepath.Join(t.TempDir(), "node.zip")
	require.NoError(t, os.WriteFile(archive, []byte(contents), 0600))
	require.NoError(t, store.Put(ctx, object, archive, digest))
	require.Equal(t, 2, putAttempts)
	require.NoError(t, store.Put(ctx, object, archive, digest))
	require.Equal(t, 3, putAttempts)

	const changed = "changed staged archive"
	changedHash := sha256.Sum256([]byte(changed))
	require.NoError(t, os.WriteFile(archive, []byte(changed), 0600))
	require.ErrorIs(t, store.Put(ctx, object, archive, hex.EncodeToString(changedHash[:])), fs.ErrExist)
	require.Equal(t, digest, storedDigest)

	result, err := store.Head(ctx, object)
	require.NoError(t, err)
	modifiedAt, err := http.ParseTime(modified)
	require.NoError(t, err)
	require.Equal(t, storedNodeArtifact{Size: int64(len(contents)), Digest: digest, LastModified: modifiedAt}, result)
	body, err := store.Open(ctx, object)
	require.NoError(t, err)
	data, err := io.ReadAll(body)
	require.NoError(t, err)
	require.NoError(t, body.Close())
	require.Equal(t, contents, string(data))

	download, err := store.DownloadURL(ctx, object)
	require.NoError(t, err)
	parsed, err := url.Parse(download)
	require.NoError(t, err)
	require.Equal(t, "/test-bucket/"+object, parsed.Path)
	require.Contains(t, parsed.EscapedPath(), "%2Bbuild")
	query := parsed.Query()
	require.Equal(t, "300", query.Get("X-Amz-Expires"))
	require.Contains(t, query.Get("X-Amz-Credential"), "test-key/")
	require.NotEmpty(t, query.Get("X-Amz-Signature"))
	require.Equal(t, "no-store", query.Get("response-cache-control"))
}

func TestS3NodeArtifactStoreHeadDistinguishesMissingObject(t *testing.T) {
	for _, test := range []struct {
		name         string
		objectStatus int
		bucketStatus int
		missing      bool
	}{
		{name: "missing key", objectStatus: http.StatusNotFound, bucketStatus: http.StatusOK, missing: true},
		{name: "missing bucket", objectStatus: http.StatusNotFound, bucketStatus: http.StatusNotFound},
		{name: "forbidden", objectStatus: http.StatusForbidden},
		{name: "unavailable", objectStatus: http.StatusServiceUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := newTestS3NodeArtifactStore(s3ArtifactHTTPClient(func(req *http.Request) (*http.Response, error) {
				require.Equal(t, http.MethodHead, req.Method)
				if strings.TrimSuffix(req.URL.Path, "/") == "/test-bucket" {
					require.NotZero(t, test.bucketStatus)
					return s3ArtifactResponse(test.bucketStatus, nil, ""), nil
				}
				return s3ArtifactResponse(test.objectStatus, nil, ""), nil
			}))
			_, err := store.Head(context.Background(), "publisher/node/1.0.0/node.zip")
			require.Error(t, err)
			if test.missing {
				require.ErrorIs(t, err, fs.ErrNotExist)
			} else {
				require.NotErrorIs(t, err, fs.ErrNotExist)
			}
		})
	}
}

type s3ArtifactHTTPClient func(*http.Request) (*http.Response, error)

func (f s3ArtifactHTTPClient) Do(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newTestS3NodeArtifactStore(httpClient aws.HTTPClient) *s3NodeArtifactStore {
	client := s3.New(s3.Options{
		BaseEndpoint: aws.String("https://s3.example.invalid"),
		Region:       "us-east-1",
		UsePathStyle: true,
		HTTPClient:   httpClient,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "test-key", SecretAccessKey: "test-secret"}, nil
		}),
		Retryer: retry.NewStandard(func(options *retry.StandardOptions) {
			options.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
		}),
	})
	return &s3NodeArtifactStore{bucket: "test-bucket", client: client, presign: s3.NewPresignClient(client)}
}

func s3ArtifactResponse(status int, headers http.Header, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     headers,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}
