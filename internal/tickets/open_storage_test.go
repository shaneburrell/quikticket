package tickets

import (
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/shaneburrell/quikticket/internal/config"
)

func TestNewStopsWhenS3BucketMissing(t *testing.T) {
	cfg := &config.Config{Env: "prod"}
	cfg.Storage.Driver = "s3"
	cfg.Storage.S3.SecretKey = "s3cr3t-value"
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	defer func() {
		rec := recover()
		if rec == nil {
			t.Fatal("New returned; s3 without a bucket must stop startup")
		}
		if strings.Contains(fmt.Sprint(rec), "s3cr3t-value") {
			t.Fatalf("panic leaked a credential: %v", rec)
		}
	}()
	New(cfg, nil, logger)
}

func TestNewLocalStillOpens(t *testing.T) {
	cfg := &config.Config{}
	cfg.Storage.Driver = "local"
	cfg.Storage.Dir = t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := New(cfg, nil, logger)
	if svc.Storage() == nil {
		t.Fatal("local Open did not install a driver")
	}
}
