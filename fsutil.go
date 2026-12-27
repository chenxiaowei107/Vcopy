package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
	"unsafe"
)

// ---------- 错误信息中文化 ----------

func humanError(err error) string {
	if err == nil {
		return ""
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		if t, ok := errnoText[errno]; ok {
			return t
		}
		return "出错了：" + errno.Error()
	}
	return err.Error()
}

func errnoIn(err error, set map[syscall.Errno]bool) bool {
	var errno syscall.Errno
	return errors.As(err, &errno) && set[errno]
}

// isTransient 是否值得自动重试（坏道、接触不良等偶发错误）
func isTransient(err error) bool { return errnoIn(err, transientErrnos) }

func isDeviceGone(err error) bool { return errnoIn(err, goneErrnos) }

// fatalKind 设备级故障的类别：full 磁盘满 / ro 变成只读 / io 读写出错或断开；其他错误返回 ""
func fatalKind(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return fatalErrnos[errno]
	}
	return ""
}

// ---------- 路径编码（兼容 GBK 等非 UTF-8 文件名）----------

const b64Prefix = "b64:"

// encodePath 非 UTF-8 路径用 base64 传给前端，保证原样往返
func encodePath(p string) string {
	if utf8.ValidString(p) && !strings.HasPrefix(p, b64Prefix) {
		return p
	}
	return b64Prefix + base64.RawURLEncoding.EncodeToString([]byte(p))
}

func decodePath(p string) string {
	if strings.HasPrefix(p, b64Prefix) {
		if b, err := base64.RawURLEncoding.DecodeString(p[len(b64Prefix):]); err == nil {
			return string(b)
		}
	}
	return p
}

// displayPath 仅用于显示
func displayPath(p string) string { return strings.ToValidUTF8(p, "�") }

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

