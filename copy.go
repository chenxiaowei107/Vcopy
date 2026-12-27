package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zeebo/xxh3"
)

const (
	bufSize     = 4 * 1024 * 1024
	maxAttempts = 3 // 读写偶发错误（坏道、接触不良）自动重试次数

	maxWorkers        = 16
	minOverwriteBatch = 64
	smallOverwriteMax = 64 << 10

	// 拷好的文件每攒够这么多数据或这么长时间，整盘刷一次，再统一打上修改时间
	commitBytes    = 1 << 30
	commitInterval = 30 * time.Second

	// dropEvery 大文件每读这么多，就把已读部分移出系统缓存
	dropEvery = 64 << 20
)

// flushChunk 每写满一段就让内核开始回写，避免大量脏数据堆积导致最后长时间“卡在写入磁盘”。
// 可用环境变量 KCOPY_FLUSH_MB 调整（0 表示关闭）。
var flushChunk int64 = envInt("KCOPY_FLUSH_MB", 32) * 1024 * 1024

func envInt(key string, def int64) int64 {
	if v, err := strconv.ParseInt(os.Getenv(key), 10, 64); err == nil && v >= 0 {
		return v
	}
	return def
}

// copyBufs 每个工作协程按需复用，只有流水线读写或同时读两个文件才需要第二块。
type copyBufs struct{ a, b []byte }

// 按倍数扩容，避免遇到一串逐渐变大的文件时逐个重新分配。
// 即使文件为空，核对时也需要非空缓冲区来读到 EOF。
func growBuffer(buf []byte, n int64) []byte {
	need := int(min(max(n, 1), bufSize))
	if len(buf) >= need {
		return buf
	}
	size := 64 << 10
	for size < need {
		size *= 2
	}
	return alignedBuf(size)
}

// fileTask 一个要拷贝的文件。只存相对路径，完整路径用到时再拼（几百万个文件时省下几百 MB 内存）
type fileTask struct {
	rel                   string
	size                  int64
	mtime                 time.Time
	mode                  fs.FileMode
	dstSize               int64  // -1 表示目标不存在
	diffIdx               int    // 对应差异列表下标，-1 表示无
	ino                   uint64 // 源文件 inode，机械硬盘上按它排序读取
	hash                  uint64 // 拷贝时顺便算出的源文件 XXH3
	hashed                bool
	bad                   atomic.Bool // 拷完后落盘时出错，已改判为失败
	srcID, dstID          fileID
	dstTime               time.Time
	dest                  string
	skipReason            string
	skipped, verifyFailed bool
	committed, verified   bool
	direct                bool
	work                  string // 仅记录本任务独占创建的文件名
	workID                fileID
}

type dirTask struct {
	created bool
	info    fs.FileInfo
	rel     string
	mtime   time.Time
	mode    fs.FileMode
}

type copyPlan struct {
	compareBuf       copyBufs
	policy           string
	syncDisk         func(string) error
	srcRoot, dstRoot string
	tasks            []*fileTask // 需要拷贝
	skipped          []*fileTask // 已一致而跳过（校验时一并校验）
	dirs             []dirTask
	workers          int // 用户设置，0 表示自动，重试时按实际设备重新判断
	verify           bool
	diff             *DiffResult // 按对比结果拷贝时，用于回写每项状态
	winFS            bool        // 目标是 FAT/exFAT 等 Windows 类文件系统
	sameDev          bool        // 源和目标在同一个文件系统上

	brk      breaker
	abortMsg atomic.Pointer[string]

	mu         sync.Mutex
	mismatched int
}

func joinRel(root, rel string) string {
	if strings.HasSuffix(root, string(os.PathSeparator)) {
		return root + rel
	}
	return root + string(os.PathSeparator) + rel
}

func (p *copyPlan) srcOf(t *fileTask) string { return joinRel(p.srcRoot, t.rel) }
func (p *copyPlan) dstOf(t *fileTask) string { return joinRel(p.dstRoot, t.targetRel()) }

func (p *copyPlan) fail(j *Job, t *fileTask, reason string, retryable bool) {
	var rt *fileTask
	if retryable {
		rt = t
	}
	j.addFailure(t.rel, reason, rt)

	if p.diff != nil && t.diffIdx >= 0 {
		p.diff.setStatus(t.diffIdx, "failed", reason)
	}
}

func (p *copyPlan) lateFail(j *Job, t *fileTask, err error) {
	if t.bad.Swap(true) {
		return
	}
	// 若确认时间已经写入，撤去标记。仅允许修改仍属于这次拷贝的同一个文件。
	if t.dstTime.Equal(t.mtime) {
		path := p.dstOf(t)
		if f, e := safeOpen(path, os.O_WRONLY, 0); e == nil {
			if st, e := f.Stat(); e == nil {
				if m, e := metaFor(path, st); e == nil && m == t.targetMeta() && setFileTime(f, unfinishedTime(t.mtime)) == nil {
					if actual, e := f.Stat(); e == nil {
						t.dstTime = actual.ModTime()
					}
				}
			}
			f.Close()
		}
	}
	p.fail(j, t, "写入磁盘失败："+humanError(err), true)
}

func (p *copyPlan) sync() error {
	if p.syncDisk != nil {
		return p.syncDisk(p.dstRoot)
	}
	return syncFS(p.dstRoot)
}

// abort 遇到设备级故障时停止整个任务，msg 作为结束提示
func (p *copyPlan) abort(j *Job, msg string) {
	if p.abortMsg.CompareAndSwap(nil, &msg) {
		j.stop()
	}
}

// ---------- 熔断：设备坏了就别一个个文件地试了 ----------

// dstErr 标记目标盘上发生的错误（源盘读取出错不会让任务停下，坏了几个文件也要把其余的抢救出来）
type dstErr struct{ err error }

func (e dstErr) Error() string { return e.err.Error() }
func (e dstErr) Unwrap() error { return e.err }

func isDstErr(err error) bool {
	var d dstErr
	return errors.As(err, &d)
}

var breakerLimit = map[string]int{"ro": 1, "full": 3, "io": 8, "src-io": 30}

