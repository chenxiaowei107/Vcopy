package main

import (
	"encoding/binary"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"unsafe"

	"golang.org/x/sys/windows"
)

const rootPath = "" // Windows 下各盘符直接列在“设备”中

const posixPerms = false

var errnoText = map[syscall.Errno]string{
	windows.ERROR_ACCESS_DENIED:        "没有访问权限",
	windows.ERROR_SHARING_VIOLATION:    "文件正被其他程序占用",
	windows.ERROR_LOCK_VIOLATION:       "文件正被其他程序占用",
	windows.ERROR_DISK_FULL:            "目标磁盘满了",
	windows.ERROR_HANDLE_DISK_FULL:     "目标磁盘满了",
	windows.ERROR_WRITE_PROTECT:        "目标磁盘是只读的（可能开了写保护）",
	windows.ERROR_CRC:                  "读写出错，磁盘可能有坏道或接触不良",
	windows.ERROR_IO_DEVICE:            "读写出错，磁盘可能有坏道或接触不良",
	windows.ERROR_FILENAME_EXCED_RANGE: "文件名或路径太长",
	windows.ERROR_INVALID_NAME:         "文件名含有目标磁盘不支持的字符",
	windows.ERROR_FILE_TOO_LARGE:       "文件太大，目标磁盘不支持超过 4GB 的文件",
	windows.ERROR_FILE_NOT_FOUND:       "文件不见了（可能已被移动或删除）",
	windows.ERROR_PATH_NOT_FOUND:       "文件夹不见了（可能已被移动或删除）",
	windows.ERROR_NOT_READY:            "设备未就绪或已断开",
	windows.ERROR_DEVICE_NOT_CONNECTED: "设备已断开",
	windows.ERROR_DEV_NOT_EXIST:        "设备已断开",
	windows.ERROR_SEM_TIMEOUT:          "设备没有响应",
}

var transientErrnos = map[syscall.Errno]bool{
	windows.ERROR_CRC: true, windows.ERROR_IO_DEVICE: true, windows.ERROR_SEM_TIMEOUT: true,
	windows.ERROR_SHARING_VIOLATION: true, windows.ERROR_LOCK_VIOLATION: true,
}

var goneErrnos = map[syscall.Errno]bool{
	windows.ERROR_NOT_READY: true, windows.ERROR_DEVICE_NOT_CONNECTED: true, windows.ERROR_DEV_NOT_EXIST: true,
	windows.ERROR_IO_DEVICE: true, windows.ERROR_PATH_NOT_FOUND: true,
}

// fatalErrnos 设备级故障：连续出现时说明继续拷也没有意义（见 breaker）
var fatalErrnos = map[syscall.Errno]string{
	windows.ERROR_DISK_FULL: "full", windows.ERROR_HANDLE_DISK_FULL: "full",
	windows.ERROR_WRITE_PROTECT: "ro",
	windows.ERROR_NOT_READY:     "io", windows.ERROR_DEVICE_NOT_CONNECTED: "io", windows.ERROR_DEV_NOT_EXIST: "io",
	windows.ERROR_IO_DEVICE: "io", windows.ERROR_CRC: "io", windows.ERROR_SEM_TIMEOUT: "io",
}

func pathKey(p string) string { return strings.ToLower(p) }

func needWinNames(string) bool { return true }

func foldCaseFS(string) bool { return true }

func fileIno(fs.FileInfo) uint64 { return 0 }

// longPath 超过 MAX_PATH 的路径加上 \\?\ 前缀，直接调用系统 API 时也能用（Go 的 os 包会自动处理）
func longPath(p string) string {
	if len(p) < 248 {
		return p
	}
	return longPathName(p)
}

func isHiddenEntry(e fs.DirEntry) bool {
	if strings.HasPrefix(e.Name(), ".") || strings.HasPrefix(e.Name(), "$") {
		return true
	}
	info, err := e.Info()
	if err != nil {
		return false
	}
	if a, ok := info.Sys().(*syscall.Win32FileAttributeData); ok {
		return a.FileAttributes&(windows.FILE_ATTRIBUTE_HIDDEN|windows.FILE_ATTRIBUTE_SYSTEM) != 0
	}
	return false
}

