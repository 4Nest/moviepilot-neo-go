//go:build unix

package pluginhost

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

func terminateProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}

func terminatePGID(pgid int) error {
	if pgid <= 1 {
		return nil
	}
	return syscall.Kill(-pgid, syscall.SIGTERM)
}

func killPGID(pgid int) error {
	if pgid <= 1 {
		return nil
	}
	return syscall.Kill(-pgid, syscall.SIGKILL)
}

func isProcessAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func isProcessGroupAlive(pgid int) bool {
	if pgid <= 1 {
		return false
	}
	err := syscall.Kill(-pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// lookupProcessExePath 查询指定 PID 对应的可执行文件绝对路径，用于防止 PID 复用误杀。
func lookupProcessExePath(pid int) (string, error) {
	if pid <= 1 {
		return "", fmt.Errorf("invalid pid %d", pid)
	}
	if runtime.GOOS == "linux" {
		link, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
		if err != nil {
			return "", err
		}
		link = strings.TrimSuffix(link, " (deleted)")
		if realPath, rErr := filepath.EvalSymlinks(link); rErr == nil {
			return realPath, nil
		}
		return link, nil
	}
	// macOS / BSD：通过 ps -p <pid> -o comm= 读取真实可执行路径
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
	if err != nil {
		return "", err
	}
	comm := strings.TrimSpace(string(out))
	if comm == "" {
		return "", os.ErrNotExist
	}
	if realPath, rErr := filepath.EvalSymlinks(comm); rErr == nil {
		return realPath, nil
	}
	return comm, nil
}

// processGroupRSSBytes 采样整个进程组（含插件派生的 ffmpeg 等所有子进程）的常驻内存 RSS 总字节数。
func processGroupRSSBytes(pgid int) (int64, error) {
	if pgid <= 1 {
		return 0, nil
	}
	if runtime.GOOS == "linux" {
		return linuxProcessGroupRSSBytes(pgid)
	}
	return psProcessGroupRSSBytes(pgid)
}

func linuxProcessGroupRSSBytes(pgid int) (int64, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, err
	}
	pageSize := int64(os.Getpagesize())
	var total int64
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		statRaw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			continue
		}
		// /proc/<pid>/stat 中 comm 可能含空格与括号，取最后一个 ')' 之后的字段：state(0) ppid(1) pgrp(2)
		idx := bytes.LastIndexByte(statRaw, ')')
		if idx < 0 || idx+2 >= len(statRaw) {
			continue
		}
		fields := strings.Fields(string(statRaw[idx+2:]))
		if len(fields) < 3 {
			continue
		}
		pgrp, err := strconv.Atoi(fields[2])
		if err != nil || pgrp != pgid {
			continue
		}
		statmRaw, err := os.ReadFile(fmt.Sprintf("/proc/%d/statm", pid))
		if err != nil {
			continue
		}
		mFields := strings.Fields(string(statmRaw))
		if len(mFields) < 2 {
			continue
		}
		rssPages, err := strconv.ParseInt(mFields[1], 10, 64)
		if err != nil || rssPages < 0 {
			continue
		}
		total += rssPages * pageSize
	}
	return total, nil
}

func psProcessGroupRSSBytes(pgid int) (int64, error) {
	out, err := exec.Command("ps", "-axo", "pgid=,rss=").Output()
	if err != nil {
		return 0, err
	}
	var totalKB int64
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		p, err1 := strconv.Atoi(fields[0])
		rssKB, err2 := strconv.ParseInt(fields[1], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		if p == pgid && rssKB > 0 {
			totalKB += rssKB
		}
	}
	return totalKB * 1024, nil
}

