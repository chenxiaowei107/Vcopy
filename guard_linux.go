package main

import (
	"errors"
	"golang.org/x/sys/unix"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func isLink(st fs.FileInfo) bool { return st.Mode()&fs.ModeSymlink != 0 }
func identity(_ string, st fs.FileInfo) (fileID, error) {
	s := st.Sys().(*syscall.Stat_t)
	return fileID{uint64(s.Dev), s.Ino}, nil
}

// 用已打开的目录作为后续创建、改名、清理的锚点，任何一层都不跟随链接。
func guardDir(path string, create bool) (*dirGuard, error) {
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) {
		return nil, fs.ErrInvalid
	}
	const flags = unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{Flags: flags, Resolve: unix.RESOLVE_NO_SYMLINKS})
	created := false
	if err != nil {
		if !create && err == unix.ENOENT {
			return nil, err
		}
		fd, err = unix.Open("/", flags, 0)
		if err != nil {
			return nil, err
		}
		for _, name := range strings.Split(path, "/") {
			if name == "" {
				continue
			}
			created = false
			next, e := unix.Openat(fd, name, flags|unix.O_NOFOLLOW, 0)
			if create && e == unix.ENOENT {
				e = unix.Mkdirat(fd, name, 0755)
				created = e == nil
				if created || e == unix.EEXIST {
					next, e = unix.Openat(fd, name, flags|unix.O_NOFOLLOW, 0)
				}
			}
			unix.Close(fd)
			if e != nil {
				return nil, e
			}
			fd = next
		}
	}
	return &dirGuard{path: "/proc/self/fd/" + strconv.Itoa(fd), created: created, close: func() { unix.Close(fd) }}, nil
}
func publish(from, to string, replace bool) error {
	if replace {
		return renameFile(from, to)
	}
	err := unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP) {
		if err = os.Link(from, to); err == nil {
			err = os.Remove(from)
		}
	}
	return err
}
func setFileTime(f *os.File, mt time.Time) error {
	ts := unix.NsecToTimespec(mt.UnixNano())
	if e := unix.UtimesNanoAt(int(f.Fd()), "", []unix.Timespec{ts, ts}, unix.AT_EMPTY_PATH); e == nil {
		return nil
	}
	path := "/proc/self/fd/" + strconv.Itoa(int(f.Fd()))
	return os.Chtimes(path, mt, mt)
}

// 一次系统调用完成路径检查和打开。旧内核退回逐层检查。
func safeOpen(path string, flag int, perm uint32) (*os.File, error) {
	fd, e := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{Flags: uint64(flag | unix.O_CLOEXEC | unix.O_NOFOLLOW), Mode: uint64(perm), Resolve: unix.RESOLVE_NO_SYMLINKS})
	if e == nil {
		return os.NewFile(uintptr(fd), path), nil
	}
	if e != unix.ENOSYS && e != unix.EPERM && e != unix.EINVAL {
		return nil, e
	}
	g, e := guardDir(filepath.Dir(path), false)
	if e != nil {
		return nil, e
	}
	defer g.close()
	return openFile(joinRel(g.path, filepath.Base(path)), flag, perm)
}
