package storage

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/logging"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/itsmunim/kheya/internal/config"
)

var (
	ErrNotFound = errors.New("object not found")
	ErrUpstream = errors.New("upstream storage error")
)

type Options struct {
	Range             string
	IfMatch           string
	IfNoneMatch       string
	IfModifiedSince   string
	IfUnmodifiedSince string
}

type Object struct {
	Status int
	Body   io.ReadCloser
	Header http.Header
}

type Store interface {
	Get(ctx context.Context, bucket, key string, opts Options) (*Object, error)
	Head(ctx context.Context, bucket, key string, opts Options) (*Object, error)
}

type Error struct {
	Op     string
	Status int
	Err    error
}

func (e *Error) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("storage %s failed: status %d", e.Op, e.Status)
	}
	return fmt.Sprintf("storage %s failed", e.Op)
}

func (e *Error) Unwrap() error { return e.Err }

func (e *Error) Is(target error) bool { return target == ErrUpstream }

type S3 struct {
	client *s3.Client
}

func NewS3(ctx context.Context, cfg config.StorageConfig) (*S3, error) {
	loadOpts := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRegion(cfg.Region),
		awsconfig.WithRetryMaxAttempts(2),
		awsconfig.WithClientLogMode(aws.ClientLogMode(0)),
		awsconfig.WithLogger(logging.Nop{}),
	}
	if cfg.CredentialsFile != "" {
		loadOpts = append(loadOpts, awsconfig.WithSharedCredentialsFiles([]string{cfg.CredentialsFile}))
	}
	if cfg.CredentialsProfile != "" {
		loadOpts = append(loadOpts, awsconfig.WithSharedConfigProfile(cfg.CredentialsProfile))
	}
	if cfg.AccessKeyEnv != "" {
		access := os.Getenv(cfg.AccessKeyEnv)
		secret := os.Getenv(cfg.SecretKeyEnv)
		if access == "" || secret == "" {
			return nil, fmt.Errorf("storage credentials env %s/%s must be set", cfg.AccessKeyEnv, cfg.SecretKeyEnv)
		}
		loadOpts = append(loadOpts, awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(access, secret, "")))
	}
	transport, err := buildTransport(cfg)
	if err != nil {
		return nil, err
	}
	loadOpts = append(loadOpts, awsconfig.WithHTTPClient(&http.Client{Transport: transport}))
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, loadOpts...)
	if err != nil {
		return nil, fmt.Errorf("load storage config: %w", err)
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.UsePathStyle = cfg.UsePathStyle()
		if cfg.Endpoint != "" {
			o.BaseEndpoint = aws.String(cfg.Endpoint)
		}
	})
	return &S3{client: client}, nil
}

func buildTransport(cfg config.StorageConfig) (*http.Transport, error) {
	base, ok := http.DefaultTransport.(*http.Transport)
	if ok {
		base = base.Clone()
	} else {
		base = &http.Transport{}
	}
	base.DisableCompression = true
	base.ResponseHeaderTimeout = 15 * time.Second
	base.MaxIdleConns = 256
	base.MaxIdleConnsPerHost = 128
	if cfg.CAFile != "" || cfg.InsecureSkipVerify {
		tlsCfg := &tls.Config{InsecureSkipVerify: cfg.InsecureSkipVerify} //nolint:gosec
		if cfg.CAFile != "" {
			pemData, err := os.ReadFile(cfg.CAFile)
			if err != nil {
				return nil, fmt.Errorf("read storage CA file: %w", err)
			}
			pool, err := x509.SystemCertPool()
			if err != nil || pool == nil {
				pool = x509.NewCertPool()
			}
			if !pool.AppendCertsFromPEM(pemData) {
				return nil, errors.New("storage CA file contains no valid certificates")
			}
			tlsCfg.RootCAs = pool
		}
		base.TLSClientConfig = tlsCfg
	}
	return base, nil
}