var abortText = map[string]string{
	"ro":     "目标磁盘变成只读的了（可能是 U 盘出了错，或者开了写保护），拷贝已停止。重新插好后再点一次“开始拷贝”，已拷好的文件会自动跳过",
	"full":   "目标磁盘满了，拷贝已停止。腾出空间后再点一次“开始拷贝”，已拷好的文件会自动跳过",
	"io":     "连续多个文件写不进目标磁盘，设备可能已断开或出了故障，拷贝已停止。检查后再点一次“开始拷贝”，已拷好的文件会自动跳过",
	"src-io": "连续多个文件读不出来，源磁盘可能已断开或出了故障，拷贝已停止。检查后再点一次“开始拷贝”，已拷好的文件会自动跳过",
	"gone":   "设备已断开，拷贝已停止。重新插好后再点一次“开始拷贝”即可，已拷好的文件会自动跳过",
}

// breaker 连续多个文件都因设备故障（磁盘满、变只读、读写出错）失败时，返回故障类别
type breaker struct {
	mu   sync.Mutex
	kind string
	n    int
}

func (b *breaker) record(err error) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err == nil {
		b.kind, b.n = "", 0
		return ""
	}
	k := fatalKind(err)
	if k == "" {
		return ""
	}
	if k == "io" && !isDstErr(err) {
		k = "src-io"
	}
	if k != b.kind {
		b.kind, b.n = k, 0
	}
	b.n++
	if b.n >= breakerLimit[k] {
		return k
	}
	return ""
}

func clampWorkers(n int) int {
	return min(max(1, n), maxWorkers)
}

type CopyOptions struct {
	Conflict     string `json:"conflict"`
	Src          string `json:"src"`
	Dst          string `json:"dst"`
	Workers      int    `json:"workers"`
	SkipExisting bool   `json:"skipExisting"`
	FilterJunk   bool   `json:"filterJunk"`
	Verify       bool   `json:"verify"`
	Include      string `json:"include"`
	Exclude      string `json:"exclude"`
	// Into 为 true 时把源文件夹里的东西直接放进目标文件夹，不再新建同名文件夹
	Into bool `json:"into"`
	// Pick 只拷勾选的内容；为空表示全部
	Pick []PickRule `json:"pick"`
}

// copyDestRoot 拷贝“文件夹本身”：/abc 拷到 /home/desktop 得到 /home/desktop/abc。
// 源是整个磁盘根目录（如 E:\）时放到 “E盘” 文件夹；无法取名时直接拷内容。
func copyDestRoot(src, dst string) string {
	name := filepath.Base(src)
	if v := filepath.VolumeName(src); v != "" && (src == v || src == v+string(os.PathSeparator)) {
		name = ""
		if len(v) == 2 && v[1] == ':' {
			name = strings.ToUpper(v[:1]) + "盘"
		}
	}
	if name == "" || name == "." || name == string(os.PathSeparator) {
		return dst
	}
	return filepath.Join(dst, name)
}

// resolveCopyTarget 检查源和目标，返回源文件夹和实际写入的位置：
// 默认是“目标/源文件夹名”；into 为 true 时直接写进目标文件夹
func resolveCopyTarget(srcIn, dstIn string, into bool) (string, string, error) {
	src := filepath.Clean(expandHome(strings.TrimSpace(decodePath(srcIn))))
	dst := filepath.Clean(expandHome(strings.TrimSpace(decodePath(dstIn))))
	if strings.TrimSpace(srcIn) == "" || strings.TrimSpace(dstIn) == "" {
		return "", "", errors.New("请先选择源文件夹和目标文件夹")
	}
	if !filepath.IsAbs(src) || !filepath.IsAbs(dst) {
		return "", "", errors.New("请填写完整的文件夹路径，或点“选择”来挑选")
	}
	if dt, err := os.Stat(dst); err == nil && !dt.IsDir() {
		return "", "", errors.New("目标路径是一个文件，不是文件夹")
	}
	if into {
		return validatePair(encodePath(src), encodePath(dst), false)
	}
	final := copyDestRoot(src, dst)
	if final != dst && pathKey(resolveExisting(src)) == pathKey(resolveExisting(final)) {
		return "", "", errors.New("这个文件夹本来就在目标位置里，请换一个目标文件夹")
	}
	return validatePair(encodePath(src), encodePath(final), false)
}

// dstIndex 扫描时判断目标里有没有同名文件：每个目标文件夹只读一次文件名列表，
// 不存在的文件就不用再逐个查询（第一次拷到空盘时省掉每个文件一次查询，U 盘、网络盘上尤其明显）。
// WalkDir 是深度优先的，只需缓存当前路径上的几层文件夹。
type dstIndex struct {
	fold  bool
	stack []dirNames
}

type dirNames struct {
	dir     string
	names   map[string]struct{}
	unknown bool // 读不出列表：退回逐个查询
}

func (x *dstIndex) key(name string) string {
	if x.fold {
		return foldName(name)
	}
	return name
}

