//go:build !windows

package session

func retryLeaseRename(error) bool { return false }
