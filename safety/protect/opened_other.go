//go:build !linux && !darwin && !windows

package protect

import (
	"errors"
	"os"
)

// openedPath fails closed on platforms without descriptor-path lookup so
// OpenChecked never verifies against a re-followed path name.
func openedPath(_ *os.File) (string, error) {
	return "", errors.New("protect: descriptor path lookup is unsupported on this platform")
}
