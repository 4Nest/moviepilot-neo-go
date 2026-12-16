//go:build linux

package api

import (
	"encoding/hex"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

const (
	linuxBtrfsSuperMagic = uint32(0x9123683e)
	linuxZFSSuperMagic   = uint32(0x2fc12fc1)
	// BTRFS_IOC_FS_INFO = _IOR(0x94, 31, struct btrfs_ioctl_fs_info_args[1024])
	linuxBtrfsIocFsInfo = uintptr(0x8400941f)
)

// statFSUsage 采集单个本地路径所属文件系统的容量与物理池去重标识（Linux）。
// - 优先使用 st.Frsize（在 FUSE/rclone 等挂载上 Blocks 以 Frsize 为单位，而非 Bsize），拒绝无效 unit/Blocks==0；
// - 对 Btrfs 子卷调用 BTRFS_IOC_FS_INFO 获取共享 16 字节池 UUID（失败时回退 /proc/self/mountinfo 挂载源），避免 Synology/NAS 同池多子卷重复翻倍统计；
// - 对 ZFS 数据集按 /proc/self/mountinfo 归并到 zpool 名称，避免同池多 dataset 重复叠加；
// - 其余文件系统优先采用非零 FSID，全零 FSID 回退 st_dev。
func statFSUsage(path string) (fsUsageSample, bool) {
	var statT syscall.Stat_t
	if err := syscall.Stat(path, &statT); err != nil {
		return fsUsageSample{}, false
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return fsUsageSample{}, false
	}
	unit := int64(st.Frsize)
	if unit <= 0 {
		unit = int64(st.Bsize)
	}
	if unit <= 0 || st.Blocks == 0 {
		return fsUsageSample{}, false
	}
	bsize := uint64(unit)
	total := uint64(st.Blocks) * bsize
	avail := uint64(0)
	if st.Bavail > 0 {
		avail = uint64(st.Bavail) * bsize
	}
	used := uint64(0)
	if total >= avail {
		used = total - avail
	}

	fsKey := resolveLinuxFSKey(path, uint32(st.Type), uint64(statT.Dev), st.Fsid.X__val)
	return fsUsageSample{
		fsKey: fsKey,
		total: total,
		used:  used,
		avail: avail,
	}, true
}

func resolveLinuxFSKey(path string, fsType uint32, dev uint64, fsid [2]int32) string {
	switch fsType {
	case linuxBtrfsSuperMagic:
		if uuid := readLinuxBtrfsPoolUUID(path); uuid != "" {
			return "btrfs:" + uuid
		}
		if src := lookupLinuxMountinfoSource(dev); src != "" {
			return "btrfs-src:" + src
		}
	case linuxZFSSuperMagic:
		if src := lookupLinuxMountinfoSource(dev); src != "" {
			pool := strings.SplitN(src, "/", 2)[0]
			if pool != "" {
				return "zfs:" + pool
			}
		}
	}
	if fsid[0] != 0 || fsid[1] != 0 {
		return fmt.Sprintf("fsid:%d:%d", fsid[0], fsid[1])
	}
	return "dev:" + strconv.FormatUint(dev, 10)
}

func readLinuxBtrfsPoolUUID(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	// struct btrfs_ioctl_fs_info_args: max_id(8) + num_devices(8) + fsid[16] + ... = 1024 bytes
	var buf [1024]byte
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), linuxBtrfsIocFsInfo, uintptr(unsafe.Pointer(&buf[0])))
	if errno != 0 {
		return ""
	}
	uuid := buf[16:32]
	nonZero := false
	for _, b := range uuid {
		if b != 0 {
			nonZero = true
			break
		}
	}
	if !nonZero {
		return ""
	}
	return hex.EncodeToString(uuid)
}

func lookupLinuxMountinfoSource(dev uint64) string {
	raw, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return ""
	}
	major, minor := linuxDevMajorMinor(dev)
	_, src, ok := parseMountinfoSourceForDev(string(raw), major, minor)
	if !ok {
		return ""
	}
	return src
}
