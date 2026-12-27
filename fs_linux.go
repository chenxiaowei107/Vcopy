package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const rootPath = "/"

const posixPerms = true

var errnoText = map[syscall.Errno]string{
	syscall.EACCES:       "没有访问权限",
	syscall.EPERM:        "没有访问权限",
	syscall.ENOSPC:       "目标磁盘满了",
	syscall.EDQUOT:       "目标磁盘满了",
	syscall.EROFS:        "目标磁盘是只读的，无法写入",
	syscall.EIO:          "读写出错，磁盘可能有坏道或接触不良",
	syscall.ENAMETOOLONG: "文件名太长",
	syscall.EINVAL:       "文件名含有目标磁盘不支持的字符",
	syscall.EFBIG:        "文件太大，目标磁盘不支持超过 4GB 的文件",
	syscall.ENOENT:       "文件不见了（可能已被移动或删除）",
	syscall.ENOTDIR:      "有同名的文件挡住了文件夹",
	syscall.EISDIR:       "目标位置有同名的文件夹",
	syscall.EBUSY:        "文件正被其他程序占用",
	syscall.ETXTBSY:      "文件正被其他程序占用",
	syscall.ENODEV:       "设备已断开",
	syscall.ENXIO:        "设备已断开",
	syscall.ENOTCONN:     "设备已断开",
	syscall.ETIMEDOUT:    "设备没有响应",
}

var transientErrnos = map[syscall.Errno]bool{
	syscall.EIO: true, syscall.ETIMEDOUT: true, syscall.EAGAIN: true, syscall.EINTR: true, syscall.EBUSY: true,
}

var goneErrnos = map[syscall.Errno]bool{
	syscall.EIO: true, syscall.ENODEV: true, syscall.ENXIO: true, syscall.ENOTCONN: true, syscall.ENOENT: true,
}

// fatalErrnos 设备级故障：连续出现时说明继续拷也没有意义（见 breaker）
var fatalErrnos = map[syscall.Errno]string{
	syscall.ENOSPC: "full", syscall.EDQUOT: "full",
	syscall.EROFS: "ro",
	syscall.EIO:   "io", syscall.ENODEV: "io", syscall.ENXIO: "io", syscall.ENOTCONN: "io", syscall.ETIMEDOUT: "io",
}

func pathKey(p string) string { return p }

// needWinNames 目标文件系统是否有 Windows 的文件名限制
func needWinNames(fsType string) bool { return isWindowsFS(fsType) }

// foldCaseFS 目标文件系统是否不区分文件名大小写（A.txt 和 a.txt 是同一个文件）
func foldCaseFS(fsType string) bool {
	return isWindowsFS(fsType) || fsType == "cifs" || fsType == "smb3"
}

func fileIno(info fs.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return st.Ino
	}
	return 0
}

func isHiddenEntry(e fs.DirEntry) bool { return strings.HasPrefix(e.Name(), ".") }

// ---------- 挂载信息 ----------

type mountEntry struct {
	Device, Mount, FsType, Options string
}

func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func readMounts() []mountEntry {
	b, err := os.ReadFile("/proc/self/mounts")
	if err != nil {
		return nil
	}
	var out []mountEntry
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		out = append(out, mountEntry{unescapeMount(f[0]), unescapeMount(f[1]), f[2], f[3]})
	}
	return out
}

func mountOf(path string, mounts []mountEntry) *mountEntry {
	var best *mountEntry
	for i := range mounts {
		m := &mounts[i]
		if isWithin(path, m.Mount) && (best == nil || len(m.Mount) >= len(best.Mount)) {
			best = m
		}
	}
	return best
}

func platformFsInfo(base string, info *FsInfo) {
	if m := mountOf(base, readMounts()); m != nil {
		info.Mount = encodePath(m.Mount)
		info.Device = displayPath(m.Device)
		info.FsType = m.FsType
		info.Removable = isRemovableDevice(m.Device)
		for _, o := range strings.Split(m.Options, ",") {
			if o == "ro" {
				info.ReadOnly = true
			}
		}
	}
	var sfs unix.Statfs_t
	if unix.Statfs(base, &sfs) == nil {
		info.Total = sfs.Blocks * uint64(sfs.Bsize)
		info.spaceKnown = true
		info.Free = sfs.Bavail * uint64(sfs.Bsize)
		info.Cluster = uint64(sfs.Bsize) // vfat/exfat 下就是簇大小
	}
}

