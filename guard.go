package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

var (
	errLink       = errors.New("路径中有链接或同名文件，请选择真实文件夹")
	errDstChanged = errors.New("目标文件已变化，请检查后重新扫描")
	errStale      = errors.New("对比结果已变化，请重新对比或确认")
)

type fileID struct{ dev, ino uint64 }

type dirGuard struct {
	path    string
	created bool
	close   func()
}

func checkDir(path string, allowMissing bool) error {
	g, err := guardDir(path, false)
	if err != nil {
		if allowMissing && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("无法打开真实目录（不支持链接）：%s", humanError(err))
	}
	g.close()
	return nil
}

type fileMeta struct {
	size  int64
	mtime time.Time
	id    fileID
}

func metaFor(path string, st fs.FileInfo) (fileMeta, error) {
	if isLink(st) || !st.Mode().IsRegular() {
		return fileMeta{}, errLink
	}
	id, e := identity(path, st)
	return fileMeta{st.Size(), st.ModTime(), id}, e
}
func (m fileMeta) matches(path string) bool {
	st, err := os.Lstat(path)
	if m.size < 0 {
		return errors.Is(err, fs.ErrNotExist)
	}
	if err != nil || st.Size() != m.size || !st.ModTime().Equal(m.mtime) {
		return false
	}
	got, e := metaFor(path, st)
	return e == nil && got.id == m.id
}
func (t *fileTask) targetRel() string {
	if t.dest != "" {
		return t.dest
	}
	return t.rel
}
func (t *fileTask) targetMeta() fileMeta { return fileMeta{t.dstSize, t.dstTime, t.dstID} }
func (t *fileTask) setTarget(m fileMeta) { t.dstSize, t.dstTime, t.dstID = m.size, m.mtime, m.id }
func (t *fileTask) sourceMeta() fileMeta { return fileMeta{t.size, t.mtime, t.srcID} }
func (t *fileTask) setSource(path string, st fs.FileInfo) error {
	m, e := metaFor(path, st)
	if e != nil {
		return e
	}
	t.size, t.mtime, t.mode, t.ino, t.srcID = m.size, m.mtime, st.Mode(), fileIno(st), m.id
	return nil
}
func (p *copyPlan) validateTask(t *fileTask) error {
	if err := checkDir(filepath.Dir(p.srcOf(t)), false); err != nil {
		return err
	}
	if err := checkDir(filepath.Dir(p.dstOf(t)), true); err != nil {
		return err
	}
	if !t.sourceMeta().matches(p.srcOf(t)) {
		return errSrcChanged
	}
	if !t.targetMeta().matches(p.dstOf(t)) {
		return errDstChanged
	}
	return nil
}