// resolveExisting 解析符号链接；不存在的部分保持原样拼接
func resolveExisting(p string) string {
	p = filepath.Clean(p)
	rest := ""
	cur := p
	for {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			if rest == "" {
				return r
			}
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

func isWithin(child, parent string) bool {
	child, parent = pathKey(child), pathKey(parent)
	if !strings.HasSuffix(parent, string(os.PathSeparator)) {
		parent += string(os.PathSeparator)
	}
	return child+string(os.PathSeparator) == parent || strings.HasPrefix(child, parent)
}

// validatePair 校验源/目标目录，返回规范化后的绝对路径
func validatePair(srcIn, dstIn string, dstMustExist bool) (string, string, error) {
	src := expandHome(strings.TrimSpace(decodePath(srcIn)))
	dst := expandHome(strings.TrimSpace(decodePath(dstIn)))
	if src == "" || dst == "" {
		return "", "", errors.New("请先选择源文件夹和目标文件夹")
	}
	if !filepath.IsAbs(src) || !filepath.IsAbs(dst) {
		return "", "", errors.New("请填写完整的文件夹路径，或点“选择”来挑选")
	}
	src, dst = filepath.Clean(src), filepath.Clean(dst)
	st, err := os.Stat(src)
	if err != nil {
		return "", "", fmt.Errorf("源文件夹无法访问：%s", humanError(err))
	}
	if !st.IsDir() {
		return "", "", errors.New("源路径不是文件夹")
	}
	if dt, err := os.Stat(dst); err == nil {
		if !dt.IsDir() {
			return "", "", errors.New("目标路径是一个文件，不是文件夹")
		}
	} else if dstMustExist || !errors.Is(err, fs.ErrNotExist) {
		return "", "", fmt.Errorf("目标文件夹无法访问：%s", humanError(err))
	}
	if e := checkDir(src, false); e != nil {
		return "", "", e
	}
	if e := checkDir(dst, true); e != nil {
		return "", "", e
	}
	rs, rd := resolveExisting(src), resolveExisting(dst)
	if pathKey(rs) == pathKey(rd) {
		return "", "", errors.New("源文件夹和目标文件夹不能是同一个")
	}
	if isWithin(rd, rs) {
		return "", "", errors.New("目标文件夹不能位于源文件夹内部，否则会无限循环拷贝")
	}
	if isWithin(rs, rd) {
		return "", "", errors.New("源文件夹不能位于目标文件夹内部")
	}
	return src, dst, nil
}

// ---------- 过滤规则 ----------

var junkNames = map[string]bool{
	"$recycle.bin":              true,
	"system volume information": true,
	"thumbs.db":                 true,
	"ehthumbs.db":               true,
	"ehthumbs_vista.db":         true,
	".ds_store":                 true,
	"desktop.ini":               true,
	".spotlight-v100":           true,
	".trashes":                  true,
	".fseventsd":                true,
	".temporaryitems":           true,
	"lost+found":                true,
	"recycler":                  true,
	"found.000":                 true,
}

// isJunkName 只排除肯定没用的系统垃圾和 Office/WPS 临时文件
func isJunkName(name string) bool {
	lower := strings.ToLower(name)
	switch {
	case junkNames[lower]:
		return true
	case strings.HasPrefix(name, "._"), strings.HasPrefix(lower, ".trash-"):
		return true
	case strings.HasPrefix(name, "~$"): // Word/Excel/WPS 打开文档时生成的锁文件
		return true
	case strings.HasPrefix(lower, ".~lock.") && strings.HasSuffix(lower, "#"): // LibreOffice 锁文件
		return true
	case strings.HasSuffix(lower, ".tmp") && (strings.HasPrefix(lower, "~wrl") || strings.HasPrefix(lower, "~wrd") || strings.HasPrefix(lower, "~df")):
		return true // Word 自动保存临时文件
	}
	return false
}

type Filter struct {
	junk    bool
	include []string
	exclude []string
}

func parsePatterns(s string) []string {
	var out []string
	for _, p := range strings.FieldsFunc(s, func(r rune) bool {
		return r == ';' || r == '；' || r == ',' || r == '，' || r == '\n' || r == '|'
	}) {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" {
			continue
		}
		// ".docx" 视为 "*.docx"
		if strings.HasPrefix(p, ".") && !strings.ContainsAny(p, "*?[/") {
			p = "*" + p
		}
		p = strings.Trim(p, "/")
		out = append(out, p)
	}
	return out
}

func newFilter(junk bool, include, exclude string) *Filter {
	return &Filter{junk: junk, include: parsePatterns(include), exclude: parsePatterns(exclude)}
}

func matchAny(pats []string, name, rel string) bool {
	ln, lr := strings.ToLower(name), strings.ToLower(filepath.ToSlash(rel))
	for _, p := range pats {
		target := ln
		if strings.Contains(p, "/") {
			target = lr
		}
		if ok, _ := filepath.Match(p, target); ok {
			return true
		}
	}
	return false
}

func (f *Filter) SkipDir(name, rel string) bool {
	if f.junk && isJunkName(name) {
		return true
	}
	return matchAny(f.exclude, name, rel)
}

func (f *Filter) SkipFile(name, rel string) bool {
	if f.junk && isJunkName(name) {
		return true
	}
	if matchAny(f.exclude, name, rel) {
		return true
	}
	if len(f.include) > 0 && !matchAny(f.include, name, rel) {
		return true
	}
	return false
}

// ---------- 文件系统信息 ----------

func existingAncestor(p string) string {
	p = filepath.Clean(p)
	for {
		if _, err := os.Stat(p); err == nil {
			return p
		}
		parent := filepath.Dir(p)
		if parent == p {
			return p
		}
		p = parent
	}
}

type FsInfo struct {
	spaceKnown bool
	Path       string   `json:"path"`
	Removable  bool     `json:"removable"`
	Exists     bool     `json:"exists"`
	IsDir      bool     `json:"isDir"`
	Mount      string   `json:"mount"`
	Device     string   `json:"device"`
	FsType     string   `json:"fsType"`
	FsName     string   `json:"fsName"`
	Total      uint64   `json:"total"`
	Free       uint64   `json:"free"`
	ReadOnly   bool     `json:"readOnly"`
	Warnings   []string `json:"warnings"`
	NonEmpty   bool     `json:"nonEmpty"` // 文件夹里已经有东西（仅界面查询时填写）
	Cluster    uint64   `json:"-"`        // 分配单元（簇）大小，0 表示未知
}

func fsTypeName(t string) string {
	switch t {
	case "vfat", "msdos":
		return "FAT32"
	case "exfat":
		return "exFAT"
	case "ntfs", "ntfs3", "fuseblk":
		return "NTFS"
	case "ext2", "ext3", "ext4", "xfs", "btrfs":
		return strings.ToUpper(t[:1]) + t[1:]
	case "iso9660", "udf":
		return "光盘"
	case "cifs", "smb3", "nfs", "nfs4":
		return "网络共享"
	}
	return t
}

// dirNonEmpty 文件夹里有没有东西（只读一个名字，不遍历）
func dirNonEmpty(p string) bool {
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()
	names, _ := f.Readdirnames(1)
	return len(names) > 0
}

func isFAT(fsType string) bool { return fsType == "vfat" || fsType == "msdos" }

func isWindowsFS(fsType string) bool { return isFAT(fsType) || fsType == "exfat" }

func getFsInfo(path string) FsInfo {
	info := FsInfo{Path: encodePath(path), Warnings: []string{}}
	if st, err := os.Stat(path); err == nil {
		info.Exists = true
		info.IsDir = st.IsDir()
	}
	platformFsInfo(resolveExisting(existingAncestor(path)), &info)
	info.FsName = fsTypeName(info.FsType)
	if isFAT(info.FsType) {
		info.Warnings = append(info.Warnings, "这个盘是 FAT32 格式，放不下超过 4GB 的单个文件")
	}
	if info.ReadOnly {
		info.Warnings = append(info.Warnings, "这个盘是只读的，无法写入")
	}
	return info
}

var winReserved = map[string]bool{"con": true, "prn": true, "aux": true, "nul": true,
	"com1": true, "com2": true, "com3": true, "com4": true, "com5": true, "com6": true, "com7": true, "com8": true, "com9": true,
	"lpt1": true, "lpt2": true, "lpt3": true, "lpt4": true, "lpt5": true, "lpt6": true, "lpt7": true, "lpt8": true, "lpt9": true}

const badNameReason = "名字里有 : ? * 等符号（或以点、空格结尾），目标磁盘不支持，改个名字就能拷"

// invalidNameReason 目标为 Windows 类文件系统时，检查路径中每一段是否合法
func invalidNameReason(rel string) string {
	for _, seg := range strings.Split(rel, string(os.PathSeparator)) {
		if seg == "" {
			continue
		}
		if strings.ContainsAny(seg, `<>:"\|?*`) || strings.IndexFunc(seg, func(r rune) bool { return r < 0x20 }) >= 0 ||
			strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
			return badNameReason
		}
		base := strings.ToLower(seg)
		if i := strings.IndexByte(base, '.'); i >= 0 {
			base = base[:i]
		}
		if winReserved[base] {
			return badNameReason
		}
	}
	return ""
}