func sysBlockDir(dev string) string {
	if !strings.HasPrefix(dev, "/dev/") {
		return ""
	}
	real, err := filepath.EvalSymlinks(dev)
	if err != nil {
		real = dev
	}
	sys, err := filepath.EvalSymlinks("/sys/class/block/" + filepath.Base(real))
	if err != nil {
		return ""
	}
	return sys
}

func isRemovableDevice(dev string) bool {
	sys := sysBlockDir(dev)
	if sys == "" {
		return false
	}
	if strings.Contains(sys, "/usb") {
		return true
	}
	for d := sys; d != "/" && d != "."; d = filepath.Dir(d) {
		if b, err := os.ReadFile(filepath.Join(d, "removable")); err == nil && strings.TrimSpace(string(b)) == "1" {
			return true
		}
	}
	return false
}

func detectDisk(path string) diskKind {
	m := mountOf(resolveExisting(existingAncestor(path)), readMounts())
	if m == nil {
		return diskUnknown
	}
	if isRemovableDevice(m.Device) {
		return diskRemovable
	}
	sys := sysBlockDir(m.Device)
	for d := sys; d != "" && d != "/" && d != "."; d = filepath.Dir(d) {
		if b, err := os.ReadFile(filepath.Join(d, "queue/rotational")); err == nil {
			switch strings.TrimSpace(string(b)) {
			case "0":
				return diskSSD
			case "1":
				return diskHDD
			}
		}
	}
	return diskUnknown
}

func platformVolumes() []Place {
	seen := map[string]bool{}
	var vols []Place
	for _, m := range readMounts() {
		mp := m.Mount
		userMount := strings.HasPrefix(mp, "/media/") || strings.HasPrefix(mp, "/run/media/") || strings.HasPrefix(mp, "/mnt/")
		winFs := isWindowsFS(m.FsType) || m.FsType == "ntfs" || m.FsType == "ntfs3" || m.FsType == "fuseblk"
		if !userMount && !(winFs && strings.HasPrefix(m.Device, "/dev/")) {
			continue
		}
		if seen[mp] || strings.HasPrefix(mp, "/boot") || mp == "/" {
			continue
		}
		seen[mp] = true
		p := Place{Name: displayPath(filepath.Base(mp)), Path: encodePath(mp), Kind: "disk", FsName: fsTypeName(m.FsType)}
		var sfs unix.Statfs_t
		if unix.Statfs(mp, &sfs) == nil {
			p.Total = sfs.Blocks * uint64(sfs.Bsize)
			p.Free = sfs.Bavail * uint64(sfs.Bsize)
		}
		if p.Total == 0 {
			continue
		}
		if isRemovableDevice(m.Device) {
			p.Kind, p.Removable = "usb", true
		}
		vols = append(vols, p)
	}
	return vols
}

// ---------- IO 辅助 ----------

// syncFS 将目标文件系统的缓存全部刷入磁盘
// openFile 直接用系统调用打开普通文件，再交给 os.NewFile。
// os.OpenFile 打开每个文件都会先试着把它注册进网络轮询器（普通文件注册不了），
// 之后每次取句柄又要改回阻塞模式，一个文件要多出五六次系统调用；拷几万个小文件时很明显
func openFile(path string, flag int, perm uint32) (*os.File, error) {
	for {
		fd, err := unix.Open(path, flag|unix.O_CLOEXEC|unix.O_NOFOLLOW, perm)
		if err == nil {
			return os.NewFile(uintptr(fd), path), nil
		}
		if err != unix.EINTR {
			return nil, &os.PathError{Op: "open", Path: path, Err: err}
		}
	}
}

// renameFile 改名。os.Rename 每次会先查一下新名字是不是文件夹（多一次系统调用）；
// 是文件夹时系统本身就会报错（EISDIR），不用多查
func renameFile(from, to string) error {
	for {
		err := unix.Rename(from, to)
		if err == nil {
			return nil
		}
		if err != unix.EINTR {
			return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
		}
	}
}

