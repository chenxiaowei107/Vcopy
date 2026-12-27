package main

import (
	"bytes"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"
)

const tmpSuffix = ".kcopytmp"

func writeFile(t *testing.T, p string, data []byte, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0644); err != nil {
		t.Fatal(err)
	}
	if !mtime.IsZero() {
		_ = os.Chtimes(p, mtime, mtime)
	}
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func runJob(t *testing.T, kind string, fn func(j *Job)) *Job {
	t.Helper()
	j, err := mgr.Start(kind, fn)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-j.done:
	case <-time.After(60 * time.Second):
		t.Fatal("job timeout")
	}
	return j
}

func makeTree(t *testing.T) (string, string) {
	root := t.TempDir()
	src, dst := filepath.Join(root, "src"), filepath.Join(root, "out", "src") // 拷到 out 后出现 out/src
	old := time.Now().Add(-48 * time.Hour)
	writeFile(t, filepath.Join(src, "a.txt"), []byte("hello"), old)
	writeFile(t, filepath.Join(src, "dir/b.bin"), randBytes(9*1024*1024+123), old) // 走流水线 + 回写
	writeFile(t, filepath.Join(src, "dir/sub/c.txt"), []byte("ccc"), old)
	writeFile(t, filepath.Join(src, "Thumbs.db"), []byte("junk"), old)
	writeFile(t, filepath.Join(src, "~$报告.docx"), []byte("lock"), old)
	writeFile(t, filepath.Join(src, "中文/文件.txt"), []byte("中文内容"), old)
	_ = os.MkdirAll(filepath.Join(src, "empty"), 0755)
	return src, dst
}

func sameContent(t *testing.T, a, b string) bool {
	x, err1 := os.ReadFile(a)
	y, err2 := os.ReadFile(b)
	return err1 == nil && err2 == nil && bytes.Equal(x, y)
}

func TestCopyAndSkipAndVerify(t *testing.T) {
	src, dst := makeTree(t)
	j := runJob(t, "copy", func(j *Job) {
		runCopyJob(j, CopyOptions{Src: src, Dst: filepath.Dir(dst), SkipExisting: true, FilterJunk: true, Verify: true})
	})
	if j.result != "success" {
		t.Fatalf("result=%s msg=%s failed=%v", j.result, j.message, j.failed)
	}
	for _, rel := range []string{"a.txt", "dir/b.bin", "dir/sub/c.txt", "中文/文件.txt"} {
		if !sameContent(t, filepath.Join(src, rel), filepath.Join(dst, rel)) {
			t.Fatalf("%s not copied correctly", rel)
		}
	}
	for _, rel := range []string{"Thumbs.db", "~$报告.docx"} {
		if _, err := os.Stat(filepath.Join(dst, rel)); err == nil {
			t.Fatalf("junk %s should be filtered", rel)
		}
	}
	if st, err := os.Stat(filepath.Join(dst, "empty")); err != nil || !st.IsDir() {
		t.Fatal("empty dir not created")
	}
	if j.copiedFiles.Load() != 4 || j.verifiedFiles.Load() != 4 {
		t.Fatalf("copied=%d verified=%d", j.copiedFiles.Load(), j.verifiedFiles.Load())
	}
	// 第二次：全部跳过
	j2 := runJob(t, "copy", func(j *Job) {
		runCopyJob(j, CopyOptions{Src: src, Dst: filepath.Dir(dst), SkipExisting: true, FilterJunk: true})
	})
	if j2.copiedFiles.Load() != 0 || j2.skippedFiles.Load() != 4 {
		t.Fatalf("second run copied=%d skipped=%d", j2.copiedFiles.Load(), j2.skippedFiles.Load())
	}
	// 没有残留临时文件
	_ = filepath.Walk(dst, func(p string, info os.FileInfo, err error) error {
		if filepath.Ext(p) == tmpSuffix {
			t.Fatalf("leftover tmp %s", p)
		}
		return nil
	})
}

