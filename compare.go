package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type CompareOptions struct {
	Src        string `json:"src"`
	Dst        string `json:"dst"`
	Mode       string `json:"mode"` // quick：看大小和修改时间；exact：核对内容
	FilterJunk bool   `json:"filterJunk"`
	Include    string `json:"include"`
	Exclude    string `json:"exclude"`
	Workers    int    `json:"workers"`
}

// DiffEntry 一条差异。Kind: new 仅源有 / changed 两边不同 / extra 仅目标有
type DiffEntry struct {
	source, target fileMeta
	ID             int    `json:"id"`
	rel            string // 系统原始相对路径
	key            string // 统一用 / 分隔，用于按文件夹浏览
	Name           string `json:"name"`
	Rel            string `json:"rel"`
	Kind           string `json:"kind"`
	Reason         string `json:"reason"`
	SrcSize        int64  `json:"srcSize"`
	DstSize        int64  `json:"dstSize"`
	SrcTime        int64  `json:"srcTime"`
	DstTime        int64  `json:"dstTime"`
	Newer          string `json:"newer"` // src / dst / ""
	Selected       bool   `json:"selected"`
	Status         string `json:"status"` // "" / copied / failed
	StatusMsg      string `json:"statusMsg"`
}

func (e *DiffEntry) selectable() bool { return e.Kind != "extra" && e.Status != "copied" }

type DiffResult struct {
	options  CompareOptions
	ranges   map[string][2]int
	ID       int64
	Src, Dst string
	Mode     string

	mu        sync.Mutex
	entries   []*DiffEntry
	same      int
	sameBytes int64
	version   int64
	meta      *DiffMeta
}

type DiffMeta struct {
	Options     CompareOptions   `json:"options"`
	ID          int64            `json:"id"`
	Version     int64            `json:"version"`
	Src         string           `json:"src"`
	Dst         string           `json:"dst"`
	Mode        string           `json:"mode"`
	Counts      map[string]int   `json:"counts"`
	Bytes       map[string]int64 `json:"bytes"`
	DstNewer    int              `json:"dstNewer"`
	SelCount    int              `json:"selCount"`
	SelBytes    int64            `json:"selBytes"`
	SelReplace  int              `json:"selReplace"`  // 选中项中会覆盖目标已有文件的数量
	SelDstNewer int              `json:"selDstNewer"` // 其中目标反而更新的数量
	Copied      int              `json:"copied"`
	Failed      int              `json:"failed"`
}

func (d *DiffResult) bump() {
	d.version++
	if d.meta != nil {
		d.meta.Version = d.version
	}
}

// 已缓存的分类总数不变，勾选和拷贝状态只更新受影响的计数。
func (m *DiffMeta) adjust(e *DiffEntry, delta int) {
	if m == nil {
		return
	}
	if e.Status == "copied" {
		m.Copied += delta
	}
	if e.Status == "failed" {
		m.Failed += delta
	}
	if e.Selected && e.selectable() {
		m.SelCount += delta
		m.SelBytes += int64(delta) * e.SrcSize
		if e.Kind == "changed" {
			m.SelReplace += delta
			if e.Newer == "dst" {
				m.SelDstNewer += delta
			}
		}
	}
}
func (d *DiffResult) choose(e *DiffEntry, on bool) {
	if e.Selected == on {
		return
	}
	d.meta.adjust(e, -1)
	e.Selected = on
	d.meta.adjust(e, 1)
}

func (d *DiffResult) Meta() *DiffMeta {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.meta != nil {
		snapshot := *d.meta
		return &snapshot
	}
	m := &DiffMeta{Options: d.options, ID: d.ID, Version: d.version, Src: displayPath(d.Src), Dst: displayPath(d.Dst), Mode: d.Mode,
		Counts: map[string]int{"new": 0, "changed": 0, "extra": 0, "same": d.same},
		Bytes:  map[string]int64{"new": 0, "changed": 0, "extra": 0, "same": d.sameBytes}}
	for _, e := range d.entries {
		m.Counts[e.Kind]++
		if e.Kind == "extra" {
			m.Bytes[e.Kind] += e.DstSize
		} else {
			m.Bytes[e.Kind] += e.SrcSize
		}
		if e.Kind == "changed" && e.Newer == "dst" {
			m.DstNewer++
		}
		m.adjust(e, 1)
	}
	d.meta = m
	snapshot := *m
	return &snapshot
}

