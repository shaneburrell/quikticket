package storage

import (
	"errors"
	"fmt"
	"strings"

	"github.com/shaneburrell/quikticket/internal/config"
)

// Open returns the attachment driver selected by cfg.Storage.Driver.
//
// "local" (and an empty driver) keeps the on-disk behavior: an empty directory
// means no driver, not an error. "s3" with an empty bucket returns an error so
// the process can fail at startup instead of on the first upload.
func Open(cfg *config.Config) (Driver, error) {
	if cfg == nil {
		return nil, errors.New("storage: nil config")
	}
	switch strings.ToLower(strings.TrimSpace(cfg.Storage.Driver)) {
	case "":
		return nil, nil
	case "local":
		if strings.TrimSpace(cfg.Storage.Dir) == "" {
			return nil, nil
		}
		return NewLocal(cfg.Storage.Dir)
	case "s3":
		return openS3(cfg)
	default:
		return nil, fmt.Errorf("storage: unknown driver %q", cfg.Storage.Driver)
	}
}