func TestCompareAndApply(t *testing.T) {
	src, dst := makeTree(t)
	runJob(t, "copy", func(j *Job) { runCopyJob(j, CopyOptions{Src: src, Dst: filepath.Dir(dst), FilterJunk: true}) })

	now := time.Now()
	writeFile(t, filepath.Join(src, "new/n1.txt"), []byte("new"), now)
	writeFile(t, filepath.Join(src, "a.txt"), []byte("hello world"), now)          // 大小不同
	writeFile(t, filepath.Join(dst, "dir/sub/c.txt"), []byte("xyz"), now)          // 同大小不同内容，目标较新
	writeFile(t, filepath.Join(dst, "extra/only-dst.txt"), []byte("keep me"), now) // 仅目标有

	// 快速模式
	runJob(t, "compare", func(j *Job) {
		runCompareJob(j, CompareOptions{Src: src, Dst: dst, Mode: "quick", FilterJunk: true})
	})
	m := mgr.Diff().Meta()
	if m.Counts["new"] != 1 || m.Counts["changed"] != 2 || m.Counts["extra"] != 1 {
		t.Fatalf("quick counts %+v", m.Counts)
	}
	if m.DstNewer != 1 {
		t.Fatalf("dstNewer=%d", m.DstNewer)
	}

	// 精确模式：把 c.txt 的时间改回一致，内容仍不同，必须被发现
	st, _ := os.Stat(filepath.Join(src, "dir/sub/c.txt"))
	_ = os.Chtimes(filepath.Join(dst, "dir/sub/c.txt"), st.ModTime(), st.ModTime())
	runJob(t, "compare", func(j *Job) {
		runCompareJob(j, CompareOptions{Src: src, Dst: dst, Mode: "exact", FilterJunk: true})
	})
	d := mgr.Diff()
	m = d.Meta()
	if m.Counts["changed"] != 2 || m.Counts["same"] != 2 {
		t.Fatalf("exact counts %+v", m.Counts)
	}

	// 树形浏览
	tr := d.Tree("all", "", "", 0, 50)
	if len(tr.Folders) == 0 {
		t.Fatal("tree has no folders")
	}
	// 取消勾选 new/ 文件夹，应用后它不应被拷贝
	d.Select(nil, "all", "new/", "", true, false)
	if d.Meta().SelCount != 2 {
		t.Fatalf("selCount=%d", d.Meta().SelCount)
	}
	j := runJob(t, "apply", func(j *Job) { runApplyJob(j, d, ApplyOptions{Verify: true}) })
	if j.result != "success" {
		t.Fatalf("apply %s %s %v", j.result, j.message, j.failed)
	}
	if !sameContent(t, filepath.Join(src, "a.txt"), filepath.Join(dst, "a.txt")) ||
		!sameContent(t, filepath.Join(src, "dir/sub/c.txt"), filepath.Join(dst, "dir/sub/c.txt")) {
		t.Fatal("changed files not overwritten")
	}
	if _, err := os.Stat(filepath.Join(dst, "new/n1.txt")); err == nil {
		t.Fatal("unselected file was copied")
	}
	if _, err := os.Stat(filepath.Join(dst, "extra/only-dst.txt")); err != nil {
		t.Fatal("extra file must never be deleted")
	}
	if d.Meta().Copied != 2 {
		t.Fatalf("copied status=%d", d.Meta().Copied)
	}
}

func TestRetryFailed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	src, dst := makeTree(t)
	locked := filepath.Join(src, "dir/sub/c.txt")
	_ = os.Chmod(locked, 0)
	j := runJob(t, "copy", func(j *Job) { runCopyJob(j, CopyOptions{Src: src, Dst: filepath.Dir(dst), FilterJunk: true}) })
	if j.result != "warning" || j.failedCount() != 1 {
		t.Fatalf("expected 1 failure, got %s %v", j.result, j.failed)
	}
	_ = os.Chmod(locked, 0644)
	j2 := runJob(t, "retry", func(nj *Job) { runRetryJob(nj, j) })
	if j2.result != "success" || j2.copiedFiles.Load() != 1 {
		t.Fatalf("retry %s %s", j2.result, j2.message)
	}
}

