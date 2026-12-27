package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

//go:embed web
var webFS embed.FS

// appVersion 版本号，编译时由 build.sh 写入（-X main.appVersion=1.2）
var appVersion = "dev"

const (
	appTitle    = "Vcopy"
	appAuthor   = "小巍工作室"
	cookieName  = "kc_token"
	idleTimeout = 90 * time.Second // 窗口关闭且无任务时，多久后自动退出
	bootGrace   = 3 * time.Minute  // 启动后等待窗口连接的宽限期
)

var (
	authToken  string
	listenAddr string

	sseClients   atomic.Int64
	lastClientAt atomic.Int64 // unix 秒：最后一次有客户端在线的时间
)

func main() {
	noWindow := flag.Bool("no-window", false, "只启动后台服务，不自动打开窗口（也不会空闲自动退出）")
	port := flag.Int("port", 0, "监听端口，默认随机")
	install := flag.Bool("install", false, "在开始菜单和桌面创建快捷方式")
	version := flag.Bool("version", false, "显示版本号和作者")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "%s\n\n用法：\n", versionLine())
		flag.PrintDefaults()
	}
	flag.Parse()

	if *version {
		showMessage(versionLine(), false)
		return
	}

	if *install {
		if err := installShortcuts(); err != nil {
			showMessage("创建快捷方式失败："+err.Error(), true)
			os.Exit(1)
		}
		installDone()
		return
	}

	// 单实例：已有实例在运行则直接唤起它的窗口
	if !*noWindow && activateExisting() {
		return
	}

	authToken = randomHex(16)
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		fmt.Fprintln(os.Stderr, "启动失败:", err)
		os.Exit(1)
	}
	listenAddr = ln.Addr().String()
	writeInstanceFile()

	// 终端输出只有自己看得到，给长期有效的地址（--no-window 时要靠它打开）；浏览器命令行里只放一次性令牌
	fmt.Printf("%s 已启动: http://%s/?t=%s\n", appTitle, listenAddr, authToken)
	url := fmt.Sprintf("http://%s/?t=%s", listenAddr, newLaunchToken())

	srv := &http.Server{Handler: withAuth(newRouter()), ReadHeaderTimeout: 10 * time.Second}

	go handleSignals()
	go setupAppIcon()
	if !*noWindow {
		lastClientAt.Store(time.Now().Add(bootGrace - idleTimeout).Unix())
		go launchWindow(url)
		go idleWatcher()
	}

	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func versionLine() string {
	return fmt.Sprintf("%s %s · 文件夹快速拷贝与差异对比 · 作者：%s", appTitle, appVersion, appAuthor)
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// gracefulExit 取消当前任务（让临时文件得到清理）后退出进程
func gracefulExit() {
	mgr.CancelAndWait(5 * time.Second)
	removeInstanceFile()
	os.Exit(0)
}

func handleSignals() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	<-ch
	gracefulExit()
}

// idleWatcher 窗口全部关闭、且没有正在执行的任务时自动退出，避免进程残留在后台
func idleWatcher() {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for range t.C {
		if sseClients.Load() > 0 {
			lastClientAt.Store(time.Now().Unix())
			continue
		}
		if mgr.Running() {
			continue
		}
		if time.Since(time.Unix(lastClientAt.Load(), 0)) > idleTimeout {
			gracefulExit()
		}
	}
}

// ---------- 安全：令牌 + Host/Origin 校验 ----------

