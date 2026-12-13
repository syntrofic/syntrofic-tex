//go:build !unix

package httpapp

import (
	"fmt"
	"os"
)

func openRegular(path string) (*os.File, error) {
	return nil, fmt.Errorf("source archive requires a unix system")
}
