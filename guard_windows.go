package main

import (
	"golang.org/x/sys/windows"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func isLink(st fs.FileInfo) bool {
	a, ok := st.Sys().(*syscall.Win32FileAttributeData)
	return st.Mode()&fs.ModeSymlink != 0 || ok && a.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
}
func infoID(info windows.ByHandleFileInformation) fileID {
	return fileID{uint64(info.VolumeSerialNumber), uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)}
}
func identity(path string, _ fs.FileInfo) (fileID, error) {
	h, e := windows.CreateFile(utf16(longPath(path)), windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if e != nil {
		return fileID{}, e
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if e = windows.GetFileInformationByHandle(h, &info); e != nil {
		return fileID{}, e
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fileID{}, errLink
	}
	return infoID(info), nil
}

// 逐级检查重解析点，持有不共享删除的目录句柄直到操作结束。
func guardDir(path string, create bool) (*dirGuard, error) {
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) {
		return nil, fs.ErrInvalid
	}
	root := filepath.VolumeName(path)
	cur := root + string(filepath.Separator)
	var handles []windows.Handle
	g := &dirGuard{path: path, close: func() {
		for _, h := range handles {
			windows.CloseHandle(h)
		}
	}}
	for _, part := range strings.Split(path[len(root):], string(filepath.Separator)) {
		if part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
		g.created = false
		open := func() (windows.Handle, error) {
			return windows.CreateFile(utf16(longPath(cur)), windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
		}
		h, e := open()
		if create && os.IsNotExist(e) {
			e = os.Mkdir(cur, 0755)
			g.created = e == nil
			if e == nil || os.IsExist(e) {
				h, e = open()
			}
		}
		if e != nil {
			g.close()
			return nil, e
		}
		handles = append(handles, h)
		var info windows.ByHandleFileInformation
		if e = windows.GetFileInformationByHandle(h, &info); e != nil {
			g.close()
			return nil, e
		}
		if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
			g.close()
			return nil, errLink
		}
	}
	if len(handles) == 0 {
		if _, err := os.Stat(cur); err != nil {
			return nil, err
		}
	}
	return g, nil
}
func publish(from, to string, replace bool) error {
	flags := uint32(windows.MOVEFILE_WRITE_THROUGH)
	if replace {
		flags |= windows.MOVEFILE_REPLACE_EXISTING
	}
	return windows.MoveFileEx(utf16(longPath(from)), utf16(longPath(to)), flags)
}
func setFileTime(f *os.File, mt time.Time) error {
	ft := windows.NsecToFiletime(mt.UnixNano())
	return windows.SetFileTime(windows.Handle(f.Fd()), nil, &ft, &ft)
}

func safeOpen(path string, flag int, perm uint32) (*os.File, error) {
	g, e := guardDir(filepath.Dir(path), false)
	if e != nil {
		return nil, e
	}
	defer g.close()
	if flag&os.O_EXCL == 0 {
		if st, e := os.Lstat(path); e != nil {
			return nil, e
		} else if isLink(st) {
			return nil, errLink
		}
	}
	return openFile(path, flag, perm)
}
