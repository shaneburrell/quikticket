package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/shaneburrell/quikticket/internal/config"
)

func TestOpenLocal(t *testing.T) {
	cfg := &config.Config{}
	cfg.Storage.Driver = "local"
	cfg.Storage.Dir = t.TempDir()

	d, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx := context.Background()
	body := []byte("local-bytes")
	n, err := d.Put(ctx, "tenant-a/notes.txt", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if n != int64(len(body)) {
		t.Fatalf("Put size = %d, want %d", n, len(body))
	}
	rc, err := d.Open(ctx, "tenant-a/notes.txt")
	if err != nil {
		t.Fatalf("Open key: %v", err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("got %q", got)
	}
	if _, err := d.Put(ctx, "../etc/passwd", bytes.NewReader(body)); err == nil {
		t.Fatal("traversal key was accepted")
	}
	if _, err := d.Open(ctx, "/abs/path"); err == nil {
		t.Fatal("absolute key was accepted")
	}
}

func TestOpenLocalEmptyDir(t *testing.T) {
	cfg := &config.Config{}
	cfg.Storage.Driver = "local"
	d, err := Open(cfg)
	if err != nil || d != nil {
		t.Fatalf("Open() = %#v, %v; want nil, nil", d, err)
	}
}

func TestOpenS3RejectsEmptyBucket(t *testing.T) {
	cfg := &config.Config{Env: "dev"}
	cfg.Storage.Driver = "s3"
	cfg.Storage.S3.SecretKey = "s3cr3t-value"
	_, err := Open(cfg)
	if err == nil {
		t.Fatal("expected error for empty bucket")
	}
	if strings.Contains(err.Error(), "s3cr3t-value") {
		t.Fatalf("error leaked secret: %v", err)
	}
}

func TestOpenS3RejectsCleartextOutsideDev(t *testing.T) {
	cfg := &config.Config{Env: "prod"}
	cfg.Storage.Driver = "s3"
	cfg.Storage.S3.Bucket = "attachments"
	cfg.Storage.S3.Endpoint = "http://minio:9000"
	cfg.Storage.S3.AccessKey = "quikticket"
	cfg.Storage.S3.SecretKey = "s3cr3t-value"
	_, err := Open(cfg)
	if err == nil {
		t.Fatal("expected cleartext endpoint to be rejected outside dev")
	}
	if strings.Contains(err.Error(), "s3cr3t-value") || strings.Contains(err.Error(), "quikticket") {
		t.Fatalf("error leaked credentials: %v", err)
	}
}

func TestOpenS3RejectsCredentialsInEndpoint(t *testing.T) {
	cfg := &config.Config{Env: "dev"}
	cfg.Storage.Driver = "s3"
	cfg.Storage.S3.Bucket = "attachments"
	cfg.Storage.S3.Endpoint = "http://user:s3cr3t-value@minio:9000"
	_, err := Open(cfg)
	if err == nil {
		t.Fatal("expected endpoint userinfo to be rejected")
	}
	if strings.Contains(err.Error(), "s3cr3t-value") {
		t.Fatalf("error leaked secret: %v", err)
	}
}

func TestOpenS3WithoutStaticKeys(t *testing.T) {
	quietAWS(t)
	cfg := &config.Config{Env: "prod"}
	cfg.Storage.Driver = "s3"
	cfg.Storage.S3.Bucket = "attachments"
	cfg.Storage.S3.Region = "eu-central-1"
	d, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if d.String() != "s3://attachments" {
		t.Fatalf("String = %s", d.String())
	}
}

func TestS3PutOpenTenantIsolation(t *testing.T) {
	quietAWS(t)
	fake := newFakeS3()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	const secret = "s3cr3t-value"
	cfg := &config.Config{Env: "dev"}
	cfg.Storage.Driver = "s3"
	cfg.Storage.S3.Bucket = "attachments"
	cfg.Storage.S3.Region = "us-east-1"
	cfg.Storage.S3.Endpoint = srv.URL
	cfg.Storage.S3.UsePathStyle = true
	cfg.Storage.S3.AccessKey = "test-access"
	cfg.Storage.S3.SecretKey = secret
	cfg.Storage.S3.Prefix = "pool"

	d, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if strings.Contains(d.String(), secret) || strings.Contains(d.String(), "test-access") {
		t.Fatalf("String leaked credentials: %s", d.String())
	}
	if d.String() != "s3://attachments/pool" {
		t.Fatalf("String = %s", d.String())
	}

	ctx := context.Background()
	tenantA := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa/ticket/notes.txt"
	tenantB := "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb/ticket/notes.txt"
	bodyA := []byte("bytes-for-tenant-a")
	bodyB := []byte("bytes-for-tenant-b")

	if _, err := d.Put(ctx, tenantA, bytes.NewReader(bodyA)); err != nil {
		t.Fatalf("Put A: %v\nrequests: %s", err, fake.dump())
	}
	if _, err := d.Put(ctx, tenantB, bytes.NewReader(bodyB)); err != nil {
		t.Fatalf("Put B: %v\nrequests: %s", err, fake.dump())
	}
	if got := fake.object("attachments", "pool/"+tenantA); !bytes.Equal(got, bodyA) {
		t.Fatalf("stored A = %q, requests: %s", got, fake.dump())
	}
	if got := fake.object("attachments", "pool/"+tenantB); !bytes.Equal(got, bodyB) {
		t.Fatalf("stored B = %q", got)
	}

	gotA := readAll(t, d, tenantA)
	gotB := readAll(t, d, tenantB)
	if !bytes.Equal(gotA, bodyA) || !bytes.Equal(gotB, bodyB) {
		t.Fatalf("round trip A=%q B=%q", gotA, gotB)
	}

	n, err := d.Stat(ctx, tenantA)
	if err != nil || n != int64(len(bodyA)) {
		t.Fatalf("Stat A = %d, %v", n, err)
	}

	before := fake.count()
	for _, key := range []string{
		"../" + tenantB,
		"/" + tenantB,
		"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa/../../" + tenantB,
	} {
		if _, err := d.Open(ctx, key); err == nil {
			t.Fatalf("key %q was readable", key)
		}
		if _, err := d.Put(ctx, key, bytes.NewReader([]byte("overwrite"))); err == nil {
			t.Fatalf("key %q was writable", key)
		}
	}
	if fake.count() != before {
		t.Fatalf("unsafe key reached the bucket: %s", fake.dump())
	}
	if !bytes.Equal(fake.object("attachments", "pool/"+tenantB), bodyB) {
		t.Fatal("traversal changed tenant B's object")
	}

	if err := d.Delete(ctx, tenantA); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Open(ctx, tenantA); !errors.Is(err, ErrMissing) {
		t.Fatalf("deleted A: %v", err)
	}
	if !bytes.Equal(readAll(t, d, tenantB), bodyB) {
		t.Fatal("deleting tenant A removed tenant B")
	}
	if _, err := d.Open(ctx, "cccccccc-cccc-cccc-cccc-cccccccccccc/ticket/notes.txt"); !errors.Is(err, ErrMissing) {
		t.Fatalf("missing tenant: %v", err)
	}
}

func readAll(t *testing.T, d Driver, key string) []byte {
	t.Helper()
	rc, err := d.Open(context.Background(), key)
	if err != nil {
		t.Fatalf("Open %s: %v", key, err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func quietAWS(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "config")
	credFile := filepath.Join(dir, "credentials")
	if err := os.WriteFile(cfgFile, []byte("[default]\nregion=us-east-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credFile, []byte("[default]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", cfgFile)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", credFile)
	t.Setenv("AWS_PROFILE", "default")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", "")
}

// fakeS3 is a path-style S3 stand-in. It stores bytes and records every
// request so tests can prove a rejected key never left the process.
type fakeS3 struct {
	mu   sync.Mutex
	objs map[string][]byte
	seen []string
}

func newFakeS3() *fakeS3 {
	return &fakeS3{objs: map[string][]byte{}}
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	bucket, key, ok := pathStyleKey(r.URL)
	f.mu.Lock()
	f.seen = append(f.seen, r.Method+" "+r.URL.RequestURI())
	f.mu.Unlock()
	if !ok {
		http.Error(w, "bad path", http.StatusBadRequest)
		return
	}
	id := bucket + "\n" + key
	switch r.Method {
	case http.MethodPut:
		body, err := readObjectBody(r)
		if err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.objs[id] = append([]byte(nil), body...)
		f.mu.Unlock()
		w.Header().Set("ETag", `"fake"`)
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		f.mu.Lock()
		body, found := f.objs[id]
		if found {
			body = append([]byte(nil), body...)
		}
		f.mu.Unlock()
		if !found {
			writeNoSuchKey(w, bucket, key)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	case http.MethodHead:
		f.mu.Lock()
		body, found := f.objs[id]
		f.mu.Unlock()
		if !found {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
	case http.MethodDelete:
		f.mu.Lock()
		delete(f.objs, id)
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (f *fakeS3) object(bucket, key string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]byte(nil), f.objs[bucket+"\n"+key]...)
}

func (f *fakeS3) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.seen)
}

func (f *fakeS3) dump() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.seen, "\n")
}

func pathStyleKey(u *url.URL) (bucket, key string, ok bool) {
	p := strings.TrimPrefix(u.EscapedPath(), "/")
	bucket, key, ok = strings.Cut(p, "/")
	if !ok || bucket == "" || key == "" {
		return "", "", false
	}
	bucket, err := url.PathUnescape(bucket)
	if err != nil {
		return "", "", false
	}
	key, err = url.PathUnescape(key)
	if err != nil {
		return "", "", false
	}
	return bucket, key, true
}

func writeNoSuchKey(w http.ResponseWriter, bucket, key string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>`+
		`<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message>`+
		`<Key>`+key+`</Key><BucketName>`+bucket+`</BucketName></Error>`)
}

// readObjectBody returns the uploaded bytes. Checksums are set to when_required
// so the body is raw; aws-chunked is still unwrapped if a client sends it.
func readObjectBody(r *http.Request) ([]byte, error) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	enc := strings.ToLower(r.Header.Get("Content-Encoding"))
	if !strings.Contains(enc, "aws-chunked") && !bytes.Contains(raw, []byte(";chunk-signature=")) {
		return raw, nil
	}
	return decodeAWSChunked(raw)
}

func decodeAWSChunked(raw []byte) ([]byte, error) {
	var out bytes.Buffer
	rest := raw
	for len(rest) > 0 {
		line, next, ok := bytes.Cut(rest, []byte("\r\n"))
		if !ok {
			break
		}
		sizePart := line
		if i := bytes.IndexByte(sizePart, ';'); i >= 0 {
			sizePart = sizePart[:i]
		}
		n, err := parseHex(string(sizePart))
		if err != nil {
			return nil, err
		}
		if n == 0 {
			break
		}
		if len(next) < n {
			return nil, errors.New("short aws-chunk")
		}
		out.Write(next[:n])
		rest = next[n:]
		rest = bytes.TrimPrefix(rest, []byte("\r\n"))
	}
	return out.Bytes(), nil
}

func parseHex(s string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("empty chunk size")
	}
	n := 0
	for _, c := range s {
		n *= 16
		switch {
		case c >= '0' && c <= '9':
			n += int(c - '0')
		case c >= 'a' && c <= 'f':
			n += int(c-'a') + 10
		case c >= 'A' && c <= 'F':
			n += int(c-'A') + 10
		default:
			return 0, errors.New("bad chunk size")
		}
	}
	return n, nil
}
