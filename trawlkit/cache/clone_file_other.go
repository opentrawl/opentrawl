//go:build !darwin

package cache

import "errors"

func cloneFile(string, string) error {
	return errors.ErrUnsupported
}
