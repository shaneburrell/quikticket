// Package version carries build-time metadata injected with -ldflags.
package version

import (
	"fmt"
	"runtime"
)

var (
	// Version is the semantic version, or "dev" for untagged builds.
	Version = "dev"
	// Commit is the git SHA the binary was built from.
	Commit = "none"
	// Date is the build date in RFC3339 form.
	Date = "unknown"
)

// Report returns a one-line human readable version string.
func Report() string {
	return fmt.Sprintf("quikticket %s (commit %s, built %s, %s)", Version, Commit, Date, runtime.Version())
}

// JSON returns the fields exposed by the /version endpoint.
type JSON struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Date    string `json:"date"`
	Go      string `json:"go"`
}

// AsJSON converts the linker values into an API response body.
func AsJSON() JSON {
	return JSON{Version: Version, Commit: Commit, Date: Date, Go: runtime.Version()}
}
