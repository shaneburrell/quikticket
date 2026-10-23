package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/shaneburrell/quikticket/internal/config"
)

// s3Driver stores objects in an S3 or S3-compatible bucket (AWS, MinIO).
// Credentials come from the default chain (IRSA, environment, shared config)
// unless both access key and secret are set, in which case those are used and
// nothing else. Keys and errors never include the secret.
type s3Driver struct {
	client *s3.Client
	bucket string
	prefix string
}

func openS3(cfg *config.Config) (Driver, error) {
	bucket := strings.TrimSpace(cfg.Storage.S3.Bucket)
	if bucket == "" {
		return nil, errors.New("storage: s3 driver needs a bucket (QUIK_S3_BUCKET)")
	}
	endpoint := strings.TrimSpace(cfg.Storage.S3.Endpoint)
	if err := checkEndpoint(endpoint, cfg.Env); err != nil {
		return nil, err
	}
	endpoint = strings.TrimRight(endpoint, "/")

	prefix := strings.Trim(strings.TrimSpace(cfg.Storage.S3.Prefix), "/")
	if prefix != "" {
		if err := ValidateKey(prefix); err != nil {
			return nil, fmt.Errorf("storage: s3 prefix: %w", err)
		}
	}

	region := strings.TrimSpace(cfg.Storage.S3.Region)
	if region == "" {
		region = "us-east-1"
	}
	accessKey := strings.TrimSpace(cfg.Storage.S3.AccessKey)
	secret := cfg.Storage.S3.SecretKey
	if strings.TrimSpace(secret) == "" {
		secret = ""
	}
	if (accessKey == "") != (secret == "") {
		return nil, errors.New("storage: set both QUIK_S3_ACCESS_KEY and QUIK_S3_SECRET_KEY, or neither")
	}

	// Static keys, when both are present, replace the chain so a developer's
	// ambient AWS credentials are not sent to MinIO. Otherwise LoadDefaultConfig
	// keeps the default chain: env, shared config, and IRSA web identity.
	loadOpts := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRegion(region),
	}
	if accessKey != "" {
		loadOpts = append(loadOpts, awsconfig.WithCredentialsProvider(staticKeys{
			accessKey: accessKey,
			secret:    secret,
		}))
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(context.Background(), loadOpts...)
	if err != nil {
		return nil, fmt.Errorf("storage: aws config: %w", err)
	}

	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
		o.UsePathStyle = cfg.Storage.S3.UsePathStyle
		// when_supported adds flexible checksums MinIO does not implement.
		// when_required leaves signing and TLS verification alone.
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	})
	return &s3Driver{client: client, bucket: bucket, prefix: prefix}, nil
}

// checkEndpoint refuses cleartext except in dev, and refuses URLs that embed
// credentials. The default HTTP client verifies TLS; this driver never sets
// InsecureSkipVerify.
func checkEndpoint(endpoint, env string) error {
	if endpoint == "" {
		return nil
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("storage: s3 endpoint must be an absolute http(s) URL")
	}
	if u.User != nil {
		return errors.New("storage: s3 endpoint must not include credentials")
	}
	if u.Path != "" && u.Path != "/" {
		return errors.New("storage: s3 endpoint must not include a path")
	}
	if u.Scheme == "http" && !strings.EqualFold(env, "dev") {
		return errors.New("storage: cleartext s3 endpoint is only allowed when QUIK_ENV=dev")
	}
	return nil
}

// staticKeys is a credentials provider. Source is the env var name, never the secret.
type staticKeys struct {
	accessKey string
	secret    string
}

func (s staticKeys) Retrieve(context.Context) (aws.Credentials, error) {
	return aws.Credentials{
		AccessKeyID:     s.accessKey,
		SecretAccessKey: s.secret,
		Source:          "QUIK_S3_ACCESS_KEY",
	}, nil
}

// objectKey rejects the same keys as Local.path and, when a prefix is set,
// keeps the object under that prefix. Tenant ids are the first path segment
// of keys the ticket service generates; traversal cannot reach another tenant.
func (s *s3Driver) objectKey(key string) (string, error) {
	if err := ValidateKey(key); err != nil {
		return "", err
	}
	if s.prefix == "" {
		return key, nil
	}
	full := s.prefix + "/" + key
	if strings.Contains(full, "..") || path.IsAbs(full) || path.Clean(full) != full {
		return "", fmt.Errorf("storage: unsafe key %q", key)
	}
	if !strings.HasPrefix(full, s.prefix+"/") {
		return "", fmt.Errorf("storage: key %q escapes prefix", key)
	}
	return full, nil
}

func (s *s3Driver) Put(ctx context.Context, key string, body io.Reader) (int64, error) {
	obj, err := s.objectKey(key)
	if err != nil {
		return 0, err
	}
	var buf bytes.Buffer
	n, err := io.Copy(&buf, body)
	if err != nil {
		return 0, fmt.Errorf("storage: read body: %w", err)
	}
	_, err = s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(s.bucket),
		Key:           aws.String(obj),
		Body:          bytes.NewReader(buf.Bytes()),
		ContentLength: aws.Int64(n),
	})
	if err != nil {
		return 0, fmt.Errorf("storage: put %s: %w", obj, err)
	}
	return n, nil
}

func (s *s3Driver) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	obj, err := s.objectKey(key)
	if err != nil {
		return nil, err
	}
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(obj),
	})
	if err != nil {
		if out != nil && out.Body != nil {
			_ = out.Body.Close()
		}
		if missingObject(err) {
			return nil, ErrMissing
		}
		return nil, fmt.Errorf("storage: open %s: %w", obj, err)
	}
	return out.Body, nil
}

func (s *s3Driver) Stat(ctx context.Context, key string) (int64, error) {
	obj, err := s.objectKey(key)
	if err != nil {
		return 0, err
	}
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(obj),
	})
	if missingObject(err) {
		return 0, ErrMissing
	}
	if err != nil {
		return 0, fmt.Errorf("storage: stat %s: %w", obj, err)
	}
	if out.ContentLength == nil {
		return 0, nil
	}
	return *out.ContentLength, nil
}

func (s *s3Driver) Delete(ctx context.Context, key string) error {
	obj, err := s.objectKey(key)
	if err != nil {
		return err
	}
	_, err = s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(obj),
	})
	if err != nil && !missingObject(err) {
		return fmt.Errorf("storage: delete %s: %w", obj, err)
	}
	return nil
}

func (s *s3Driver) String() string {
	if s.prefix == "" {
		return "s3://" + s.bucket
	}
	return "s3://" + s.bucket + "/" + s.prefix
}

func missingObject(err error) bool {
	if err == nil {
		return false
	}
	var noSuchKey *types.NoSuchKey
	var notFound *types.NotFound
	if errors.As(err, &noSuchKey) || errors.As(err, &notFound) {
		return true
	}
	var api smithy.APIError
	if errors.As(err, &api) {
		switch api.ErrorCode() {
		case "NoSuchKey", "NotFound":
			return true
		}
	}
	return false
}

var _ Driver = (*s3Driver)(nil)