const fat32MaxFile = 4*1024*1024*1024 - 1

func sameMeta(srcSize int64, srcTime time.Time, dstSize int64, dstTime time.Time) bool {
	same, _ := sameMetaTZ(srcSize, srcTime, dstSize, dstTime, false)
	return same
}

// sameMetaTZ 高精度文件系统要求时间相同，只有 FAT 允许两秒偏差。
// tzTolerant 时（有一边是 FAT）：FAT 记录的是本地时间，Windows 写的 U 盘拿到时区设置不同的
// 麒麟上读，时间会正好差整小时，这种情况也视为相同，shifted 为 true。
func sameMetaTZ(srcSize int64, srcTime time.Time, dstSize int64, dstTime time.Time, tzTolerant bool) (same, shifted bool) {
	if srcSize != dstSize {
		return false, false
	}
	d := srcTime.Sub(dstTime)
	if d < 0 {
		d = -d
	}
	if d == 0 || tzTolerant && d <= 2*time.Second {
		return true, false
	}
	if tzTolerant && d <= 14*time.Hour+2*time.Second {
		if r := d % time.Hour; r <= 2*time.Second || r >= time.Hour-2*time.Second {
			return true, true
		}
	}
	return false, false
}

// foldName 不区分大小写的文件系统上用于判断“是不是同一个名字”
func foldName(s string) string { return strings.ToLower(s) }