func TestResolveCopyTarget(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "abc")
	_ = os.MkdirAll(src, 0755)
	desk := filepath.Join(root, "desktop")
	if _, d, err := resolveCopyTarget(src, desk, false); err != nil || d != filepath.Join(desk, "abc") {
		t.Fatalf("got %q %v", d, err)
	}
	// 拷到自己所在的上级：其实就是原地，不允许
	if _, _, err := resolveCopyTarget(src, root, false); err == nil {
		t.Fatal("copy into own parent should fail")
	}
	// 拷到更上层是允许的：/r/abc -> /  得到 /abc 之类
	inner := filepath.Join(root, "x", "abc")
	_ = os.MkdirAll(inner, 0755)
	if _, d, err := resolveCopyTarget(inner, root, false); err != nil || d != filepath.Join(root, "abc") {
		t.Fatalf("got %q %v", d, err)
	}
	if _, _, err := resolveCopyTarget(src, filepath.Join(src, "sub"), false); err == nil {
		t.Fatal("dst inside src should fail")
	}

	// 直接放进目标文件夹：不套源文件夹名
	if _, d, err := resolveCopyTarget(src, desk, true); err != nil || d != desk {
		t.Fatalf("into: got %q %v", d, err)
	}
	// 直接放进自己的上级、自己、自己里面，都不允许
	if _, _, err := resolveCopyTarget(src, root, true); err == nil {
		t.Fatal("into own parent should fail")
	}
	if _, _, err := resolveCopyTarget(src, src, true); err == nil {
		t.Fatal("into itself should fail")
	}
	if _, _, err := resolveCopyTarget(src, filepath.Join(src, "sub"), true); err == nil {
		t.Fatal("into a folder inside src should fail")
	}
}

func TestCopyInto(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "abc")
	_ = os.MkdirAll(filepath.Join(src, "sub"), 0755)
	_ = os.WriteFile(filepath.Join(src, "a.txt"), []byte("hello"), 0644)
	_ = os.WriteFile(filepath.Join(src, "sub", "b.txt"), []byte("world"), 0644)
	dst := filepath.Join(root, "desk")
	_ = os.MkdirAll(dst, 0755)
	_ = os.WriteFile(filepath.Join(dst, "keep.txt"), []byte("mine"), 0644)

	j := runJob(t, "copy", func(j *Job) { runCopyJob(j, CopyOptions{Src: src, Dst: dst, Into: true, Verify: true}) })
	if j.result != "success" {
		t.Fatalf("result %s: %s", j.result, j.message)
	}
	for name, want := range map[string]string{"a.txt": "hello", "sub/b.txt": "world", "keep.txt": "mine"} {
		b, err := os.ReadFile(filepath.Join(dst, filepath.FromSlash(name)))
		if err != nil || string(b) != want {
			t.Fatalf("%s: %q %v", name, b, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dst, "abc")); err == nil {
		t.Fatal("into mode must not create the abc folder")
	}
}

func TestValidatePair(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "a")
	_ = os.MkdirAll(src, 0755)
	if _, _, err := validatePair(src, filepath.Join(src, "inside"), false); err == nil {
		t.Fatal("dst inside src should fail")
	}
	if _, _, err := validatePair(src, src, false); err == nil {
		t.Fatal("same dir should fail")
	}
	if _, _, err := validatePair(src, root, false); err == nil {
		t.Fatal("src inside dst should fail")
	}
	if _, _, err := validatePair(src, filepath.Join(root, "b"), false); err != nil {
		t.Fatal(err)
	}
}

func TestFilter(t *testing.T) {
	f := newFilter(true, "*.docx; .xlsx", "node_modules, *.iso")
	cases := map[string]bool{ // name -> skip
		"a.docx": false, "B.XLSX": false, "c.txt": true, "~$a.docx": true, "x.iso": true, "Thumbs.db": true,
	}
	for name, want := range cases {
		if got := f.SkipFile(name, name); got != want {
			t.Errorf("SkipFile(%s)=%v want %v", name, got, want)
		}
	}
	if !f.SkipDir("node_modules", "a/node_modules") || f.SkipDir("docs", "docs") {
		t.Error("SkipDir wrong")
	}
}

func TestInvalidNames(t *testing.T) {
	for rel, bad := range map[string]bool{"a:b.txt": true, "ok/名字.txt": false, "trail./x": true, "con.txt": true, "console.txt": false} {
		if got := invalidNameReason(rel) != ""; got != bad {
			t.Errorf("%s: got %v want %v", rel, got, bad)
		}
	}
}

func TestCaseConflicts(t *testing.T) {
	dirs := []dirTask{{rel: "Docs"}}
	skipped := []*fileTask{{rel: "a.txt"}}
	tasks := []*fileTask{{rel: "A.txt"}, {rel: "docs"}, {rel: filepath.Join("Docs", "x")}, {rel: filepath.Join("DOCS", "X")}, {rel: "b.txt"}}
	got := caseConflicts(dirs, skipped, tasks)
	want := map[string]string{"A.txt": "a.txt", "docs": "Docs", filepath.Join("DOCS", "X"): filepath.Join("Docs", "x")}
	if len(got) != len(want) {
		t.Fatalf("got %d conflicts: %v", len(got), got)
	}
	for task, other := range got {
		if want[task.rel] != other {
			t.Errorf("%s conflicts with %s, want %s", task.rel, other, want[task.rel])
		}
	}
}

