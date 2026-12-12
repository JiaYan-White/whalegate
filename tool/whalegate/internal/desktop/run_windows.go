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
	getCurrentProcess   = kernel32DLL.NewProc("GetCurrentProcess")
	openProcessToken    = advapi32DLL.NewProc("OpenProcessToken")
	getTokenInformation = advapi32DLL.NewProc("GetTokenInformation")
	closeHandle         = kernel32DLL.NewProc("CloseHandle")
)

const tokenIntegrityLevel = 25

// lowIntegrityProcess detects DSH's Low IL workspace sandbox. WebView2 cannot
// create a controller from a Low IL host, but the loopback web console still
// works in the default browser.
func lowIntegrityProcess() bool {
	rid, ok := lowIntegrityProcessRID()
	return ok && rid < 0x2000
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
	sid := *(*uintptr)(unsafe.Pointer(&buf[0]))
	if sid == 0 {
		return 0, false
	}
	count := *(*byte)(unsafe.Pointer(sid + 1))
	if count == 0 {
		return 0, false
	}
	return *(*uint32)(unsafe.Pointer(sid + uintptr(8+4*(count-1)))), true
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
		width = 900
	}
	if height == 0 {
		height = 620
	}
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
			Width:  width,
			Height: height,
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
