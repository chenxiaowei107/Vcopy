package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// 保存输入和勾选规则，不保存可直接执行的差异清单。恢复后必须重新扫描。
type savedTask struct {
	Name string `json:"name"`
	Mode string `json:"mode"`
	CopyOptions
	CompareMode string `json:"cmpMode"`
	ApplyVerify bool   `json:"applyVerify"`
	SavedAt     int64  `json:"savedAt"`
	Last        bool   `json:"last"`
}

var taskMu sync.Mutex

func atomicWrite(path string, b []byte) error {
	f, e := os.CreateTemp(filepath.Dir(path), ".vcopy-settings-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if _, e = f.Write(b); e == nil {
		e = f.Sync()
	}
	if closeErr := f.Close(); e == nil {
		e = closeErr
	}
	if e != nil {
		return e
	}
	return os.Rename(f.Name(), path)
}

func tasksFile() string { return filepath.Join(filepath.Dir(settingsFile()), "tasks.json") }
func readTasks() ([]savedTask, error) {
	out := []savedTask{}
	b, e := os.ReadFile(tasksFile())
	if errors.Is(e, fs.ErrNotExist) {
		return out, nil
	}
	if e != nil {
		return nil, e
	}
	if e = json.Unmarshal(b, &out); e != nil {
		return nil, e
	}
	return out, nil
}

func saveTask(t savedTask, remove bool) error {
	taskMu.Lock()
	defer taskMu.Unlock()
	t.Name = strings.TrimSpace(t.Name)
	if len(t.Name) > 256 || t.Name == "" {
		return errors.New("请填写有效的任务名")
	}
	if !remove {
		if t.Src == "" || t.Dst == "" || !validConflict(t.Conflict) || (t.Mode != "copy" && t.Mode != "compare") {
			return errors.New("请检查任务路径和选项")
		}
		if t.Mode == "copy" {
			if _, e := newPicker(t.Pick); e != nil {
				return e
			}
		}
	}
	tasks, e := readTasks()
	if e != nil {
		return e
	}
	out := make([]savedTask, 0, len(tasks)+1)
	if !remove {
		t.SavedAt = time.Now().UnixMilli()
		out = append(out, t)
	}
	for _, old := range tasks {
		if t.Last == old.Last && (t.Last || t.Name == old.Name) {
			continue
		}
		out = append(out, old)
	}
	b, e := json.Marshal(out)
	if e != nil {
		return e
	}
	return atomicWrite(tasksFile(), b)
}

func handleTasks(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		taskMu.Lock()
		t, e := readTasks()
		taskMu.Unlock()
		if e != nil {
			writeErr(w, "读取任务失败："+humanError(e))
			return
		}
		writeJSON(w, t)
		return
	}
	var req struct {
		Task   savedTask `json:"task"`
		Remove bool      `json:"remove"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	if !req.Remove {
		req.Task.Last = false
	}
	if e := saveTask(req.Task, req.Remove); e != nil {
		writeErr(w, "保存任务失败："+humanError(e))
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}
