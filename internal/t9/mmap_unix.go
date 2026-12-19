//go:build linux || darwin || ios

package t9

import (
	"os"
	"syscall"
)

// mmapFile 只读映射文件：不占堆，页面由系统按需调入、压力下可回收，
// 正适合键盘扩展的内存上限。用标准库 syscall，不引 x/sys 依赖。
// iOS 上 syscall.Mmap 是否可用在 IPA 编译步验证；不可用就把 ios
// 从构建标签去掉，自动回退整文件读入（文件约 11MB，仍在预算内）。
func mmapFile(path string) (data []byte, mapped []byte, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	size := fi.Size()
	if size == 0 {
		return nil, nil, os.ErrInvalid
	}
	b, err := syscall.Mmap(int(f.Fd()), 0, int(size), syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		return nil, nil, err
	}
	return b, b, nil
}

func munmapFile(b []byte) error {
	return syscall.Munmap(b)
}