func TestSpaceNeeded(t *testing.T) {
	const gb = int64(1) << 30
	// 64GB 的盘上覆盖一个 30GB 的文件：需要 30GB（新文件写完前旧文件还在），而不是 30GB × 并发数
	over := []*fileTask{{size: 30 * gb, dstSize: 30 * gb}}
	if n := spaceNeeded(over, 0, 4, true); n != 30*gb {
		t.Fatalf("overwrite need=%d", n)
	}
	// 簇大小 128KB 时，1 字节的文件也占 128KB
	small := []*fileTask{{size: 1, dstSize: -1}, {size: 128 << 10, dstSize: -1}, {size: 128<<10 + 1, dstSize: -1}}
	if n := spaceNeeded(small, 128<<10, 4, false); n != 4*(128<<10) {
		t.Fatalf("cluster need=%d", n)
	}
}

func TestBreaker(t *testing.T) {
	var b breaker
	for i := 0; i < 2; i++ {
		if k := b.record(dstErr{syscall.ENOSPC}); k != "" {
			t.Fatalf("tripped too early at %d", i)
		}
	}
	if k := b.record(dstErr{syscall.ENOSPC}); k != "full" {
		t.Fatalf("want full, got %q", k)
	}
	b.record(nil)
	if k := b.record(dstErr{syscall.EROFS}); k != "ro" {
		t.Fatalf("want ro, got %q", k)
	}
	b.record(nil)
	// 源盘读取出错：要连续很多个才停（坏了几个文件也要把其余的抢救出来）
	for i := 0; i < 29; i++ {
		if k := b.record(syscall.EIO); k != "" {
			t.Fatalf("src io tripped at %d", i)
		}
	}
	if k := b.record(syscall.EIO); k != "src-io" {
		t.Fatalf("want src-io, got %q", k)
	}
	// 普通错误（如没有权限）不计入
	b.record(nil)
	for i := 0; i < 20; i++ {
		if k := b.record(syscall.EACCES); k != "" {
			t.Fatal("EACCES should not trip")
		}
	}
}

func TestSameMetaTZ(t *testing.T) {
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		d             time.Duration
		tol           bool
		same, shifted bool
	}{
		{time.Second, false, false, false},
		{8 * time.Hour, false, false, false},
		{8 * time.Hour, true, true, true},
		{-8*time.Hour + time.Second, true, true, true},
		{8*time.Hour + 10*time.Minute, true, false, false},
		{48 * time.Hour, true, false, false},
	}
	for _, c := range cases {
		same, shifted := sameMetaTZ(10, base, 10, base.Add(c.d), c.tol)
		if same != c.same || shifted != c.shifted {
			t.Errorf("d=%v tol=%v: got %v,%v", c.d, c.tol, same, shifted)
		}
	}
	if same, _ := sameMetaTZ(10, base, 11, base, true); same {
		t.Error("different sizes must differ")
	}
}

func TestLongPathName(t *testing.T) {
	for in, want := range map[string]string{
		`C:\a\b`:         `\\?\C:\a\b`,
		`\\srv\share\x`:  `\\?\UNC\srv\share\x`,
		`\\?\C:\already`: `\\?\C:\already`,
		`relative\path`:  `relative\path`,
	} {
		if got := longPathName(in); got != want {
			t.Errorf("%s → %s, want %s", in, got, want)
		}
	}
}

func TestDstIndex(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "d", "A.txt"), []byte("x"), time.Time{})
	writeFile(t, filepath.Join(root, "d", "sub", "b.txt"), []byte("x"), time.Time{})
	x := &dstIndex{}
	if !x.mayExist(filepath.Join(root, "d", "A.txt")) || x.mayExist(filepath.Join(root, "d", "a.txt")) {
		t.Fatal("case-sensitive lookup wrong")
	}
	if !x.mayExist(filepath.Join(root, "d", "sub", "b.txt")) || !x.mayExist(filepath.Join(root, "d", "A.txt")) {
		t.Fatal("lookup after descending wrong")
	}
	if x.mayExist(filepath.Join(root, "missing", "z.txt")) {
		t.Fatal("missing dir must report not exist")
	}
	f := &dstIndex{fold: true}
	if !f.mayExist(filepath.Join(root, "d", "a.TXT")) {
		t.Fatal("fold lookup wrong")
	}
}

