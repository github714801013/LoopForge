package objectstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	awshttp "github.com/aws/smithy-go/transport/http"
)

// S3Store 是 AWS SDK for Go v2 的 S3 兼容实现。
type S3Store struct {
	bucket       string
	client       *s3.Client
	usePathStyle bool
}

type s3Options struct {
	Bucket          string
	Region          string
	Endpoint        string
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	UsePathStyle    bool
}

func newS3Store(ctx context.Context, opts s3Options) (*S3Store, error) {
	loadOptions := []func(*awsconfig.LoadOptions) error{awsconfig.WithRegion(opts.Region)}
	if opts.AccessKeyID != "" {
		loadOptions = append(loadOptions, awsconfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(opts.AccessKeyID, opts.SecretAccessKey, opts.SessionToken),
		))
	}
	awsConfig, err := awsconfig.LoadDefaultConfig(ctx, loadOptions...)
	if err != nil {
		return nil, fmt.Errorf("objectstore: load aws config for bucket %q: %w", opts.Bucket, err)
	}
	client := s3.NewFromConfig(awsConfig, func(o *s3.Options) {
		o.UsePathStyle = opts.UsePathStyle
		if opts.Endpoint != "" {
			o.BaseEndpoint = aws.String(opts.Endpoint)
		}
	})
	return &S3Store{bucket: opts.Bucket, client: client, usePathStyle: opts.UsePathStyle}, nil
}

// Ping 通过 HeadBucket 检查 bucket 可达性。
func (s *S3Store) Ping(ctx context.Context) error {
	if _, err := s.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(s.bucket)}); err != nil {
		return fmt.Errorf("objectstore: head bucket %q: %w", s.bucket, err)
	}
	return nil
}

// Put 校验声明长度、计算 SHA-256 并上传对象。
func (s *S3Store) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) (Object, error) {
	if size < 0 {
		return Object{}, fmt.Errorf("objectstore: put %q: negative size %d", key, size)
	}
	data, err := io.ReadAll(io.LimitReader(r, size+1))
	if err != nil {
		return Object{}, fmt.Errorf("objectstore: put %q: read: %w", key, err)
	}
	if int64(len(data)) != size {
		return Object{}, fmt.Errorf("objectstore: put %q: size mismatch: declared %d, read %d", key, size, len(data))
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	out, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(s.bucket),
		Key:           aws.String(key),
		Body:          bytes.NewReader(data),
		ContentLength: aws.Int64(size),
		ContentType:   aws.String(contentType),
		Metadata:      map[string]string{"sha256": sha},
	})
	if err != nil {
		return Object{}, fmt.Errorf("objectstore: put %q: %w", key, err)
	}
	object := Object{
		Key:         key,
		Size:        size,
		ContentType: contentType,
		SHA256:      sha,
		ModTime:     time.Now().UTC(),
	}
	if out.ETag != nil {
		object.ETag = *out.ETag
	}
	return object, nil
}

// Head 读取对象元数据；对象缺失时返回 ErrNotFound。
func (s *S3Store) Head(ctx context.Context, key string) (Object, error) {
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if isNotFound(err) {
			return Object{}, fmt.Errorf("objectstore: head %q: %w", key, ErrNotFound)
		}
		return Object{}, fmt.Errorf("objectstore: head %q: %w", key, err)
	}
	object := Object{Key: key}
	if out.ContentLength != nil {
		object.Size = *out.ContentLength
	}
	if out.ContentType != nil {
		object.ContentType = *out.ContentType
	}
	if out.ETag != nil {
		object.ETag = *out.ETag
	}
	if out.LastModified != nil {
		object.ModTime = *out.LastModified
	}
	object.SHA256 = out.Metadata["sha256"]
	return object, nil
}

// Open 惰性创建基于 Range GET 的读取器，避免读取整个对象。
func (s *S3Store) Open(ctx context.Context, key string) (Reader, error) {
	object, err := s.Head(ctx, key)
	if err != nil {
		return nil, err
	}
	return &s3Reader{ctx: ctx, client: s.client, bucket: s.bucket, key: key, object: object}, nil
}

// Delete 删除对象；对象不存在也视为成功。
func (s *S3Store) Delete(ctx context.Context, key string) error {
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("objectstore: delete %q: %w", key, err)
	}
	return nil
}

// s3Reader 惰性发起 Range GET，Seek 只记录偏移，下一次 Read 才请求。
type s3Reader struct {
	ctx    context.Context
	client *s3.Client
	bucket string
	key    string
	object Object
	body   io.ReadCloser
	pos    int64
	eof    bool
}

func (r *s3Reader) Read(p []byte) (int, error) {
	if r.eof || r.pos >= r.object.Size {
		return 0, io.EOF
	}
	if r.body == nil {
		if err := r.openBody(); err != nil {
			return 0, err
		}
	}
	n, err := r.body.Read(p)
	r.pos += int64(n)
	if err == io.EOF {
		r.eof = true
		_ = r.body.Close()
		r.body = nil
	}
	return n, err
}

func (r *s3Reader) openBody() error {
	out, err := r.client.GetObject(r.ctx, &s3.GetObjectInput{
		Bucket: aws.String(r.bucket),
		Key:    aws.String(r.key),
		Range:  aws.String(fmt.Sprintf("bytes=%d-", r.pos)),
	})
	if err != nil {
		if isNotFound(err) {
			return fmt.Errorf("objectstore: get %q at %d: %w", r.key, r.pos, ErrNotFound)
		}
		return fmt.Errorf("objectstore: get %q at %d: %w", r.key, r.pos, err)
	}
	r.body = out.Body
	return nil
}

func (r *s3Reader) Seek(offset int64, whence int) (int64, error) {
	target, err := seekTarget(offset, whence, r.pos, r.object.Size)
	if err != nil {
		return 0, fmt.Errorf("objectstore: seek %q: %w", r.key, err)
	}
	if target != r.pos || r.eof {
		if r.body != nil {
			_ = r.body.Close()
			r.body = nil
		}
		r.eof = false
		r.pos = target
	}
	return r.pos, nil
}

func (r *s3Reader) Close() error {
	if r.body != nil {
		err := r.body.Close()
		r.body = nil
		return err
	}
	return nil
}

func (r *s3Reader) Stat() (Object, error) { return r.object, nil }

func isNotFound(err error) bool {
	var noSuchKey *s3types.NoSuchKey
	if errors.As(err, &noSuchKey) {
		return true
	}
	var notFound *s3types.NotFound
	if errors.As(err, &notFound) {
		return true
	}
	var responseError *awshttp.ResponseError
	if errors.As(err, &responseError) && responseError.HTTPStatusCode() == http.StatusNotFound {
		return true
	}
	var apiError smithy.APIError
	if errors.As(err, &apiError) {
		return apiError.ErrorCode() == "NoSuchKey" || apiError.ErrorCode() == "NotFound"
	}
	return false
}
