package storage

import (
	"context"
	"errors"
	"io"
	"net/url"
	"strconv"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// S3 talks to any S3-compatible object store (AWS S3, MinIO, R2, OSS).
type S3 struct {
	client *minio.Client
	bucket string
}

func NewS3(endpoint, region, bucket, accessKey, secretKey string, useSSL bool) (*S3, error) {
	client, err := minio.New(endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(accessKey, secretKey, ""),
		Secure: useSSL,
		Region: region,
	})
	if err != nil {
		return nil, err
	}
	return &S3{client: client, bucket: bucket}, nil
}

func (s *S3) PresignUpload(ctx context.Context, key string) (string, error) {
	u, err := s.client.PresignedPutObject(ctx, s.bucket, key, PresignTTL)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

func (s *S3) PresignDownload(ctx context.Context, key, filename string) (string, error) {
	params := url.Values{}
	params.Set("response-content-disposition", `attachment; filename="`+filename+`"`)
	u, err := s.client.PresignedGetObject(ctx, s.bucket, key, PresignTTL, params)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

func (s *S3) Stat(ctx context.Context, key string) (int64, error) {
	info, err := s.client.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		var resp minio.ErrorResponse
		if errors.As(err, &resp) && (resp.Code == "NoSuchKey" || resp.Code == "NotFound") {
			return 0, ErrNotFound
		}
		return 0, err
	}
	return info.Size, nil
}

func (s *S3) Delete(ctx context.Context, key string) error {
	return s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{})
}

func (s *S3) Put(ctx context.Context, key string, body io.Reader, size int64) error {
	_, err := s.client.PutObject(ctx, s.bucket, key, body, size, minio.PutObjectOptions{})
	return err
}

func (s *S3) Snapshot(ctx context.Context, source, destination string) (io.ReadCloser, error) {
	// 用调用方上下文读取元数据，不走 ComposeObject 的后台 Stat。普通对象
	// 在存储端复制；超过单次 CopyObject 限制时才走有界内存的分片转存。
	info, err := s.client.StatObject(ctx, s.bucket, source, minio.StatObjectOptions{})
	if err == nil && info.Size <= 5<<30 {
		_, err = s.client.CopyObject(ctx, minio.CopyDestOptions{Bucket: s.bucket, Object: destination},
			minio.CopySrcOptions{Bucket: s.bucket, Object: source, MatchETag: strconv.Quote(info.ETag)})
	} else if err == nil {
		var input *minio.Object
		opts := minio.GetObjectOptions{}
		if err = opts.SetMatchETag(info.ETag); err == nil {
			input, err = s.client.GetObject(ctx, s.bucket, source, opts)
			if err == nil {
				_, err = s.client.PutObject(ctx, s.bucket, destination, input, info.Size, minio.PutObjectOptions{NumThreads: 1})
				closeErr := input.Close()
				if err == nil {
					err = closeErr
				}
			}
		}
	}
	if err != nil {
		if resp := minio.ToErrorResponse(err); resp.Code == "NoSuchKey" || resp.Code == "NotFound" {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return s.client.GetObject(ctx, s.bucket, destination, minio.GetObjectOptions{})
}

// EnsureBucket creates the bucket if it does not exist yet (handy for MinIO
// in docker-compose).
func (s *S3) EnsureBucket(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	exists, err := s.client.BucketExists(ctx, s.bucket)
	if err != nil || exists {
		return err
	}
	return s.client.MakeBucket(ctx, s.bucket, minio.MakeBucketOptions{})
}
