package main

// 拷贝时“选择要拷的内容”：默认全选，可以逐层展开，取消或重新勾选任意文件夹、文件。
// © 小巍工作室

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// PickRule 一条勾选规则：Rel 是相对源文件夹的路径（"" 表示整个源文件夹），On 表示拷还是不拷。
// 没有规则的路径跟随离它最近的上级，最终都没有就是“拷”，所以源里之后新增的东西默认也会拷
type PickRule struct {
	Chain []string `json:"chain,omitempty"`
	Label string   `json:"label,omitempty"`
	Rel   string   `json:"rel"`
	On    bool     `json:"on"`
}

type picker struct {
	rules   map[string]bool
	onBelow map[string]bool // 下面还有被勾选内容的文件夹（自己没勾也要进去看）
}

// newPicker 没有规则时返回 nil，表示全部都拷
func newPicker(in []PickRule) (*picker, error) {
	if len(in) == 0 {
		return nil, nil
	}
	p := &picker{rules: map[string]bool{}, onBelow: map[string]bool{}}
	for _, r := range in {
		rel := filepath.Clean(decodePath(r.Rel))
		if rel == "" {
			rel = "."
		}
		if filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, errors.New("勾选的内容不在源文件夹里")
		}
		p.rules[rel] = r.On
		if r.On {
			for d := filepath.Dir(rel); ; d = filepath.Dir(d) {
				p.onBelow[d] = true
				if d == "." {
					break
				}
			}
		}
	}
	if p.state(".") || len(p.onBelow) > 0 {
		return p, nil
	}
	return nil, errors.New("还没有勾选要拷的内容")
}

// state 这个路径拷不拷
func (p *picker) state(rel string) bool {
	if p == nil {
		return true
	}
	for r := rel; ; r = filepath.Dir(r) {
		if v, ok := p.rules[r]; ok {
			return v
		}
		if r == "." {
			return true
		}
	}
}

// skipDir 整个文件夹都不用进去
func (p *picker) skipDir(rel string) bool {
	return p != nil && !p.state(rel) && !p.onBelow[rel]
}

// PickEntry 选择列表里的一项
type PickEntry struct {
	Name   string `json:"name"`
	Rel    string `json:"rel"`
	Dir    bool   `json:"dir"`
	Hidden bool   `json:"hidden,omitempty"`
	Size   int64  `json:"size,omitempty"`
}

type PickLevel struct {
	Folders    []PickEntry `json:"folders"`
	Files      []PickEntry `json:"files"`
	FilesTotal int         `json:"filesTotal"`
}

type pickItem struct {
	name   string
	size   int64
	hidden bool
}

type pickCacheEntry struct {
	path           string
	stamp          fs.FileInfo
	at             time.Time
	files, folders []pickItem
}

const (
	pickCacheBudget = 32 << 20
	pickCacheTTL    = time.Minute
)

var pickCache struct {
	sync.Mutex
	value  *pickCacheEntry
	expiry *time.Timer
}

// 排序键和系统目录项只在本次排序时使用。缓存仅保留文件名和显示所需的属性。
func buildPickIndex(ents []fs.DirEntry) (folders, files []pickItem, cost int64) {
	type sortable struct {
		key   string
		entry fs.DirEntry
	}
	items := make([]sortable, len(ents))
	left, right := 0, len(items)
	for _, e := range ents {
		var i int
		switch {
		case e.IsDir():
			i = left
			left++
		case e.Type().IsRegular():
			right--
			i = right
		default:
			continue
		}
		name := e.Name()
		items[i] = sortable{strings.ToLower(name), e}
		// 按 64 位 pickItem 和向上取整的文件名长度估算常驻开销。
		cost += 32 + int64((len(name)+15)&^15)
	}
	compact := func(group []sortable) []pickItem {
		slices.SortFunc(group, func(a, b sortable) int {
			if n := naturalCompare(a.key, b.key); n != 0 {
				return n
			}
			// 大小写或前导零不同的文件也要有稳定的分页顺序。
			return strings.Compare(a.entry.Name(), b.entry.Name())
		})
		out := make([]pickItem, len(group))
		for i, v := range group {
			e := v.entry
			out[i] = pickItem{name: e.Name(), hidden: isHiddenEntry(e)}
			// Windows 枚举时已返回大小。Linux 只为当前页查询属性。
			if runtime.GOOS == "windows" && !e.IsDir() {
				if info, err := e.Info(); err == nil {
					out[i].size = info.Size()
				}
			}
		}
		return out
	}
	return compact(items[:left]), compact(items[right:]), cost
}

