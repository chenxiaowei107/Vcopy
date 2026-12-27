package main

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func runFolder(t *testing.T, s, d, policy string) *Job {
	t.Helper()
	return runJob(t, "copy", func(j *Job) {
		runCopyJob(j, CopyOptions{Src: s, Dst: d, Into: true, Conflict: policy, SkipExisting: true, Verify: true})
	})
}
func compareFolders(t *testing.T, s, d string) *Job {
	t.Helper()
	return runJob(t, "compare", func(j *Job) { runCompareJob(j, CompareOptions{Src: s, Dst: d, Mode: "exact"}) })
}
func requireText(t *testing.T, dir, name, want string) {
	t.Helper()
	b, e := os.ReadFile(filepath.Join(dir, name))
	if e != nil || string(b) != want {
		t.Fatalf("%s got %q %v, want %q", name, b, e, want)
	}
}
func TestApplyRefusesChangedFiles(t *testing.T) {
	for _, change := range []string{"created", "changed", "removed", "source", "replaced"} {
		t.Run(change, func(t *testing.T) {
			_, s, d := newTestPlan(t, true)
			now := time.Now().Add(-time.Hour).Truncate(time.Second)
			writeFile(t, filepath.Join(s, "x"), []byte("src"), now)
			dst := filepath.Join(d, "x")
			if change != "created" {
				writeFile(t, dst, []byte("old"), now.Add(-time.Hour))
			}
			compareFolders(t, s, d)
			diff := mgr.Diff()
			if diff == nil || diff.Meta().SelCount != 1 {
				t.Fatal("missing diff")
			}
			switch change {
			case "created", "changed":
				writeFile(t, dst, []byte("user"), now)
			case "replaced":
				if e := os.Rename(dst, dst+".saved"); e != nil {
					t.Fatal(e)
				}
				writeFile(t, dst, []byte("new"), now.Add(-time.Hour))
			case "removed":
				if e := os.Remove(dst); e != nil {
					t.Fatal(e)
				}
			case "source":
				writeFile(t, filepath.Join(s, "x"), []byte("update"), now)
			}
			before, _ := os.ReadFile(dst)
			j := runJob(t, "apply", func(j *Job) { runApplyJob(j, diff, ApplyOptions{Verify: true}) })
			after, _ := os.ReadFile(dst)
			if j.result != "warning" || j.retryCount != 0 || !bytes.Equal(before, after) || diff.Meta().Failed != 1 {
				t.Fatalf("%s %s %s", j.result, before, after)
			}
		})
	}
}
func TestTargetLinkAndDirectoryCollision(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires symlink privileges")
	}
	_, s, d := newTestPlan(t, true)
	third := t.TempDir()
	if e := os.Symlink(third, filepath.Join(d, "link")); e != nil {
		t.Fatal(e)
	}
	for _, dir := range []string{"link", "file", "existing"} {
		writeFile(t, filepath.Join(s, dir, "x"), []byte("abc"), time.Time{})
	}
	if e := os.Mkdir(filepath.Join(d, "existing"), 0700); e != nil {
		t.Fatal(e)
	}
	fixed := time.Unix(1700000000, 0)
	writeFile(t, filepath.Join(d, "file"), []byte("mine"), fixed)
	if e := os.Chmod(filepath.Join(d, "file"), 0600); e != nil {
		t.Fatal(e)
	}
	j := runFolder(t, s, d, "replace")
	if j.result != "warning" || j.failedCount() != 2 {
		t.Fatal(j.message, j.failed)
	}
	if _, e := os.Stat(filepath.Join(third, "x")); !os.IsNotExist(e) {
		t.Fatal("write outside target")
	}
	for name, mode := range map[string]os.FileMode{"existing": 0700, "file": 0600} {
		st, e := os.Stat(filepath.Join(d, name))
		if e != nil || st.Mode().Perm() != mode || (name == "file" && !st.ModTime().Equal(fixed)) {
			t.Fatal(st, e)
		}
	}
	requireText(t, d, "file", "mine")
}
func TestScanErrorsInvalidateDiff(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip()
	}
	_, s, d := newTestPlan(t, true)
	writeFile(t, filepath.Join(s, "file"), []byte("data"), time.Time{})
	compareFolders(t, s, d)
	if mgr.Diff() == nil {
		t.Fatal("missing first diff")
	}
	if err := os.Chmod(s, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(s, 0755)
	if j := compareFolders(t, s, d); j.result != "error" || mgr.Diff() != nil {
		t.Fatal(j.result, j.message)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(s, alias); err != nil {
		t.Fatal(err)
	}
	if j := runFolder(t, alias, d, "replace"); j.result != "error" {
		t.Fatal(j.message)
	}
	if j := compareFolders(t, alias, d); j.result != "error" || mgr.Diff() != nil {
		t.Fatal(j.message)
	}
}
func TestConflictPolicies(t *testing.T) {
	for _, p := range []string{"keepBoth", "skip", "newer", "replace"} {
		t.Run(p, func(t *testing.T) {
			_, s, d := newTestPlan(t, true)
			base := time.Unix(1710000000, 0)
			for _, name := range []string{"older.txt", "newer.txt"} {
				writeFile(t, filepath.Join(s, name), []byte("new"), base)
				mt := base.Add(time.Second)
				if name == "older.txt" {
					mt = base.Add(-time.Second)
				}
				writeFile(t, filepath.Join(d, name), []byte("old"), mt)
			}
			if j := compareFolders(t, s, d); j.result != "success" || mgr.Diff().Meta().SelCount != 1 {
				t.Fatal(j.message)
			}
			for i := 0; i < 2; i++ {
				j := runFolder(t, s, d, p)
				if j.result != "success" || (i == 1 && j.copiedFiles.Load() != 0) {
					t.Fatal(j.message, j.failed)
				}
			}
			for _, name := range []string{"older", "newer"} {
				want := "old"
				if p == "replace" || p == "newer" && name == "older" {
					want = "new"
				}
				requireText(t, d, name+".txt", want)
				if p == "keepBoth" {
					requireText(t, d, name+" (副本 1).txt", "new")
				}
			}
			got, _ := os.ReadDir(d)
			if len(got) > 4 {
				t.Fatal("duplicate copies")
			}
		})
	}
}
func TestFailedCommitDoesNotCount(t *testing.T) {
	if !posixPerms {
		t.Skip()
	}
	for _, failAt := range []int{1, 2} {
		p, s, d := newTestPlan(t, false)
		writeFile(t, filepath.Join(s, "x"), []byte("data"), time.Now().Add(-time.Hour))
		task := taskFor(t, p, "x")
		task.diffIdx = 0
		p.tasks = []*fileTask{task}
		p.diff = &DiffResult{entries: []*DiffEntry{{Kind: "new", Selected: true}}}
		calls := 0
		p.syncDisk = func(string) error {
			calls++
			if calls == failAt {
				return errors.New("模拟刷盘失败")
			}
			return nil
		}
		j := runJob(t, "copy", func(j *Job) {
			if executePlan(j, p) {
				finishWithSummary(j, p)
			}
		})
		if j.result != "warning" || j.copiedFiles.Load() != 0 || j.retryCount != 1 || p.diff.Meta().Copied != 0 || p.diff.Meta().Failed != 1 {
			t.Fatalf("phase %d %s %+v", failAt, j.message, p.diff.Meta())
		}
		if failAt == 2 {
			writeFile(t, filepath.Join(d, "x"), []byte("user edit"), time.Time{})
			retry := runJob(t, "retry", func(r *Job) { runRetryJob(r, j) })
			if retry.result != "warning" {
				t.Fatal(retry.message)
			}
			requireText(t, d, "x", "user edit")
		} else {
			retry := runJob(t, "retry", func(r *Job) { runRetryJob(r, j) })
			if retry.result != "success" {
				t.Fatal(retry.message, retry.failed)
			}
		}
	}
}
func TestOverwriteEstimate(t *testing.T) {
	if n := spaceNeeded([]*fileTask{{size: 1 << 20, dstSize: 10 << 30}}, 4096, 1, false); n != 1<<20 {
		t.Fatal(n)
	}
}
func requestAPI(t *testing.T, url string, data any) *httptest.ResponseRecorder {
	t.Helper()
	method := "GET"
	if data != nil {
		method = "POST"
	}
	body, e := json.Marshal(data)
	if e != nil {
		t.Fatal(e)
	}
	w := httptest.NewRecorder()
	newRouter().ServeHTTP(w, httptest.NewRequest(method, url, bytes.NewReader(body)))
	return w
}
func TestDiffVersionAndSettings(t *testing.T) {
	_, s, d := newTestPlan(t, true)
	writeFile(t, filepath.Join(s, "x"), []byte("x"), time.Time{})
	compareFolders(t, s, d)
	m := mgr.Diff().Meta()
	opt := ApplyOptions{DiffID: m.ID, Version: m.Version, Options: m.Options}
	opt.Options.Dst = t.TempDir()
	if w := requestAPI(t, "/api/diff/apply", opt); w.Code != http.StatusBadRequest {
		t.Fatal(w.Body)
	}
	opt.Options = m.Options
	req := map[string]any{"diffId": m.ID, "version": m.Version, "all": true, "selected": false}
	if w := requestAPI(t, "/api/diff/select", req); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if w := requestAPI(t, "/api/diff/select", req); w.Code != 400 {
		t.Fatal("accepted stale selection")
	}
	if w := requestAPI(t, "/api/diff/apply", opt); w.Code != 400 {
		t.Fatal("accepted stale version")
	}
	compareFolders(t, s, d)
	if w := requestAPI(t, "/api/diff/apply", opt); w.Code != 400 {
		t.Fatal("accepted wrong diff")
	}
}
func TestSaveRestoreAndReport(t *testing.T) {
	temp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", temp)
	t.Setenv("AppData", temp)
	_, s, d := newTestPlan(t, true)
	for _, name := range []string{"=x.csv", "keep", "ignore"} {
		writeFile(t, filepath.Join(s, name), []byte("abc"), time.Time{})
	}
	writeFile(t, filepath.Join(d, "keep"), []byte("edit"), time.Time{})
	o := CopyOptions{Src: s, Dst: d, Into: true, Verify: true, Conflict: "keepBoth", Pick: []PickRule{{Rel: "ignore", On: false}}}
	preset := savedTask{Mode: "copy", Name: "工作资料", CopyOptions: o}
	if w := requestAPI(t, "/api/tasks", map[string]any{"task": preset}); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if w := requestAPI(t, "/api/copy", o); w.Code != 200 {
		t.Fatal(w.Body)
	}
	j := mgr.Current()
	<-j.done
	tasks, e := readTasks()
	if e != nil || len(tasks) != 2 || !tasks[0].Last || tasks[1].Conflict != "keepBoth" || len(tasks[1].Pick) != 1 {
		t.Fatal(e, tasks)
	}
	if _, e := os.Stat(filepath.Join(d, "ignore")); !os.IsNotExist(e) {
		t.Fatal("ignored file copied")
	}
	w := requestAPI(t, fmt.Sprintf("/api/export?type=report&jobId=%d", j.ID), nil)
	rows, e := csv.NewReader(strings.NewReader(strings.TrimPrefix(w.Body.String(), "\uFEFF"))).ReadAll()
	if e != nil || len(rows) != 3 || !strings.Contains(w.Body.String(), "'=x.csv") || !strings.Contains(w.Body.String(), "keep (副本 1)") || !strings.Contains(w.Body.String(), "核对一致") {
		t.Fatal(w.Body, e)
	}
	if e = saveTask(preset, true); e != nil {
		t.Fatal(e)
	}
	if got, _ := readTasks(); len(got) != 1 || !got[0].Last {
		t.Fatal("remove failed")
	}
}
func TestPauseCancel(t *testing.T) {
	j, e := mgr.Start("copy", func(j *Job) {
		j.pause.Pause()
		if j.pause.Wait(j.ctx) != nil {
			j.finish("cancelled", "已取消")
		}
	})
	if e != nil {
		t.Fatal(e)
	}
	mgr.Cancel()
	select {
	case <-j.done:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked")
	}
	if j.result != "cancelled" {
		t.Fatal(j.result)
	}
}
func TestPickerCacheInvalidation(t *testing.T) {
	d := t.TempDir()
	for _, name := range []string{"F1", "F10", "F2"} {
		writeFile(t, filepath.Join(d, name), nil, time.Time{})
	}
	if _, e := listPickLevel(d, "", 0, 1); e != nil {
		t.Fatal(e)
	}
	lv, e := listPickLevel(d, "", 1, 1)
	if e != nil || lv.Files[0].Name != "F2" {
		t.Fatal(lv, e)
	}
	writeFile(t, filepath.Join(d, "F3"), nil, time.Time{})
	if e = os.Chtimes(d, time.Now(), time.Now().Add(time.Second)); e != nil {
		t.Fatal(e)
	}
	lv, e = listPickLevel(d, "", 2, 1)
	if e != nil || lv.Files[0].Name != "F3" {
		t.Fatal(lv, e)
	}
}

func TestVerificationRespectsPolicy(t *testing.T) {
	for _, policy := range []string{"newer", "keepBoth", "skip"} {
		t.Run(policy, func(t *testing.T) {
			_, s, d := newTestPlan(t, true)
			stamp := time.Unix(1700010000, 0)
			writeFile(t, filepath.Join(s, "a"), []byte("new"), stamp)
			writeFile(t, filepath.Join(d, "a"), []byte("old"), stamp)
			j := runFolder(t, s, d, policy)
			requireText(t, d, "a", "old")
			if j.retryCount != 0 {
				t.Fatal("retry would overwrite protected file")
			}
			if policy == "newer" && j.result != "warning" {
				t.Fatal(j.message)
			}
			if policy == "keepBoth" {
				requireText(t, d, "a (副本 1)", "new")
			}
		})
	}
}

func TestApplyKeepBothRepeated(t *testing.T) {
	_, s, d := newTestPlan(t, true)
	writeFile(t, filepath.Join(s, "a.txt"), []byte("abc"), time.Unix(1700010000, 0))
	writeFile(t, filepath.Join(d, "a.txt"), []byte("mine"), time.Unix(1700000000, 0))
	for i := 0; i < 2; i++ {
		compareFolders(t, s, d)
		diff := mgr.Diff()
		m := diff.Meta()
		w := requestAPI(t, "/api/diff/apply", ApplyOptions{DiffID: m.ID, Options: m.Options, Version: m.Version, Conflict: "keepBoth", Verify: true})
		if w.Code != 200 {
			t.Fatal(w.Body)
		}
		j := mgr.Current()
		<-j.done
		if j.result != "success" || diff.Meta().SelCount != 0 || diff.Meta().Copied != 1 {
			t.Fatal(j.message, diff.Meta())
		}
	}
	requireText(t, d, "a.txt", "mine")
	requireText(t, d, "a (副本 1).txt", "abc")
	if names, _ := os.ReadDir(d); len(names) != 2 {
		t.Fatal("created redundant backup")
	}
}

func TestDiffIndexAndSnapshot(t *testing.T) {
	_, s, d := newTestPlan(t, true)
	for _, name := range []string{"aa/a", "aa/b", "b/a", "c/r", "aa.txt"} {
		writeFile(t, filepath.Join(s, name), []byte("file"), time.Time{})
	}
	compareFolders(t, s, d)
	diff := mgr.Diff()
	before := diff.Meta()
	if v := diff.Tree("new", "aa/", "", 1, 1); v.FilesTotal != 2 || len(v.Files) != 1 || v.Files[0].Name != "b" {
		t.Fatal(v)
	}
	diff.Select(nil, "new", "aa/", "", true, false)
	if diff.Meta().SelCount != 3 || before.SelCount != 5 {
		t.Fatal(diff.Meta(), before)
	}
	if v := diff.Tree("all", "", "aa", 0, 2); v.FilesTotal != 3 || len(v.Files) != 2 {
		t.Fatal(v)
	}
	w := requestAPI(t, fmt.Sprintf("/api/export?type=diff&diffId=%d", before.ID), nil)
	rows, err := csv.NewReader(strings.NewReader(w.Body.String())).ReadAll()
	if w.Code != 200 || err != nil || len(rows) != 6 || rows[1][1] != "目标里没有" {
		t.Fatal(w.Body)
	}
}
func TestBatchProgress(t *testing.T) {
	if !posixPerms {
		t.Skip()
	}
	if testing.Short() {
		t.Skip()
	}
	_, s, d := newTestPlan(t, true)
	for i := 0; i < 4120; i++ {
		writeFile(t, filepath.Join(s, fmt.Sprint(i)), nil, time.Unix(1700010000, 0))
	}
	j := runFolder(t, s, d, "newer")
	if j.result != "success" || j.copiedFiles.Load() != 4120 || j.verifiedFiles.Load() != 4120 || len(j.records) != 4120 {
		t.Fatal(j.message, j.failedCount())
	}
}