func TestFilesEqual(t *testing.T) {
	root := t.TempDir()
	data := randBytes(9*1024*1024 + 7)
	a, b, c, d := filepath.Join(root, "a"), filepath.Join(root, "b"), filepath.Join(root, "c"), filepath.Join(root, "d")
	writeFile(t, a, data, time.Time{})
	writeFile(t, b, data, time.Time{})
	diff := append([]byte{}, data...)
	diff[len(diff)-1] ^= 1
	writeFile(t, c, diff, time.Time{})
	writeFile(t, d, data[:len(data)-1], time.Time{})
	runJob(t, "test", func(j *Job) {
		bufs := &copyBufs{}
		if eq, e1, e2 := filesEqual(j, a, b, int64(len(data)), bufs); !eq || e1 != nil || e2 != nil {
			t.Errorf("equal files: %v %v %v", eq, e1, e2)
		}
		if eq, _, _ := filesEqual(j, a, c, int64(len(data)), bufs); eq {
			t.Error("last byte differs but reported equal")
		}
		if eq, _, _ := filesEqual(j, a, d, int64(len(data)), bufs); eq {
			t.Error("different length reported equal")
		}
	})
}

// newTestPlan 构造一个最小的拷贝计划，用于直接测试单个文件的拷贝
func newTestPlan(t *testing.T, verify bool) (*copyPlan, string, string) {
	root := t.TempDir()
	src, dst := filepath.Join(root, "s"), filepath.Join(root, "d")
	_ = os.MkdirAll(src, 0755)
	_ = os.MkdirAll(dst, 0755)
	return &copyPlan{srcRoot: src, dstRoot: dst, workers: 1, verify: verify}, src, dst
}

func taskFor(t *testing.T, p *copyPlan, rel string) *fileTask {
	st, err := os.Stat(filepath.Join(p.srcRoot, rel))
	if err != nil {
		t.Fatal(err)
	}
	return &fileTask{rel: rel, size: st.Size(), mtime: st.ModTime(), mode: st.Mode(), dstSize: -1, diffIdx: -1}
}

func TestResumeFromOffset(t *testing.T) {
	for _, size := range []int{1000, 9*1024*1024 + 5} { // 小文件路径和流水线路径
		p, src, dst := newTestPlan(t, true)
		data := randBytes(size)
		writeFile(t, filepath.Join(src, "f.bin"), data, time.Time{})
		off := size / 3
		// 上次拷到一半出错留下的临时文件（末尾还多出一段写了一半的垃圾）
		writeFile(t, filepath.Join(dst, "f.bin"+tmpSuffix), append(append([]byte{}, data[:off]...), 0xde, 0xad), time.Time{})
		runJob(t, "test", func(j *Job) {
			c := newCopier(j, p)
			defer c.fl.drain()
			task := taskFor(t, p, "f.bin")
			task.work = "f.bin" + tmpSuffix
			st, err := os.Lstat(filepath.Join(dst, task.work))
			if err != nil {
				t.Error(err)
				return
			}
			task.workID, err = identity(filepath.Join(dst, task.work), st)
			if err != nil {
				t.Error(err)
				return
			}
			task.direct = false
			task.dstSize = -1
			c.hashOK = false
			var counted int64
			if _, err := c.copyOnce(task, int64(off), &counted); err != nil {
				t.Errorf("resume failed: %v", err)
			}
			if counted != int64(size-off) {
				t.Errorf("counted=%d want %d", counted, size-off)
			}
		})
		if !sameContent(t, filepath.Join(src, "f.bin"), filepath.Join(dst, "f.bin")) {
			t.Fatalf("size %d: resumed copy differs", size)
		}
	}
}

