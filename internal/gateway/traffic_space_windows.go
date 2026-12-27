package gateway

import (
	"errors"

	"golang.org/x/sys/windows"
)

func trafficSpace(dir string) error {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return err
	}
	var free uint64
	if err := windows.GetDiskFreeSpaceEx(p, &free, nil, nil); err != nil {
		return err
	}
	if free < 8<<30 {
		return errors.New("less than 8 GiB free on traffic volume")
	}
	return nil
}