// currentHostBootID 返回当前宿主内核启动唯一标识（Linux 读取 /proc/sys/kernel/random/boot_id，其他平台返回空串）。
func currentHostBootID() string {
	if runtime.GOOS != "linux" {
		return ""
	}
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// parseLinuxProcStat 解析 /proc/<pid>/stat，返回 pgrp（进程组 ID）与 starttime（启动时钟滴答）。
func parseLinuxProcStat(statRaw []byte) (pgrp int, startTicks uint64, ok bool) {
	idx := bytes.LastIndexByte(statRaw, ')')
	if idx < 0 || idx+2 >= len(statRaw) {
		return 0, 0, false
	}
	// ')' 之后的字段依次为：state(0) ppid(1) pgrp(2) ... starttime(19)
	fields := strings.Fields(string(statRaw[idx+2:]))
	if len(fields) < 20 {
		return 0, 0, false
	}
	pg, err1 := strconv.Atoi(fields[2])
	ticks, err2 := strconv.ParseUint(fields[19], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return pg, ticks, true
}

// lookupProcessStartTicks 读取进程启动时间指纹（仅 Linux /proc/<pid>/stat 可用）。
func lookupProcessStartTicks(pid int) (uint64, bool) {
	if runtime.GOOS != "linux" || pid <= 1 {
		return 0, false
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, false
	}
	_, ticks, ok := parseLinuxProcStat(raw)
	return ticks, ok
}

// verifyOrphanProcessGroup 在主 PID 已退出但 PGID 仍存活时验证该进程组是否确实归属于目标插件。
// 非 Linux 平台缺少可靠的 /proc 进程组成员与环境校验，一律保守返回 false 防止误杀复用 PGID 的无关进程组。
func verifyOrphanProcessGroup(rec pidRecord) (bool, string) {
	if runtime.GOOS != "linux" {
		return false, "non-linux platform cannot verify stale pgid without live leader"
	}
	return verifyLinuxProcGroupOwnership("/proc", rec)
}

// verifyLinuxProcGroupOwnership 遍历 procRoot 校验 pgrp == rec.PGID 的存活进程成员归属。
func verifyLinuxProcGroupOwnership(procRoot string, rec pidRecord) (bool, string) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return false, "cannot read procfs"
	}
	expectedDir := ""
	if strings.TrimSpace(rec.ExePath) != "" {
		cleanExe := filepath.Clean(rec.ExePath)
		if realExe, rErr := filepath.EvalSymlinks(cleanExe); rErr == nil {
			cleanExe = realExe
		}
		expectedDir = filepath.Dir(cleanExe)
	}
	expectedEnvToken := ""
	if strings.TrimSpace(rec.PluginID) != "" {
		expectedEnvToken = "MP_PLUGIN_ID=" + strings.TrimSpace(rec.PluginID)
	}

	members := 0
	matchedOwner := false
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 {
			continue
		}
		statRaw, err := os.ReadFile(filepath.Join(procRoot, e.Name(), "stat"))
		if err != nil {
			continue
		}
		pgrp, ticks, ok := parseLinuxProcStat(statRaw)
		if !ok || pgrp != rec.PGID {
			continue
		}
		members++
		// 若存在主进程启动时间指纹，任何早于主进程启动的成员均证明 PGID 属于更早启动的无关进程组
		if rec.StartTicks > 0 && ticks > 0 && ticks < rec.StartTicks {
			return false, fmt.Sprintf("member pid %d predates plugin start (%d < %d)", pid, ticks, rec.StartTicks)
		}
		// 1) 校验 /proc/<pid>/exe 是否匹配原插件二进制或位于其插件目录下
		if exeLink, lErr := os.Readlink(filepath.Join(procRoot, e.Name(), "exe")); lErr == nil {
			exeLink = strings.TrimSuffix(exeLink, " (deleted)")
			if exePathsMatch(rec.ExePath, exeLink) {
				matchedOwner = true
				continue
			}
			if expectedDir != "" && expectedDir != "." && expectedDir != string(filepath.Separator) {
				normLink := filepath.Clean(exeLink)
				if realLink, rErr := filepath.EvalSymlinks(normLink); rErr == nil {
					normLink = realLink
				}
				if strings.HasPrefix(normLink, expectedDir+string(filepath.Separator)) {
					matchedOwner = true
					continue
				}
			}
		}
		// 2) 校验 /proc/<pid>/environ 是否继承了插件专属标识 MP_PLUGIN_ID=<id>
		if expectedEnvToken != "" {
			if envRaw, eErr := os.ReadFile(filepath.Join(procRoot, e.Name(), "environ")); eErr == nil {
				for _, kv := range bytes.Split(envRaw, []byte{0}) {
					if string(kv) == expectedEnvToken {
						matchedOwner = true
						break
					}
				}
			}
		}
	}
	if members == 0 {
		return false, "no live process members found for pgid"
	}
	if !matchedOwner {
		return false, "pgid members do not match plugin executable or environment"
	}
	return true, ""
}
