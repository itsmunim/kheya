//go:build integration

package integration

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/logging"

	"github.com/itsmunim/kheya/internal/cache"
	"github.com/itsmunim/kheya/internal/config"
	"github.com/itsmunim/kheya/internal/metrics"
	"github.com/itsmunim/kheya/internal/server"
	"github.com/itsmunim/kheya/internal/storage"
)

func loadDotEnv(path string) map[string]string {
	out := map[string]string{}
	data, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		out[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
	}
	return out
}

func envValue(dotEnv map[string]string, keys ...string) string {
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	for _, k := range keys {
		if v := dotEnv[k]; v != "" {
			return v
		}
	}
	return ""
}

func adminClient(ctx context.Context, endpoint, access, secret string) (*s3.Client, error) {
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx,
		awsconfig.WithRegion("auto"),
		awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(access, secret, "")),
		awsconfig.WithRetryMaxAttempts(3),
		awsconfig.WithClientLogMode(aws.ClientLogMode(0)),
		awsconfig.WithLogger(logging.Nop{}),
	)
	if err != nil {
		return nil, err
	}
	return s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.UsePathStyle = true
		o.BaseEndpoint = aws.String(endpoint)
	}), nil
}

func put(t *testing.T, ctx context.Context, client *s3.Client, bucket, key, body, contentType string) {
	t.Helper()
	in := &s3.PutObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
		Body:   strings.NewReader(body),
	}
	if contentType != "" {
		in.ContentType = aws.String(contentType)
	}
	if _, err := client.PutObject(ctx, in); err != nil {
		t.Fatalf("put %s: %v", key, err)
	}
}

func putBytes(t *testing.T, ctx context.Context, client *s3.Client, bucket, key string, body []byte, contentType string) {
	t.Helper()
	in := &s3.PutObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
		Body:   bytes.NewReader(body),
	}
	if contentType != "" {
		in.ContentType = aws.String(contentType)
	}
	if _, err := client.PutObject(ctx, in); err != nil {
		t.Fatalf("put %s: %v", key, err)
	}
}

func deleteBucket(t *testing.T, ctx context.Context, client *s3.Client, bucket string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		var token *string
		for {
			out, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), ContinuationToken: token})
			if err != nil {
				t.Logf("cleanup list objects: %v", err)
				break
			}
			for _, obj := range out.Contents {
				if _, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: obj.Key}); err != nil {
					t.Logf("cleanup delete %s: %v", aws.ToString(obj.Key), err)
				}
			}
			if !aws.ToBool(out.IsTruncated) {
				break
			}
			token = out.NextContinuationToken
		}
		_, err := client.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String(bucket)})
		if err == nil {
			t.Logf("deleted bucket %s", bucket)
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("failed to delete bucket %s: %v", bucket, err)
			return
		}
		t.Logf("delete bucket retry: %v", err)
		select {
		case <-ctx.Done():
			t.Errorf("cleanup canceled for bucket %s: %v", bucket, ctx.Err())
			return
		case <-time.After(time.Second):
		}
	}
}

func do(t *testing.T, client *http.Client, baseURL, method, host, path string, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, baseURL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s %s: %v", method, path, err)
	}
	return resp, body
}