func TestSourceChanged(t *testing.T) {
	p, src, dst := newTestPlan(t, false)
	data := randBytes(1000)
	writeFile(t, filepath.Join(src, "f.txt"), data, time.Time{})
	runJob(t, "test", func(j *Job) {
		c := newCopier(j, p)
		defer c.fl.drain()
		// 扫描之后文件又被改过：以打开时的实际状态为准，照常拷贝
		task := taskFor(t, p, "f.txt")
		real := task.mtime
		task.mtime = task.mtime.Add(-time.Hour)
		task.size = 10
		var counted int64
		if _, err := c.copyOnce(task, 0, &counted); err != nil {
			t.Fatalf("copy after scan-time change: %v", err)
		}
		if !task.mtime.Equal(real) || task.size != 1000 {
			t.Errorf("task not refreshed: %v %d", task.mtime, task.size)
		}
		// 接着上次拷时文件变了：不能拼接新旧内容
		_ = os.Remove(filepath.Join(dst, "f.txt"))
		writeFile(t, filepath.Join(dst, "f.txt"+tmpSuffix), data[:500], time.Time{})
		task2 := taskFor(t, p, "f.txt")
		task2.mtime = task2.mtime.Add(-time.Hour)
		if _, err := c.copyOnce(task2, 500, &counted); !errors.Is(err, errSrcChanged) {
			t.Errorf("want errSrcChanged on resume, got %v", err)
		}
	})
	if _, err := os.Stat(filepath.Join(dst, "f.txt")); err == nil {
		t.Fatal("changed file must not be renamed into place")
	}
}

func TestHashOnCopyVerify(t *testing.T) {
	p, src, _ := newTestPlan(t, true)
	writeFile(t, filepath.Join(src, "big.bin"), randBytes(9*1024*1024), time.Time{})
	writeFile(t, filepath.Join(src, "small.txt"), []byte("small"), time.Time{})
	p.tasks = []*fileTask{taskFor(t, p, "big.bin"), taskFor(t, p, "small.txt")}
	j := runJob(t, "test", func(j *Job) {
		if executePlan(j, p) {
			finishWithSummary(j, p)
		}
	})
	if j.result != "success" || j.verifiedFiles.Load() != 2 {
		t.Fatalf("%s %s verified=%d %v", j.result, j.message, j.verifiedFiles.Load(), j.failed)
	}
	for _, task := range p.tasks {
		if !task.hashed {
			t.Errorf("%s: source hash should be computed during copy", task.rel)
		}
	}
	// 拷好后目标被改坏：只读目标的核对也必须发现
	_ = os.WriteFile(p.dstOf(p.tasks[1]), []byte("SMALL"), 0644)
	j2 := runJob(t, "test", func(j *Job) { verifyFiles(j, p, p.tasks, workerConfig{count: 1}) })
	if p.mismatched != 1 || j2.failedCount() != 1 {
		t.Fatalf("mismatched=%d failed=%v", p.mismatched, j2.failed)
	}
}

func TestCommitStampsMtime(t *testing.T) {
	src, dst := makeTree(t)
	runJob(t, "copy", func(j *Job) { runCopyJob(j, CopyOptions{Src: src, Dst: filepath.Dir(dst), FilterJunk: true}) })
	for _, rel := range []string{"a.txt", "dir/b.bin", "中文/文件.txt"} {
		if !sameContent(t, filepath.Join(src, rel), filepath.Join(dst, rel)) { // 同盘：走 copy_file_range
			t.Fatalf("%s not copied correctly", rel)
		}
		s, _ := os.Stat(filepath.Join(src, rel))
		d, _ := os.Stat(filepath.Join(dst, rel))
		if !s.ModTime().Equal(d.ModTime()) {
			t.Errorf("%s: mtime %v want %v", rel, d.ModTime(), s.ModTime())
		}
	}
	s, _ := os.Stat(filepath.Join(src, "dir"))
	d, _ := os.Stat(filepath.Join(dst, "dir"))
	if !s.ModTime().Equal(d.ModTime()) {
		t.Errorf("dir mtime %v want %v", d.ModTime(), s.ModTime())
	}
}

func TestRetryNothing(t *testing.T) {
	src, dst := makeTree(t)
	j := runJob(t, "copy", func(j *Job) { runCopyJob(j, CopyOptions{Src: src, Dst: filepath.Dir(dst)}) })
	j2 := runJob(t, "retry", func(nj *Job) { runRetryJob(nj, j) })
	if j2.result != "warning" || j2.message != "没有可以重试的文件" {
		t.Fatalf("got %s %s", j2.result, j2.message)
	}
}

func TestLaunchToken(t *testing.T) {
	tok := newLaunchToken()
	if !useLaunchToken(tok) || !useLaunchToken(tok) {
		t.Fatal("token should work within grace period")
	}
	launchMu.Lock()
	v := launchTokens[tok]
	v.used = time.Now().Add(-time.Minute)
	launchTokens[tok] = v
	launchMu.Unlock()
	if useLaunchToken(tok) {
		t.Fatal("token must expire after grace period")
	}
	if useLaunchToken("") || useLaunchToken("nope") {
		t.Fatal("unknown token accepted")
	}
}