func (s *S3) Get(ctx context.Context, bucket, key string, opts Options) (*Object, error) {
	out, err := s.client.GetObject(ctx, getInput(bucket, key, opts))
	if err != nil {
		return handleError(err, "get")
	}
	h := make(http.Header)
	setHeader(h, "Content-Type", out.ContentType)
	setHeader(h, "Content-Encoding", out.ContentEncoding)
	setHeader(h, "ETag", out.ETag)
	setHeader(h, "Cache-Control", out.CacheControl)
	setHeader(h, "Content-Disposition", out.ContentDisposition)
	setHeader(h, "Content-Language", out.ContentLanguage)
	setHeader(h, "Content-Range", out.ContentRange)
	setHeader(h, "Accept-Ranges", out.AcceptRanges)
	setHeader(h, "Expires", out.ExpiresString)
	if out.ContentLength != nil {
		h.Set("Content-Length", strconv.FormatInt(*out.ContentLength, 10))
	}
	if out.LastModified != nil {
		h.Set("Last-Modified", out.LastModified.UTC().Format(http.TimeFormat))
	}
	status := http.StatusOK
	if opts.Range != "" && out.ContentRange != nil && strings.HasPrefix(*out.ContentRange, "bytes ") {
		status = http.StatusPartialContent
	}
	return &Object{Status: status, Body: out.Body, Header: h}, nil
}

func (s *S3) Head(ctx context.Context, bucket, key string, opts Options) (*Object, error) {
	out, err := s.client.HeadObject(ctx, headInput(bucket, key, opts))
	if err != nil {
		return handleError(err, "head")
	}
	h := make(http.Header)
	setHeader(h, "Content-Type", out.ContentType)
	setHeader(h, "Content-Encoding", out.ContentEncoding)
	setHeader(h, "ETag", out.ETag)
	setHeader(h, "Cache-Control", out.CacheControl)
	setHeader(h, "Content-Disposition", out.ContentDisposition)
	setHeader(h, "Content-Language", out.ContentLanguage)
	setHeader(h, "Content-Range", out.ContentRange)
	setHeader(h, "Accept-Ranges", out.AcceptRanges)
	setHeader(h, "Expires", out.ExpiresString)
	if out.ContentLength != nil {
		h.Set("Content-Length", strconv.FormatInt(*out.ContentLength, 10))
	}
	if out.LastModified != nil {
		h.Set("Last-Modified", out.LastModified.UTC().Format(http.TimeFormat))
	}
	return &Object{Status: http.StatusOK, Body: http.NoBody, Header: h}, nil
}

func setHeader(h http.Header, name string, value *string) {
	if value != nil && *value != "" {
		h.Set(name, *value)
	}
}

func optString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func optTime(s string) *time.Time {
	if s == "" {
		return nil
	}
	t, err := http.ParseTime(s)
	if err != nil {
		return nil
	}
	return &t
}

func getInput(bucket, key string, opts Options) *s3.GetObjectInput {
	return &s3.GetObjectInput{
		Bucket:            &bucket,
		Key:               &key,
		Range:             optString(opts.Range),
		IfMatch:           optString(opts.IfMatch),
		IfNoneMatch:       optString(opts.IfNoneMatch),
		IfModifiedSince:   optTime(opts.IfModifiedSince),
		IfUnmodifiedSince: optTime(opts.IfUnmodifiedSince),
	}
}

func headInput(bucket, key string, opts Options) *s3.HeadObjectInput {
	return &s3.HeadObjectInput{
		Bucket:            &bucket,
		Key:               &key,
		Range:             optString(opts.Range),
		IfMatch:           optString(opts.IfMatch),
		IfNoneMatch:       optString(opts.IfNoneMatch),
		IfModifiedSince:   optTime(opts.IfModifiedSince),
		IfUnmodifiedSince: optTime(opts.IfUnmodifiedSince),
	}
}

func handleError(err error, op string) (*Object, error) {
	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) {
		status := respErr.HTTPStatusCode()
		if respErr.Response != nil && respErr.Response.Body != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(respErr.Response.Body, 4096))
			respErr.Response.Body.Close()
		}
		switch status {
		case http.StatusNotFound, http.StatusForbidden:
			return nil, ErrNotFound
		case http.StatusNotModified, http.StatusPreconditionFailed, http.StatusRequestedRangeNotSatisfiable:
			return &Object{Status: status, Body: http.NoBody, Header: safeHeaders(respErr.Response.Response)}, nil
		default:
			return nil, &Error{Op: op, Status: status, Err: err}
		}
	}
	return nil, &Error{Op: op, Err: err}
}

func safeHeaders(resp *http.Response) http.Header {
	h := make(http.Header)
	if resp == nil {
		return h
	}
	for _, name := range []string{
		"Content-Type", "Content-Encoding", "ETag", "Last-Modified", "Cache-Control",
		"Expires", "Content-Range", "Accept-Ranges", "Content-Disposition", "Content-Language",
	} {
		if v := resp.Header.Get(name); v != "" {
			h.Set(name, v)
		}
	}
	return h
}
