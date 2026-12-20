//go:build !windows

package config

import "os"

func privateRoot(path string) (string, error) { return path, nil }

func createPrivateFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
}

// ReplaceFile publishes a completed file in the same filesystem.
func ReplaceFile(src, dst string) error { return os.Rename(src, dst) }
