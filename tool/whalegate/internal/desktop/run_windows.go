//go:build windows

package desktop

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"

	webview2 "github.com/jchv/go-webview2"
)

// ErrRuntimeMissing reports that the Edge WebView2 runtime is not installed.
//
// It is a distinct error because the remedy is different from every other
// failure: the user installs the runtime, or asks for browser mode. Retrying
// changes nothing.
var ErrRuntimeMissing = errors.New("desktop: Microsoft Edge WebView2 runtime is not installed")

var (
	kernel32DLL         = syscall.NewLazyDLL("kernel32.dll")
	advapi32DLL         = syscall.NewLazyDLL("advapi32.dll")
	user32DLL           = syscall.NewLazyDLL("user32.dll")
	gdi32DLL            = syscall.NewLazyDLL("gdi32.dll")
	shcoreDLL           = syscall.NewLazyDLL("shcore.dll")
	getCurrentProcess   = kernel32DLL.NewProc("GetCurrentProcess")
	openProcessToken    = advapi32DLL.NewProc("OpenProcessToken")
	getTokenInformation = advapi32DLL.NewProc("GetTokenInformation")
	closeHandle         = kernel32DLL.NewProc("CloseHandle")

	setProcessDpiAwarenessContext = user32DLL.NewProc("SetProcessDpiAwarenessContext")
	setProcessDPIAware            = user32DLL.NewProc("SetProcessDPIAware")
	getDpiForSystem               = user32DLL.NewProc("GetDpiForSystem")
	getDC                         = user32DLL.NewProc("GetDC")
	releaseDC                     = user32DLL.NewProc("ReleaseDC")
	getDeviceCaps                 = gdi32DLL.NewProc("GetDeviceCaps")
	systemParametersInfoW         = user32DLL.NewProc("SystemParametersInfoW")
	setProcessDpiAwareness        = shcoreDLL.NewProc("SetProcessDpiAwareness")
	setWindowPos                  = user32DLL.NewProc("SetWindowPos")
	setForegroundWindow           = user32DLL.NewProc("SetForegroundWindow")
	showWindow                    = user32DLL.NewProc("ShowWindow")
)

const (
	// HWND_TOPMOST/HWND_NOTOPMOST are the pseudo-handles -1/-2.
	hwndTopmost    = ^uintptr(0)
	hwndNotTopmost = ^uintptr(1)
	swRestore      = 9
	swpNoSize      = 0x0001
	swpNoMove      = 0x0002
	swpShowWindow  = 0x0040
)

const tokenIntegrityLevel = 25

// callIfAvailable invokes a lazily loaded Win32 function, reporting false when
// the entry point does not exist on this Windows version instead of panicking.
func callIfAvailable(proc *syscall.LazyProc, args ...uintptr) (uintptr, bool) {
	if proc.Find() != nil {
		return 0, false
	}
	r, _, _ := proc.Call(args...)
	return r, true
}

// enableDPIAwareness opts the process into per-monitor DPI awareness before any
// window exists. Without it Windows treats the process as DPI-unaware and DWM
// bitmap-upscales the whole window on scaled displays, which is what makes text
// and borders look blurry. Falls back to older APIs for Windows versions that
// lack per-monitor v2.
func enableDPIAwareness() {
	// DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 is (HANDLE)-4.
	if r, ok := callIfAvailable(setProcessDpiAwarenessContext, ^uintptr(3)); ok && r != 0 {
		return
	}
	// PROCESS_PER_MONITOR_DPI_AWARE = 2, returns S_OK (0) on success.
	if r, ok := callIfAvailable(setProcessDpiAwareness, 2); ok && r == 0 {
		return
	}
	if r, ok := callIfAvailable(setProcessDPIAware); ok && r != 0 {
		return
	}
}