// mayExist 返回 false 表示目标里肯定没有这个文件
func (x *dstIndex) mayExist(path string) bool {
	dir, name := filepath.Dir(path), filepath.Base(path)
	for len(x.stack) > 0 {
		top := x.stack[len(x.stack)-1].dir
		if top == dir || isWithin(dir, top) {
			break
		}
		x.stack = x.stack[:len(x.stack)-1]
	}
	if len(x.stack) == 0 || x.stack[len(x.stack)-1].dir != dir {
		dn := dirNames{dir: dir}
		if f, err := os.Open(dir); err == nil {
			names, err := f.Readdirnames(-1)
			f.Close()
			if err != nil {
				dn.unknown = true
			} else {
				dn.names = make(map[string]struct{}, len(names))
				for _, n := range names {
					dn.names[x.key(n)] = struct{}{}
				}
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			dn.unknown = true
		}
		x.stack = append(x.stack, dn)
	}
	top := &x.stack[len(x.stack)-1]
	if top.unknown {
		return true
	}
	_, ok := top.names[x.key(name)]
	return ok
}

// runCopyJob 整个文件夹拷贝
func runCopyJob(j *Job, o CopyOptions) {
	src, dst, err := resolveCopyTarget(o.Src, o.Dst, o.Into)
	if err != nil {
		j.finish("error", err.Error())
		return
	}
	pick, err := newPicker(o.Pick)
	if err != nil {
		j.finish("error", err.Error())
		return
	}
	if !validConflict(o.Conflict) {
		j.finish("error", "未知的同名处理方式")
		return
	}
	mgr.setDiff(nil)
	filter := newFilter(o.FilterJunk, o.Include, o.Exclude)
	plan := &copyPlan{policy: o.Conflict, srcRoot: src, dstRoot: dst, workers: o.Workers, verify: o.Verify}
	dstFs := getFsInfo(dst).FsType
	tzTolerant := isFAT(dstFs) || isFAT(getFsInfo(src).FsType)
	idx := &dstIndex{fold: foldCaseFS(dstFs)}

	j.setPhase("scanning", "正在扫描源文件夹…", true)
	err = filepath.WalkDir(src, func(path string, d fs.DirEntry, werr error) error {
		if e := j.pause.Wait(j.ctx); e != nil {
			return e
		}
		rel, _ := filepath.Rel(src, path)
		if werr != nil {
			if path == src {
				return werr
			}
			j.addFailure(rel, "无法读取："+humanError(werr), nil)
			return nil
		}
		if path == src {
			if !d.IsDir() {
				return errLink
			}
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if filter.SkipDir(name, rel) || pick.skipDir(rel) {
				return filepath.SkipDir
			}
			info, e := d.Info()
			if e != nil || isLink(info) {
				j.addFailure(rel, "无法确认源目录或遇到链接", nil)
				return filepath.SkipDir
			}
			if e = checkDir(joinRel(dst, rel), true); e != nil {
				j.addFailure(rel, humanError(e), nil)
				return filepath.SkipDir
			}
			plan.dirs = append(plan.dirs, dirTask{rel: rel, mtime: info.ModTime(), mode: info.Mode()})
			return nil
		}
		if !pick.state(rel) {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if !filter.SkipFile(name, rel) {
				j.skippedLinks.Add(1)
				j.records = append(j.records, reportRecord{src: rel, status: "跳过链接", verification: "未核对"})
			}
			return nil
		}
		if filter.SkipFile(name, rel) {
			return nil
		}
		if !d.Type().IsRegular() {
			j.addFailure(rel, "不支持特殊文件", nil)
			return nil
		}
		info, e := d.Info()
		if e != nil {
			j.addFailure(rel, "读取属性失败："+humanError(e), nil)
			return nil
		}
		t := &fileTask{rel: rel, dstSize: -1, diffIdx: -1}
		if e = t.setSource(path, info); e != nil {
			j.addFailure(rel, humanError(e), nil)
			return nil
		}
		dstPath := plan.dstOf(t)
		if idx.mayExist(dstPath) {
			di, e := os.Lstat(dstPath)
			if e == nil {
				m, e := metaFor(dstPath, di)
				if e != nil {
					j.addFailure(rel, "目标位置有同名目录、链接或特殊文件", nil)
					return nil
				}
				t.setTarget(m)
				if o.SkipExisting && o.Conflict != "skip" {
					skip, e := plan.canSkip(j, t, tzTolerant)
					if e != nil {
						j.addFailure(rel, "检查已有文件失败："+humanError(e), nil)
						return nil
					}
					if skip {
						plan.skip(j, t, "")
						j.pDoneFiles.Add(1)
						return nil
					}
				}
			} else if !errors.Is(e, fs.ErrNotExist) {
				j.addFailure(rel, "读取目标属性失败："+humanError(e), nil)
				return nil
			}
		}
		plan.tasks = append(plan.tasks, t)
		j.pDoneFiles.Add(1)
		j.pDoneBytes.Add(t.size)
		return nil
	})
	if j.cancelled() {
		j.finish("cancelled", "还没有开始拷贝")
		return
	}
	if err != nil {
		j.finish("error", "读取源文件夹失败："+humanError(err))
		return
	}

	if !executePlan(j, plan) {
		return
	}
	finishWithSummary(j, plan)
}

// caseConflicts 目标盘不区分大小写时，找出会撞名的文件（A.txt 和 a.txt 在 U 盘上是同一个文件，
// 后拷的会悄悄盖掉先拷的）。first 中的文件优先保留，返回 撞名的文件 → 和它撞名的那个路径
func caseConflicts(dirs []dirTask, first, rest []*fileTask) map[*fileTask]string {
	seen := make(map[string]string, len(dirs)+len(first)+len(rest))
	for _, d := range dirs {
		if k := foldName(d.rel); seen[k] == "" {
			seen[k] = d.rel
		}
	}
	out := map[*fileTask]string{}
	for _, list := range [][]*fileTask{first, rest} {
		for _, t := range list {
			k := foldName(t.rel)
			if prev, ok := seen[k]; ok && prev != t.rel {
				out[t] = prev
			} else if !ok {
				seen[k] = t.rel
			}
		}
	}
	return out
}

func caseConflictReason(other string) string {
	return fmt.Sprintf("和“%s”只是字母大小写不同，目标磁盘分不出大小写，两个放不到一起（改个名字就能拷）", displayPath(other))
}

// spaceNeeded 估算需要的空间：每个文件按簇向上取整；覆盖已有文件时，新文件写完前旧文件仍占着空间，
// 同时进行的覆盖最多 workers 个（大文件走单车道时只有一个）
func spaceNeeded(tasks []*fileTask, cluster int64, workers int, serialBig bool) int64 {
	round := func(n int64) int64 {
		if cluster <= 1 {
			return n
		}
		return (n + cluster - 1) / cluster * cluster
	}
	var need int64
	var overs []int64
	for _, t := range tasks {
		if t.dstSize >= 0 {
			if d := round(t.size) - round(t.dstSize); d > 0 {
				need += d
			}
			overs = append(overs, min(round(t.size), round(t.dstSize)))
		} else {
			need += round(t.size)
		}
	}
	sort.Slice(overs, func(a, b int) bool { return overs[a] > overs[b] })
	for i, o := range overs {
		if i >= workers {
			break
		}
		if serialBig && i > 0 && o > bigFile {
			o = bigFile // 大文件一次只拷一个，其余车道上只会是小文件
		}
		need += o
	}
	return need
}

func (t *fileTask) smallOverwrite() bool {
	return t.dstSize >= 0 && t.size <= smallOverwriteMax
}

// 在保留两份、跳过等策略生效后，只为成批的小文件覆盖增加并发。
// 预检按最大并发保守估算，空间紧张时优先取消额外并发。
func (w workerConfig) copyLimit(tasks []*fileTask, info FsInfo) (limit int, need int64) {
	limit = w.count
	if w.boostOverwrite && len(tasks) >= minOverwriteBatch {
		n := 0
		for _, t := range tasks {
			if t.smallOverwrite() {
				n++
				if n >= minOverwriteBatch {
					limit = maxWorkers
					break
				}
			}
		}
	}
	need = spaceNeeded(tasks, int64(info.Cluster), limit, w.bigLane != nil)
	if limit > w.count && info.spaceKnown && uint64(need) > info.Free {
		limit = w.count
		need = spaceNeeded(tasks, int64(info.Cluster), limit, w.bigLane != nil)
	}
	return limit, need
}

// executePlan 预检 → 建目录 → 拷贝（后台陆续落盘）→ 刷盘 → 恢复目录属性 → 校验。返回 false 表示任务已以错误/取消结束
func executePlan(j *Job, p *copyPlan) bool {
	diffID := int64(0)
	if p.diff != nil {
		diffID = p.diff.ID
	}
	j.mu.Lock()
	j.retry = retryContext{srcRoot: p.srcRoot, dstRoot: p.dstRoot, workers: p.workers, verify: p.verify, diffID: diffID}
	j.mu.Unlock()

	// 1. 目标磁盘预检
	j.setPhase("checking", "正在检查目标磁盘…", true)
	info := getFsInfo(p.dstRoot)

	p.winFS = needWinNames(info.FsType)
	p.sameDev = sameDevice(p.srcRoot, p.dstRoot)
	if info.ReadOnly {
		j.finish("error", "目标磁盘是只读的，无法写入")
		return false
	}
	if foldCaseFS(info.FsType) {
		conf := caseConflicts(p.dirs, p.skipped, p.tasks)
		if len(conf) > 0 {
			keepSkipped := p.skipped[:0]
			for _, t := range p.skipped {
				if other, ok := conf[t]; ok {
					j.skippedFiles.Add(-1)
					j.skippedBytes.Add(-t.size)
					p.fail(j, t, caseConflictReason(other), false)
					continue
				}
				keepSkipped = append(keepSkipped, t)
			}
			p.skipped = keepSkipped
		}
		kept := p.tasks[:0]
		for _, t := range p.tasks {
			if other, ok := conf[t]; ok {
				p.fail(j, t, caseConflictReason(other), false)
				continue
			}
			kept = append(kept, t)
		}
		p.tasks = kept
	}
	kept := p.tasks[:0]
	for _, t := range p.tasks {
		if p.winFS {
			if r := invalidNameReason(t.rel); r != "" {
				p.fail(j, t, r, false)
				continue
			}
		}
		if isFAT(info.FsType) && t.size > fat32MaxFile {
			p.fail(j, t, "文件超过 4GB，FAT32 格式的 U 盘放不下（可把 U 盘格式化为 exFAT）", false)
			continue
		}
		kept = append(kept, t)
	}
	p.tasks = kept
	p.resolveConflicts(j, p.policy, foldCaseFS(info.FsType))
	p.compareBuf = copyBufs{}
	if j.cancelled() {
		j.finish("cancelled", "已停止")
		return false
	}
	j.report = append(p.tasks[:len(p.tasks):len(p.tasks)], p.skipped...)
	w := resolveWorkers(p.workers, detectDisk(p.srcRoot), detectDisk(p.dstRoot))
	limit, need := w.copyLimit(p.tasks, info)
	if info.spaceKnown && need > 0 && uint64(need) > info.Free {
		j.finish("error", fmt.Sprintf("目标磁盘空间不够：需要约 %s，只剩 %s", formatSize(need), formatSize(int64(info.Free))))
		return false
	}
	// 源在机械硬盘上：按 inode 顺序读，更接近数据在盘上的物理顺序，大量小文件时能少很多寻道
	if w.srcRotational && len(p.tasks) > 1 && p.tasks[0].ino != 0 {
		sort.SliceStable(p.tasks, func(a, b int) bool { return p.tasks[a].ino < p.tasks[b].ino })
	}

	// 2. 创建目录结构
	root, e := guardDir(p.dstRoot, true)
	if e != nil {
		j.finish("error", "无法创建目标文件夹："+humanError(e))
		return false
	}
	root.close()
	for i := range p.dirs {
		d := &p.dirs[i]
		if j.pause.Wait(j.ctx) != nil {
			break
		}
		if p.winFS {
			if r := invalidNameReason(d.rel); r != "" {
				j.addFailure(d.rel, r, nil)
				continue
			}
		}
		g, e := guardDir(joinRel(p.dstRoot, d.rel), true)
		if e == nil {
			if g.created {
				d.info, e = os.Stat(g.path)
				d.created = e == nil
			}
			g.close()
		}
		if e != nil {
			j.addFailure(d.rel, "创建文件夹失败："+humanError(e), nil)
		}
	}
	// 3. 拷贝。拷好的文件交给 committer：确认数据已写进磁盘后才打上修改时间（“已拷好”的标记）
	cm := newCommitter(j, p)
	if len(p.tasks) > 0 && !j.cancelled() {
		j.setPhase("copying", "正在拷贝…", false)
		copyStart := time.Now()
		var total int64
		for _, t := range p.tasks {
			total += t.size
		}
		j.pTotalBytes.Store(total)
		j.pTotalFiles.Store(int64(len(p.tasks)))

		ch := make(chan *fileTask)
		var extra chan *fileTask
		if limit > w.count {
			extra = make(chan *fileTask)
		}
		var wg sync.WaitGroup
		for i := 0; i < min(limit, len(p.tasks)); i++ {
			input := ch
			if i >= w.count {
				input = extra
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				c := newCopier(j, p)
				local := c.bufs
				c.fl.onReady = cm.add
				defer c.fl.drain()
				for t := range input {
					bufs, release := w.buffersFor(t.size, local)
					c.bufs = bufs
					err := c.copyWithRetry(t)
					release()
					if err == nil {
						// 即使刚好在这时取消，拷好的文件也照常记下，下次续传可以跳过
						j.pDoneFiles.Add(1)
						j.writtenFiles.Add(1)
						p.brk.record(nil)
						if !posixPerms {
							cm.add(t)
						}
						continue
					}
					if j.cancelled() {
						continue
					}
					j.pDoneFiles.Add(1)
					if errors.Is(err, errDstChanged) || errors.Is(err, errLink) {
						p.fail(j, t, humanError(err), false)
						continue
					}
					if errors.Is(err, errSrcChanged) {
						p.fail(j, t, errSrcChanged.Error(), true)
						continue
					}
					p.fail(j, t, humanError(err), true)
					if k := p.brk.record(err); k != "" {
						p.abort(j, abortText[k])
					} else if isDeviceGone(err) && !rootsAlive(p.srcRoot, p.dstRoot) {
						p.abort(j, abortText["gone"])
					}
				}
			}()
		}
	feed:
		for _, t := range p.tasks {
			// 不打乱源文件顺序。新文件和大文件只交给常规协程。
			var overflow chan *fileTask
			if t.smallOverwrite() {
				overflow = extra
			}
			select {
			case <-j.ctx.Done():
				break feed
			case ch <- t:
			case overflow <- t:
			}
		}
		close(ch)
		if extra != nil {
			close(extra)
		}
		wg.Wait()
		j.copyNanos.Add(int64(time.Since(copyStart)))
	}
	j.setPhase("syncing", "正在确认写入，请勿拔出设备…", true)
	cm.close()
	p.restoreDirs(j)
	if len(p.dirs) > 0 {
		if e := p.sync(); e != nil {
			j.addFailure("（目标目录）", "目录属性写入失败："+humanError(e), nil)
		}
	}
	if msg := p.abortMsg.Load(); msg != nil {
		j.finish("error", *msg)
		return false
	}
	if j.cancelled() {
		j.finish("cancelled", "已拷好的文件都会保留，下次可以接着拷")
		return false
	}
	// 6. 校验
	if p.verify {
		list := make([]*fileTask, 0, len(p.tasks)+len(p.skipped))
		for _, t := range p.tasks {
			if t.committed && !t.bad.Load() {
				list = append(list, t)
			}
		}
		// 跳过的文件核对时要读源文件：源在机械硬盘上时同样按 inode 顺序读，少寻道
		skipped := p.skipped
		if w.srcRotational && len(skipped) > 1 && skipped[0].ino != 0 {
			skipped = append([]*fileTask(nil), skipped...)
			sort.SliceStable(skipped, func(a, b int) bool { return skipped[a].ino < skipped[b].ino })
		}
		for _, t := range skipped {
			if t.skipReason == "" || t.skipReason == "已有相同副本" {
				list = append(list, t)
			}
		}
		if len(list) > 0 {
			verifyFiles(j, p, list, w)
			if j.cancelled() {
				j.finish("cancelled", "文件已经拷完，只是没有核对完")
				return false
			}
		}
	}
	return true
}

func rootsAlive(roots ...string) bool {
	for _, r := range roots {
		if _, err := os.Stat(r); err != nil {
			return false
		}
	}
	return true
}

// Linux 按批确认刷盘，再设置正式修改时间。Windows 在关闭句柄前逐个 Sync。
type committer struct {
	j          *Job
	p          *copyPlan
	mu         sync.Mutex
	queue      []*fileTask
	qBytes     int64
	wake, quit chan struct{}
	wg         sync.WaitGroup
}

func newCommitter(j *Job, p *copyPlan) *committer {
	c := &committer{j: j, p: p, wake: make(chan struct{}, 1), quit: make(chan struct{})}
	if posixPerms {
		c.wg.Add(1)
		go c.loopBatch()
	}
	return c
}
func (c *committer) add(t *fileTask) {
	if !posixPerms {
		c.p.markCommitted(c.j, t)
		return
	}
	c.mu.Lock()
	c.queue = append(c.queue, t)
	c.qBytes += t.size
	wake := c.qBytes >= commitBytes || len(c.queue) >= 4096
	c.mu.Unlock()
	if wake {
		select {
		case c.wake <- struct{}{}:
		default:
		}
	}
}
func (c *committer) close() { close(c.quit); c.wg.Wait() }

func (c *committer) loopBatch() {
	defer c.wg.Done()
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	last := time.Now()
	for {
		final := false
		select {
		case <-c.wake:
		case <-tick.C:
		case <-c.quit:
			final = true
		}

		c.mu.Lock()
		n, bytes := len(c.queue), c.qBytes
		var batch []*fileTask
		if n > 0 && (final || n >= 4096 || bytes >= commitBytes || time.Since(last) >= commitInterval) {
			batch, c.queue, c.qBytes = c.queue, nil, 0
		}
		c.mu.Unlock()
		if batch != nil {
			c.commitBatch(batch)
			last = time.Now()
		}
		if final {
			return
		}
	}
}

func (c *committer) commitBatch(batch []*fileTask) {
	if err := c.p.sync(); err != nil {
		for _, t := range batch {
			c.p.lateFail(c.j, t, err)
		}
		return
	}
	for _, t := range batch {
		if t.direct {
			if e := c.p.stampDirect(t); e != nil {
				if errors.Is(e, errDstChanged) || errors.Is(e, fs.ErrNotExist) || errors.Is(e, errLink) {
					t.bad.Store(true)
					c.p.fail(c.j, t, e.Error(), false)
					continue
				}
				c.j.addFailure(t.rel, "数据已写入，恢复文件属性失败："+humanError(e), nil)
			}
		}
	}
	if err := c.p.sync(); err != nil {
		for _, t := range batch {
			if !t.bad.Load() {
				c.p.lateFail(c.j, t, err)
			}
		}
		return
	}
	for _, t := range batch {
		c.p.markCommitted(c.j, t)
	}
}

// ---------- 单个文件的拷贝 ----------

var errSrcChanged = errors.New("拷贝过程中这个文件被修改了，等它保存好后再试一次")

// copier 每个拷贝协程一个，复用缓冲区和哈希状态
type copier struct {
	j      *Job
	p      *copyPlan
	bufs   *copyBufs
	h      *xxh3.Hasher
	hashOK bool // h 恰好覆盖了已写入的全部数据
	fl     *flusher
}

func newCopier(j *Job, p *copyPlan) *copier {
	return &copier{j: j, p: p, bufs: &copyBufs{}, h: xxh3.New(),
		fl: newFlusher(func(t *fileTask, err error) { p.lateFail(j, t, err) })}
}

// copyWithRetry 偶发读写错误时自动重试，并从出错的位置接着拷，不用整个文件从头来
func (c *copier) copyWithRetry(t *fileTask) error {
	j := c.j
	var err error
	var off, counted int64
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(time.Duration(attempt) * time.Second):
			case <-j.ctx.Done():
				err = j.ctx.Err()
			}
			if j.cancelled() {
				break
			}
		}
		var end int64
		end, err = c.copyOnce(t, off, &counted)
		if err == nil {
			return nil
		}
		if j.cancelled() || !isTransient(err) {
			break
		}
		off = end
	}
	c.discard(t)
	if !j.cancelled() {
		j.pDoneBytes.Add(t.size - counted) // 失败文件也计入已处理，进度能走到 100%
	}
	return err
}