func (d *DiffResult) setStatus(idx int, status, msg string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if idx < 0 || idx >= len(d.entries) {
		return
	}
	e := d.entries[idx]
	d.meta.adjust(e, -1)
	e.Status, e.StatusMsg = status, msg
	if status == "copied" {
		e.Selected = false
	}
	d.meta.adjust(e, 1)
	d.bump()
}

// ---------- 树形浏览（按文件夹折叠，避免一次显示过多） ----------

type TreeFolder struct {
	Name       string `json:"name"`
	Prefix     string `json:"prefix"`
	Count      int    `json:"count"`
	Bytes      int64  `json:"bytes"`
	Sel        int    `json:"sel"`
	Selectable int    `json:"selectable"`
}

type TreeResult struct {
	Folders    []TreeFolder `json:"folders"`
	Files      []DiffEntry  `json:"files"`
	FilesTotal int          `json:"filesTotal"`
}

func entrySize(e *DiffEntry) int64 {
	if e.Kind == "extra" {
		return e.DstSize
	}
	return e.SrcSize
}

// 条目按分类和路径排序，每次只访问匹配的区间。
func (d *DiffResult) intervals(kind, prefix string) [][]*DiffEntry {
	if d.ranges == nil {
		return [][]*DiffEntry{d.entries}
	}
	var out [][]*DiffEntry
	for _, k := range []string{"new", "changed", "extra"} {
		if kind != "" && kind != "all" && kind != k {
			continue
		}
		r := d.ranges[k]
		a := d.entries[r[0]:r[1]]
		if prefix != "" {
			start := sort.Search(len(a), func(i int) bool { return a[i].key >= prefix })
			end := sort.Search(len(a), func(i int) bool { return a[i].key > prefix && !strings.HasPrefix(a[i].key, prefix) })
			a = a[start:end]
		}
		out = append(out, a)
	}
	return out
}

// Tree 列出 prefix 下一层的子文件夹（带汇总）和文件；有搜索词时直接平铺匹配的文件
func (d *DiffResult) Tree(kind, prefix, q string, offset, limit int) TreeResult {
	d.mu.Lock()
	defer d.mu.Unlock()
	res := TreeResult{Folders: []TreeFolder{}, Files: []DiffEntry{}}
	q = strings.ToLower(strings.TrimSpace(q))
	folders := map[string]*TreeFolder{}
	if q != "" {
		prefix = ""
	}
	take := func(e *DiffEntry) {
		if res.FilesTotal >= offset && len(res.Files) < limit {
			res.Files = append(res.Files, *e)
		}
		res.FilesTotal++
	}
	for _, group := range d.intervals(kind, prefix) {
		for _, e := range group {
			if kind != "" && kind != "all" && e.Kind != kind {
				continue
			}
			if q != "" {
				if strings.Contains(strings.ToLower(e.Rel), q) {
					take(e)
				}
				continue
			}
			if !strings.HasPrefix(e.key, prefix) {
				continue
			}
			rest := e.key[len(prefix):]
			if i := strings.IndexByte(rest, '/'); i >= 0 {
				name := rest[:i]
				f := folders[name]
				if f == nil {
					f = &TreeFolder{Name: displayPath(name), Prefix: encodePath(prefix + name + "/")}
					folders[name] = f
				}
				f.Count++
				f.Bytes += entrySize(e)
				if e.selectable() {
					f.Selectable++
					if e.Selected {
						f.Sel++
					}
				}
				continue
			}
			take(e)
		}
	}
	for _, f := range folders {
		res.Folders = append(res.Folders, *f)
	}
	sort.Slice(res.Folders, func(a, b int) bool { return res.Folders[a].Name < res.Folders[b].Name })
	return res
}

// Select 按编号或按“分类 + 文件夹前缀/搜索词”批量勾选
func (d *DiffResult) Select(ids []int, kind, prefix, q string, all bool, selected bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if all {
		q = strings.ToLower(strings.TrimSpace(q))
		if q != "" {
			prefix = ""
		}
		for _, group := range d.intervals(kind, prefix) {
			for _, e := range group {
				if !e.selectable() || (kind != "" && kind != "all" && e.Kind != kind) {
					continue
				}
				if q != "" && !strings.Contains(strings.ToLower(e.Rel), q) {
					continue
				}
				if q == "" && !strings.HasPrefix(e.key, prefix) {
					continue
				}
				d.choose(e, selected)
			}
		}
	} else {
		for _, id := range ids {
			if id >= 0 && id < len(d.entries) && d.entries[id].selectable() {
				d.choose(d.entries[id], selected)
			}
		}
	}
	d.bump()
}