// systemDPI returns the primary monitor's DPI (96 = 100% scaling).
func systemDPI() int {
	if r, ok := callIfAvailable(getDpiForSystem); ok && r != 0 {
		return int(r)
	}
	if hdc, ok := callIfAvailable(getDC, 0); ok && hdc != 0 {
		defer callIfAvailable(releaseDC, 0, hdc)
		// LOGPIXELSX = 88
		if r, ok := callIfAvailable(getDeviceCaps, hdc, 88); ok && r > 0 {
			return int(r)
		}
	}
	return 96
}

// workArea returns the primary monitor's usable rectangle in physical pixels.
func workArea() (int, int, bool) {
	var r struct{ Left, Top, Right, Bottom int32 }
	// SPI_GETWORKAREA = 0x0030
	if _, ok := callIfAvailable(systemParametersInfoW, 0x0030, 0, uintptr(unsafe.Pointer(&r)), 0); ok &&
		r.Right > r.Left && r.Bottom > r.Top {
		return int(r.Right - r.Left), int(r.Bottom - r.Top), true
	}
	return 0, 0, false
}

// scaleDIP converts device-independent pixels to physical pixels at dpi,
// rounding to the nearest pixel.
func scaleDIP(dip, dpi int) int {
	if dip <= 0 {
		return 0
	}
	if dpi <= 0 {
		dpi = 96
	}
	return (dip*dpi + 48) / 96
}

// fitWindowSize scales the desired window dimensions and keeps them inside the
// monitor work area, leaving a 16 DIP margin on each side. Passing a work area
// of 0 skips clamping.
func fitWindowSize(dipW, dipH, dpi, workW, workH int) (int, int) {
	w, h := scaleDIP(dipW, dpi), scaleDIP(dipH, dpi)
	margin := scaleDIP(16, dpi)
	if workW > 0 {
		maxW := workW - 2*margin
		if maxW < 480 {
			maxW = workW
		}
		if maxW > 0 && w > maxW {
			w = maxW
		}
	}
	if workH > 0 {
		maxH := workH - 2*margin
		if maxH < 360 {
			maxH = workH
		}
		if maxH > 0 && h > maxH {
			h = maxH
		}
	}
	return w, h
}

// bringToFront puts the new window above the window that launched it.
//
// SetForegroundWindow can be refused when the caller was not started by the
// foreground process. A short topmost pass changes the z-order regardless of
// that foreground lock, then the window returns to the normal band; ShowWindow
// also restores a window the runtime created minimized.
func bringToFront(view webview2.WebView) {
	hwnd := view.Window()
	if hwnd == nil {
		return
	}
	h := uintptr(hwnd)
	_, _, _ = showWindow.Call(h, swRestore)
	_, _, _ = setWindowPos.Call(h, hwndTopmost, 0, 0, 0, 0,
		swpNoSize|swpNoMove|swpShowWindow)
	_, _, _ = setWindowPos.Call(h, hwndNotTopmost, 0, 0, 0, 0,
		swpNoSize|swpNoMove|swpShowWindow)
	_, _, _ = setForegroundWindow.Call(h)
}

// lowIntegrityProcessRID reports the token integrity RID when it can be read.
// A false second result means token inspection failed and does not block launch.
func lowIntegrityProcessRID() (uint32, bool) {
	process, _, _ := getCurrentProcess.Call()
	var token uintptr
	ok, _, _ := openProcessToken.Call(process, 0x0008, uintptr(unsafe.Pointer(&token)))
	if ok == 0 || token == 0 {
		return 0, false
	}
	defer closeHandle.Call(token)
	return tokenIntegrityRID(token)
}