func volumeRoot(p string) string {
	v := filepath.VolumeName(p)
	if v == "" {
		return ""
	}
	return v + `\`
}

func utf16(s string) *uint16 {
	p, _ := windows.UTF16PtrFromString(s)
	return p
}

func volumeInfo(root string) (label, fsType string, readOnly bool) {
	lb := make([]uint16, 261)
	fb := make([]uint16, 261)
	var flags uint32
	if windows.GetVolumeInformation(utf16(root), &lb[0], uint32(len(lb)), nil, nil, &flags, &fb[0], uint32(len(fb))) != nil {
		return "", "", false
	}
	switch strings.ToUpper(windows.UTF16ToString(fb)) {
	case "FAT32", "FAT":
		fsType = "vfat"
	case "EXFAT":
		fsType = "exfat"
	case "NTFS":
		fsType = "ntfs"
	default:
		fsType = windows.UTF16ToString(fb)
	}
	return windows.UTF16ToString(lb), fsType, flags&windows.FILE_READ_ONLY_VOLUME != 0
}

func diskSpace(root string) (total, free uint64, ok bool) {
	var avail, tot, totFree uint64
	if windows.GetDiskFreeSpaceEx(utf16(root), &avail, &tot, &totFree) != nil {
		return 0, 0, false
	}
	return tot, avail, true
}

func platformFsInfo(base string, info *FsInfo) {
	root := volumeRoot(base)
	if root == "" {
		return
	}
	info.Mount = encodePath(root)
	label, fsType, ro := volumeInfo(root)
	info.Device, info.FsType, info.ReadOnly = label, fsType, ro
	info.Removable = isRemovableRoot(root)
	info.Total, info.Free, info.spaceKnown = diskSpace(root)
	info.Cluster = clusterSize(root)
}

var procGetDiskFreeSpaceW = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetDiskFreeSpaceW")

// clusterSize 簇大小：每个文件实际占用的空间要按簇向上取整
func clusterSize(root string) uint64 {
	var spc, bps, free, total uint32
	r, _, _ := procGetDiskFreeSpaceW.Call(uintptr(unsafe.Pointer(utf16(root))),
		uintptr(unsafe.Pointer(&spc)), uintptr(unsafe.Pointer(&bps)),
		uintptr(unsafe.Pointer(&free)), uintptr(unsafe.Pointer(&total)))
	if r == 0 {
		return 0
	}
	return uint64(spc) * uint64(bps)
}

// storageQuery 对卷执行 IOCTL_STORAGE_QUERY_PROPERTY（不需要管理员权限）
func storageQuery(root string, propertyID uint32, out []byte) uint32 {
	h, err := windows.CreateFile(utf16(`\\.\`+strings.TrimSuffix(root, `\`)), 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return 0
	}
	defer windows.CloseHandle(h)
	q := struct {
		PropertyID, QueryType uint32
		Extra                 [4]byte
	}{PropertyID: propertyID}
	var n uint32
	if windows.DeviceIoControl(h, 0x2D1400, (*byte)(unsafe.Pointer(&q)), uint32(unsafe.Sizeof(q)),
		&out[0], uint32(len(out)), &n, nil) != nil {
		return 0
	}
	return n
}

const busTypeUSB = 7

// USB 移动硬盘可能报告为本地磁盘。查询失败时保留未知状态，不启用额外并发。
func storageBusType(root string) uint32 {
	buf := make([]byte, 1024)
	if storageQuery(root, 0, buf) < 32 { // StorageDeviceProperty → STORAGE_DEVICE_DESCRIPTOR
		return 0
	}
	return binary.LittleEndian.Uint32(buf[28:32])
}

// isRemovableRoot U 盘、读卡器，以及接在 USB 上的移动硬盘
func isRemovableRoot(root string) bool {
	return windows.GetDriveType(utf16(root)) == windows.DRIVE_REMOVABLE || storageBusType(root) == busTypeUSB
}

func detectDisk(path string) diskKind {
	root := volumeRoot(resolveExisting(existingAncestor(path)))
	if root == "" {
		return diskUnknown
	}
	switch windows.GetDriveType(utf16(root)) {
	case windows.DRIVE_REMOVABLE:
		return diskRemovable
	case windows.DRIVE_FIXED:
		switch storageBusType(root) {
		case 0:
			return diskUnknown
		case busTypeUSB:
			return diskRemovable
		}
	default:
		return diskUnknown
	}
	// StorageDeviceSeekPenaltyProperty → DEVICE_SEEK_PENALTY_DESCRIPTOR{Version, Size uint32; IncursSeekPenalty byte}
	buf := make([]byte, 12)
	if storageQuery(root, 7, buf) < 9 {
		return diskUnknown
	}
	if buf[8] != 0 {
		return diskHDD
	}
	return diskSSD
}

func platformVolumes() []Place {
	var vols []Place
	mask, err := windows.GetLogicalDrives()
	if err != nil {
		return nil
	}
	for i := 0; i < 26; i++ {
		if mask&(1<<uint(i)) == 0 {
			continue
		}
		letter := string(rune('A' + i))
		root := letter + `:\`
		dt := windows.GetDriveType(utf16(root))
		if dt == windows.DRIVE_NO_ROOT_DIR || dt == windows.DRIVE_UNKNOWN {
			continue
		}
		total, free, ok := diskSpace(root)
		if !ok || total == 0 {
			continue // 无介质的光驱/读卡器
		}
		label, fsType, _ := volumeInfo(root)
		p := Place{Path: root, Kind: "disk", FsName: fsTypeName(fsType), Total: total, Free: free}
		if dt == windows.DRIVE_REMOVABLE || (dt == windows.DRIVE_FIXED && storageBusType(root) == busTypeUSB) {
			p.Kind, p.Removable = "usb", true
		}
		if label == "" {
			label = "本地磁盘"
			if p.Removable {
				label = "U 盘"
			} else if dt == windows.DRIVE_REMOTE {
				label = "网络磁盘"
			}
		}
		p.Name = label + " (" + letter + ":)"
		vols = append(vols, p)
	}
	return vols
}

// ---------- IO 辅助 ----------

// syncFS Windows 下普通用户无法整盘刷新，文件在改名前逐个 Sync，改名采用 WRITE_THROUGH
func syncFS(string) error { return nil }

func openFile(path string, flag int, perm uint32) (*os.File, error) {
	return os.OpenFile(path, flag, fs.FileMode(perm))
}

// openNoCache 无缓存方式打开，读到的一定是磁盘上的真实数据（缓冲区需 4KB 对齐）
func openNoCache(path string) (*os.File, error) {
	g, e := guardDir(filepath.Dir(path), false)
	if e != nil {
		return nil, e
	}
	defer g.close()
	if st, e := os.Lstat(path); e != nil {
		return nil, e
	} else if isLink(st) {
		return nil, errLink
	}
	h, err := windows.CreateFile(utf16(longPath(path)), windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_NO_BUFFERING|windows.FILE_FLAG_SEQUENTIAL_SCAN, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}

func adviseSequential(*os.File) {}

func dropCache(*os.File, int64, int64) {}

func sameDevice(string, string) bool { return false }

func kernelCopy(_, _ *os.File, _ int64, _ func(int64) error) (bool, error) { return false, nil }

type writeback struct{}

func newWriteback(*os.File, int64) *writeback { return &writeback{} }

func (w *writeback) advance(int64) error { return nil }

func (w *writeback) finish(int64) (int64, error) { return 0, nil }

// flusher Windows 在关闭文件前已确认写入
type flusher struct{ onReady func(*fileTask) }

func newFlusher(func(*fileTask, error)) *flusher { return &flusher{} }

func (fl *flusher) hold(f *os.File, _ *fileTask, _ int64) { _ = f.Close() }

func (fl *flusher) drain() {}