// ---------- 对比任务 ----------

func scanTree(j *Job, root, side string, optional bool, f *Filter, out map[string]fileMeta) {
	if _, e := os.Lstat(root); optional && errors.Is(e, fs.ErrNotExist) {
		return
	}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, werr error) error {
		if e := j.pause.Wait(j.ctx); e != nil {
			return e
		}
		rel, _ := filepath.Rel(root, path)
		if werr != nil {
			j.addFailure(rel, side+"读取失败："+humanError(werr), nil)
			return nil
		}
		if path == root {
			if !d.IsDir() {
				return errLink
			}
			return nil
		}
		if d.IsDir() && f.SkipDir(d.Name(), rel) {
			return filepath.SkipDir
		}
		if !d.IsDir() && f.SkipFile(d.Name(), rel) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			j.addFailure(rel, side+"属性读取失败："+humanError(err), nil)
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if isLink(info) {
			j.addFailure(rel, side+"含链接，无法确认内容", nil)
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		m, e := metaFor(path, info)
		if e != nil {
			j.addFailure(rel, side+"无法确认普通文件："+humanError(e), nil)
			return nil
		}
		out[rel] = m
		j.pDoneFiles.Add(1)
		return nil
	})
	if err != nil && !j.cancelled() {
		j.addFailure(root, side+"读取失败："+humanError(err), nil)
	}
}

func newerSide(s, d time.Time) string {
	diff := s.Sub(d)
	if diff > 0 {
		return "src"
	}
	if diff < 0 {
		return "dst"
	}
	return ""
}

