package session

import (
	"errors"
	"syscall"
)

func retryLeaseRename(err error) bool {
	return errors.Is(err, errorSharingViolation) || errors.Is(err, syscall.ERROR_ACCESS_DENIED)
}