// 只清理本次创建且身份没有变化的文件。
func (c *copier) discard(t *fileTask) {
	if t.work == "" {
		return
	}
	g, e := guardDir(filepath.Dir(c.p.dstOf(t)), false)
	if e != nil {
		return
	}
	defer g.close()
	path := joinRel(g.path, t.work)
	if t.owns(path) {
		if e = os.Remove(path); e != nil {
			c.j.addFailure(t.rel, "清理未完成文件失败："+humanError(e), nil)
		}
	}
	t.work = ""
}
func (t *fileTask) owns(path string) bool {
	st, e := os.Lstat(path)
	if e != nil {
		return false
	}
	m, e := metaFor(path, st)
	return e == nil && m.id == t.workID
}
func (p *copyPlan) stampDirect(t *fileTask) error {
	path := p.dstOf(t)
	f, e := safeOpen(path, os.O_WRONLY, 0)
	if e != nil {
		return e
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil {
		return e
	}
	m, e := metaFor(path, st)
	if e != nil || m != t.targetMeta() {
		return errDstChanged
	}
	if !p.winFS && st.Mode().Perm() != t.mode.Perm() {
		if e = f.Chmod(t.mode.Perm()); e != nil {
			return e
		}
	}
	if e = setFileTime(f, t.mtime); e != nil {
		return e
	}
	t.dstTime = t.mtime
	if p.winFS {
		if actual, err := f.Stat(); err == nil {
			t.dstTime = actual.ModTime()
		}
	}
	return nil
}

type chunk struct {
	b   []byte
	n   int
	err error
}

// 覆盖前每次重试都重新确认目标，不能将扫描后出现的文件直接替换。
func renameRetry(j *Job, t *fileTask, tmp, dst string) error {
	var err error
	for i := 0; i < 5; i++ {
		if e := j.pause.Wait(j.ctx); e != nil {
			return e
		}
		if !t.owns(tmp) || !t.targetMeta().matches(dst) {
			return errDstChanged
		}
		if err = publish(tmp, dst, t.dstSize >= 0); err == nil || !isTransient(err) {
			return err
		}
		select {
		case <-time.After(time.Duration(i+1) * 300 * time.Millisecond):
		case <-j.ctx.Done():
			return j.ctx.Err()
		}
	}
	return err
}

// 新文件使用独占创建后直接写入，已有文件只在临时文件同步成功且目标未变时替换。
func (c *copier) copyOnce(t *fileTask, off int64, counted *int64) (written int64, err error) {
	j, p := c.j, c.p
	j.setCurrent(t.rel)
	if err = j.pause.Wait(j.ctx); err != nil {
		return off, err
	}
	src := p.srcOf(t)
	in, e := safeOpen(src, os.O_RDONLY, 0)
	if e != nil {
		return off, e
	}
	defer in.Close()
	st0, e := in.Stat()
	if e != nil {
		return off, e
	}
	sm, e := metaFor(src, st0)
	if e != nil {
		return off, e
	}
	if t.srcID == (fileID{}) && off == 0 {
		j.pTotalBytes.Add(st0.Size() - t.size)
		if e = t.setSource(src, st0); e != nil {
			return off, e
		}
	} else if sm.size != t.size || !sm.mtime.Equal(t.mtime) || t.srcID != (fileID{}) && sm.id != t.srcID {
		return off, errSrcChanged
	}
	dst := p.dstOf(t)
	var dg *dirGuard
	if t.work != "" || t.dstSize >= 0 {
		dg, e = guardDir(filepath.Dir(dst), false)
		if e != nil {
			return off, dstErr{e}
		}
		defer dg.close()
		dst = joinRel(dg.path, filepath.Base(dst))
	}
	var out *os.File
	var work string
	if t.work != "" {
		work = joinRel(dg.path, t.work)
		if !t.owns(work) {
			return off, errDstChanged
		}
		out, e = openFile(work, os.O_WRONLY, 0)
		if e != nil {
			return off, dstErr{e}
		}
		st, e := out.Stat()
		if e != nil || st.Size() < off {
			out.Close()
			return off, errDstChanged
		}
		m, e := metaFor(work, st)
		if e != nil || m.id != t.workID {
			out.Close()
			return off, errDstChanged
		}
		if e = out.Truncate(off); e == nil {
			_, e = out.Seek(off, io.SeekStart)
		}
		if e == nil {
			_, e = in.Seek(off, io.SeekStart)
		}
		if e != nil {
			out.Close()
			return off, e
		}
	} else {
		if off != 0 {
			return off, errDstChanged
		}
		t.direct = t.dstSize < 0
		if t.direct {
			work = dst
			out, e = safeOpen(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if errors.Is(e, fs.ErrNotExist) && (p.diff != nil || j.Kind == "retry") {
				g, ge := guardDir(filepath.Dir(dst), true)
				if ge != nil {
					return off, dstErr{ge}
				}
				defer g.close()
				work = joinRel(g.path, filepath.Base(dst))
				out, e = openFile(work, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			}
		} else {
			if !t.targetMeta().matches(dst) {
				return off, errDstChanged
			}
			out, e = os.CreateTemp(dg.path, ".vcopy-*.part")
			if e == nil {
				work = out.Name()
			}
		}
		if errors.Is(e, fs.ErrExist) {
			return off, errDstChanged
		}
		if e != nil {
			return off, dstErr{e}
		}
		st, e := out.Stat()
		if e != nil {
			out.Close()
			return off, dstErr{e}
		}
		id, e := identity(work, st)
		if e != nil {
			out.Close()
			return off, dstErr{e}
		}
		t.work, t.workID = filepath.Base(work), id
	}
	if off == 0 {
		c.h.Reset()
		c.hashOK = p.verify
	}
	written = off
	closed := false
	defer func() {
		if err != nil && !closed {
			_ = out.Close()
		}
	}()

	big := t.size >= bigFile
	if big {
		adviseSequential(in)
	}
	wb := newWriteback(out, off)
	advance := func(n int64) error {
		written += n
		*counted += n
		j.pDoneBytes.Add(n)
		if err := wb.advance(written); err != nil {
			return dstErr{err}
		}
		return nil
	}
	write := func(b []byte) error {
		if _, err := out.Write(b); err != nil {
			return dstErr{err}
		}
		if c.hashOK {
			_, _ = c.h.Write(b)
		}
		return advance(int64(len(b)))
	}

	// 源和目标在同一个文件系统上：交给内核拷（共享拷贝、服务器端拷贝）。
	// 要核对时不走这条路：边拷边算哈希，核对时就不用再读一遍源文件，同一块盘上反而更快
	if p.sameDev && !p.verify {
		used, kerr := kernelCopy(out, in, t.size-written, func(n int64) error {
			if err := advance(n); err != nil {
				return err
			}
			return j.pause.Wait(j.ctx)
		})
		if used {
			c.hashOK = false // 数据没经过本程序，核对时两边都读
		}
		if kerr != nil {
			return written, kerr
		}
	}

	if written > t.size {
		return written, errSrcChanged
	}
	if rest := t.size - written; rest > int64(len(c.bufs.a)) {
		c.bufs.a = growBuffer(c.bufs.a, rest)
	}
	if rest := t.size - written; rest <= bufSize {
		// 小文件：按大小一次读完直接写。不再多读一次去确认读到了末尾：
		// 文件在这期间变大或变小，最后的状态检查都会发现（大小或修改时间变了）
		if err := j.pause.Wait(j.ctx); err != nil {
			return written, err
		}
		n, rerr := io.ReadFull(in, c.bufs.a[:rest])
		if n > 0 {
			if err := write(c.bufs.a[:n]); err != nil {
				return written, err
			}
		}
		if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
			return written, rerr
		}
	} else {
		free := make(chan []byte, 2)
		full := make(chan chunk, 2)
		stop := make(chan struct{})
		readerDone := make(chan struct{})
		c.bufs.b = growBuffer(c.bufs.b, bufSize)
		free <- c.bufs.a
		free <- c.bufs.b
		go func() {
			defer close(readerDone)
			defer close(full)
			pos, dropped := written, written
			for {
				var b []byte
				select {
				case b = <-free:
				case <-stop:
					return
				}
				if err := j.pause.Wait(j.ctx); err != nil {
					full <- chunk{err: err}
					return
				}
				if pos >= t.size {
					full <- chunk{err: io.EOF}
					return
				}
				n, rerr := io.ReadFull(in, b[:min(int64(len(b)), t.size-pos)])
				if rerr == io.ErrUnexpectedEOF {
					rerr = io.EOF
				}
				pos += int64(n)
				if big && pos-dropped >= dropEvery {
					dropCache(in, dropped, pos-dropped)
					dropped = pos
				}
				full <- chunk{b: b, n: n, err: rerr}
				if rerr != nil {
					if big {
						dropCache(in, 0, 0)
					}
					return
				}
			}
		}()
		// 返回前必须等读协程退出，缓冲区才能给下一个文件复用
		defer func() { close(stop); <-readerDone }()

		for ck := range full {
			if ck.n > 0 {
				if err := write(ck.b[:ck.n]); err != nil {
					return written, err
				}
			}
			if ck.err == io.EOF {
				break
			}
			if ck.err != nil {
				return written, ck.err
			}
			free <- ck.b
		}
	}

	unwaited, err := wb.finish(written)
	if err != nil {
		return written, dstErr{err}
	}
	// 拷贝期间源文件被改过：拷出来的可能是新旧混杂的内容
	if written != t.size || !sm.matches(src) {
		return written, errSrcChanged
	}
	if !posixPerms && !t.owns(work) {
		return written, errDstChanged
	}
	if e = j.pause.Wait(j.ctx); e != nil {
		return written, e
	}
	if !t.direct || !posixPerms {
		if e = out.Sync(); e != nil {
			return written, dstErr{e}
		}
		if e = setFileTime(out, t.mtime); e != nil {
			j.addFailure(t.rel, "写入修改时间失败："+humanError(e), nil)
		}
		if posixPerms && !p.winFS {
			if e = out.Chmod(t.mode.Perm()); e != nil {
				j.addFailure(t.rel, "写入权限失败："+humanError(e), nil)
			}
		}
	} else if p.winFS || p.policy == "newer" {
		if e = setFileTime(out, unfinishedTime(t.mtime)); e != nil {
			return written, dstErr{e}
		}
	}
	st, e := out.Stat()
	if e != nil {
		return written, dstErr{e}
	}
	if t.direct && posixPerms && !p.winFS && st.ModTime().Equal(t.mtime) {
		if e = setFileTime(out, unfinishedTime(t.mtime)); e != nil {
			return written, dstErr{e}
		}
		st, e = out.Stat()
		if e != nil {
			return written, dstErr{e}
		}
	}
	if st.Size() != t.size {
		return written, errDstChanged
	}
	if !t.direct || !posixPerms {
		closed = true
		if e = out.Close(); e != nil {
			return written, dstErr{e}
		}
		if !t.direct {
			if e = renameRetry(j, t, work, dst); e != nil {
				return written, dstErr{e}
			}
		}
		if !posixPerms && t.mode.Perm()&0200 == 0 && t.owns(dst) {
			if e = os.Chmod(dst, t.mode.Perm()); e != nil {
				j.addFailure(t.rel, "恢复只读属性失败："+humanError(e), nil)
			}
		}
	}
	t.work = ""
	t.setTarget(fileMeta{size: t.size, mtime: st.ModTime(), id: t.workID})
	t.hashed = c.hashOK
	if t.hashed {
		t.hash = c.h.Sum64()
	}
	if posixPerms {
		if !closed {
			closed = true
			c.fl.hold(out, t, unwaited)
		} else if c.fl.onReady != nil {
			c.fl.onReady(t)
		}
	}
	return written, nil
}

// ---------- 核对 ----------

var errMismatch = errors.New("核对发现内容不一致")

// verifyFiles 逐个比对源与目标的 XXH3。拷贝时已经算好源文件哈希的，只需读目标；
// 目标文件读取前丢弃页缓存，确保读到的是磁盘上的真实数据
func verifyFiles(j *Job, p *copyPlan, list []*fileTask, w workerConfig) {
	j.setPhase("verifying", "正在核对文件内容…", false)
	var total int64
	for _, t := range list {
		if t.hashed {
			total += t.size
		} else {
			total += t.size * 2
		}
	}
	j.pTotalBytes.Store(total)
	j.pTotalFiles.Store(int64(len(list)))

	ch := make(chan *fileTask)
	var wg sync.WaitGroup
	for i := 0; i < min(w.count, len(list)); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			local := &copyBufs{}
			for t := range ch {
				bufs, release := w.buffersFor(t.size, local)
				j.setCurrent(t.rel)
				var hs, hd uint64
				var e1, e2 error
				bufs.b = growBuffer(bufs.b, t.size)
				if t.hashed {
					hs = t.hash
					hd, e2 = hashFile(j, p.dstOf(t), bufs.b, true)
				} else {
					bufs.a = growBuffer(bufs.a, t.size)
					hs, hd, e1, e2 = hashPair(j, p.srcOf(t), p.dstOf(t), bufs)
				}
				release()
				if j.cancelled() {
					continue
				}
				j.pDoneFiles.Add(1)
				t.verifyFailed = e1 != nil || e2 != nil || hs != hd
				retryable := !t.skipped || p.policy == "" || p.policy == "replace"
				if t.verifyFailed && t.committed {
					if j.copiedFiles.Load() > 0 {
						j.copiedFiles.Add(-1)
						j.copiedBytes.Add(-t.size)
					}
					t.committed = false
				}
				switch {
				case e1 != nil:
					p.fail(j, t, "核对时读取源文件失败："+humanError(e1), retryable)
				case e2 != nil:
					p.fail(j, t, "核对时读取目标文件失败："+humanError(e2), retryable)
				case hs != hd:
					p.mu.Lock()
					p.mismatched++
					p.mu.Unlock()
					p.fail(j, t, errMismatch.Error(), retryable)
				default:
					t.verified = true
					j.verifiedFiles.Add(1)
				}
			}
		}()
	}
feed:
	for _, t := range list {
		select {
		case <-j.ctx.Done():
			break feed
		case ch <- t:
		}
	}
	close(ch)
	wg.Wait()
}

