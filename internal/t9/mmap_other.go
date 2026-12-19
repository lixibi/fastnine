//go:build !linux && !darwin && !ios

package t9

import "errors"

var errMmapUnsupported = errors.New("此平台不支持 mmap")

func mmapFile(path string) (data []byte, mapped []byte, err error) {
	return nil, nil, errMmapUnsupported
}

func munmapFile(b []byte) error { return nil }