func syncFS(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return unix.Syncfs(int(f.Fd()))
}

// openNoCache 打开文件并丢弃其页缓存，后续读取会真正来自磁盘
func openNoCache(path string) (*os.File, error) {
	f, err := safeOpen(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	_ = unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED)
	return f, nil
}

func adviseSequential(f *os.File) {
	_ = unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_SEQUENTIAL)
}

// dropCache 已经用完的数据不再占系统缓存，拷几百 GB 时也不会把其他程序的缓存挤掉
func dropCache(f *os.File, off, n int64) {
	_ = unix.Fadvise(int(f.Fd()), off, n, unix.FADV_DONTNEED)
}

// ---------- 同盘拷贝：交给内核 ----------

// kernelCopyOK copy_file_range 在 5.3 之前的内核上有各种问题（Go 标准库也是这么处理的）
var kernelCopyOK = func() bool {
	var u unix.Utsname
	if unix.Uname(&u) != nil {
		return false
	}
	rel := unix.ByteSliceToString(u.Release[:])
	var major, minor int
	for i, part := range strings.SplitN(rel, ".", 3) {
		n := 0
		for _, c := range part {
			if c < '0' || c > '9' {
				break
			}
			n = n*10 + int(c-'0')
		}
		if i == 0 {
			major = n
		} else if i == 1 {
			minor = n
		}
	}
	return major > 5 || (major == 5 && minor >= 3)
}()

// sameDevice 源和目标是否在同一个文件系统上
func sameDevice(src, dst string) bool {
	if !kernelCopyOK {
		return false
	}
	var a, b unix.Stat_t
	if unix.Stat(src, &a) != nil || unix.Stat(existingAncestor(dst), &b) != nil {
		return false
	}
	return a.Dev == b.Dev
}

// kernelCopy 用 copy_file_range 在内核里完成拷贝：btrfs/xfs 上是瞬间完成的共享拷贝，
// NFS/SMB 上是服务器端拷贝，数据不经过本机。used=false 表示不支持，调用方照常拷贝。
// 返回时两个文件的读写位置都停在已拷贝处，调用方可以接着用普通方式拷剩下的部分。
// want 是预计还要拷的字节数：拷够了就停（省一次确认末尾的调用），文件变大由调用方最后的检查发现。
func kernelCopy(out, in *os.File, want int64, step func(n int64) error) (used bool, err error) {
	rfd, wfd := int(in.Fd()), int(out.Fd())
	var done int64
	for {
		if done >= want {
			return used, nil
		}
		n, err := unix.CopyFileRange(rfd, nil, wfd, nil, int(min(want-done, 32<<20)), 0)
		if err != nil {
			if err == unix.EINTR {
				continue
			}
			if !used && (err == unix.EXDEV || err == unix.EINVAL || err == unix.ENOSYS ||
				err == unix.EOPNOTSUPP || err == unix.EPERM || err == unix.EBADF) {
				return false, nil
			}
			return used, err
		}
		if n == 0 {
			return used, nil
		}
		used = true
		done += int64(n)
		if err := step(int64(n)); err != nil {
			return used, err
		}
	}
}

// ---------- 边写边落盘 ----------

// writeback 边写边让内核回写：每写满一段就启动这段的回写（不等待），
// 同时等待更早的一段落盘。脏数据始终有上限，显示的速度就是真实写入速度，
// 结束时也不会长时间“卡在写入磁盘”；又保留了足够的队列深度，不拖慢磁盘。
// 等待落盘时内核会报告写入错误，坏文件不会被当成拷贝成功。
type writeback struct {
	fd     int
	start  int64
	queued [][2]int64 // 已提交回写、尚未等待的段
	off    bool
}

var flushLag = int(envInt("KCOPY_FLUSH_LAG", 2))

func newWriteback(f *os.File, start int64) *writeback {
	return &writeback{fd: int(f.Fd()), start: start, off: flushChunk == 0}
}

// syncUnsupported 个别特殊文件系统不支持 sync_file_range，此时退回到最后统一刷盘
func syncUnsupported(err error) bool {
	return errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ESPIPE) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP)
}

