package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// launchWindow 优先用 Edge/Chrome 的 --app 独立窗口模式打开（Win10 自带 Edge），找不到则用默认浏览器
func launchWindow(url string) {
	var candidates []string
	if b := os.Getenv("KCOPY_BROWSER"); b != "" {
		candidates = append(candidates, b)
	}
	for _, base := range []string{os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramFiles"), os.Getenv("LocalAppData")} {
		if base == "" {
			continue
		}
		candidates = append(candidates,
			filepath.Join(base, `Microsoft\Edge\Application\msedge.exe`),
			filepath.Join(base, `Google\Chrome\Application\chrome.exe`))
	}
	profile := filepath.Join(stateDir(), "window-profile")
	for _, p := range candidates {
		if _, err := os.Stat(p); err != nil {
			continue
		}
		cmd := exec.Command(p, "--app="+url, "--user-data-dir="+profile, "--window-size=1180,820",
			"--no-first-run", "--no-default-browser-check", "--disable-features=Translate")
		if cmd.Start() == nil {
			go func() { _ = cmd.Wait() }()
			return
		}
	}
	// 找不到 Edge/Chrome：交给系统默认浏览器（用系统接口，不借道 rundll32，免得被安全软件当成可疑行为）
	verb, _ := windows.UTF16PtrFromString("open")
	target, _ := windows.UTF16PtrFromString(url)
	_ = windows.ShellExecute(0, verb, target, nil, nil, windows.SW_SHOWNORMAL)
}

// showMessage 程序是窗口程序（没有黑框），命令行里看不到打印的文字，所以用系统提示框告诉用户结果
func showMessage(msg string, isErr bool) {
	const mbOK, mbIconInfo, mbIconError = 0x0, 0x40, 0x10
	flags := uint32(mbOK | mbIconInfo)
	if isErr {
		flags = mbOK | mbIconError
	}
	text, _ := windows.UTF16PtrFromString(msg)
	title, _ := windows.UTF16PtrFromString(appTitle)
	_, _ = windows.MessageBox(0, text, title, flags)
}

func installDone() { showMessage("已在桌面创建 "+appTitle+" 快捷方式", false) }

var folderIDs = map[string]*windows.KNOWNFOLDERID{
	"DESKTOP":   windows.FOLDERID_Desktop,
	"DOCUMENTS": windows.FOLDERID_Documents,
	"DOWNLOAD":  windows.FOLDERID_Downloads,
	"PICTURES":  windows.FOLDERID_Pictures,
}

func userDir(home, key string) string {
	if id := folderIDs[key]; id != nil {
		if p, err := windows.KnownFolderPath(id, 0); err == nil {
			return p
		}
	}
	return ""
}

// setupAppIcon Windows 的图标已编进 exe（见 winres/），无需处理
func setupAppIcon() {}

// installShortcuts 在桌面创建快捷方式
// 直接调用系统的 IShellLink 接口（安装程序的标准做法），不再隐藏窗口调用 powershell，免得被安全软件误报
func installShortcuts() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	desk := userDir("", "DESKTOP")
	if desk == "" {
		return fmt.Errorf("找不到桌面文件夹")
	}
	return createShortcut(filepath.Join(desk, appTitle+".lnk"), exe, filepath.Dir(exe))
}

var (
	ole32                = windows.NewLazySystemDLL("ole32.dll")
	procCoCreateInstance = ole32.NewProc("CoCreateInstance")

	clsidShellLink  = windows.GUID{Data1: 0x00021401, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	iidIShellLinkW  = windows.GUID{Data1: 0x000214F9, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	iidIPersistFile = windows.GUID{Data1: 0x0000010B, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
)

// COM 虚函数表下标
const (
	vtQueryInterface      = 0
	vtRelease             = 2
	vtSetWorkingDirectory = 9  // IShellLinkW
	vtSetIconLocation     = 17 // IShellLinkW
	vtSetPath             = 20 // IShellLinkW
	vtPersistSave         = 6  // IPersistFile
)

// comCall 调用 COM 对象 obj 虚函数表里第 idx 个方法，返回 HRESULT
func comCall(obj unsafe.Pointer, idx int, args ...uintptr) error {
	vtbl := *(*unsafe.Pointer)(obj)
	fn := *(*uintptr)(unsafe.Add(vtbl, uintptr(idx)*unsafe.Sizeof(uintptr(0))))
	hr, _, _ := syscall.SyscallN(fn, append([]uintptr{uintptr(obj)}, args...)...)
	if int32(hr) < 0 {
		return fmt.Errorf("系统接口返回错误 0x%08X", uint32(hr))
	}
	return nil
}

func comRelease(obj unsafe.Pointer) { _ = comCall(obj, vtRelease) }

func createShortcut(lnk, target, workDir string) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	// S_FALSE(1) 表示本线程已初始化过，也算成功
	if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED); err != nil && err != syscall.Errno(1) {
		return fmt.Errorf("初始化系统组件失败: %v", err)
	}
	defer windows.CoUninitialize()

	const clsctxInprocServer = 1
	var link unsafe.Pointer
	hr, _, _ := procCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidShellLink)), 0, clsctxInprocServer,
		uintptr(unsafe.Pointer(&iidIShellLinkW)), uintptr(unsafe.Pointer(&link)))
	if int32(hr) < 0 || link == nil {
		return fmt.Errorf("创建快捷方式组件失败 0x%08X", uint32(hr))
	}
	defer comRelease(link)

	// 字符串缓冲区用 *uint16 持有，最后 KeepAlive，保证系统调用期间不被回收
	u16 := func(s string) *uint16 { p, _ := windows.UTF16PtrFromString(s); return p }
	pTarget, pDir, pLnk := u16(target), u16(workDir), u16(lnk)
	defer runtime.KeepAlive(pTarget)
	defer runtime.KeepAlive(pDir)
	defer runtime.KeepAlive(pLnk)

	if err := comCall(link, vtSetPath, uintptr(unsafe.Pointer(pTarget))); err != nil {
		return err
	}
	if err := comCall(link, vtSetWorkingDirectory, uintptr(unsafe.Pointer(pDir))); err != nil {
		return err
	}
	_ = comCall(link, vtSetIconLocation, uintptr(unsafe.Pointer(pTarget)), 0)

	var pf unsafe.Pointer
	if err := comCall(link, vtQueryInterface, uintptr(unsafe.Pointer(&iidIPersistFile)), uintptr(unsafe.Pointer(&pf))); err != nil {
		return err
	}
	defer comRelease(pf)
	return comCall(pf, vtPersistSave, uintptr(unsafe.Pointer(pLnk)), 1)
}