func TestCsvSafe(t *testing.T) {
	for in, want := range map[string]string{
		"a.txt": "a.txt", "=cmd|x": "'=cmd|x", "+1+2": "'+1+2", "@SUM(1)": "'@SUM(1)",
		"-abc.txt": "'-abc.txt", "-12": "-12", "": "",
	} {
		if got := csvSafe(in); got != want {
			t.Errorf("csvSafe(%q) = %q, want %q", in, got, want)
		}
	}
}

// tick 会被定时器和接口同时调用，-race 下不能报数据竞争
func TestTickConcurrent(t *testing.T) {
	j := runJob(t, "copy", func(j *Job) {})
	_ = j
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := 0; k < 50; k++ {
				mgr.tick()
			}
		}()
	}
	wg.Wait()
}

// 权限照原样拷过去：新建时能直接设上的不再单独改，设不上的（只读等）要改；
// 保留权限，不动其他同后缀文件
func TestCopyKeepsPerms(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip()
	}
	root := t.TempDir()
	src := filepath.Join(root, "src")
	_ = os.MkdirAll(src, 0755)
	modes := map[string]os.FileMode{"a": 0644, "b": 0600, "c": 0444, "d": 0755, "e": 0664, "f": 0640}
	for name, m := range modes {
		p := filepath.Join(src, name)
		_ = os.WriteFile(p, []byte(name), 0644)
		_ = os.Chmod(p, m)
	}
	dst := filepath.Join(root, "dst")
	_ = os.MkdirAll(dst, 0755)
	// 上次中断留下的临时文件，权限和源文件不一样
	_ = os.WriteFile(filepath.Join(dst, "e"+tmpSuffix), []byte("old"), 0600)

	j := runJob(t, "copy", func(j *Job) { runCopyJob(j, CopyOptions{Src: src, Dst: dst, Into: true, Verify: true}) })
	if j.result != "success" {
		t.Fatalf("result %s: %s", j.result, j.message)
	}
	for name, m := range modes {
		st, err := os.Stat(filepath.Join(dst, name))
		if err != nil || st.Mode().Perm() != m {
			t.Errorf("%s: mode %v, want %v (%v)", name, st.Mode().Perm(), m, err)
		}
	}
	if b, err := os.ReadFile(filepath.Join(dst, "e"+tmpSuffix)); err != nil || string(b) != "old" {
		t.Error("unrelated file changed")
	}
}

// 新文件直接创建，晚到的同名文件不允许替换。
func TestDirectWrite(t *testing.T) {
	p, src, dst := newTestPlan(t, true)
	for _, n := range []string{"new.txt", "late.txt"} {
		writeFile(t, filepath.Join(src, n), []byte("new"), time.Time{})
	}
	writeFile(t, filepath.Join(dst, "late.txt"), []byte("mine"), time.Time{})
	runJob(t, "test", func(j *Job) {
		c := newCopier(j, p)
		defer c.fl.drain()
		nt := taskFor(t, p, "new.txt")
		if e := c.copyWithRetry(nt); e != nil || !nt.direct {
			t.Errorf("direct copy %v", e)
		}
		if e := c.copyWithRetry(taskFor(t, p, "late.txt")); !errors.Is(e, errDstChanged) {
			t.Errorf("late file %v", e)
		}
	})
	if b, _ := os.ReadFile(filepath.Join(dst, "late.txt")); string(b) != "mine" {
		t.Fatal("overwrote late file")
	}
}
func TestCopyJobLeavesNoTmp(t *testing.T) {
	src, final := makeTree(t)
	writeFile(t, filepath.Join(final, "a.txt"+tmpSuffix), []byte("stale"), time.Time{})
	writeFile(t, filepath.Join(final, "a.txt"), []byte("prior"), time.Time{})
	writeFile(t, filepath.Join(src, "user"+tmpSuffix), []byte("user"), time.Time{})
	j := runJob(t, "copy", func(j *Job) { runCopyJob(j, CopyOptions{Src: src, Dst: filepath.Dir(final), Verify: true}) })
	if j.result != "success" {
		t.Fatalf("%s %v", j.message, j.failed)
	}
	if b, _ := os.ReadFile(filepath.Join(final, "a.txt"+tmpSuffix)); string(b) != "stale" {
		t.Fatal("unrelated file removed")
	}
	if b, _ := os.ReadFile(filepath.Join(final, "user"+tmpSuffix)); string(b) != "user" {
		t.Fatal("user file skipped")
	}
	if leftovers, _ := filepath.Glob(filepath.Join(final, ".vcopy-*.part")); len(leftovers) != 0 {
		t.Fatal(leftovers)
	}
}