func TestR2StaticHosting(t *testing.T) {
	dotEnv := loadDotEnv(filepath.Join("..", "..", ".env"))
	endpoint := envValue(dotEnv, "KHEYA_R2_ENDPOINT", "R2_ENDPOINT")
	if endpoint == "" {
		t.Skip("R2 endpoint not configured (set KHEYA_R2_ENDPOINT or R2_ENDPOINT)")
	}
	access := envValue(dotEnv, "R2_ACCESS_KEY", "R2_ACCESS_KEY_ID", "AWS_ACCESS_KEY_ID")
	secret := envValue(dotEnv, "R2_ACCESS_SECRET", "R2_SECRET_ACCESS_KEY", "AWS_SECRET_ACCESS_KEY")
	if access == "" || secret == "" {
		t.Skip("R2 credentials not configured")
	}
	// Make sure the server-side credential provider resolves the same values.
	if os.Getenv("R2_ACCESS_KEY") == "" {
		t.Setenv("R2_ACCESS_KEY", access)
	}
	if os.Getenv("R2_ACCESS_SECRET") == "" {
		t.Setenv("R2_ACCESS_SECRET", secret)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	admin, err := adminClient(ctx, endpoint, access, secret)
	if err != nil {
		t.Fatal(err)
	}
	bucket := fmt.Sprintf("kheya-it-%d", time.Now().Unix())
	if _, err := admin.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		t.Fatalf("create bucket %s: %v (the R2 token needs bucket create/delete permission)", bucket, err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cleanupCancel()
		deleteBucket(t, cleanupCtx, admin, bucket)
	})

	js := "console.log(1)"
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(js))
	_ = zw.Close()

	put(t, ctx, admin, bucket, "site1/index.html", "<h1>hello</h1>", "text/html")
	put(t, ctx, admin, bucket, "site1/sub/index.html", "sub-index", "text/html")
	put(t, ctx, admin, bucket, "site1/spa.html", "spa-shell", "text/html")
	put(t, ctx, admin, bucket, "site1/404.html", "custom-404", "text/html")
	put(t, ctx, admin, bucket, "site1/assets/app.js", js, "text/javascript")
	putBytes(t, ctx, admin, bucket, "site1/assets/app.js.gz", gz.Bytes(), "text/javascript")
	put(t, ctx, admin, bucket, "site1/assets/app.js.br", "brotli-bytes", "text/javascript")
	put(t, ctx, admin, bucket, "site1/range.txt", "0123456789", "text/plain")
	put(t, ctx, admin, bucket, "site2/index.html", "site2-home", "text/html")
	put(t, ctx, admin, bucket, "site2/other.txt", "site2-other", "text/plain")

	cacheDir := t.TempDir()
	site := func(id string, hosts []string, prefix string, extra map[string]any) map[string]any {
		m := map[string]any{
			"id": id, "hosts": hosts, "bucket": bucket, "prefix": prefix, "index": "index.html",
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	cfgObj := map[string]any{
		"storage": map[string]any{
			"endpoint":     endpoint,
			"region":       "auto",
			"pathStyle":    true,
			"accessKeyEnv": "R2_ACCESS_KEY",
			"secretKeyEnv": "R2_ACCESS_SECRET",
		},
		"cache": map[string]any{"dir": cacheDir, "ttl": "1m", "maxObjectBytes": 1 << 20},
		"sites": []any{
			site("docs", []string{"docs.test"}, "site1", map[string]any{
				"spaFallback":    "spa.html",
				"notFoundObject": "404.html",
				"precompressed":  true,
				"cors":           true,
				"headers":        map[string]any{"/assets/*": map[string]string{"Cache-Control": "public, max-age=31536000, immutable"}},
				"redirects":      map[string]string{"/old": "/new"},
			}),
			site("two", []string{"two.test"}, "site2", nil),
		},
	}
	rawCfg, err := json.Marshal(cfgObj)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := config.Parse(rawCfg)
	if err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewS3(ctx, snap.Config.Storage)
	if err != nil {
		t.Fatal(err)
	}
	diskCache, err := cache.New(cacheDir, snap.Config.Cache.MaxBytes, snap.Config.Cache.MaxObjectBytes)
	if err != nil {
		t.Fatal(err)
	}
	m := metrics.New("it", "it")
	srv, err := server.New(server.Options{
		Snapshot: snap,
		Store:    store,
		Cache:    diskCache,
		Metrics:  m,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	client := &http.Client{
		Transport:     &http.Transport{DisableCompression: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       30 * time.Second,
	}

	resp, body := do(t, client, ts.URL, "GET", "docs.test", "/", nil)
	if resp.StatusCode != 200 || string(body) != "<h1>hello</h1>" || resp.Header.Get("Content-Type") != "text/html" ||
		resp.Header.Get("ETag") == "" || resp.Header.Get("Last-Modified") == "" {
		t.Fatalf("GET / = %d %q headers=%+v", resp.StatusCode, body, resp.Header)
	}
	etag := resp.Header.Get("ETag")
	resp, body = do(t, client, ts.URL, "HEAD", "docs.test", "/", nil)
	if resp.StatusCode != 200 || len(body) != 0 {
		t.Fatalf("HEAD / = %d %q", resp.StatusCode, body)
	}
	resp, body = do(t, client, ts.URL, "GET", "docs.test", "/sub/", nil)
	if resp.StatusCode != 200 || string(body) != "sub-index" {
		t.Fatalf("GET /sub/ = %d %q", resp.StatusCode, body)
	}
	resp, body = do(t, client, ts.URL, "GET", "docs.test", "/sub", nil)
	if resp.StatusCode != 200 || string(body) != "sub-index" {
		t.Fatalf("GET /sub = %d %q", resp.StatusCode, body)
	}
	resp, body = do(t, client, ts.URL, "GET", "docs.test", "/some/spa/route", nil)
	if resp.StatusCode != 200 || string(body) != "spa-shell" {
		t.Fatalf("SPA fallback = %d %q", resp.StatusCode, body)
	}
	resp, body = do(t, client, ts.URL, "GET", "docs.test", "/missing.js", nil)
	if resp.StatusCode != 404 || string(body) != "custom-404" || strings.Contains(string(body), "NoSuchKey") {
		t.Fatalf("custom 404 = %d %q", resp.StatusCode, body)
	}
	resp, body = do(t, client, ts.URL, "GET", "docs.test", "/old", nil)
	if resp.StatusCode != 301 || resp.Header.Get("Location") != "/new" {
		t.Fatalf("redirect = %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	resp, body = do(t, client, ts.URL, "GET", "docs.test", "/assets/app.js", map[string]string{"Accept-Encoding": "br"})
	if resp.StatusCode != 200 || string(body) != "brotli-bytes" || resp.Header.Get("Content-Encoding") != "br" ||
		!strings.Contains(resp.Header.Get("Vary"), "Accept-Encoding") ||
		resp.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("br variant = %d %q headers=%+v", resp.StatusCode, body, resp.Header)
	}
	resp, body = do(t, client, ts.URL, "GET", "docs.test", "/assets/app.js", map[string]string{"Accept-Encoding": "gzip"})
	if resp.StatusCode != 200 || resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("gzip variant = %d headers=%+v", resp.StatusCode, resp.Header)
	}
	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	unzipped, _ := io.ReadAll(zr)
	zr.Close()
	if string(unzipped) != js {
		t.Fatalf("gzip body = %q", unzipped)
	}
	resp, body = do(t, client, ts.URL, "GET", "docs.test", "/range.txt", map[string]string{"Range": "bytes=2-4"})
	if resp.StatusCode != 206 || string(body) != "234" || resp.Header.Get("Content-Range") != "bytes 2-4/10" {
		t.Fatalf("range = %d %q headers=%+v", resp.StatusCode, body, resp.Header)
	}
	resp, body = do(t, client, ts.URL, "GET", "docs.test", "/range.txt", map[string]string{"Range": "bytes=99-100"})
	if resp.StatusCode != 416 {
		t.Fatalf("bad range = %d %q headers=%+v", resp.StatusCode, body, resp.Header)
	}
	resp, body = do(t, client, ts.URL, "GET", "docs.test", "/", map[string]string{"If-None-Match": etag})
	if resp.StatusCode != 304 || len(body) != 0 {
		t.Fatalf("conditional = %d %q", resp.StatusCode, body)
	}
	resp, _ = do(t, client, ts.URL, "OPTIONS", "docs.test", "/", nil)
	if resp.StatusCode != 204 || resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("options = %d headers=%+v", resp.StatusCode, resp.Header)
	}
	resp, body = do(t, client, ts.URL, "GET", "docs.test", "/%2e%2e/site2/index.html", nil)
	if resp.StatusCode/100 == 2 || strings.Contains(string(body), "site2-home") {
		t.Fatalf("traversal escaped prefix: %d %q", resp.StatusCode, body)
	}
	resp, body = do(t, client, ts.URL, "GET", "two.test", "/", nil)
	if resp.StatusCode != 200 || string(body) != "site2-home" {
		t.Fatalf("site2 = %d %q", resp.StatusCode, body)
	}
	resp, body = do(t, client, ts.URL, "GET", "unknown.test", "/", nil)
	if resp.StatusCode != 404 || strings.Contains(string(body), bucket) {
		t.Fatalf("unknown host = %d %q", resp.StatusCode, body)
	}
	resp, body = do(t, client, ts.URL, "GET", "", "/healthz", nil)
	if resp.StatusCode != 200 || string(body) != "ok\n" {
		t.Fatalf("healthz = %d %q", resp.StatusCode, body)
	}

	// Local-disk cache served after the object is removed from R2.
	put(t, ctx, admin, bucket, "site1/cache.txt", "cached-value", "text/plain")
	resp, body = do(t, client, ts.URL, "GET", "docs.test", "/cache.txt", nil)
	if resp.StatusCode != 200 || string(body) != "cached-value" {
		t.Fatalf("cache seed = %d %q", resp.StatusCode, body)
	}
	if _, err := admin.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String("site1/cache.txt")}); err != nil {
		t.Fatalf("delete cache fixture: %v", err)
	}
	resp, body = do(t, client, ts.URL, "GET", "docs.test", "/cache.txt", nil)
	if resp.StatusCode != 200 || string(body) != "cached-value" {
		t.Fatalf("cache hit = %d %q", resp.StatusCode, body)
	}

	resp, body = do(t, client, ts.URL, "GET", "", "/metrics", nil)
	metricsBody := string(body)
	if resp.StatusCode != 200 || !strings.Contains(metricsBody, "kheya_requests_total") ||
		!strings.Contains(metricsBody, "kheya_bytes_served_total") ||
		!strings.Contains(metricsBody, "kheya_cache_hits_total") ||
		!strings.Contains(metricsBody, "kheya_upstream_duration_seconds_count") {
		t.Fatalf("metrics = %d\n%s", resp.StatusCode, metricsBody)
	}
	t.Logf("integration bucket %s verified; metrics bytes line: %s", bucket, strings.Split(metricsBody, "\n")[0])
}
