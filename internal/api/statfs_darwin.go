//go:build darwin

package api

import (
	"fmt"
	"strconv"
	"syscall"
)

// statFSUsage 采集单个本地路径所属文件系统的容量与去重标识（macOS / Darwin）。
func statFSUsage(path string) (fsUsageSample, bool) {
	var statT syscall.Stat_t
	if err := syscall.Stat(path, &statT); err != nil {
		return fsUsageSample{}, false
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return fsUsageSample{}, false
	}
	if st.Bsize == 0 || st.Blocks == 0 {
		return fsUsageSample{}, false
	}
	bsize := uint64(st.Bsize)
	total := st.Blocks * bsize
	avail := st.Bavail * bsize
	used := uint64(0)
	if total >= avail {
		used = total - avail
	}
	fsKey := ""
	if st.Fsid.Val[0] != 0 || st.Fsid.Val[1] != 0 {
		fsKey = fmt.Sprintf("fsid:%d:%d", st.Fsid.Val[0], st.Fsid.Val[1])
	} else {
		fsKey = "dev:" + strconv.FormatUint(uint64(statT.Dev), 10)
	}
	return fsUsageSample{
		fsKey: fsKey,
		total: total,
		used:  used,
		avail: avail,
	}, true
}