func (w *writeback) syncRange(off, n int64, flags int) error {
	if w.off {
		return nil
	}
	err := unix.SyncFileRange(w.fd, off, n, flags)
	if err != nil && syncUnsupported(err) {
		w.off = true
		return nil
	}
	return err
}

func (w *writeback) advance(written int64) error {
	if w.off || written-w.start < flushChunk {
		return nil
	}
	if err := w.syncRange(w.start, written-w.start, unix.SYNC_FILE_RANGE_WRITE); err != nil {
		return err
	}
	w.queued = append(w.queued, [2]int64{w.start, written - w.start})
	w.start = written
	for len(w.queued) > flushLag {
		r := w.queued[0]
		w.queued = w.queued[1:]
		if err := w.syncRange(r[0], r[1],
			unix.SYNC_FILE_RANGE_WAIT_BEFORE|unix.SYNC_FILE_RANGE_WRITE|unix.SYNC_FILE_RANGE_WAIT_AFTER); err != nil {
			return err
		}
		_ = unix.Fadvise(w.fd, r[0], r[1], unix.FADV_DONTNEED)
	}
	return nil
}

// finish 启动剩余部分的回写（不等待），返回还没确认落盘的字节数，交给 flusher 稍后确认
func (w *writeback) finish(written int64) (int64, error) {
	if w.off {
		return 0, nil
	}
	from := w.start
	if len(w.queued) > 0 {
		from = w.queued[0][0]
	}
	if written > w.start {
		if err := w.syncRange(w.start, written-w.start, unix.SYNC_FILE_RANGE_WRITE); err != nil {
			return 0, err
		}
	}
	if w.off {
		return 0, nil
	}
	return written - from, nil
}

// flusher 每个拷贝协程一个：拷好的文件先不关闭，留在队列里等它在后台落盘，
// 未确认落盘的数据超过上限时才等最早的那个。小文件也能边拷边写进磁盘，
// 又不会每个文件都停下来等。确认时发现写入错误，通过 onErr 把这个文件改判为失败。
type flusher struct {
	onReady func(*fileTask)
	ring    []heldFile
	bytes   int64
	onErr   func(t *fileTask, err error)
}

type heldFile struct {
	f *os.File
	t *fileTask
	n int64
}

const (
	ringMaxBytes = 64 << 20
	ringMaxFiles = 32
)

func newFlusher(onErr func(t *fileTask, err error)) *flusher { return &flusher{onErr: onErr} }

func (fl *flusher) hold(f *os.File, t *fileTask, unwaited int64) {
	if flushChunk == 0 || unwaited <= 0 {
		if err := f.Close(); err != nil {
			fl.onErr(t, err)
		} else if fl.onReady != nil {
			fl.onReady(t)
		}
		return
	}
	fl.ring = append(fl.ring, heldFile{f, t, unwaited})
	fl.bytes += unwaited
	// 至少留着最新的一个：它的落盘和下一个文件的拷贝同时进行
	for len(fl.ring) > 1 && (fl.bytes > ringMaxBytes || len(fl.ring) > ringMaxFiles) {
		fl.waitOldest()
	}
}

func (fl *flusher) waitOldest() {
	h := fl.ring[0]
	fl.ring[0] = heldFile{}
	fl.ring = fl.ring[1:]
	fl.bytes -= h.n
	fd := int(h.f.Fd())
	err := unix.SyncFileRange(fd, 0, 0,
		unix.SYNC_FILE_RANGE_WAIT_BEFORE|unix.SYNC_FILE_RANGE_WRITE|unix.SYNC_FILE_RANGE_WAIT_AFTER)
	if err != nil && syncUnsupported(err) {
		err = nil
	}
	if err == nil {
		_ = unix.Fadvise(fd, 0, 0, unix.FADV_DONTNEED)
	}
	if cerr := h.f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		fl.onErr(h.t, err)
	} else if fl.onReady != nil {
		fl.onReady(h.t)
	}
}

// drain 等队列里的文件全部落盘
func (fl *flusher) drain() {
	for len(fl.ring) > 0 {
		fl.waitOldest()
	}
}
