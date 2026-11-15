//go:build !linux && !darwin

package ui

import (
	"errors"
	"os"
)

func enableCbreak(_ *os.File) (func(), error) {
	return nil, errors.New("interactive arrow-key picker is not supported on this platform; specify sandbox name directly")
}