// hashPair 源和目标同时计算（通常在两块不同的盘上，并行更快）。
// 目标文件读取前丢弃页缓存，确保核对的是磁盘上真实写入的数据。
func hashPair(j *Job, src, dst string, bufs *copyBufs) (hs, hd uint64, es, ed error) {
	done := make(chan struct{})
	go func() {
		hs, es = hashFile(j, src, bufs.a, false)
		close(done)
	}()
	hd, ed = hashFile(j, dst, bufs.b, true)
	<-done
	return
}

func hashFile(j *Job, path string, buf []byte, drop bool) (uint64, error) {
	open := func(p string) (*os.File, error) { return safeOpen(p, os.O_RDONLY, 0) }
	if drop {
		open = openNoCache
	}
	f, err := open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	h := xxh3.New()
	for {
		if err := j.pause.Wait(j.ctx); err != nil {
			return 0, err
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
			j.pDoneBytes.Add(int64(n))
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return 0, rerr
		}
	}
	return h.Sum64(), nil
}

func finishWithSummary(j *Job, p *copyPlan) {
	parts := []string{fmt.Sprintf("拷贝了 %d 个文件（%s）", j.copiedFiles.Load(), formatSize(j.copiedBytes.Load()))}
	if n := j.skippedFiles.Load() - j.protected.Load(); n > 0 {
		s := fmt.Sprintf("%d 个已存在的文件无需重复拷贝", n)
		if z := j.tzShifted.Load(); z > 0 {
			s += fmt.Sprintf("（其中 %d 个修改时间正好差整小时，是 FAT 格式 U 盘的时区差异，按相同处理）", z)
		}
		parts = append(parts, s)
	}
	fails := j.failedCount()
	if n := j.protected.Load(); n > 0 {
		parts = append(parts, fmt.Sprintf("按同名策略保留 %d 个", n))
	}
	if n := j.skippedLinks.Load(); n > 0 {
		parts = append(parts, fmt.Sprintf("已跳过 %d 个链接", n))
	}
	if p.verify && fails == 0 && j.verifiedFiles.Load() > 0 {
		parts = append(parts, fmt.Sprintf("%d 个文件内容核对无误", j.verifiedFiles.Load()))
	}
	result := "success"
	if fails > 0 {
		result = "warning"
		parts = append(parts, fmt.Sprintf("%d 个没有成功", fails))
	}
	j.finish(result, joinNonEmpty(parts, "，"))
}

