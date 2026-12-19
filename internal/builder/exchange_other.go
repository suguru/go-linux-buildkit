//go:build !linux && !darwin

package builder

import "errors"

func exchangeCache(a, b string) error {
	return errors.New("atomic cache exchange requires Linux or macOS")
}
