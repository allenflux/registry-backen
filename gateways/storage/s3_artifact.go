package storage

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

const (
	s3ArtifactDigestMetadata = "sha256"
	s3ArtifactDownloadTTL    = 5 * time.Minute
)

type nodeArtifactObjectStore interface {
	Put(ctx context.Context, object, archivePath, digest string) error
	Head(ctx context.Context, object string) (storedNodeArtifact, error)
	Open(ctx context.Context, object string) (io.ReadCloser, error)
	DownloadURL(ctx context.Context, object string) (string, error)
}

type storedNodeArtifact struct {
	Size         int64
	Digest       string
	LastModified time.Time
}

type s3NodeArtifactStore struct {
	bucket  string
	client  *s3.Client
	presign *s3.PresignClient
}

func newS3NodeArtifactStore(ctx context.Context, bucket string) (nodeArtifactObjectStore, error) {
	if bucket == "" {
		return nil, errors.New("S3 artifact bucket is required")
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load AWS SDK configuration: %w", err)
	}
	if cfg.Region == "" {
		return nil, errors.New("S3 artifact storage requires an AWS region (set AWS_REGION or configure an AWS profile)")
	}
	client := s3.NewFromConfig(cfg)
	return &s3NodeArtifactStore{bucket: bucket, client: client, presign: s3.NewPresignClient(client)}, nil
}

func (s *s3NodeArtifactStore) Put(ctx context.Context, object, archivePath, digest string) error {
	hash, err := hex.DecodeString(digest)
	if err != nil || len(hash) != sha256.Size {
		return errors.New("invalid node archive SHA-256")
	}
	digest = hex.EncodeToString(hash)
	archive, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("open staged node archive: %w", err)
	}
	defer archive.Close()

	info, err := archive.Stat()
	if err != nil {
		return fmt.Errorf("stat staged node archive: %w", err)
	}
	_, err = s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:            aws.String(s.bucket),
		Key:               aws.String(object),
		Body:              archive,
		ContentLength:     aws.Int64(info.Size()),
		ContentType:       aws.String("application/zip"),
		IfNoneMatch:       aws.String("*"),
		Metadata:          map[string]string{s3ArtifactDigestMetadata: digest},
		ChecksumAlgorithm: types.ChecksumAlgorithmSha256,
		ChecksumSHA256:    aws.String(base64.StdEncoding.EncodeToString(hash)),
	}, func(options *s3.Options) {
		options.Retryer = retry.AddWithErrorCodes(options.Retryer, "ConditionalRequestConflict")
	})
	if err == nil {
		return nil
	}
	if code := s3ErrorCode(err); code != "PreconditionFailed" {
		return fmt.Errorf("put S3 node archive: %w", err)
	}

	existing, err := s.Head(ctx, object)
	if err != nil {
		return fmt.Errorf("verify existing S3 node archive after conditional write: %w", err)
	}
	if existing.Digest == digest && existing.Size == info.Size() {
		return nil
	}
	return fs.ErrExist
}

func (s *s3NodeArtifactStore) Head(ctx context.Context, object string) (storedNodeArtifact, error) {
	output, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(object),
	})
	if err != nil {
		switch s3ErrorCode(err) {
		case "NoSuchKey":
			return storedNodeArtifact{}, fs.ErrNotExist
		case "NotFound":
			// A generic HeadObject 404 can also mean that the bucket is missing.
			if _, bucketErr := s.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(s.bucket)}); bucketErr != nil {
				return storedNodeArtifact{}, fmt.Errorf("verify S3 artifact bucket after a 404: %w", bucketErr)
			}
			return storedNodeArtifact{}, fs.ErrNotExist
		default:
			return storedNodeArtifact{}, fmt.Errorf("head S3 node archive: %w", err)
		}
	}
	return storedNodeArtifact{
		Size:         aws.ToInt64(output.ContentLength),
		Digest:       output.Metadata[s3ArtifactDigestMetadata],
		LastModified: aws.ToTime(output.LastModified),
	}, nil
}

func (s *s3NodeArtifactStore) DownloadURL(ctx context.Context, object string) (string, error) {
	request, err := s.presign.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket:               aws.String(s.bucket),
		Key:                  aws.String(object),
		ResponseCacheControl: aws.String("no-store"),
	}, s3.WithPresignExpires(s3ArtifactDownloadTTL))
	if err != nil {
		return "", fmt.Errorf("presign S3 node archive download: %w", err)
	}
	return request.URL, nil
}

func (s *s3NodeArtifactStore) Open(ctx context.Context, object string) (io.ReadCloser, error) {
	result, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(object),
	})
	if err != nil {
		return nil, fmt.Errorf("open S3 node archive: %w", err)
	}
	return result.Body, nil
}

func s3ErrorCode(err error) string {
	var apiError smithy.APIError
	if errors.As(err, &apiError) {
		return apiError.ErrorCode()
	}
	return ""
}