func runCompareJob(j *Job, o CompareOptions) {
	mgr.setDiff(nil)
	src, dst, err := validatePair(o.Src, o.Dst, false)
	if err != nil {
		j.finish("error", err.Error())
		return
	}
	filter := newFilter(o.FilterJunk, o.Include, o.Exclude)
	workers := resolveWorkers(o.Workers, detectDisk(src), detectDisk(dst))
	dstFs := getFsInfo(dst).FsType
	tzTolerant := isFAT(dstFs) || isFAT(getFsInfo(src).FsType)

	// 1. 两边同时扫描
	j.setPhase("scanning", "正在查看两边的文件…", true)
	sm, dm := map[string]fileMeta{}, map[string]fileMeta{}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); scanTree(j, src, "源文件夹", false, filter, sm) }()
	go func() { defer wg.Done(); scanTree(j, dst, "目标文件夹", true, filter, dm) }()
	wg.Wait()
	if j.cancelled() {
		j.finish("cancelled", "对比没有完成")
		return
	}

	if j.failedCount() > 0 {
		j.finish("error", "有文件或目录无法读取，对比不完整，请先处理失败项")
		return
	}
	// 目标盘不区分大小写时（U 盘、Windows），源里的 Foo.txt 和目标里的 foo.txt 是同一个文件
	var dmFold map[string]string
	if foldCaseFS(dstFs) {
		dmFold = make(map[string]string, len(dm))
		for rel := range dm {
			if k := foldName(rel); dmFold[k] == "" {
				dmFold[k] = rel
			}
		}
	}
	lookup := func(rel string) (string, fileMeta, bool) {
		if t, ok := dm[rel]; ok {
			return rel, t, true
		}
		if dmFold != nil {
			if r, ok := dmFold[foldName(rel)]; ok {
				return r, dm[r], true
			}
		}
		return "", fileMeta{}, false
	}
	matched := make(map[string]bool, min(len(sm), len(dm)))

	d := &DiffResult{options: o, ID: j.ID, Src: src, Dst: dst, Mode: o.Mode}
	add := func(rel, kind, reason string, s, t *fileMeta) *DiffEntry {
		e := &DiffEntry{rel: rel, key: filepath.ToSlash(rel), Rel: displayPath(rel), Name: displayPath(filepath.Base(rel)), Kind: kind, Reason: reason}
		if s != nil {
			e.source = *s
			e.SrcSize, e.SrcTime = s.size, s.mtime.UnixMilli()
		}
		if t != nil {
			e.target = *t
			e.DstSize, e.DstTime = t.size, t.mtime.UnixMilli()
		}
		if s != nil && t != nil {
			e.Newer = newerSide(s.mtime, t.mtime)
		}
		d.entries = append(d.entries, e)
		return e
	}

	// 2. 分类
	type pair struct{ rel, drel string }
	var hashQueue []pair
	var hashBytes int64

	for rel, s := range sm {
		s := s
		drel, t, ok := lookup(rel)
		if !ok {
			add(rel, "new", "目标里没有", &s, nil)
			continue
		}
		matched[drel] = true
		if s.size != t.size {
			add(rel, "changed", "大小不同", &s, &t)
			continue
		}
		sameTime, _ := sameMetaTZ(s.size, s.mtime, t.size, t.mtime, tzTolerant)
		if o.Mode == "exact" || tzTolerant && sameTime && !s.mtime.Equal(t.mtime) {
			hashQueue = append(hashQueue, pair{rel, drel})
			hashBytes += s.size * 2
			continue
		}
		if !s.mtime.Equal(t.mtime) {
			add(rel, "changed", "修改时间不同", &s, &t)
			continue
		}
		d.same++
		d.sameBytes += s.size
	}
	for rel, t := range dm {
		t := t
		if !matched[rel] {
			add(rel, "extra", "源里没有", nil, &t)
		}
	}

	// 3. 精确模式：逐块比较内容，发现第一处不同就停（内容不同的大文件不用读完）
	if len(hashQueue) > 0 {
		j.setPhase("hashing", "正在核对文件内容…", false)
		j.pTotalBytes.Store(hashBytes)
		j.pTotalFiles.Store(int64(len(hashQueue)))
		var mu sync.Mutex
		var idx atomic.Int64
		var hwg sync.WaitGroup
		for i := 0; i < min(workers.count, len(hashQueue)); i++ {
			hwg.Add(1)
			go func() {
				defer hwg.Done()
				local := &copyBufs{}
				for {
					k := int(idx.Add(1) - 1)
					if k >= len(hashQueue) || j.cancelled() {
						return
					}
					pr := hashQueue[k]
					s, t := sm[pr.rel], dm[pr.drel]
					bufs, release := workers.buffersFor(s.size, local)
					j.setCurrent(pr.rel)
					eq, e1, e2 := filesEqual(j, filepath.Join(src, pr.rel), filepath.Join(dst, pr.drel), s.size, bufs)
					release()
					j.pDoneFiles.Add(1)
					if j.cancelled() {
						return
					}
					mu.Lock()
					switch {
					case e1 != nil || e2 != nil:
						e := e1
						if e == nil {
							e = e2
						}
						j.addFailure(pr.rel, "读取失败："+humanError(e), nil)
					case !eq:
						add(pr.rel, "changed", "内容不同", &s, &t)
					default:
						d.same++
						d.sameBytes += s.size
					}
					mu.Unlock()
				}
			}()
		}
		hwg.Wait()
		if j.cancelled() {
			j.finish("cancelled", "对比没有完成")
			return
		}
	}

	if j.failedCount() > 0 {
		j.finish("error", "核对时有文件读取失败，请处理后重新对比")
		return
	}
	// 4. 目标较新的文件由用户主动勾选
	order := map[string]int{"new": 0, "changed": 1, "extra": 2}
	sort.Slice(d.entries, func(a, b int) bool {
		ea, eb := d.entries[a], d.entries[b]
		if ea.Kind != eb.Kind {
			return order[ea.Kind] < order[eb.Kind]
		}
		return ea.key < eb.key
	})
	d.ranges = map[string][2]int{}
	for i, e := range d.entries {
		r, ok := d.ranges[e.Kind]
		if !ok {
			r[0] = i
		}
		r[1] = i + 1
		d.ranges[e.Kind] = r
		e.ID = i
		e.Selected = e.Kind != "extra" && e.Newer != "dst"
	}
	if j.cancelled() {
		j.finish("cancelled", "对比没有完成")
		return
	}
	mgr.setDiff(d)

	m := d.Meta()
	var msg string
	if m.Counts["new"]+m.Counts["changed"]+m.Counts["extra"] == 0 {
		msg = fmt.Sprintf("两边完全一致（%d 个文件）", d.same)
	} else {
		msg = fmt.Sprintf("%d 个文件需要拷贝", m.Counts["new"]+m.Counts["changed"])
		if m.Counts["extra"] > 0 {
			msg += fmt.Sprintf("，目标里多出 %d 个", m.Counts["extra"])
		}
	}
	if o.Mode != "exact" {
		msg = strings.Replace(msg, "两边完全一致", "大小和修改时间一致", 1)
	}
	j.finish("success", msg)
}

