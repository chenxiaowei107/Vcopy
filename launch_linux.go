package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// 支持 --app 独立窗口模式的 Chromium 系浏览器（按优先级）
var appModeBrowsers = []string{
	"chromium", "chromium-browser",
	"qaxbrowser-safe-stable", "qaxbrowser-safe", "qaxbrowser", // 奇安信可信浏览器
	"browser360-cn-stable", "browser360-cn", // 360 安全浏览器
	"google-chrome-stable", "google-chrome",
	"microsoft-edge-stable", "microsoft-edge",
	"/opt/apps/com.qianxin.browser-stable/files/opt/qaxbrowser/qaxbrowser-safe",
	"/opt/apps/com.360.browser-stable/files/com.360.browser-stable/browser360-cn",
}

// launchWindow 优先以无地址栏的独立应用窗口打开，找不到则退回默认浏览器
func launchWindow(url string) {
	candidates := appModeBrowsers
	if b := os.Getenv("KCOPY_BROWSER"); b != "" {
		candidates = append([]string{b}, candidates...)
	}
	profile := filepath.Join(stateDir(), "window-profile")
	seedProfile(profile)
	for _, name := range candidates {
		p, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		cmd := exec.Command(p,
			"--app="+url,
			"--user-data-dir="+profile,
			"--window-size=1180,820",
			"--no-first-run",
			"--no-default-browser-check",
			"--disable-features=Translate",
			"--class=vcopy",
		)
		if cmd.Start() == nil {
			go func() { _ = cmd.Wait() }()
			return
		}
	}
	cmd := exec.Command("xdg-open", url)
	if cmd.Start() == nil {
		go func() { _ = cmd.Wait() }()
	}
}

// seedProfile 预置独立窗口所用浏览器配置，跳过首次运行向导（奇安信会弹“欢迎使用/设为默认浏览器”）
func seedProfile(dir string) {
	_ = os.MkdirAll(dir, 0700)
	if fr := filepath.Join(dir, "First Run"); !fileExists(fr) {
		_ = os.WriteFile(fr, nil, 0600)
	}
	lsPath := filepath.Join(dir, "Local State")
	state := map[string]any{}
	if b, err := os.ReadFile(lsPath); err == nil {
		_ = json.Unmarshal(b, &state)
	}
	qax, _ := state["qax"].(map[string]any)
	if qax == nil {
		qax = map[string]any{}
	}
	if qax["browser_get_started"] == true {
		return
	}
	qax["browser_get_started"] = true
	state["qax"] = qax
	if b, err := json.Marshal(state); err == nil {
		_ = os.WriteFile(lsPath, b, 0600)
	}
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// installIcon 把程序图标装到用户图标目录（内容没变就不重写），返回图标路径
func installIcon(home string) (string, error) {
	png, err := webFS.ReadFile("web/icon.png")
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".local/share/icons/hicolor/256x256/apps")
	p := filepath.Join(dir, "vcopy.png")
	if old, err := os.ReadFile(p); err == nil && bytes.Equal(old, png) {
		return p, nil
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	return p, os.WriteFile(p, png, 0644)
}

// setupAppIcon 每次启动时给程序文件本身贴上图标：Linux 的程序文件没法内嵌图标，
// 只能借文件管理器的“自定义图标”属性（麒麟文件管理器、Caja、Nautilus 都认）。
// 第一次双击运行之后，文件管理器里这个程序就显示 Vcopy 图标了。后台进行，不拖慢启动。
func setupAppIcon() {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	icon, err := installIcon(home)
	if err != nil {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	exe, _ = filepath.EvalSymlinks(exe)
	uri := (&url.URL{Scheme: "file", Path: icon}).String()
	if out, err := exec.Command("gio", "info", "-a", "metadata::custom-icon", exe).Output(); err == nil &&
		strings.Contains(string(out), uri) {
		return
	}
	_ = exec.Command("gio", "set", exe, "metadata::custom-icon", uri).Run()
}

// installShortcuts 生成开始菜单与桌面快捷方式，Exec 指向当前可执行文件的绝对路径
func installShortcuts() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe, _ = filepath.EvalSymlinks(exe)
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}

	iconPath, err := installIcon(home)
	if err != nil {
		return err
	}

	entry := fmt.Sprintf(`[Desktop Entry]
Type=Application
Name=%s
Comment=文件夹快速拷贝、断点续传、差异对比 · 小巍工作室
Exec="%s"
Icon=%s
Terminal=false
Categories=Utility;FileTools;
StartupWMClass=vcopy
`, appTitle, strings.ReplaceAll(exe, `"`, `\"`), iconPath)

	appDir := filepath.Join(home, ".local/share/applications")
	if err := os.MkdirAll(appDir, 0755); err != nil {
		return err
	}
	menuFile := filepath.Join(appDir, "vcopy.desktop")
	if err := os.WriteFile(menuFile, []byte(entry), 0755); err != nil {
		return err
	}
	fmt.Println("已创建开始菜单项:", menuFile)

	if desk := userDir(home, "DESKTOP"); desk != "" {
		deskFile := filepath.Join(desk, "vcopy.desktop")
		if err := os.WriteFile(deskFile, []byte(entry), 0755); err == nil {
			// 标记为可信，桌面上可直接双击（部分桌面环境仍需右键“允许启动”）
			_ = exec.Command("gio", "set", deskFile, "metadata::trusted", "true").Run()
			fmt.Println("已创建桌面快捷方式:", deskFile)
		}
	}
	return nil
}

// showMessage 命令行里运行，直接打印
func showMessage(msg string, isErr bool) {
	if isErr {
		fmt.Fprintln(os.Stderr, msg)
		return
	}
	fmt.Println(msg)
}

// installDone 每个快捷方式创建时已经打印过位置
func installDone() {}

// userDir 读取 ~/.config/user-dirs.dirs 中的 XDG 目录（桌面、文档等）
func userDir(home, key string) string {
	b, err := os.ReadFile(filepath.Join(home, ".config/user-dirs.dirs"))
	if err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(line)
			prefix := "XDG_" + key + "_DIR="
			if !strings.HasPrefix(line, prefix) {
				continue
			}
			v := strings.Trim(strings.TrimPrefix(line, prefix), `"`)
			v = strings.ReplaceAll(v, "$HOME", home)
			if st, err := os.Stat(v); err == nil && st.IsDir() && v != home {
				return v
			}
		}
	}
	fallback := map[string][]string{
		"DESKTOP":   {"桌面", "Desktop"},
		"DOCUMENTS": {"文档", "Documents"},
		"DOWNLOAD":  {"下载", "Downloads"},
		"PICTURES":  {"图片", "Pictures"},
	}
	for _, n := range fallback[key] {
		p := filepath.Join(home, n)
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return p
		}
	}
	return ""
}
