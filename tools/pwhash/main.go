// Command pwhash prints an argon2id hash (the same parameters the app uses)
// for a password, so operators can bootstrap user rows directly in SQL
// without going through the invite flow.
//
//	go run ./tools/pwhash 'S3cret!'
package main

import (
	"fmt"
	"os"

	"github.com/shaneburrell/quikticket/internal/authn"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: pwhash <password>")
		os.Exit(2)
	}
	h, err := authn.HashPassword(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "pwhash:", err)
		os.Exit(1)
	}
	fmt.Print(h)
}