// filesEqual 两边同时读、逐块比较，发现不同立即返回。ea/eb 分别是源、目标的读取错误
func filesEqual(j *Job, a, b string, size int64, bufs *copyBufs) (eq bool, ea, eb error) {
	var consumed int64
	defer func() {
		if rest := size*2 - consumed; rest > 0 && !j.cancelled() {
			j.pDoneBytes.Add(rest) // 提前结束时把剩下的也计入进度
		}
	}()
	fa, ea := safeOpen(a, os.O_RDONLY, 0)
	if ea != nil {
		return false, ea, nil
	}
	defer fa.Close()
	fb, eb := safeOpen(b, os.O_RDONLY, 0)
	if eb != nil {
		return false, nil, eb
	}
	defer fb.Close()
	bufs.a = growBuffer(bufs.a, size)
	bufs.b = growBuffer(bufs.b, size)
	for {
		if err := j.pause.Wait(j.ctx); err != nil {
			return false, err, nil
		}
		var na int
		var ra error
		done := make(chan struct{})
		go func() {
			na, ra = io.ReadFull(fa, bufs.a)
			close(done)
		}()
		nb, rb := io.ReadFull(fb, bufs.b)
		<-done
		consumed += int64(na + nb)
		j.pDoneBytes.Add(int64(na + nb))
		if ra != nil && ra != io.EOF && ra != io.ErrUnexpectedEOF {
			return false, ra, nil
		}
		if rb != nil && rb != io.EOF && rb != io.ErrUnexpectedEOF {
			return false, nil, rb
		}
		if na != nb || !bytes.Equal(bufs.a[:na], bufs.b[:nb]) {
			return false, nil, nil
		}
		if ra != nil || rb != nil { // 两边同时读到末尾
			return (ra != nil) == (rb != nil), nil, nil
		}
	}
}

type ApplyOptions struct {
	DiffID   int64          `json:"diffId"`
	Version  int64          `json:"version"`
	Options  CompareOptions `json:"options"`
	Conflict string         `json:"conflict"`
	Verify   bool           `json:"verify"`
	Workers  int            `json:"workers"`
}

// runApplyJob 按对比结果把勾选的文件从源拷到目标（覆盖目标中不同的文件，从不删除任何文件）
func runApplyJob(j *Job, d *DiffResult, o ApplyOptions) {
	src, dst, err := validatePair(d.Src, d.Dst, false)
	if err != nil {
		j.finish("error", err.Error())
		return
	}
	plan := &copyPlan{policy: o.Conflict, srcRoot: src, dstRoot: dst, workers: o.Workers, verify: o.Verify, diff: d}

	j.setPhase("scanning", "正在准备…", true)
	d.mu.Lock()
	if o.DiffID != 0 && (d.ID != o.DiffID || d.version != o.Version || o.Options != d.options) {
		d.mu.Unlock()
		j.finish("error", errStale.Error())
		return
	}
	var picks []*DiffEntry
	for _, e := range d.entries {
		if e.Selected && e.selectable() {
			picks = append(picks, e)
		}
	}
	d.mu.Unlock()
	if len(picks) == 0 {
		j.finish("warning", "没有勾选需要拷贝的文件")
		return
	}
	for _, pk := range picks {
		if j.pause.Wait(j.ctx) != nil {
			j.finish("cancelled", "还没有开始拷贝")
			return
		}
		t := &fileTask{rel: pk.rel, dstSize: -1, diffIdx: pk.ID, size: pk.source.size, mtime: pk.source.mtime, srcID: pk.source.id}
		if pk.Kind == "changed" {
			t.setTarget(pk.target)
		}
		if e := plan.validateTask(t); e != nil {
			plan.fail(j, t, humanError(e), false)
			continue
		}
		st, e := os.Lstat(plan.srcOf(t))
		if e != nil {
			plan.fail(j, t, humanError(e), false)
			continue
		}
		t.mode, t.ino = st.Mode(), fileIno(st)
		plan.tasks = append(plan.tasks, t)
	}
	if !executePlan(j, plan) {
		return
	}
	finishWithSummary(j, plan)
}
