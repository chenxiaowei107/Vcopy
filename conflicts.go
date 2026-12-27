package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func validConflict(v string) bool {
	switch v {
	case "", "replace", "newer", "keepBoth", "skip":
		return true
	}
	return false
}

// 使用原文件名和扩展名生成副本名。保留本次计划内的文件名，防止覆盖另一个源文件。
func (p *copyPlan) resolveConflicts(j *Job, policy string, fold bool) {
	if policy == "" || policy == "replace" {
		return
	}
	var used map[string]bool
	key := func(s string) string {
		if fold {
			return foldName(s)
		}
		return s
	}
	if policy == "keepBoth" {
		used = make(map[string]bool, len(p.tasks)+len(p.skipped))
		for _, list := range [][]*fileTask{p.tasks, p.skipped} {
			for _, t := range list {
				used[key(t.rel)] = true
			}
		}
		for _, d := range p.dirs {
			used[key(d.rel)] = true
		}
	}
	kept := p.tasks[:0]
	for _, t := range p.tasks {
		if j.cancelled() {
			break
		}
		if t.dstSize >= 0 {
			switch policy {
			case "skip":
				p.skip(j, t, "保留已有文件")
				continue
			case "newer":
				if !t.mtime.After(t.dstTime) {
					p.skip(j, t, "目标时间相同或更新")
					continue
				}
			case "keepBoth":
				if err := p.reserveCopyName(j, t, used, key); err != nil {
					p.fail(j, t, humanError(err), false)
					continue
				}
				if t.skipReason != "" {
					continue
				}
			}
		}
		kept = append(kept, t)
	}
	p.tasks = kept
}

func (p *copyPlan) reserveCopyName(j *Job, t *fileTask, used map[string]bool, key func(string) string) error {
	ext := filepath.Ext(t.rel)
	if ext == filepath.Base(t.rel) {
		ext = ""
	}
	base := strings.TrimSuffix(t.rel, ext)
	for n := 1; ; n++ {
		if e := j.pause.Wait(j.ctx); e != nil {
			return e
		}
		name := fmt.Sprintf("%s (副本 %d)%s", base, n, ext)
		if used[key(name)] {
			continue
		}
		path := joinRel(p.dstRoot, name)
		st, e := os.Lstat(path)
		if errors.Is(e, fs.ErrNotExist) {
			used[key(name)] = true
			t.dest = name
			t.setTarget(fileMeta{size: -1})
			return nil
		}
		if e != nil {
			return e
		}
		// 恢复任务时只复用已经逐字节核对一致的副本。
		if st.Mode().IsRegular() && !isLink(st) && st.Size() == t.size {
			same, e1, e2 := filesEqual(j, p.srcOf(t), path, t.size, &p.compareBuf)
			if e1 != nil {
				return e1
			}
			if e2 != nil {
				return e2
			}
			if same {
				m, e := metaFor(path, st)
				if e != nil {
					return e
				}
				used[key(name)] = true
				t.dest = name
				t.setTarget(m)
				p.skip(j, t, "已有相同副本")
				if p.diff != nil && t.diffIdx >= 0 {
					p.diff.setStatus(t.diffIdx, "copied", "已有相同副本")
				}
				return nil
			}
		}
	}
}

func (p *copyPlan) skip(j *Job, t *fileTask, reason string) {
	t.skipped = true
	t.skipReason = reason
	p.skipped = append(p.skipped, t)
	j.skippedFiles.Add(1)
	j.skippedBytes.Add(t.size)
	if reason != "" {
		j.protected.Add(1)
	}
}

// FAT 的时间会取整或随时区变化。容差内的候选必须读内容才能跳过。
func (p *copyPlan) canSkip(j *Job, t *fileTask, fat bool) (bool, error) {
	same, shifted := sameMetaTZ(t.size, t.mtime, t.dstSize, t.dstTime, fat)
	if !same {
		return false, nil
	}
	if !fat && t.mtime.Equal(t.dstTime) && p.policy != "keepBoth" {
		return true, nil
	}
	eq, e1, e2 := filesEqual(j, p.srcOf(t), p.dstOf(t), t.size, &p.compareBuf)
	if e1 != nil {
		return false, e1
	}
	if e2 != nil {
		return false, e2
	}
	if eq && shifted {
		j.tzShifted.Add(1)
	}
	return eq, nil
}

func (p *copyPlan) restoreDirs(j *Job) {
	for i := len(p.dirs) - 1; i >= 0; i-- {
		d := p.dirs[i]
		if !d.created {
			continue
		}
		g, e := guardDir(joinRel(p.dstRoot, d.rel), false)
		if e == nil {
			st, err := os.Stat(g.path)
			if err == nil && !os.SameFile(d.info, st) {
				err = errDstChanged
			}
			if err == nil && !p.winFS && posixPerms {
				err = os.Chmod(g.path, d.mode.Perm()|0700)
			}
			if err == nil {
				err = os.Chtimes(g.path, d.mtime, d.mtime)
			}
			g.close()
			e = err
		}
		if e != nil {
			j.addFailure(d.rel, "无法恢复目录属性："+humanError(e), nil)
		}
	}
}

func (p *copyPlan) markCommitted(j *Job, t *fileTask) {
	if t.bad.Load() {
		return
	}
	t.committed = true
	j.copiedFiles.Add(1)
	j.copiedBytes.Add(t.size)
	if p.diff != nil && t.diffIdx >= 0 {
		p.diff.setStatus(t.diffIdx, "copied", "")
	}
}

// 将修改时间落在源文件时间之外，避免未确认的文件在下次扫描时被当成已完成。
func unfinishedTime(mt time.Time) time.Time { return mt.Add(-24 * time.Hour) }