func withAuth(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 防 DNS 重绑定：只接受 127.0.0.1:端口
		if r.Host != listenAddr {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		// 首次打开：URL 携带令牌，顺带种下 Cookie（供之后刷新用），但直接返回页面不做重定向——
		// 麒麟上的奇安信等老内核浏览器，重定向后首屏的子请求常常还带不上刚种的 Cookie，导致样式加载失败
		ok := false
		if t := r.URL.Query().Get("t"); tokenEq(t) || (r.URL.Path == "/" && useLaunchToken(t)) {
			ok = true
			if r.URL.Path == "/" {
				http.SetCookie(w, &http.Cookie{
					Name: cookieName, Value: authToken, Path: "/",
					HttpOnly: true, SameSite: http.SameSiteStrictMode,
				})
			}
		} else if c, err := r.Cookie(cookieName); err == nil && tokenEq(c.Value) {
			ok = true
		} else if tokenEq(r.Header.Get("X-Token")) {
			ok = true
		}
		if !ok {
			if r.URL.Path == "/" {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`<meta charset="utf-8"><body style="font:16px sans-serif;text-align:center;padding-top:80px;color:#555">会话已失效，请从桌面图标或开始菜单重新打开“` + appTitle + `”。</body>`))
				return
			}
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		// 跨站请求防护：带 Origin 的请求必须来自本页面
		if o := r.Header.Get("Origin"); o != "" && o != "http://"+listenAddr {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func tokenEq(s string) bool {
	return s != "" && subtle.ConstantTimeCompare([]byte(s), []byte(authToken)) == 1
}

// ---------- 一次性启动令牌 ----------
//
// 打开窗口时浏览器命令行里带的令牌，同一台电脑上的其他用户能从 /proc/<pid>/cmdline 看到。
// 所以命令行里只放一次性的启动令牌：首次打开页面后很快失效，之后靠 Cookie 和页面里的会话令牌。

const (
	launchTokenTTL   = 10 * time.Minute // 生成后多久内必须用掉（老电脑上浏览器启动可能很慢）
	launchTokenGrace = 15 * time.Second // 首次使用后的宽限期（个别浏览器会连续加载两次首页）
)

var (
	launchMu     sync.Mutex
	launchTokens = map[string]launchToken{}
)

type launchToken struct{ created, used time.Time }

func newLaunchToken() string {
	t := randomHex(16)
	launchMu.Lock()
	defer launchMu.Unlock()
	now := time.Now()
	for k, v := range launchTokens {
		if now.Sub(v.created) > launchTokenTTL {
			delete(launchTokens, k)
		}
	}
	launchTokens[t] = launchToken{created: now}
	return t
}

func useLaunchToken(t string) bool {
	if t == "" {
		return false
	}
	launchMu.Lock()
	defer launchMu.Unlock()
	v, ok := launchTokens[t]
	if !ok {
		return false
	}
	now := time.Now()
	if now.Sub(v.created) > launchTokenTTL || (!v.used.IsZero() && now.Sub(v.used) > launchTokenGrace) {
		delete(launchTokens, t)
		return false
	}
	if v.used.IsZero() {
		v.used = now
		launchTokens[t] = v
	}
	return true
}

// ---------- 单实例 ----------

type instanceInfo struct {
	Addr  string `json:"addr"`
	Token string `json:"token"`
	PID   int    `json:"pid"`
}

func stateDir() string {
	d, err := os.UserCacheDir()
	if err != nil {
		d = os.TempDir()
	}
	d = filepath.Join(d, "vcopy")
	_ = os.MkdirAll(d, 0700)
	return d
}

func instanceFile() string { return filepath.Join(stateDir(), "instance.json") }

func writeInstanceFile() {
	b, _ := json.Marshal(instanceInfo{Addr: listenAddr, Token: authToken, PID: os.Getpid()})
	_ = os.WriteFile(instanceFile(), b, 0600)
}

func removeInstanceFile() {
	b, err := os.ReadFile(instanceFile())
	if err != nil {
		return
	}
	var info instanceInfo
	if json.Unmarshal(b, &info) == nil && info.PID == os.Getpid() {
		_ = os.Remove(instanceFile())
	}
}

func activateExisting() bool {
	b, err := os.ReadFile(instanceFile())
	if err != nil {
		return false
	}
	var info instanceInfo
	if json.Unmarshal(b, &info) != nil || info.Addr == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+info.Addr+"/api/ping", nil)
	req.Header.Set("X-Token", info.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	token := info.Token // 老版本的实例没有一次性令牌接口，退回会话令牌
	if lt := requestLaunchToken(info); lt != "" {
		token = lt
	}
	url := fmt.Sprintf("http://%s/?t=%s", info.Addr, token)
	fmt.Println("已有实例在运行，正在打开窗口")
	launchWindow(url)
	return true
}

func requestLaunchToken(info instanceInfo) string {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+info.Addr+"/api/launch-token", nil)
	req.Header.Set("X-Token", info.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var out struct {
		Token string `json:"token"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&out) != nil {
		return ""
	}
	return out.Token
}

func staticHandler() http.Handler {
	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		panic(err)
	}
	fsrv := http.FileServer(http.FS(sub))
	var once sync.Once
	var page []byte
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			once.Do(func() { page = buildPage(sub) })
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write(page)
			return
		}
		fsrv.ServeHTTP(w, r)
	})
}

// buildPage 把样式和脚本内联进首页、并写入会话令牌：整页一次请求拿全，
// 不再依赖浏览器给子请求带 Cookie，也不会出现“首次打开没样式、刷新才正常”
func buildPage(sub fs.FS) []byte {
	read := func(name string) string {
		b, err := fs.ReadFile(sub, name)
		if err != nil {
			panic(err)
		}
		return string(b)
	}
	html := read("index.html")
	html = strings.ReplaceAll(html, "{{VERSION}}", appVersion)
	html = strings.Replace(html, `<link rel="stylesheet" href="app.css">`,
		"<meta name=\"kc-token\" content=\""+authToken+"\">\n<style>\n"+read("app.css")+"\n</style>", 1)
	html = strings.Replace(html, `<script src="app.js"></script>`, "<script>\n"+read("app.js")+"\n</script>", 1)
	// 窗口标题栏、任务栏图标取自页面图标：同样内联，不另发请求
	html = strings.Replace(html, `<link rel="icon" href="icon.png">`,
		`<link rel="icon" sizes="256x256" href="data:image/png;base64,`+base64.StdEncoding.EncodeToString([]byte(read("icon.png")))+`">`, 1)
	return []byte(html)
}
