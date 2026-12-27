package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

func newRouter() *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("GET /", staticHandler())

	mux.HandleFunc("GET /api/ping", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, map[string]bool{"ok": true}) })
	// 再次双击程序图标时，新进程向已运行的实例要一个一次性的启动令牌来打开窗口
	mux.HandleFunc("POST /api/launch-token", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]string{"token": newLaunchToken()})
	})
	mux.HandleFunc("GET /api/events", handleEvents)
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, mgr.snap.Load()) })

	mux.HandleFunc("GET /api/tasks", handleTasks)
	mux.HandleFunc("POST /api/tasks", handleTasks)
	mux.HandleFunc("GET /api/settings", handleGetSettings)
	mux.HandleFunc("POST /api/settings", handleSaveSettings)

	mux.HandleFunc("GET /api/fs/places", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, listPlaces()) })
	mux.HandleFunc("GET /api/fs/list", handleListDir)
	mux.HandleFunc("GET /api/fs/info", func(w http.ResponseWriter, r *http.Request) {
		p := expandHome(decodePath(r.URL.Query().Get("path")))
		if !filepath.IsAbs(p) {
			writeJSON(w, FsInfo{Warnings: []string{}})
			return
		}
		info := getFsInfo(filepath.Clean(p))
		if info.IsDir {
			info.NonEmpty = dirNonEmpty(filepath.Clean(p))
		}
		writeJSON(w, info)
	})
	mux.HandleFunc("POST /api/fs/mkdir", handleMkdir)
	mux.HandleFunc("GET /api/fs/pick", handlePickLevel)

	mux.HandleFunc("POST /api/copy", func(w http.ResponseWriter, r *http.Request) {
		var o CopyOptions
		if !readJSON(w, r, &o) {
			return
		}
		startJob(w, "copy", func(j *Job) {
			if _, _, e := resolveCopyTarget(o.Src, o.Dst, o.Into); e == nil {
				if err := saveTask(savedTask{Name: "上次拷贝", Mode: "copy", Last: true, CopyOptions: o}, false); err != nil {
					j.addFailure("（任务设置）", "自动保存任务失败："+humanError(err), nil)
				}
			}
			runCopyJob(j, o)
		})
	})
	mux.HandleFunc("POST /api/compare", func(w http.ResponseWriter, r *http.Request) {
		var o CompareOptions
		if !readJSON(w, r, &o) {
			return
		}
		startJob(w, "compare", func(j *Job) { runCompareJob(j, o) })
	})
	mux.HandleFunc("POST /api/diff/apply", func(w http.ResponseWriter, r *http.Request) {
		var o ApplyOptions
		if !readJSON(w, r, &o) {
			return
		}
		d := mgr.Diff()
		if d == nil {
			writeErr(w, "请先进行对比")
			return
		}
		if o.DiffID == 0 || o.Options != d.options || !validConflict(o.Conflict) {
			writeErr(w, errStale.Error())
			return
		}
		j, err := mgr.startChecked("apply", func(j *Job) { runApplyJob(j, d, o) }, func(prev *Job, current *DiffResult) bool {
			return current == d && d.ID == o.DiffID && d.Meta().Version == o.Version
		})
		respondJob(w, j, err)
	})
	mux.HandleFunc("GET /api/diff/tree", handleDiffTree)
	mux.HandleFunc("POST /api/diff/select", handleDiffSelect)

	mux.HandleFunc("POST /api/retry", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JobID int64 `json:"jobId"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		prev := mgr.Current()
		if prev == nil {
			writeErr(w, "没有可以重试的内容")
			return
		}
		j, err := mgr.startChecked("retry", func(j *Job) { runRetryJob(j, prev) }, func(current *Job, d *DiffResult) bool { return prev == current && prev.ID == req.JobID })
		respondJob(w, j, err)
	})
	mux.HandleFunc("POST /api/pause", func(w http.ResponseWriter, r *http.Request) {
		if j := mgr.Current(); j != nil {
			j.pause.Pause()
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /api/resume", func(w http.ResponseWriter, r *http.Request) {
		if j := mgr.Current(); j != nil {
			j.pause.Resume()
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /api/cancel", func(w http.ResponseWriter, r *http.Request) {
		mgr.Cancel()
		writeJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /api/shutdown", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]bool{"ok": true})
		go func() {
			time.Sleep(200 * time.Millisecond)
			gracefulExit()
		}()
	})

	mux.HandleFunc("GET /api/failed", handleFailedGroups)
	mux.HandleFunc("GET /api/failed/items", handleFailedItems)
	mux.HandleFunc("GET /api/export", handleExport)
	return mux
}

// ---------- 通用 ----------

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20)).Decode(v); err != nil {
		writeErr(w, "参数错误")
		return false
	}
	return true
}

func startJob(w http.ResponseWriter, kind string, run func(j *Job)) {
	j, err := mgr.Start(kind, run)
	respondJob(w, j, err)
}
func respondJob(w http.ResponseWriter, j *Job, err error) {
	if err != nil {
		writeErr(w, err.Error())
		return
	}
	mgr.tick()
	writeJSON(w, map[string]int64{"jobId": j.ID})
}

func qInt(r *http.Request, key string, def int) int {
	if v, err := strconv.Atoi(r.URL.Query().Get(key)); err == nil && v >= 0 {
		return v
	}
	return def
}

// ---------- 实时推送 ----------

func handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	sseClients.Add(1)
	defer func() {
		sseClients.Add(-1)
		lastClientAt.Store(time.Now().Unix())
	}()

	send := func() {
		b, _ := json.Marshal(mgr.snap.Load())
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
	}
	send()
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-t.C:
			send()
		}
	}
}

// ---------- 设置 ----------

func settingsFile() string {
	d, err := os.UserConfigDir()
	if err != nil {
		d = stateDir()
	}
	d = filepath.Join(d, "vcopy")
	_ = os.MkdirAll(d, 0700)
	return filepath.Join(d, "settings.json")
}

func handleGetSettings(w http.ResponseWriter, r *http.Request) {
	b, err := os.ReadFile(settingsFile())
	if err != nil || !json.Valid(b) {
		b = []byte("{}")
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(b)
}

func handleSaveSettings(w http.ResponseWriter, r *http.Request) {
	b, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil || !json.Valid(b) {
		writeErr(w, "参数错误")
		return
	}
	// 先写临时文件再改名：写到一半断电也不会把设置弄坏
	f := settingsFile()
	if e := atomicWrite(f, b); e != nil {
		writeErr(w, "保存设置失败："+humanError(e))
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// ---------- 目录浏览 ----------

func handleListDir(w http.ResponseWriter, r *http.Request) {
	p := expandHome(decodePath(r.URL.Query().Get("path")))
	if p == "" {
		if h, err := os.UserHomeDir(); err == nil {
			p = h
		}
	}
	if !filepath.IsAbs(p) {
		writeErr(w, "请输入完整路径")
		return
	}
	p = filepath.Clean(p)
	ents, err := listDirs(p)
	if err != nil {
		writeErr(w, "打不开这个文件夹："+humanError(err))
		return
	}
	parent := filepath.Dir(p)
	if parent == p {
		parent = ""
	}
	var crumbs []map[string]string
	for cur := p; ; {
		name := filepath.Base(cur)
		if v := filepath.VolumeName(cur); v != "" && (cur == v || cur == v+`\`) {
			name = v
		}
		crumbs = append([]map[string]string{{"name": displayPath(name), "path": encodePath(cur)}}, crumbs...)
		up := filepath.Dir(cur)
		if up == cur {
			break
		}
		cur = up
	}
	writeJSON(w, map[string]any{"path": encodePath(p), "display": displayPath(p), "parent": encodePath(parent), "crumbs": crumbs, "entries": ents})
}

// handlePickLevel “选择要拷的内容”逐层列出源文件夹
func handlePickLevel(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	root := expandHome(strings.TrimSpace(decodePath(q.Get("root"))))
	if !filepath.IsAbs(root) {
		writeErr(w, "请先选择从哪里拷")
		return
	}
	limit := qInt(r, "limit", 200)
	if limit > 1000 {
		limit = 1000
	}
	lv, err := listPickLevel(filepath.Clean(root), decodePath(q.Get("rel")), qInt(r, "offset", 0), limit)
	if err != nil {
		writeErr(w, "打不开这个文件夹："+humanError(err))
		return
	}
	writeJSON(w, lv)
}

func handleMkdir(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Parent string `json:"parent"`
		Name   string `json:"name"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		writeErr(w, "文件夹名称不合适")
		return
	}
	parent := expandHome(decodePath(req.Parent))
	if !filepath.IsAbs(parent) {
		writeErr(w, "请先选择要在哪个文件夹里新建")
		return
	}
	p := filepath.Join(parent, name)
	if err := os.Mkdir(p, 0755); err != nil {
		writeErr(w, "新建失败："+humanError(err))
		return
	}
	writeJSON(w, map[string]string{"path": encodePath(p)})
}