func tokenIntegrityRID(token uintptr) (uint32, bool) {
	var required uint32
	_, _, _ = getTokenInformation.Call(token, tokenIntegrityLevel, 0, 0, uintptr(unsafe.Pointer(&required)))
	if required < 16 {
		return 0, false
	}
	buf := make([]byte, required)
	ok, _, _ := getTokenInformation.Call(token, tokenIntegrityLevel, uintptr(unsafe.Pointer(&buf[0])), uintptr(required), uintptr(unsafe.Pointer(&required)))
	if ok == 0 {
		return 0, false
	}
	// Keep the SID pointer as unsafe.Pointer and do arithmetic with unsafe.Add.
	// Converting uintptr back to unsafe.Pointer is what vet flags: the GC is
	// allowed to move the object in between, and the check is right to complain.
	sid := *(*unsafe.Pointer)(unsafe.Pointer(&buf[0]))
	if sid == nil {
		return 0, false
	}
	count := *(*byte)(unsafe.Add(sid, 1))
	if count == 0 {
		return 0, false
	}
	return *(*uint32)(unsafe.Add(sid, uintptr(8+4*(count-1)))), true
}

func lowIntegrityRID(rid uint32, ok bool) bool { return ok && rid < 0x2000 }

// dataPath is where WebView2 keeps its profile for this application.
//
// The library's default is %AppData%\<exe name>, which ties the profile to the
// binary's file name: a renamed or upgraded copy starts with a cold profile and,
// worse, two differently named builds run side by side and fight over the same
// port. A fixed directory keyed to the application, not the file, avoids both.
func dataPath() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "whalegate", "webview"), nil
}

// Run opens the window and blocks until the user closes it.
//
// The call occupies the OS thread it is made on for the lifetime of the window,
// which is a requirement of the Win32 message loop; the caller must therefore
// have its servers running on their own goroutines before calling Run.
func Run(opts Options, log *slog.Logger) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if log == nil {
		log = slog.Default()
	}
	enableDPIAwareness()
	rid, inspected := lowIntegrityProcessRID()
	if inspected && lowIntegrityRID(rid, inspected) {
		log.Warn("low-integrity process cannot host WebView2; using browser console", "integrity_rid", rid)
		return fmt.Errorf("desktop: WebView2 is unavailable from a low-integrity workspace; use the browser console")
	}
	title := opts.Title
	if title == "" {
		title = "Whalegate"
	}
	width, height := opts.Width, opts.Height
	if width == 0 {
		width = 1160
	}
	if height == 0 {
		height = 740
	}
	dpi := systemDPI()
	workW, workH, _ := workArea()
	widthPx, heightPx := fitWindowSize(int(width), int(height), dpi, workW, workH)
	log.Debug("desktop window", "dpi", dpi, "width", widthPx, "height", heightPx)
	dp, err := dataPath()
	if err != nil {
		return fmt.Errorf("desktop: locate cache dir: %w", err)
	}

	w, err := newWebView(webview2.WebViewOptions{
		Debug:     false,
		AutoFocus: true,
		DataPath:  dp,
		WindowOptions: webview2.WindowOptions{
			Title:  title,
			Width:  uint(widthPx),
			Height: uint(heightPx),
			Center: true,
		},
	})
	if err != nil {
		return fmt.Errorf("desktop: create WebView2: %w", err)
	}
	if w == nil {
		return ErrRuntimeMissing
	}
	defer w.Destroy()

	w.Navigate(opts.URL)
	bringToFront(w)
	w.Run()

	// The message loop has returned: the window is destroyed and the servers can
	// stop. Running the hook here rather than in an atexit handler means cleanup
	// happens while the process is still healthy.
	if opts.OnClose != nil {
		opts.OnClose()
	}
	return nil
}

// newWebView isolates the third-party library's process-wide failure paths.
// Its Win32 callbacks contain log.Fatalf and may pass a nil controller on
// failure; recover those failures so the caller can use the browser fallback.
func newWebView(opts webview2.WebViewOptions) (view webview2.WebView, err error) {
	return createWebView(func() webview2.WebView { return webview2.NewWithOptions(opts) })
}

func createWebView(create func() webview2.WebView) (view webview2.WebView, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			view = nil
			err = fmt.Errorf("WebView2 initialization panicked: %v", recovered)
		}
	}()
	return create(), nil
}