// longPathName 给 Windows 绝对路径加上长路径前缀：C:\x → \\?\C:\x，\\srv\share → \\?\UNC\srv\share
func longPathName(p string) string {
	switch {
	case strings.HasPrefix(p, `\\?\`), strings.HasPrefix(p, `\\.\`):
		return p
	case strings.HasPrefix(p, `\\`):
		return `\\?\UNC\` + p[2:]
	case len(p) >= 3 && p[1] == ':' && p[2] == '\\':
		return `\\?\` + p
	}
	return p
}

// ---------- 目录浏览 ----------

type DirEntry struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Hidden bool   `json:"hidden"`
}

func listDirs(path string) ([]DirEntry, error) {
	ents, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	out := []DirEntry{}
	for _, e := range ents {
		full := filepath.Join(path, e.Name())
		isDir := e.IsDir()
		if e.Type()&fs.ModeSymlink != 0 {
			if st, err := os.Stat(full); err == nil && st.IsDir() {
				isDir = true
			}
		}
		if !isDir {
			continue
		}
		out = append(out, DirEntry{Name: displayPath(e.Name()), Path: encodePath(full), Hidden: isHiddenEntry(e)})
		if len(out) >= 10000 {
			break
		}
	}
	return out, nil
}

type Place struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	Kind      string `json:"kind"` // home, desktop, documents, downloads, pictures, root, usb, disk
	FsName    string `json:"fsName,omitempty"`
	Total     uint64 `json:"total,omitempty"`
	Free      uint64 `json:"free,omitempty"`
	Removable bool   `json:"removable,omitempty"`
}

func listPlaces() []Place {
	var out []Place
	if home, _ := os.UserHomeDir(); home != "" {
		out = append(out, Place{Name: "主目录", Path: encodePath(home), Kind: "home"})
		for _, x := range []struct{ key, name, kind string }{
			{"DESKTOP", "桌面", "desktop"}, {"DOCUMENTS", "文档", "documents"},
			{"DOWNLOAD", "下载", "downloads"}, {"PICTURES", "图片", "pictures"},
		} {
			if p := userDir(home, x.key); p != "" {
				out = append(out, Place{Name: x.name, Path: encodePath(p), Kind: x.kind})
			}
		}
	}
	vols := platformVolumes()
	sort.SliceStable(vols, func(a, b int) bool {
		if vols[a].Removable != vols[b].Removable {
			return vols[a].Removable
		}
		return vols[a].Name < vols[b].Name
	})
	out = append(out, vols...)
	if rootPath != "" {
		out = append(out, Place{Name: "计算机", Path: rootPath, Kind: "root"})
	}
	return out
}

// alignedBuf 按 4KB 对齐分配（Windows 无缓存读取要求缓冲区对齐）
func alignedBuf(size int) []byte {
	const align = 4096
	b := make([]byte, size+align)
	off := 0
	if r := int(uintptr(unsafe.Pointer(&b[0])) & (align - 1)); r != 0 {
		off = align - r
	}
	return b[off : off+size : off+size]
}

// bigFile 达到此大小的文件在机械硬盘/U 盘上一次只处理一个，避免磁头来回寻道
const bigFile = 16 << 20

type diskKind uint8

const (
	diskUnknown diskKind = iota // 包括无法判断介质的网络共享
	diskSSD
	diskHDD
	diskRemovable
)

type workerConfig struct {
	count          int
	bigLane        chan *copyBufs
	srcRotational  bool
	boostOverwrite bool
}

// 手动设置优先。自动模式下，机械盘或移动盘参与时仍只并行处理小文件。
func resolveWorkers(n int, src, dst diskKind) workerConfig {
	w := workerConfig{srcRotational: src == diskHDD || src == diskRemovable}
	if n > 0 {
		w.count = clampWorkers(n)
		return w
	}
	w.count = 8
	if src != diskSSD || dst != diskSSD {
		w.count = 4
		w.bigLane = make(chan *copyBufs, 1)
		w.bigLane <- &copyBufs{}
	}
	// SSD 同盘或跨盘、SSD 与固定机械盘之间可以重叠等待临时文件同步。
	w.boostOverwrite = src == diskSSD && (dst == diskSSD || dst == diskHDD) ||
		src == diskHDD && dst == diskSSD
	return w
}

// 串行处理的大文件共用一组缓冲区，从拷贝一直复用到核对。
// 归还前必须等该文件的读写协程退出。其余文件使用各协程自己的缓冲区。
func (w workerConfig) buffersFor(size int64, local *copyBufs) (*copyBufs, func()) {
	if w.bigLane == nil || size < bigFile {
		return local, func() {}
	}
	bufs := <-w.bigLane
	return bufs, func() { w.bigLane <- bufs }
}
