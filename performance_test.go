package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOverwriteWorkers(t *testing.T) {
	tasks := make([]*fileTask, 64)
	for i := range tasks {
		tasks[i] = &fileTask{size: 64 << 10, dstSize: 4096}
	}
	for _, tc := range []struct {
		src, dst             diskKind
		request, base, limit int
		serial               bool
	}{
		{diskSSD, diskSSD, 0, 8, 16, false},
		{diskSSD, diskHDD, 0, 4, 16, true},
		{diskHDD, diskSSD, 0, 4, 16, true},
		{diskHDD, diskHDD, 0, 4, 4, true},
		{diskRemovable, diskSSD, 0, 4, 4, true},
		{diskSSD, diskRemovable, 0, 4, 4, true},
		{diskSSD, diskUnknown, 0, 4, 4, true},
		{diskSSD, diskHDD, 1, 1, 1, false},
		{diskSSD, diskSSD, 8, 8, 8, false},
	} {
		w := resolveWorkers(tc.request, tc.src, tc.dst)
		limit, _ := w.copyLimit(tasks, FsInfo{})
		if w.count != tc.base || limit != tc.limit || (w.bigLane != nil) != tc.serial {
			t.Errorf("%+v got base=%d limit=%d lane=%v", tc, w.count, limit, w.bigLane != nil)
		}
	}
	w := resolveWorkers(0, diskHDD, diskSSD)
	if !w.srcRotational {
		t.Fatal("HDD source should keep inode ordering")
	}
	// 额外并发放不下时，退回常规并发并重新估算。
	regular := spaceNeeded(tasks, 4096, 4, true)
	info := FsInfo{spaceKnown: true, Cluster: 4096, Free: uint64(regular)}
	if n, need := w.copyLimit(tasks, info); n != 4 || need != regular {
		t.Fatalf("insufficient temporary space: workers=%d need=%d", n, need)
	}
	tasks[0].size++
	tasks = append(tasks, &fileTask{size: 4096, dstSize: -1})
	if n, _ := w.copyLimit(tasks, FsInfo{}); n != 4 {
		t.Fatal("new or larger files should not count toward the overwrite threshold")
	}
}

func TestMixedOverwriteAndResume(t *testing.T) {
	_, src, dst := newTestPlan(t, true)
	stamp := time.Unix(1700010000, 0)
	for i := 0; i < 96; i++ {
		name := fmt.Sprintf("file%03d", i)
		writeFile(t, filepath.Join(src, name), []byte(name), stamp)
		if i%3 != 0 {
			writeFile(t, filepath.Join(dst, name), []byte("old"), stamp.Add(-time.Hour))
		}
	}
	writeFile(t, filepath.Join(src, "empty"), nil, stamp)
	writeFile(t, filepath.Join(src, "protected"), []byte("old"), stamp)
	writeFile(t, filepath.Join(dst, "protected"), []byte("new"), stamp.Add(time.Hour))
	j := runFolder(t, src, dst, "newer")
	if j.result != "success" || j.copiedFiles.Load() != 97 || j.verifiedFiles.Load() != 97 || j.protected.Load() != 1 {
		t.Fatal(j.message, j.failed)
	}
	for i := 0; i < 96; i++ {
		name := fmt.Sprintf("file%03d", i)
		requireText(t, dst, name, name)
	}
	requireText(t, dst, "protected", "new")
	j = runFolder(t, src, dst, "newer")
	if j.result != "success" || j.copiedFiles.Load() != 0 || j.verifiedFiles.Load() != 97 || j.protected.Load() != 1 {
		t.Fatal(j.message, j.failed)
	}
}

func TestBufferGrowthAndReuse(t *testing.T) {
	buf := growBuffer(nil, 0)
	if len(buf) == 0 {
		t.Fatal("zero-length reads would never reach EOF")
	}
	grown := growBuffer(buf, int64(len(buf)+1))
	if len(grown) != 2*len(buf) || &growBuffer(grown, 1)[0] != &grown[0] {
		t.Fatal("buffer should double and stay available for smaller files")
	}
	if n := len(growBuffer(grown, 1<<34)); n != bufSize {
		t.Fatalf("unbounded allocation: %d", n)
	}

	w := resolveWorkers(0, diskHDD, diskSSD)
	local := &copyBufs{}
	b, release := w.buffersFor(bigFile, local)
	if b == local || len(w.bigLane) != 0 {
		t.Fatal("large file did not acquire exclusive buffers")
	}
	small, done := w.buffersFor(bigFile-1, local)
	done()
	release()
	next, release := w.buffersFor(bigFile, &copyBufs{})
	release()
	if small != local || next != b {
		t.Fatal("expected independent local buffers and reuse between large files")
	}
}

func TestPickerBudgetAndPaging(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"file10", "file2", "file02", ".hidden"} {
		writeFile(t, filepath.Join(root, name), []byte(name), time.Time{})
	}
	if err := os.Mkdir(filepath.Join(root, "folder"), 0700); err != nil {
		t.Fatal(err)
	}
	first, err := listPickLevel(root, "", 0, 2)
	if err != nil || len(first.Folders) != 1 || len(first.Files) != 2 || !first.Files[0].Hidden || first.Files[1].Name != "file02" {
		t.Fatal(first, err)
	}
	next, err := listPickLevel(root, "", 2, 2)
	if err != nil || len(next.Folders) != 0 || len(next.Files) != 2 || next.Files[0].Name != "file2" || next.Files[1].Size != 6 {
		t.Fatal(next, err)
	}
	index, err := readPickDir(root, 2)
	if err != nil {
		t.Fatal(err)
	}
	cachePickDir(index, pickCacheBudget)
	if hit, err := readPickDir(root, 2); err != nil || hit != index {
		t.Fatal("expected cache hit at byte limit", err)
	}
	cachePickDir(index, pickCacheBudget+1)
	if hit, err := readPickDir(root, 2); err != nil || hit == index {
		t.Fatal("oversized index was retained", err)
	}
}