func TestPicker(t *testing.T) {
	j := filepath.Join
	p, err := newPicker([]PickRule{{Rel: "照片", On: false}, {Rel: j("照片", "精选"), On: true}, {Rel: j("合同", "旧.pdf"), On: false}})
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]bool{
		"a.txt": true, "照片": false, j("照片", "1.jpg"): false, j("照片", "精选"): true,
		j("照片", "精选", "x.jpg"): true, "合同": true, j("合同", "旧.pdf"): false, j("合同", "新.pdf"): true,
	}
	for rel, want := range cases {
		if got := p.state(rel); got != want {
			t.Errorf("state(%s)=%v want %v", rel, got, want)
		}
	}
	if p.skipDir("照片") {
		t.Error("照片 has a picked child, must be walked")
	}
	if !p.skipDir(j("照片", "其他")) {
		t.Error("照片/其他 should be skipped")
	}
	if p, _ := newPicker(nil); p != nil || !p.state("x") || p.skipDir("x") {
		t.Error("nil picker must copy everything")
	}
	if _, err := newPicker([]PickRule{{Rel: "", On: false}}); err == nil {
		t.Error("nothing picked should fail")
	}
	if _, err := newPicker([]PickRule{{Rel: "", On: false}, {Rel: "a", On: false}}); err == nil {
		t.Error("only off rules under an off root should fail")
	}
	if _, err := newPicker([]PickRule{{Rel: "", On: false}, {Rel: "a", On: true}}); err != nil {
		t.Error(err)
	}
	if _, err := newPicker([]PickRule{{Rel: j("..", "x"), On: true}}); err == nil {
		t.Error("escaping path must fail")
	}
}

func TestCopyPick(t *testing.T) {
	src, final := makeTree(t)
	rules := []PickRule{
		{Rel: "dir", On: false},
		{Rel: filepath.Join("dir", "sub"), On: true},
		{Rel: "a.txt", On: false},
	}
	j := runJob(t, "copy", func(j *Job) {
		runCopyJob(j, CopyOptions{Src: src, Dst: filepath.Dir(final), FilterJunk: true, Verify: true, Pick: rules})
	})
	if j.result != "success" {
		t.Fatalf("result %s: %s", j.result, j.message)
	}
	for rel, want := range map[string]bool{"a.txt": false, "dir/b.bin": false, "dir/sub/c.txt": true, "中文/文件.txt": true, "empty": true} {
		_, err := os.Stat(filepath.Join(final, filepath.FromSlash(rel)))
		if (err == nil) != want {
			t.Errorf("%s exists=%v want %v", rel, err == nil, want)
		}
	}
	j2 := runJob(t, "copy", func(j *Job) {
		runCopyJob(j, CopyOptions{Src: src, Dst: filepath.Dir(final), Pick: []PickRule{{Rel: "", On: false}}})
	})
	if j2.result != "error" {
		t.Fatalf("nothing picked should be an error, got %s", j2.result)
	}
}

func TestPickLevel(t *testing.T) {
	root := t.TempDir()
	for _, n := range []string{"IMG_10.jpg", "IMG_9.jpg", "b.txt", "x" + tmpSuffix} {
		writeFile(t, filepath.Join(root, "d", n), []byte("1"), time.Time{})
	}
	_ = os.MkdirAll(filepath.Join(root, "d", "10月"), 0755)
	_ = os.MkdirAll(filepath.Join(root, "d", "2月"), 0755)
	lv, err := listPickLevel(root, "d", 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(lv.Folders) != 2 || lv.Folders[0].Name != "2月" || lv.FilesTotal != 4 || len(lv.Files) != 2 || lv.Files[1].Name != "IMG_9.jpg" {
		t.Fatalf("unexpected level: %+v", lv)
	}
	if decodePath(lv.Files[1].Rel) != filepath.Join("d", "IMG_9.jpg") {
		t.Fatalf("rel %q", lv.Files[0].Rel)
	}
	if _, err := listPickLevel(root, "..", 0, 10); err == nil {
		t.Fatal("escaping rel must fail")
	}
}