// ---------- 差异结果 ----------

func handleDiffTree(w http.ResponseWriter, r *http.Request) {
	d := mgr.Diff()
	if d == nil {
		writeJSON(w, TreeResult{Folders: []TreeFolder{}, Files: []DiffEntry{}})
		return
	}
	q := r.URL.Query()
	limit := qInt(r, "limit", 50)
	if limit > 500 {
		limit = 500
	}
	if id := qInt(r, "diffId", 0); id != 0 && int64(id) != d.ID {
		writeErr(w, errStale.Error())
		return
	}
	writeJSON(w, d.Tree(q.Get("kind"), decodePath(q.Get("prefix")), q.Get("q"), qInt(r, "offset", 0), limit))
}

func handleDiffSelect(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DiffID   int64  `json:"diffId"`
		Version  int64  `json:"version"`
		IDs      []int  `json:"ids"`
		Kind     string `json:"kind"`
		Prefix   string `json:"prefix"`
		Q        string `json:"q"`
		All      bool   `json:"all"`
		Selected bool   `json:"selected"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	mgr.mu.Lock()
	d := mgr.diff
	busy := false
	if j := mgr.cur; j != nil {
		j.mu.Lock()
		busy = !j.finished
		j.mu.Unlock()
	}
	if busy || d == nil || req.DiffID != d.ID || req.Version != d.Meta().Version {
		mgr.mu.Unlock()
		writeErr(w, errStale.Error())
		return
	}
	d.Select(req.IDs, req.Kind, decodePath(req.Prefix), req.Q, req.All, req.Selected)
	mgr.mu.Unlock()
	mgr.tick()
	writeJSON(w, d.Meta())
}

// ---------- 失败清单（按原因归类） ----------

type failGroup struct {
	Reason  string   `json:"reason"`
	Count   int      `json:"count"`
	Samples []string `json:"samples"`
}

func handleFailedGroups(w http.ResponseWriter, r *http.Request) {
	j := mgr.Current()
	groups := []*failGroup{}
	if j != nil {
		idx := map[string]*failGroup{}
		j.mu.Lock()
		for _, f := range j.failed {
			g := idx[f.Reason]
			if g == nil {
				g = &failGroup{Reason: f.Reason, Samples: []string{}}
				idx[f.Reason] = g
				groups = append(groups, g)
			}
			g.Count++
			if len(g.Samples) < 3 {
				g.Samples = append(g.Samples, f.Rel)
			}
		}
		j.mu.Unlock()
		sort.SliceStable(groups, func(a, b int) bool { return groups[a].Count > groups[b].Count })
	}
	writeJSON(w, groups)
}

func handleFailedItems(w http.ResponseWriter, r *http.Request) {
	j := mgr.Current()
	reason := r.URL.Query().Get("reason")
	offset, limit := qInt(r, "offset", 0), qInt(r, "limit", 50)
	items := []string{}
	total := 0
	if j != nil {
		j.mu.Lock()
		for _, f := range j.failed {
			if f.Reason != reason {
				continue
			}
			if total >= offset && len(items) < limit {
				items = append(items, f.Rel)
			}
			total++
		}
		j.mu.Unlock()
	}
	writeJSON(w, map[string]any{"total": total, "items": items})
}

// ---------- 导出完整清单 ----------

var kindText = map[string]string{"new": "目标里没有", "changed": "两边不一样", "extra": "只在目标里有"}

// csvSafe 以 = + - @ 开头的文件名，WPS/Excel 打开时会当成公式执行（U 盘里别人放的文件可能故意这样起名）。
// 前面加一个单引号，表格软件就只当文字显示
func csvSafe(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		if _, err := strconv.ParseFloat(s, 64); err != nil { // 普通负数不用处理
			return "'" + s
		}
	}
	return s
}
