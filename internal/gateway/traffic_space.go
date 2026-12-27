//go:build !windows

package gateway

import (
	"errors"

	"golang.org/x/sys/unix"
)

func trafficSpace(dir string) error {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return err
	}
	if int64(st.Bavail)*int64(st.Bsize) < 8<<30 {
		return errors.New("less than 8 GiB free on traffic volume")
	}
	return nil
}