// runRetryJob 仅重试上一个任务中可重试的失败项（强制覆盖，不做跳过判断）
func runRetryJob(j *Job, prev *Job) {
	prev.mu.Lock()
	rc := prev.retry
	var old []*fileTask
	for _, f := range prev.failed {
		if f.task != nil {
			old = append(old, f.task)
		}
	}
	prev.mu.Unlock()
	if len(old) == 0 || rc.srcRoot == "" || rc.dstRoot == "" {
		j.finish("warning", "没有可以重试的文件")
		return
	}

	plan := &copyPlan{srcRoot: rc.srcRoot, dstRoot: rc.dstRoot, workers: rc.workers, verify: rc.verify}
	if d := mgr.Diff(); d != nil && rc.diffID != 0 && d.ID == rc.diffID {
		plan.diff = d
	}
	j.setPhase("scanning", "正在准备…", true)
	for _, o := range old {
		t := &fileTask{rel: o.rel, dest: o.dest, diffIdx: o.diffIdx, dstSize: -1}
		t.setTarget(o.targetMeta())
		st, e := os.Lstat(plan.srcOf(t))
		if e != nil || t.setSource(plan.srcOf(t), st) != nil {
			plan.fail(j, t, "无法读取原文件，请重新扫描", false)
			continue
		}
		if t.sourceMeta() != o.sourceMeta() {
			plan.fail(j, t, errStale.Error(), false)
			continue
		}
		if e = plan.validateTask(t); e != nil {
			plan.fail(j, t, humanError(e), false)
			continue
		}
		plan.tasks = append(plan.tasks, t)
	}
	if !executePlan(j, plan) {
		return
	}
	finishWithSummary(j, plan)
}