func cachePickDir(c *pickCacheEntry, cost int64) {
	pickCache.Lock()
	defer pickCache.Unlock()
	if pickCache.expiry != nil {
		pickCache.expiry.Stop()
		pickCache.expiry = nil
	}
	pickCache.value = nil
	if cost > pickCacheBudget {
		return
	}
	pickCache.value = c
	pickCache.expiry = time.AfterFunc(pickCacheTTL, func() {
		pickCache.Lock()
		if pickCache.value == c {
			pickCache.value = nil
			pickCache.expiry = nil
		}
		pickCache.Unlock()
	})
}

// 仅缓存最近翻看的大目录。第一页总是刷新，后续页检查目录身份和修改时间。
func readPickDir(dir string, offset int) (*pickCacheEntry, error) {
	if err := checkDir(dir, false); err != nil {
		return nil, err
	}
	st, e := os.Stat(dir)
	if e != nil {
		return nil, e
	}
	pickCache.Lock()
	last := pickCache.value
	pickCache.Unlock()
	if offset > 0 && last != nil && last.path == dir && time.Since(last.at) < pickCacheTTL && st.ModTime().Equal(last.stamp.ModTime()) && os.SameFile(st, last.stamp) {
		return last, nil
	}
	f, e := os.Open(dir)
	if e != nil {
		return nil, e
	}
	ents, e := f.ReadDir(-1)
	f.Close()
	if e != nil {
		return nil, e
	}
	folders, files, cost := buildPickIndex(ents)
	c := &pickCacheEntry{path: dir, stamp: st, at: time.Now(), folders: folders, files: files}
	cachePickDir(c, cost)
	return c, nil
}

func listPickLevel(root, rel string, offset, limit int) (*PickLevel, error) {
	rel = filepath.Clean(rel)
	if !filepath.IsLocal(rel) || offset < 0 || limit < 0 {
		return nil, errors.New("路径或页码无效")
	}
	items, e := readPickDir(filepath.Join(root, rel), offset)
	if e != nil {
		return nil, e
	}
	out := &PickLevel{Folders: []PickEntry{}, Files: []PickEntry{}, FilesTotal: len(items.files)}
	entry := func(x pickItem, dir bool) PickEntry {
		return PickEntry{Name: displayPath(x.name), Rel: encodePath(filepath.Join(rel, x.name)), Hidden: x.hidden, Dir: dir, Size: x.size}
	}
	if offset == 0 {
		out.Folders = make([]PickEntry, 0, len(items.folders))
		for _, x := range items.folders {
			out.Folders = append(out.Folders, entry(x, true))
		}
	}
	offset = min(offset, len(items.files))
	page := items.files[offset : offset+min(limit, len(items.files)-offset)]
	out.Files = make([]PickEntry, 0, len(page))
	for _, x := range page {
		pe := entry(x, false)
		if runtime.GOOS != "windows" {
			if info, e := os.Lstat(joinRel(items.path, x.name)); e == nil {
				pe.Size = info.Size()
			}
		}
		out.Files = append(out.Files, pe)
	}
	return out, nil
}

// naturalCompare 数字按大小比：IMG_9 排在 IMG_10 前面，2月 排在 10月 前面
func naturalCompare(a, b string) int {
	for a != "" && b != "" {
		if a[0] >= '0' && a[0] <= '9' && b[0] >= '0' && b[0] <= '9' {
			da, db := digits(a), digits(b)
			x, y := strings.TrimLeft(a[:da], "0"), strings.TrimLeft(b[:db], "0")
			if len(x) != len(y) {
				return len(x) - len(y)
			}
			if cmp := strings.Compare(x, y); cmp != 0 {
				return cmp
			}
			a, b = a[da:], b[db:]
			continue
		}
		if a[0] != b[0] {
			return int(a[0]) - int(b[0])
		}
		a, b = a[1:], b[1:]
	}
	return len(a) - len(b)
}

func digits(s string) int {
	n := 0
	for n < len(s) && s[n] >= '0' && s[n] <= '9' {
		n++
	}
	return n
}
